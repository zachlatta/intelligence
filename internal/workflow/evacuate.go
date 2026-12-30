package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

// EvacuateFromDevbox moves a started V1 (paseo) run off a devbox that is expiring, or lacks a login
// the run needs (devbox_return.go), back to its home host (resolveHomeHost): re-queued there with
// its step, its sign-off approval (moved_approval.go) and its worktree branch, which the caller has
// had the box save (SaveDevboxWork). Returns a *Refusal if no non-ephemeral host of the account's has
// its project, and an error if that work is not stored or the run is not a V1 run, so the caller can
// fall back to stopping the run.
func (e *Engine) EvacuateFromDevbox(ctx context.Context, account int64, runID, reason string) error {
	return e.evacuate(ctx, account, runID, reason, reason)
}

// evacuate is EvacuateFromDevbox with a reason of its own for the server's log, which holds no agent's words.
func (e *Engine) evacuate(ctx context.Context, account int64, runID, reason, logged string) error {
	if !uuidRe.MatchString(runID) {
		return ErrNotFound
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "devbox hit hard lifetime/spend cap"
		logged = reason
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
		if peek.FixedAction != "" {
			return nil // no agent of it to start at home: it ends by itself, its box gone or not (fixed_action.go)
		}
		if peek.Runtime != "" && peek.Runtime != RuntimePaseo {
			return fmt.Errorf("run %s uses runtime %q; only V1 paseo runs evacuate to a home host", runID, peek.Runtime)
		}
		if box, err := IsDevbox(ctx, tx, peek.Host); err != nil || !box {
			return err // home already: a teardown and a missing login may both send it
		}
		homeHost, why, err := resolveHomeHost(ctx, tx, peek, peek.repoRefs())
		if err != nil {
			return err
		}
		if homeHost == "" {
			return conflict("no non-ephemeral home host for run %s: %s", runID, why)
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
		if r.Branch != "" {
			// It never starts at home without what it did here, or on a box before this one.
			var saved, before bool
			if err := tx.QueryRow(ctx, `SELECT coalesce(bool_or(from_host = $2), false), coalesce(bool_or(head <> ''), false)
				FROM run_handovers WHERE run_id = $1 AND `+handoverOpen, r.ID, r.Host).Scan(&saved, &before); err != nil {
				return err
			}
			workspace, err := workspaceOnBox(ctx, tx, r.Host, r.WorkspaceID, r.Branch)
			if err != nil {
				return err
			}
			if !saved && workspace != "" {
				return fmt.Errorf("run %s: its work on %s is not saved yet", r.ID, r.Host)
			}
			if !saved && !before { // no agent of it started on a box: home starts it from the default branch
				if _, err := tx.Exec(ctx, `INSERT INTO run_handovers (account_id, run_id, from_host, branch, started_at, stored_at, dropped_at, dropped_why)
					VALUES ($1, $2, $3, $4, $5, $5, $5, 'nothing to carry')`, r.Account, r.ID, r.Host, r.Branch, now); err != nil {
					return err
				}
			}
		}
		// Cancel any active agent on the devbox cleanly.
		for _, agent := range []string{r.Orchestrator, r.ProjectAgent} {
			if agent != "" {
				args, _ := json.Marshal(hostclient.AgentArgs{AgentID: agent})
				if _, err := fleet.EnqueueTx(ctx, tx, r.Host, hostclient.CancelAgentKind, args, commandTTL, now); err != nil {
					return err
				}
				break
			}
		}

		if _, err := e.resolveModelWait(ctx, tx, r.ID, "evacuated"); err != nil {
			return err
		}
		if err := e.carryMessages(ctx, tx, r, homeHost); err != nil {
			return err
		}
		if err := fleet.CaptureWorkflowAgents(ctx, tx, r.Host, r.ID, now); err != nil {
			return err
		}

		repo, requested, lacks, err := r.reposOn(ctx, tx, homeHost)
		if err != nil {
			return err
		}
		if lacks != "" { // its project was chosen, or the host reported, since the peek
			return conflict("no non-ephemeral home host for run %s: %s", runID, lacks)
		}
		est, err := repositoryMemory(ctx, tx, r.Account, homeHost, r.WorkflowID, repo, r.ProjectSelected)
		if err != nil {
			return err
		}

		// A run whose step needs the answer to an ask ahead, or that waits on an ask for a secret or one
		// that is Zach's alone to answer, waits for it at home without an agent, its ask still on show,
		// and starts with the answer (answerForHome). An approval with a hold is that answer.
		status, note := Queued, ""
		ahead, err := openAheadAsk(ctx, tx, r.ID)
		if err != nil {
			return err
		}
		if ahead.Open && r.Step >= ahead.Step {
			status, note = Waiting, ahead.Note
		} else if r.Status == Waiting {
			by, err := ownerOnlyAsk(ctx, tx, r)
			if err != nil {
				return err
			}
			held, err := waitingHold(ctx, tx, r.ID)
			if err != nil {
				return err
			}
			secrets, err := pendingSecretNames(ctx, tx, r.ID)
			if err != nil {
				return err
			}
			if (by != "" && held == "") || len(secrets) > 0 {
				status = Waiting
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE workflow_runs
			SET host = $2,
			    host_chosen = $3,
			    status = $4,
			    note = CASE WHEN $10 <> '' THEN $10 ELSE note END,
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
			    -- The recovery fences the old host's agents. The fresh orchestrator gets what it held back.
			    resume_prompt = resume_prompt || coalesce((SELECT string_agg(E'\n\n' || value, '' ORDER BY key::bigint)
			        FROM jsonb_each_text(orchestrator_recovery->'pending')), ''),
			    orchestrator_recovery = NULL,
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
			r.ID, homeHost, homeHost != r.Def.Host, status, est.Bytes, est.Source, now, repo, requested, note); err != nil {
			return err
		}

		moveReason := fmt.Sprintf("%s; evacuated from %s to home host %s", reason, r.Host, homeHost)
		if _, err := tx.Exec(ctx, `INSERT INTO workflow_run_host_moves (run_id, account_id, at, from_host, to_host, kind, reason)
			VALUES ($1, $2, $3, $4, $5, 'reschedule', $6)`,
			r.ID, r.Account, now, r.Host, homeHost, moveReason); err != nil {
			return err
		}

		how := "re-queued on home host"
		if status == Waiting {
			how = "waiting there for the answer to its ask"
		}
		detail := fmt.Sprintf("moved from %s to %s: %s (%s, keeping step %d", r.Host, homeHost, reason, how, r.Step+1)
		if r.Branch != "" {
			detail += " and branch " + r.Branch
		}
		detail += ")"
		if err := e.event(ctx, tx, r, "moved", nil, nil, detail); err != nil {
			return err
		}
		e.logAdmission(homeHost, r.ID, "move", fmt.Sprintf("reschedule from %s: %s", r.Host, logged), "none")
		_, err = tx.Exec(ctx, fleet.NotifySQL, fleet.WorkflowRunTopic(r.ID))
		return err
	})
	if err == nil {
		flushPushes()
	}
	return err
}

// resolveHomeHost picks the non-ephemeral home host for r (r.ID may be empty: a run not made yet): the
// first that has every one of repos (repo_places.go), of
//  1. The non-ephemeral hosts r moved from in workflow_run_host_moves, the most recent first.
//  2. The workflow definition's configured host (when named, owned, non-ephemeral, and not r.Host).
//  3. Any non-ephemeral, unarchived host of r.Account, connected ones first.
//
// With no repos, a stand-in for the workflow's own host is the first with every repository that one has,
// as r's finder may pick any, when there is one.
//
// None is a laptop, except the workflow's own host (withoutLaptops). With none, home is "" and why
// says so: r must not go to a host without its project, where its path may be another repository's.
func resolveHomeHost(ctx context.Context, tx pgx.Tx, r run, repos []repoRef) (home, why string, _ error) {
	rows, err := tx.Query(ctx, `SELECT c.host FROM (
			SELECT m.from_host AS host, 1 AS rank, m.id FROM workflow_run_host_moves m WHERE m.run_id = NULLIF($1, '')::uuid
			UNION ALL SELECT $4, 2, 0
			UNION ALL SELECT host, 3, 0 FROM host_keys WHERE account_id = $2) c
		JOIN host_keys k ON k.host = c.host AND k.account_id = $2
		JOIN hosts h ON h.name = c.host
		WHERE c.host <> $3 AND NOT h.ephemeral AND h.archived_at IS NULL
		ORDER BY c.rank, c.id DESC, (h.stream_id IS NOT NULL AND h.connected) DESC, c.host`, r.ID, r.Account, r.Host, r.Def.Host)
	if err != nil {
		return "", "", err
	}
	hosts, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return "", "", err
	}
	if hosts, err = withoutLaptops(ctx, tx, hosts, []string{r.Def.Host}); err != nil {
		return "", "", err
	}
	if len(hosts) == 0 {
		return "", "this account has no other host for it", nil
	}
	places, err := loadRepoPlaces(ctx, tx, r.Account)
	if err != nil {
		return "", "", err
	}
	if len(repos) == 0 {
		if r.Host == r.Def.Host {
			for _, h := range hosts {
				if places.hasAllOf(h, r.Def.Host) {
					return h, "", nil
				}
			}
		}
		return hosts[0], "", nil
	}
	var lacks []string
	for _, h := range hosts {
		l := places.lacks(h, repos)
		if l == "" {
			return h, "", nil
		}
		if !slices.Contains(lacks, l) {
			lacks = append(lacks, l)
		}
	}
	return "", "no other host of this account's can take it: " + strings.Join(lacks, "; "), nil
}

