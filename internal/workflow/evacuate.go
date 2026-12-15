package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

// EvacuateFromDevbox moves a started V1 (paseo) run off an expiring devbox back to its workflow's
// home host, asking the run's orchestrator to push its work branch before teardown and re-queuing
// the run on its home host while preserving its step and worktree branch. Returns an error if no
// non-ephemeral home host is available or if the run is not a V1 run, so the caller can fall back
// to canceling the run.
func (e *Engine) EvacuateFromDevbox(ctx context.Context, account int64, runID, reason string) error {
	if !uuidRe.MatchString(runID) {
		return ErrNotFound
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "devbox hit hard lifetime/spend cap"
	}
	ctx, flushPushes := e.CollectPushes(ctx)
	err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		// Unlocked peek to determine current host and target home host so queue locks are taken
		// before locking the run row (matching lockQueues -> FOR UPDATE OF r order everywhere).
		peek, err := scanRun(tx.QueryRow(ctx, runSelect+"WHERE r.id = $1 AND r.account_id = $2", runID, account))
		if err != nil {
			return err
		}
		switch peek.Status {
		case Succeeded, Failed, Canceled:
			return nil
		}
		if peek.Runtime != "" && peek.Runtime != RuntimePaseo {
			return fmt.Errorf("run %s uses runtime %q; only V1 paseo runs evacuate to a home host", runID, peek.Runtime)
		}
		homeHost, err := resolveHomeHost(ctx, tx, peek)
		if err != nil {
			return err
		}
		if homeHost == "" {
			return fmt.Errorf("no non-ephemeral home host available for run %s", runID)
		}
		if err := lockQueues(ctx, tx, peek.Host, homeHost); err != nil {
			return err
		}
		r, err := scanRun(tx.QueryRow(ctx, runSelect+"WHERE r.id = $1 AND r.account_id = $2 FOR UPDATE OF r", runID, account))
		if err != nil {
			return err
		}
		switch r.Status {
		case Succeeded, Failed, Canceled:
			return nil
		}
		if r.Host != peek.Host {
			return nil // already moved elsewhere
		}

		now := e.Now()
		// Ask the orchestrator on the expiring devbox to push its work branch before the box is wiped.
		// If there is no work branch (or only a project finder), cancel the old agent cleanly.
		if r.Orchestrator != "" && r.Branch != "" {
			msg := fmt.Sprintf(
				"URGENT: This ephemeral devbox (%s) is tearing down (%s). This run is being moved back to %s at step %d on branch %s.\n\n"+
					"Immediately commit any uncommitted work and push branch `%s` to origin (`git push -u origin %s`), then stop all work on this host.",
				r.Host, reason, homeHost, r.Step+1, r.Branch, r.Branch, r.Branch,
			)
			args, _ := json.Marshal(hostclient.AgentArgs{
				AgentID:  r.Orchestrator,
				Text:     msg,
				Behavior: hostclient.Queue,
			})
			if _, err := fleet.EnqueueTx(ctx, tx, r.Host, hostclient.SendMessageKind, args, 2*time.Minute, now); err != nil {
				return err
			}
		} else {
			for _, agent := range []string{r.Orchestrator, r.ProjectAgent} {
				if agent != "" {
					args, _ := json.Marshal(hostclient.AgentArgs{AgentID: agent})
					if _, err := fleet.EnqueueTx(ctx, tx, r.Host, hostclient.CancelAgentKind, args, commandTTL, now); err != nil {
						return err
					}
					break
				}
			}
		}

		if _, err := e.resolveModelWait(ctx, tx, r.ID, "evacuated", nil); err != nil {
			return err
		}
		if err := fleet.CaptureWorkflowAgents(ctx, tx, r.Host, r.ID, now); err != nil {
			return err
		}

		est, err := repositoryMemory(ctx, tx, r.Account, homeHost, r.WorkflowID, r.Repo, r.ProjectSelected)
		if err != nil {
			return err
		}

		if _, err := tx.Exec(ctx, `UPDATE workflow_runs
			SET host = $2,
			    host_chosen = $3,
			    status = $4,
			    workspace_id = '',
			    orchestrator_id = '',
			    project_agent_id = '',
			    pending_command = NULL,
			    launch_command = NULL,
			    park_command = NULL,
			    launched_at = NULL,
			    start_retries = 0,
			    start_retry_at = NULL,
			    start_retry_queued = false,
			    resume_queued_at = NULL,
			    resume_prompt = '',
			    resume_event_id = NULL,
			    reconnect_wait_due_at = NULL,
			    queue_reason = '',
			    estimated_memory_bytes = $5,
			    estimated_memory_source = $6,
			    moved_at = $7,
			    host_moves = host_moves + 1,
			    updated_at = $7,
			    finished_at = NULL
			WHERE id = $1`,
			r.ID, homeHost, homeHost != r.Def.Host, Queued, est.Bytes, est.Source, now); err != nil {
			return err
		}

		moveReason := fmt.Sprintf("%s; evacuated from %s to home host %s", reason, r.Host, homeHost)
		if _, err := tx.Exec(ctx, `INSERT INTO workflow_run_host_moves (run_id, account_id, at, from_host, to_host, kind, reason)
			VALUES ($1, $2, $3, $4, $5, 'reschedule', $6)`,
			r.ID, r.Account, now, r.Host, homeHost, moveReason); err != nil {
			return err
		}

		detail := fmt.Sprintf("moved from %s to %s: %s (re-queued on home host, keeping step %d", r.Host, homeHost, reason, r.Step+1)
		if r.Branch != "" {
			detail += " and branch " + r.Branch
		}
		detail += ")"
		if err := e.event(ctx, tx, r, "moved", nil, nil, detail); err != nil {
			return err
		}
		e.logAdmission(homeHost, r.ID, "move", fmt.Sprintf("reschedule from %s: %s", r.Host, reason), "none")
		_, err = tx.Exec(ctx, fleet.NotifySQL, fleet.WorkflowRunTopic(r.ID))
		return err
	})
	if err == nil {
		flushPushes()
	}
	return err
}

