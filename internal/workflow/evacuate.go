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

// EvacuateFromDevbox moves a started V1 (paseo) run off a devbox that is expiring, or lacks a login
// the run needs (devbox_return.go), back to its home host (resolveHomeHost): re-queued there with
// its step and worktree branch, which the caller has had the box push. Returns an error if no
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
		homeHost, err := resolveHomeHost(ctx, tx, peek, repoRef{peek.Host, peek.Repo})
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
		// Cancel any active agent on the devbox cleanly (the caller's devbox_push_branch command has
		// ended before evacuation).
		for _, agent := range []string{r.Orchestrator, r.ProjectAgent} {
			if agent != "" {
				args, _ := json.Marshal(hostclient.AgentArgs{AgentID: agent})
				if _, err := fleet.EnqueueTx(ctx, tx, r.Host, hostclient.CancelAgentKind, args, commandTTL, now); err != nil {
					return err
				}
				break
			}
		}

		if _, err := e.resolveModelWait(ctx, tx, r.ID, "evacuated", nil); err != nil {
			return err
		}
		if err := fleet.CaptureWorkflowAgents(ctx, tx, r.Host, r.ID, now); err != nil {
			return err
		}

		repo, requested, err := r.reposOn(ctx, tx, homeHost)
		if err != nil {
			return err
		}
		est, err := repositoryMemory(ctx, tx, r.Account, homeHost, r.WorkflowID, repo, r.ProjectSelected)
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
			    reconnect_wait_due_at = NULL,
			    queue_reason = '',
			    estimated_memory_bytes = $5,
			    estimated_memory_source = $6,
			    burst_accepted_at = NULL,
			    repo = $8,
			    requested_repo = $9,
			    host_named = CASE WHEN host_named THEN NULL ELSE host_named END, -- not the host it was named for
			    moved_at = $7,
			    host_moves = host_moves + 1,
			    updated_at = $7,
			    finished_at = NULL
			WHERE id = $1`,
			r.ID, homeHost, homeHost != r.Def.Host, Queued, est.Bytes, est.Source, now, repo, requested); err != nil {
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

// resolveHomeHost picks the non-ephemeral home host for r (r.ID may be empty: a run not made yet):
//  1. The most recent non-ephemeral host r moved from in workflow_run_host_moves.
//  2. The workflow definition's configured host (when named, owned, non-ephemeral, and not r.Host).
//  3. Any non-ephemeral, unarchived host of r.Account (preferring one with repo, then connected).
//
// None is a laptop, except the workflow's own host (withoutLaptops).
func resolveHomeHost(ctx context.Context, tx pgx.Tx, r run, repo repoRef) (string, error) {
	permanent := func(sql string, args ...any) ([]string, error) {
		rows, err := tx.Query(ctx, sql, args...)
		if err != nil {
			return nil, err
		}
		hosts, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return nil, err
		}
		return withoutLaptops(ctx, tx, hosts, []string{r.Def.Host})
	}
	known, err := permanent(`SELECT c.host FROM (
			SELECT m.from_host AS host, 1 AS rank, m.id FROM workflow_run_host_moves m WHERE m.run_id = NULLIF($1, '')::uuid
			UNION ALL SELECT $4, 2, 0) c
		JOIN host_keys k ON k.host = c.host AND k.account_id = $2
		JOIN hosts h ON h.name = c.host
		WHERE c.host <> $3 AND NOT h.ephemeral AND h.archived_at IS NULL
		ORDER BY c.rank, c.id DESC`, r.ID, r.Account, r.Host, r.Def.Host)
	if err != nil {
		return "", err
	}
	if len(known) > 0 {
		return known[0], nil
	}

	hosts, err := permanent(`SELECT k.host
		FROM host_keys k
		JOIN hosts h ON h.name = k.host
		WHERE k.account_id = $1 AND k.host <> $2 AND NOT h.ephemeral AND h.archived_at IS NULL
		ORDER BY (h.stream_id IS NOT NULL AND h.connected) DESC, k.host`, r.Account, r.Host)
	if err != nil || len(hosts) == 0 {
		return "", err
	}
	if repo.dir != "" {
		places, err := loadRepoPlaces(ctx, tx, r.Account)
		if err != nil {
			return "", err
		}
		for _, h := range hosts {
			if _, ok := places.on(h, repo); ok {
				return h, nil
			}
		}
	}
	return hosts[0], nil
}

// loadRescheduledResumeContext builds the handoff section included in OrchestratorPrompt when a
// rescheduled V1 run restarts on its home host: the move reason, resumed step, worktree branch,
// and any undelivered human reply or latest reply/ask context.
func loadRescheduledResumeContext(ctx context.Context, tx pgx.Tx, r run, d Definition) (string, error) {
	var fromHost, moveReason string
	err := tx.QueryRow(ctx, `SELECT from_host, reason
		FROM workflow_run_host_moves
		WHERE run_id = $1 AND kind = 'reschedule'
		ORDER BY at DESC, id DESC LIMIT 1`, r.ID).Scan(&fromHost, &moveReason)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}

	var b strings.Builder
	b.WriteString("Resumed after host move:")
	if fromHost != "" {
		fmt.Fprintf(&b, " this run was moved from %s to %s", fromHost, r.Host)
	} else {
		fmt.Fprintf(&b, " this run was moved to %s", r.Host)
	}
	if strings.TrimSpace(moveReason) != "" {
		fmt.Fprintf(&b, " (%s)", strings.TrimSpace(moveReason))
	}
	b.WriteString(".\n")
	if r.Step >= 0 && r.Step < len(d.Steps) {
		fmt.Fprintf(&b, "- Resuming at step %d of %d: %s (id %s). Do not redo completed earlier steps.\n",
			r.Step+1, len(d.Steps), d.Steps[r.Step].Title, d.Steps[r.Step].ID)
		b.WriteString("- Part of this step may already be done, including actions outside this repository: a message or email sent, an order or payment placed, a form submitted, a push. " +
			"Check what was done (sent mail, the service itself, this run's page and branch) before you act, and never repeat one.\n")
	}
	if r.Branch != "" {
		fmt.Fprintf(&b, "- Worktree branch: %s. Inspect `git status` and `git log` to see work already committed on this branch.\n", r.Branch)
	}

	var missing string
	if err := tx.QueryRow(ctx, `SELECT coalesce((SELECT text FROM workflow_run_events
		WHERE run_id = $1 AND kind = 'devbox_return' ORDER BY id DESC LIMIT 1), '')`, r.ID).Scan(&missing); err != nil {
		return "", err
	}
	if missing != "" {
		fmt.Fprintf(&b, "\nWhat the agent there said it was missing (try it again here before you ask anyone):\n\n%s\n", missing)
	}

	if strings.TrimSpace(r.ResumePrompt) != "" {
		fmt.Fprintf(&b, "\nUndelivered human reply from before the move:\n\n%s\n", strings.TrimSpace(r.ResumePrompt))
	} else {
		// Check whether a reply event arrived after the latest ask event (e.g. human answered
		// right before teardown), and surface it so the new orchestrator has the answer.
		var latestReply string
		var replyAt time.Time
		err := tx.QueryRow(ctx, `SELECT text, at FROM workflow_run_events
			WHERE run_id = $1 AND kind = 'reply'
			ORDER BY id DESC LIMIT 1`, r.ID).Scan(&latestReply, &replyAt)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return "", err
		}
		if strings.TrimSpace(latestReply) != "" {
			fmt.Fprintf(&b, "\nLatest human reply recorded before the move:\n\n%s\n", strings.TrimSpace(latestReply))
		}
	}
	return b.String(), nil
}