// loadRescheduledResumeContext builds the handoff section included in OrchestratorPrompt when a
// rescheduled V1 run restarts on its home host: the move reason, resumed step, worktree branch, its
// sign-off approval (moved_approval.go), what was not delivered before the move, and the latest reply.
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
		var unchecked string
		if err := tx.QueryRow(ctx, `SELECT coalesce((SELECT saved_commit FROM run_handovers
			WHERE run_id = $1 AND stored_at IS NOT NULL `+savedWorkFirst+`), '')`, r.ID).Scan(&unchecked); err != nil {
			return "", err
		}
		if unchecked != "" && r.quotaHeld() { // it takes over from an agent here, which may have done that
			fmt.Fprintf(&b, "- Intelligence saved uncommitted work in commit %.12s (%q) without running this repository's commit hooks. "+
				"If `git log` still shows it, commit that work again yourself before you push anything, so the hooks check it, and keep the commits made since.\n", unchecked, hostclient.SavedWorkSubject)
		} else if unchecked != "" {
			fmt.Fprintf(&b, "- Intelligence saved the uncommitted work in commit %.12s (%q) without running this repository's commit hooks, and pushed it nowhere. "+
				"First run `git reset --soft %.12s^`, then commit that work again yourself, so the hooks check it. Push nothing before that.\n",
				unchecked, hostclient.SavedWorkSubject, unchecked)
		}
	}

	var missing string
	if err := tx.QueryRow(ctx, `SELECT coalesce((SELECT text FROM workflow_run_events
		WHERE run_id = $1 AND kind = 'devbox_return'
			AND NOT EXISTS (SELECT 1 FROM workflow_runs WHERE id = $1 AND burst_barred IN ('landing', 'scheduled_landing')) ORDER BY id DESC LIMIT 1), '')`, r.ID).Scan(&missing); err != nil {
		return "", err
	}
	if missing != "" {
		fmt.Fprintf(&b, "\nWhat the agent there said it was missing (try it again here before you ask anyone):\n\n%s\n", missing)
	}

	approval, err := approvalAfterMove(ctx, tx, r)
	if err != nil {
		return "", err
	}
	if approval != nil {
		fmt.Fprintf(&b, "\n%s\n", approval.tell(r.ID))
	}

	undelivered := strings.TrimSpace(r.ResumePrompt)
	if undelivered != "" {
		fmt.Fprintf(&b, "\nNot delivered before the move (a reply, or notices that came while the run waited):\n\n%s\n", undelivered)
	}
	// The latest reply too, unless it is in what was not delivered or an approval came after it: a
	// notice waiting beside it must not hide a human's answer from the new orchestrator.
	var latestReply string
	var replyEvent int64
	err = tx.QueryRow(ctx, `SELECT text, id FROM workflow_run_events
		WHERE run_id = $1 AND kind = 'reply'
		ORDER BY id DESC LIMIT 1`, r.ID).Scan(&latestReply, &replyEvent)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	latestReply = strings.TrimSpace(latestReply)
	carried := strings.Contains(undelivered, latestReply) || (undelivered != "" && r.ResumeEventID != nil && *r.ResumeEventID == replyEvent)
	if latestReply != "" && !carried && (approval == nil || replyEvent > approval.event) {
		fmt.Fprintf(&b, "\nLatest human reply recorded before the move:\n\n%s\n", latestReply)
	}
	return b.String(), nil
}