// resolveHomeHost picks the non-ephemeral home host for r:
//  1. The workflow definition's configured host (when named, owned, non-ephemeral, and not r.Host).
//  2. The most recent non-ephemeral host r moved from in workflow_run_host_moves.
//  3. Any non-ephemeral, unarchived host of r.Account (preferring one reporting r.Repo, then connected).
func resolveHomeHost(ctx context.Context, tx pgx.Tx, r run) (string, error) {
	isValidHome := func(host string) (bool, error) {
		if host == "" || host == HostAuto || host == r.Host {
			return false, nil
		}
		var ok bool
		err := tx.QueryRow(ctx, `SELECT EXISTS (
			SELECT 1 FROM host_keys k
			JOIN hosts h ON h.name = k.host
			WHERE k.account_id = $1 AND k.host = $2 AND NOT h.ephemeral AND h.archived_at IS NULL
		)`, r.Account, host).Scan(&ok)
		return ok, err
	}

	if ok, err := isValidHome(r.Def.Host); err != nil {
		return "", err
	} else if ok {
		return r.Def.Host, nil
	}

	var prevHost string
	err := tx.QueryRow(ctx, `SELECT m.from_host
		FROM workflow_run_host_moves m
		JOIN host_keys k ON k.host = m.from_host AND k.account_id = $2
		JOIN hosts h ON h.name = m.from_host
		WHERE m.run_id = $1 AND m.from_host <> $3 AND NOT h.ephemeral AND h.archived_at IS NULL
		ORDER BY m.at DESC, m.id DESC
		LIMIT 1`, r.ID, r.Account, r.Host).Scan(&prevHost)
	if err == nil && prevHost != "" {
		return prevHost, nil
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}

	var fallback string
	err = tx.QueryRow(ctx, `SELECT k.host
		FROM host_keys k
		JOIN hosts h ON h.name = k.host
		WHERE k.account_id = $1 AND k.host <> $2 AND NOT h.ephemeral AND h.archived_at IS NULL
		ORDER BY
			($3 <> '' AND EXISTS (SELECT 1 FROM host_repositories hr WHERE hr.host = k.host AND hr.directory = $3)) DESC,
			(h.stream_id IS NOT NULL AND h.connected) DESC,
			k.host
		LIMIT 1`, r.Account, r.Host, r.Repo).Scan(&fallback)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return fallback, err
}
