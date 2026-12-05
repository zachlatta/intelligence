package grimm

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// The supervisor moves each active session along: it picks up the host's answers to the session's
// commands (the worktree, a manager or a worker started or failed), follows its agents' statuses
// in the hosts' reports, and wakes the manager with what its workers did. Everything it acts on is
// in the tables, so after a restart it carries on where it was. One server instance at a time runs
// it (a session advisory lock in each pass keeps two from racing).

// RunEvery is the supervisor's fallback pass, for the debounce and grace timers.
const RunEvery = time.Second

// Run supervises every active session until ctx ends, waking on Grimm changes and host reports.
func (s *Service) Run(ctx context.Context, changes *fleet.Changes) {
	grimm, stop := changes.Subscribe(fleet.GrimmTopic(""))
	defer stop()
	hostSubs := map[string]func(){}
	runSubs := map[string]func(){}
	defer func() {
		for _, stop := range hostSubs {
			stop()
		}
		for _, stop := range runSubs {
			stop()
		}
	}()
	reports := make(chan struct{}, 1)
	tick := time.NewTicker(RunEvery)
	defer tick.Stop()
	var wakeTimer *time.Timer
	var wakeC <-chan time.Time
	defer func() {
		if wakeTimer != nil {
			wakeTimer.Stop()
		}
	}()
	lastErr := ""
	for {
		hosts, nextWake, err := s.passWithNextWake(ctx)
		if msg := fmt.Sprint(err); err != nil && msg != lastErr && ctx.Err() == nil {
			log.Printf("grimm supervisor: %v", err)
			lastErr = msg
		} else if err == nil {
			lastErr = ""
		}
		if wakeTimer != nil {
			if !wakeTimer.Stop() {
				select {
				case <-wakeTimer.C:
				default:
				}
			}
			wakeC = nil
		}
		if nextWake > 0 && nextWake < RunEvery {
			if wakeTimer == nil {
				wakeTimer = time.NewTimer(nextWake)
			} else {
				wakeTimer.Reset(nextWake)
			}
			wakeC = wakeTimer.C
		}
		for _, h := range hosts {
			if hostSubs[h] != nil {
				continue
			}
			ch, stop := changes.Subscribe(fleet.AgentsTopic(h))
			done := make(chan struct{})
			go func() {
				for {
					select {
					case <-done:
						return
					case <-ch:
						select {
						case reports <- struct{}{}:
						default:
						}
					}
				}
			}()
			hostSubs[h] = func() { close(done); stop() }
		}
		if runIDs, rerr := s.activeWorkflowRunIDs(ctx); rerr == nil {
			active := map[string]bool{}
			for _, rid := range runIDs {
				active[rid] = true
				if runSubs[rid] != nil {
					continue
				}
				ch, stop := changes.Subscribe(fleet.WorkflowRunTopic(rid))
				done := make(chan struct{})
				go func() {
					for {
						select {
						case <-done:
							return
						case <-ch:
							select {
							case reports <- struct{}{}:
							default:
							}
						}
					}
				}()
				runSubs[rid] = func() { close(done); stop() }
			}
			for rid, stop := range runSubs {
				if !active[rid] {
					stop()
					delete(runSubs, rid)
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-grimm:
		case <-reports:
		case <-wakeC:
		case <-tick.C:
		}
	}
}

// Pass reconciles every active session once, and returns their hosts.
func (s *Service) Pass(ctx context.Context) ([]string, error) {
	hosts, _, err := s.passWithNextWake(ctx)
	return hosts, err
}

func (s *Service) passWithNextWake(ctx context.Context) ([]string, time.Duration, error) {
	// The supervisor drives V1 sessions through their host's Paseo daemon, and, while the server has
	// the container runtime on, placed V2 container sessions through their container's (container.go).
	rows, err := s.DB.Query(ctx, `SELECT id::text, host FROM grimm_sessions WHERE status = 'active'
		AND (runtime = 'paseo' OR (runtime = 'container' AND host <> '' AND $1)) ORDER BY created_at`, s.ContainerRuntime)
	if err != nil {
		return nil, 0, err
	}
	type sh struct{ id, host string }
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (sh, error) {
		var x sh
		return x, r.Scan(&x.id, &x.host)
	})
	if err != nil {
		return nil, 0, err
	}
	var hosts []string
	seen := map[string]bool{}
	var first error
	var nextWake time.Duration
	for _, x := range list {
		if !seen[x.host] {
			seen[x.host] = true
			hosts = append(hosts, x.host)
		}
		nw, err := s.reconcileWithNextWake(ctx, x.id)
		if err != nil && first == nil {
			first = fmt.Errorf("session %s: %w", x.id, err)
		}
		if nw > 0 && (nextWake == 0 || nw < nextWake) {
			nextWake = nw
		}
	}
	if err := s.reconcileRemovingSandboxes(ctx); err != nil && first == nil {
		first = fmt.Errorf("removing sandboxes: %w", err)
	}
	return hosts, nextWake, first
}

// cmdState is a command as the host last reported it; an expired one counts as failed.
type cmdState struct {
	status string
	result hostclient.CommandResult
	err    string
}

func commandState(ctx context.Context, tx pgx.Tx, id *string) (cmdState, error) {
	var c cmdState
	if id == nil {
		return c, nil
	}
	var result []byte
	err := tx.QueryRow(ctx, `SELECT status, result, error FROM commands WHERE id = $1`, *id).Scan(&c.status, &result, &c.err)
	if err != nil {
		return c, err
	}
	if len(result) > 0 {
		_ = json.Unmarshal(result, &c.result)
	}
	return c, nil
}

func (c cmdState) failed() bool {
	return c.status == hostclient.CommandFailed || c.status == hostclient.CommandExpired
}

// drives says whether the supervisor moves sess along: every V1 session, and a container session
// while it is placed and the server has the container runtime on.
func (s *Service) drives(sess Session) bool {
	switch sess.Runtime {
	case workflow.RuntimePaseo:
		return true
	case workflow.RuntimeContainer:
		return s.ContainerRuntime && sess.Host != ""
	}
	return false
}

// Reconcile moves one session along, in one transaction under its lock.
func (s *Service) Reconcile(ctx context.Context, id string) error {
	_, err := s.reconcileWithNextWake(ctx, id)
	return err
}

func (s *Service) reconcileWithNextWake(ctx context.Context, id string) (time.Duration, error) {
	var nextWake time.Duration
	var due *duePush
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		sess, err := session(ctx, tx, 0, id)
		if err != nil || sess.Status != "active" || !s.drives(sess) {
			return err
		}
		changed := false
		mark := func(ok bool, err error) error {
			changed = changed || ok
			return err
		}
		reconcileWorkspace := s.reconcileWorkspace
		if sess.inContainer() {
			reconcileWorkspace = s.reconcileContainerWorkspace
		}
		if err := mark(reconcileWorkspace(ctx, tx, &sess)); err != nil {
			return err
		}
		if err := mark(s.reconcileSandbox(ctx, tx, &sess)); err != nil {
			return err
		}
		if err := mark(s.reconcileManagers(ctx, tx, &sess)); err != nil {
			return err
		}
		if err := mark(s.reconcileWorkers(ctx, tx, sess)); err != nil {
			return err
		}
		if err := mark(s.reconcileQuietWorkers(ctx, tx, sess)); err != nil {
			return err
		}
		if err := mark(s.reconcileWorkflowRuns(ctx, tx, sess)); err != nil {
			return err
		}
		if err := mark(s.reconcileHumanDeliveries(ctx, tx, sess)); err != nil {
			return err
		}
		if err := mark(s.reconcileWakeupDeliveries(ctx, tx, sess)); err != nil {
			return err
		}
		if err := mark(s.reconcileWorkerDeliveries(ctx, tx, sess)); err != nil {
			return err
		}
		if err := s.deliverHuman(ctx, tx, sess, false); err != nil {
			return err
		}
		if err := mark(s.prestartManager(ctx, tx, sess)); err != nil {
			return err
		}
		flushed, nw, err := s.flushUpdates(ctx, tx, sess)
		if err != nil {
			return err
		}
		changed = changed || flushed
		nextWake = nw
		if err := mark(s.reconcileReplyPush(ctx, tx, sess)); err != nil {
			return err
		}
		dp, pushWake, err := s.claimDuePush(ctx, tx, sess)
		if err != nil {
			return err
		}
		due = dp
		if pushWake > 0 && (nextWake == 0 || pushWake < nextWake) {
			nextWake = pushWake
		}
		if changed {
			return notify(ctx, tx, sess.ID)
		}
		return nil
	})
	if err == nil && due != nil {
		s.deliverPushBestEffort(ctx, due)
	}
	return nextWake, err
}

func (s *Service) reconcileWorkspace(ctx context.Context, tx pgx.Tx, sess *Session) (bool, error) {
	if sess.WorkspaceID != "" {
		return false, nil
	}
	var cmd *string
	var failure string
	if err := tx.QueryRow(ctx, `SELECT workspace_command_id::text, workspace_error FROM grimm_sessions WHERE id = $1`, sess.ID).Scan(&cmd, &failure); err != nil {
		return false, err
	}
	if failure != "" {
		return false, nil
	}
	c, err := commandState(ctx, tx, cmd)
	if err != nil {
		return false, err
	}
	switch {
	case c.status == hostclient.CommandSucceeded && c.result.WorkspaceID != "":
		sess.WorkspaceID = c.result.WorkspaceID
		if _, err := tx.Exec(ctx, `UPDATE grimm_sessions SET workspace_id = $2 WHERE id = $1`, sess.ID, sess.WorkspaceID); err != nil {
			return false, err
		}
		where := "on " + sess.Host
		if sess.inContainer() {
			where = "in its container on " + sess.Host
		}
		return true, event(ctx, tx, *sess, "intelligence", "workspace", "info", "The session's worktree is ready "+where+" (branch "+sess.Branch+")", nil)
	case c.failed():
		why := c.err
		if why == "" {
			why = "the host did not answer in time"
		}
		if _, err := tx.Exec(ctx, `UPDATE grimm_sessions SET workspace_error = $2 WHERE id = $1`, sess.ID, why); err != nil {
			return false, err
		}
		if _, err := threadRow(ctx, tx, *sess, "notice", "intelligence", "Could not make the session's worktree on "+sess.Host+": "+why, map[string]string{"level": "error"}); err != nil {
			return false, err
		}
		return true, event(ctx, tx, *sess, "intelligence", "workspace_failed", "warn", "Could not make the worktree: "+why, nil)
	}
	return false, nil
}

// reconcileSandbox starts the per-session Docker container once the session worktree is ready,
// and tracks its creation command until it is running or failed.
func (s *Service) reconcileSandbox(ctx context.Context, tx pgx.Tx, sess *Session) (bool, error) {
	if !sess.Sandbox || sess.WorkspaceID == "" || sess.SandboxStatus == "running" || sess.SandboxStatus == "failed" {
		return false, nil
	}
	var cmd *string
	if err := tx.QueryRow(ctx, `SELECT container_command_id::text FROM grimm_sessions WHERE id = $1`, sess.ID).Scan(&cmd); err != nil {
		return false, err
	}
	if sess.SandboxStatus == "pending" && cmd == nil {
		c, err := enqueue(ctx, tx, sess.Host, hostclient.SandboxCreateKind, hostclient.SandboxCreateArgs{
			SessionID:   sess.ID,
			WorkspaceID: sess.WorkspaceID,
			Image:       sess.SandboxImage,
		}, commandTTL, s.now())
		if err != nil {
			return false, err
		}
		sess.SandboxStatus = "creating"
		if _, err := tx.Exec(ctx, `UPDATE grimm_sessions SET container_status = 'creating', container_command_id = $2 WHERE id = $1`, sess.ID, c.ID); err != nil {
			return false, err
		}
		return true, event(ctx, tx, *sess, "intelligence", "sandbox_create", "info", "Starting the sandbox container on "+sess.Host, nil)
	}
	if sess.SandboxStatus != "creating" || cmd == nil {
		return false, nil
	}
	c, err := commandState(ctx, tx, cmd)
	if err != nil {
		return false, err
	}
	switch {
	case c.status == hostclient.CommandSucceeded:
		sess.SandboxStatus = "running"
		sess.SandboxContainerID = c.result.ContainerID
		if c.result.SandboxImage != "" {
			sess.SandboxImage = c.result.SandboxImage
		}
		if _, err := tx.Exec(ctx, `UPDATE grimm_sessions SET container_status = 'running', container_id = $2, container_image = $3 WHERE id = $1`,
			sess.ID, sess.SandboxContainerID, sess.SandboxImage); err != nil {
			return false, err
		}
		return true, event(ctx, tx, *sess, "intelligence", "sandbox_ready", "info", "Sandbox container is running on "+sess.Host, map[string]string{
			"containerId": sess.SandboxContainerID, "image": sess.SandboxImage,
		})
	case c.failed():
		why := c.err
		if why == "" {
			why = "the host did not answer in time"
		}
		sess.SandboxStatus = "failed"
		sess.SandboxError = why
		if _, err := tx.Exec(ctx, `UPDATE grimm_sessions SET container_status = 'failed', container_error = $2 WHERE id = $1`, sess.ID, why); err != nil {
			return false, err
		}
		if _, err := threadRow(ctx, tx, *sess, "notice", "intelligence", "Could not start the sandbox container on "+sess.Host+": "+why, map[string]string{"level": "error"}); err != nil {
			return false, err
		}
		return true, event(ctx, tx, *sess, "intelligence", "sandbox_failed", "warn", "Could not start the sandbox container: "+why, nil)
	}
	return false, nil
}

// reconcileRemovingSandboxes tracks sandbox_remove commands for archived sessions so container_status
// transitions cleanly from 'removing' to 'removed' (or 'remove_failed').
func (s *Service) reconcileRemovingSandboxes(ctx context.Context) error {
	rows, err := s.DB.Query(ctx, `SELECT id::text FROM grimm_sessions WHERE container_status = 'removing' AND runtime = 'paseo' ORDER BY archived_at NULLS LAST LIMIT 50`)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil || len(ids) == 0 {
		return err
	}
	for _, id := range ids {
		err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
			sess, err := session(ctx, tx, 0, id)
			if err != nil || sess.SandboxStatus != "removing" || sess.Runtime != workflow.RuntimePaseo {
				return err
			}
			var cmd *string
			if err := tx.QueryRow(ctx, `SELECT container_remove_command_id::text FROM grimm_sessions WHERE id = $1`, id).Scan(&cmd); err != nil {
				return err
			}
			c, err := commandState(ctx, tx, cmd)
			if err != nil {
				return err
			}
			switch {
			case c.status == hostclient.CommandSucceeded:
				if _, err := tx.Exec(ctx, `UPDATE grimm_sessions SET container_status = 'removed' WHERE id = $1`, id); err != nil {
					return err
				}
				if err := event(ctx, tx, sess, "intelligence", "sandbox_removed", "info", "Sandbox container removed on "+sess.Host, nil); err != nil {
					return err
				}
				return notify(ctx, tx, id)
			case c.failed():
				why := c.err
				if why == "" {
					why = "the host did not answer in time"
				}
				if _, err := tx.Exec(ctx, `UPDATE grimm_sessions SET container_status = 'remove_failed', container_error = $2 WHERE id = $1`, id, why); err != nil {
					return err
				}
				if err := event(ctx, tx, sess, "intelligence", "sandbox_remove_failed", "warn", "Could not remove the sandbox container: "+why, nil); err != nil {
					return err
				}
				return notify(ctx, tx, id)
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

const (
	maxManagerResumeAttempts = 2
	maxWorkerResumeAttempts  = 2
)

func (s *Service) reconcileManagers(ctx context.Context, tx pgx.Tx, sess *Session) (bool, error) {
	rows, err := tx.Query(ctx, `SELECT epoch, command_id::text, status FROM grimm_managers WHERE session_id = $1 AND agent_id = ''
		AND command_id IS NOT NULL AND status IN ('starting', 'ended')`, sess.ID)
	if err != nil {
		return false, err
	}
	type pm struct {
		epoch  int
		cmd    *string
		status string
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (pm, error) {
		var x pm
		return x, r.Scan(&x.epoch, &x.cmd, &x.status)
	})
	if err != nil {
		return false, err
	}
	changed := false
	for _, m := range list {
		c, err := commandState(ctx, tx, m.cmd)
		if err != nil {
			return false, err
		}
		switch {
		case c.status == hostclient.CommandSucceeded && c.result.AgentID != "":
			changed = true
			if m.status == "ended" { // /new or archive came before it started: do not strand it
				if _, err := tx.Exec(ctx, `UPDATE grimm_managers SET agent_id = $3 WHERE session_id = $1 AND epoch = $2`, sess.ID, m.epoch, c.result.AgentID); err != nil {
					return false, err
				}
				if _, err := s.agentCmd(ctx, tx, *sess, hostclient.ArchiveAgentKind, hostclient.AgentArgs{AgentID: c.result.AgentID}); err != nil {
					return false, err
				}
				continue
			}
			if _, err := tx.Exec(ctx, `UPDATE grimm_managers SET agent_id = $3, status = 'live' WHERE session_id = $1 AND epoch = $2`, sess.ID, m.epoch, c.result.AgentID); err != nil {
				return false, err
			}
			if sess.NeedsContextRebuild {
				if _, err := tx.Exec(ctx, `UPDATE grimm_sessions SET needs_context_rebuild = false, context_rebuild_reason = '' WHERE id = $1`, sess.ID); err != nil {
					return false, err
				}
				sess.NeedsContextRebuild = false
				sess.ContextRebuildReason = ""
			}
			if err := event(ctx, tx, *sess, "intelligence", "manager_live", "info", "Grimm is running", map[string]string{"agentId": c.result.AgentID}); err != nil {
				return false, err
			}
		case c.failed() && m.status == "starting":
			changed = true
			why := c.err
			if why == "" {
				why = "the host did not answer in time"
			}
			if _, err := tx.Exec(ctx, `UPDATE grimm_managers SET status = 'failed', error = $3, ended_at = $4 WHERE session_id = $1 AND epoch = $2`,
				sess.ID, m.epoch, why, s.now()); err != nil {
				return false, err
			}
			if err := s.postStartFailureNotice(ctx, tx, *sess, "Grimm could not start: "+why+". Your next message tries again."); err != nil {
				return false, err
			}
			if err := event(ctx, tx, *sess, "intelligence", "manager_failed", "warn", "The manager failed to start: "+why, nil); err != nil {
				return false, err
			}
		}
	}

	// Reconcile the current live manager: model/provider changes, parked/missing agent resume
	// (via refresh_agent), context-rebuild fallback when resume is impossible, and prompt updates.
	liveOK, err := s.reconcileLiveManager(ctx, tx, sess)
	if err != nil {
		return false, err
	}
	return changed || liveOK, nil
}

func (s *Service) reconcileLiveManager(ctx context.Context, tx pgx.Tx, sess *Session) (bool, error) {
	m, ok, err := currentManager(ctx, tx, sess.ID)
	if err != nil || !ok || m.Status != "live" || m.AgentID == "" {
		return false, err
	}

	// 1. If the session's requested manager provider/model/thinking/speed changed, provider session
	// resume is impossible (a codex speed is fixed when Paseo makes the agent): persist the rebuild
	// flag, archive the old manager, and start a new one with rebuilt context (or defer until
	// worktree/sandbox is ready or the next human message).
	modelChanged := sess.ManagerProvider != "" &&
		(sess.ManagerProvider != m.Provider || sess.ManagerModel != m.Model || (sess.ManagerThinking != "" && sess.ManagerThinking != m.Thinking) ||
			(m.Provider == "codex" && sess.ManagerServiceTier != m.ServiceTier))
	if modelChanged {
		reason := fmt.Sprintf("manager model changed from %s/%s to %s/%s", m.Provider, m.Model, sess.ManagerProvider, sess.ManagerModel)
		if sess.ManagerProvider == m.Provider && sess.ManagerModel == m.Model && sess.ManagerServiceTier != m.ServiceTier {
			reason = fmt.Sprintf("manager speed changed from %s to %s", tierName(m.ServiceTier), tierName(sess.ManagerServiceTier))
		}
		if _, err := tx.Exec(ctx, `UPDATE grimm_sessions SET needs_context_rebuild = true, context_rebuild_reason = $2 WHERE id = $1`, sess.ID, reason); err != nil {
			return false, err
		}
		sess.NeedsContextRebuild = true
		sess.ContextRebuildReason = reason
		if err := s.endManager(ctx, tx, *sess, true); err != nil {
			return false, err
		}
		if sess.WorkspaceID != "" && sess.sandboxReady() {
			rc, err := loadRebuiltContext(ctx, tx, *sess, reason)
			if err != nil {
				return false, err
			}
			if _, err := s.startManagerWithContext(ctx, tx, *sess, nil, rc); err != nil {
				return false, err
			}
		}
		to := sess.ManagerProvider + "/" + sess.ManagerModel
		if sess.ManagerServiceTier != "" {
			to += " at " + sess.ManagerServiceTier
		}
		if _, err := s.threadRow(ctx, tx, *sess, "notice", "intelligence",
			fmt.Sprintf("Switched Grimm to %s with rebuilt session context.", to), nil); err != nil {
			return false, err
		}
		return true, event(ctx, tx, *sess, "intelligence", "manager_rebuild", "info", "Rebuilt manager after "+reason, nil)
	}

	// 2. If a refresh_agent resume command is in flight, track its outcome.
	if m.ResumeCommand != nil {
		c, err := commandState(ctx, tx, m.ResumeCommand)
		if err != nil {
			return false, err
		}
		switch {
		case c.status == hostclient.CommandSucceeded:
			// resume_attempts resets only once the agent is reported again (below), so a refresh that
			// succeeds without the agent ever reappearing cannot loop.
			if _, err := tx.Exec(ctx, `UPDATE grimm_managers SET resume_command_id = NULL WHERE session_id = $1 AND epoch = $2`, sess.ID, m.Epoch); err != nil {
				return false, err
			}
			return true, event(ctx, tx, *sess, "intelligence", "manager_resumed", "info", "Resumed Grimm's manager session", map[string]string{"agentId": m.AgentID})
		case c.failed():
			if c.result.AgentGone || m.ResumeAttempts >= maxManagerResumeAttempts {
				return true, s.rebuildGoneManager(ctx, tx, sess, m, c.err)
			}
			// Transient failure: clear resume_command_id so the next connected pass retries.
			if _, err := tx.Exec(ctx, `UPDATE grimm_managers SET resume_command_id = NULL WHERE session_id = $1 AND epoch = $2`, sess.ID, m.Epoch); err != nil {
				return false, err
			}
			return true, nil
		default:
			return false, nil
		}
	}

	// 3. Check whether the live manager agent is reported by its connected host.
	var reported, hostConnected bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM agents WHERE host = $1 AND id = $2),
		coalesce((SELECT connected FROM hosts WHERE name = $1), false)`, sess.Host, m.AgentID).Scan(&reported, &hostConnected); err != nil {
		return false, err
	}
	if !reported {
		if !hostConnected || s.now().Sub(m.CreatedAt) <= startGrace {
			return false, nil
		}
		if m.ResumeAttempts >= maxManagerResumeAttempts {
			return true, s.rebuildGoneManager(ctx, tx, sess, m, "refresh_agent succeeded but the agent never reappeared")
		}
		// Manager is missing from a connected host's live agents (e.g., parked or closed in Paseo):
		// try refresh_agent to resume the same Paseo agent and provider session before rebuilding.
		cmd, err := s.agentCmd(ctx, tx, *sess, hostclient.RefreshAgentKind, hostclient.AgentArgs{AgentID: m.AgentID})
		if err != nil {
			return false, err
		}
		if _, err := tx.Exec(ctx, `UPDATE grimm_managers SET resume_command_id = $3, resume_attempts = resume_attempts + 1 WHERE session_id = $1 AND epoch = $2`,
			sess.ID, m.Epoch, cmd.ID); err != nil {
			return false, err
		}
		return true, event(ctx, tx, *sess, "intelligence", "manager_resuming", "info", "Resuming Grimm's manager session on "+sess.Host, map[string]string{"agentId": m.AgentID})
	}

	if m.ResumeAttempts > 0 {
		if _, err := tx.Exec(ctx, `UPDATE grimm_managers SET resume_attempts = 0 WHERE session_id = $1 AND epoch = $2`, sess.ID, m.Epoch); err != nil {
			return false, err
		}
	}

	// 4. Manager is live and reported: inject a one-time "[Grimm update]" note if Grimm's prompt
	// or CLI changed since this manager was started or last notified.
	curHash := s.promptHash()
	curVer := s.promptVersion()
	if curHash != "" && m.PromptHash != curHash {
		note := strings.TrimSpace(s.promptUpdateNote(m.PromptVersion))
		if _, err := tx.Exec(ctx, `UPDATE grimm_managers SET prompt_hash = $3, prompt_version = $4 WHERE session_id = $1 AND epoch = $2`,
			sess.ID, m.Epoch, curHash, curVer); err != nil {
			return false, err
		}
		if note != "" {
			foldKey := "grimm_update:" + curHash
			var already bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM grimm_wakeups WHERE session_id = $1 AND fold_key = $2)`, sess.ID, foldKey).Scan(&already); err != nil {
				return false, err
			}
			if !already {
				if _, err := tx.Exec(ctx, `INSERT INTO grimm_wakeups (session_id, account_id, worker, summary, detail, created_at, wakes_manager, fold_key)
					VALUES ($1, $2, '', 'Grimm was updated', $3, $4, true, $5)`,
					sess.ID, sess.Account, "Grimm was updated: "+note, s.now(), foldKey); err != nil {
					return false, err
				}
			}
		}
		return true, nil
	}
	return false, nil
}

// rebuildGoneManager ends a live manager whose Paseo agent cannot be resumed and starts a new one
// with context rebuilt from stored session state (or defers that until the worktree is ready).
func (s *Service) rebuildGoneManager(ctx context.Context, tx pgx.Tx, sess *Session, m manager, why string) error {
	if why == "" {
		why = "previous manager agent is no longer available"
	}
	reason := "previous manager agent could not be resumed (" + cut(why, 160) + ")"
	if _, err := tx.Exec(ctx, `UPDATE grimm_managers SET status = 'ended', ended_at = $3, resume_command_id = NULL, error = $4 WHERE session_id = $1 AND epoch = $2`,
		sess.ID, m.Epoch, s.now(), why); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE grimm_sessions SET needs_context_rebuild = true, context_rebuild_reason = $2 WHERE id = $1`, sess.ID, reason); err != nil {
		return err
	}
	sess.NeedsContextRebuild = true
	sess.ContextRebuildReason = reason
	if sess.WorkspaceID != "" && sess.sandboxReady() {
		rc, err := loadRebuiltContext(ctx, tx, *sess, reason)
		if err != nil {
			return err
		}
		if _, err := s.startManagerWithContext(ctx, tx, *sess, nil, rc); err != nil {
			return err
		}
	}
	if _, err := s.threadRow(ctx, tx, *sess, "notice", "intelligence",
		"Previous manager session could not be resumed; continuing with rebuilt session context.", nil); err != nil {
		return err
	}
	return event(ctx, tx, *sess, "intelligence", "manager_rebuild", "warn", "Rebuilt manager context: "+cut(why, 200), nil)
}

const maxHumanDeliveryRetries = 3

// reconcileHumanDeliveries checks human messages whose send_message command failed or expired.
// While retries remain and the host's Paseo daemon is connected, it clears delivered_at so
// deliverHuman resends the message; once retries are exhausted, it marks the message undelivered
// and appends an error notice to the thread.
func (s *Service) reconcileHumanDeliveries(ctx context.Context, tx pgx.Tx, sess Session) (bool, error) {
	rows, err := tx.Query(ctx, `SELECT m.id, c.status, coalesce(c.error, ''), coalesce((m.data->>'delivery_attempts')::int, 0)
		FROM grimm_messages m
		JOIN commands c ON c.id = m.command_id
		WHERE m.session_id = $1 AND m.kind = 'human' AND m.delivered_at IS NOT NULL
		  AND coalesce((m.data->>'undelivered')::boolean, false) = false
		  AND c.kind = 'send_message'
		  AND c.status IN ('failed', 'expired')
		ORDER BY m.id`, sess.ID)
	if err != nil {
		return false, err
	}
	type failedMsg struct {
		id       int64
		status   string
		err      string
		attempts int
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (failedMsg, error) {
		var x failedMsg
		return x, r.Scan(&x.id, &x.status, &x.err, &x.attempts)
	})
	if err != nil || len(list) == 0 {
		return false, err
	}
	var hostConnected bool
	_ = tx.QueryRow(ctx, `SELECT coalesce(connected, false) FROM hosts WHERE name = $1`, sess.Host).Scan(&hostConnected)
	changed := false
	for _, m := range list {
		if m.attempts < maxHumanDeliveryRetries {
			if !hostConnected {
				continue // wait until the host's Paseo daemon is connected before spending a retry
			}
			if _, err := tx.Exec(ctx, `UPDATE grimm_messages
				SET delivered_at = NULL, command_id = NULL,
				    data = data || jsonb_build_object('delivery_attempts', $2::int)
				WHERE id = $1`, m.id, m.attempts+1); err != nil {
				return false, err
			}
			changed = true
			continue
		}
		why := m.err
		if why == "" {
			if m.status == hostclient.CommandExpired {
				why = "the host did not answer in time"
			} else {
				why = "delivery failed"
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE grimm_messages SET data = data || '{"undelivered": true}' WHERE id = $1`, m.id); err != nil {
			return false, err
		}
		if _, err := s.threadRow(ctx, tx, sess, "notice", "intelligence", "That message did not reach Grimm: "+why, map[string]string{"level": "error"}); err != nil {
			return false, err
		}
		changed = true
	}
	return changed, nil
}

const (
	maxWakeupDeliveryRetries = 3
	maxWorkerDeliveryRetries = 3
)

// reconcileWakeupDeliveries retries "[Grimm update]" wakeups whose send_message command failed or
// expired (e.g. during an Intelligence deploy or host reconnect) once the host is connected again,
// ensuring worker results and bus messages to Grimm are not silently dropped.
func (s *Service) reconcileWakeupDeliveries(ctx context.Context, tx pgx.Tx, sess Session) (bool, error) {
	rows, err := tx.Query(ctx, `SELECT u.id, u.delivery_attempts, u.message_id, c.status, coalesce(c.error, '')
		FROM grimm_wakeups u
		JOIN commands c ON c.id = u.command_id
		WHERE u.session_id = $1 AND u.delivered_at IS NOT NULL AND NOT u.dropped
		  AND u.command_id IS NOT NULL
		  AND c.status IN ('failed', 'expired')
		ORDER BY u.id`, sess.ID)
	if err != nil {
		return false, err
	}
	type failedWake struct {
		id       int64
		attempts int
		msgID    *int64
		status   string
		err      string
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (failedWake, error) {
		var x failedWake
		return x, r.Scan(&x.id, &x.attempts, &x.msgID, &x.status, &x.err)
	})
	if err != nil || len(list) == 0 {
		return false, err
	}
	var hostConnected bool
	_ = tx.QueryRow(ctx, `SELECT coalesce(connected, false) FROM hosts WHERE name = $1`, sess.Host).Scan(&hostConnected)
	changed := false
	for _, w := range list {
		if w.attempts < maxWakeupDeliveryRetries {
			if !hostConnected {
				continue
			}
			// Keep message_id so flushUpdates updates the existing thread row in place on retry
			// rather than inserting a duplicate "[Grimm update]" row.
			if _, err := tx.Exec(ctx, `UPDATE grimm_wakeups
				SET delivered_at = NULL, command_id = NULL, delivery_attempts = $2
				WHERE id = $1`, w.id, w.attempts+1); err != nil {
				return false, err
			}
			changed = true
			continue
		}
		if _, err := tx.Exec(ctx, `UPDATE grimm_wakeups SET command_id = NULL WHERE id = $1`, w.id); err != nil {
			return false, err
		}
		why := w.err
		if why == "" {
			why = w.status
		}
		if err := event(ctx, tx, sess, "intelligence", "wakeup_failed", "warn", "An update did not reach Grimm after retries: "+cut(why, 200), nil); err != nil {
			return false, err
		}
		changed = true
	}
	return changed, nil
}

// reconcileWorkerDeliveries retries worker-bound bus messages (from manager, human, or peers)
// whose send_message command failed or expired during a deploy or reconnect, once the host is
// connected again.
func (s *Service) reconcileWorkerDeliveries(ctx context.Context, tx pgx.Tx, sess Session) (bool, error) {
	rows, err := tx.Query(ctx, `SELECT m.id, w.name, w.agent_id, coalesce(c.args->>'text', ''), c.status, coalesce(c.error, ''),
		coalesce((m.data->>'delivery_attempts')::int, 0)
		FROM grimm_messages m
		JOIN commands c ON c.id = m.command_id
		JOIN grimm_workers w ON w.session_id = m.session_id AND w.name = m.recipient
		WHERE m.session_id = $1 AND m.channel = 'bus' AND m.command_id IS NOT NULL
		  AND coalesce((m.data->>'undelivered')::boolean, false) = false
		  AND c.kind = 'send_message' AND c.status IN ('failed', 'expired')
		  AND w.status NOT IN ('archived', 'failed') AND w.agent_id <> ''
		ORDER BY m.id`, sess.ID)
	if err != nil {
		return false, err
	}
	type failedBus struct {
		id       int64
		worker   string
		agentID  string
		text     string
		status   string
		err      string
		attempts int
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (failedBus, error) {
		var x failedBus
		return x, r.Scan(&x.id, &x.worker, &x.agentID, &x.text, &x.status, &x.err, &x.attempts)
	})
	if err != nil || len(list) == 0 {
		return false, err
	}
	var hostConnected bool
	_ = tx.QueryRow(ctx, `SELECT coalesce(connected, false) FROM hosts WHERE name = $1`, sess.Host).Scan(&hostConnected)
	changed := false
	for _, m := range list {
		if m.attempts < maxWorkerDeliveryRetries && m.text != "" {
			if !hostConnected {
				continue
			}
			c, err := s.agentCmd(ctx, tx, sess, hostclient.SendMessageKind, hostclient.AgentArgs{
				AgentID: m.agentID, Text: m.text, Behavior: hostclient.Steer,
			})
			if err != nil {
				return false, err
			}
			if _, err := tx.Exec(ctx, `UPDATE grimm_messages
				SET command_id = $2, delivered_at = $3, data = data || jsonb_build_object('delivery_attempts', $4::int)
				WHERE id = $1`, m.id, c.ID, s.now(), m.attempts+1); err != nil {
				return false, err
			}
			if _, err := tx.Exec(ctx, `UPDATE grimm_workers SET status = 'running', seen_running = false, result_posted = false, turn_at = $3, finished_at = NULL
				WHERE session_id = $1 AND name = $2`, sess.ID, m.worker, s.now()); err != nil {
				return false, err
			}
			changed = true
			continue
		}
		if _, err := tx.Exec(ctx, `UPDATE grimm_messages SET data = data || '{"undelivered": true}' WHERE id = $1`, m.id); err != nil {
			return false, err
		}
		why := m.err
		if why == "" {
			why = m.status
		}
		if err := event(ctx, tx, sess, "intelligence", "worker_delivery_failed", "warn",
			fmt.Sprintf("Bus message #%d did not reach %s: %s", m.id, m.worker, cut(why, 200)), map[string]string{"worker": m.worker}); err != nil {
			return false, err
		}
		changed = true
	}
	return changed, nil
}

type liveWorker struct {
	name, role, provider, model, status, agentID, agentStatus string
	cmd, resumeCmd                                            *string
	resumeAttempts                                            int
	seenRunning, resultPosted, reported, connected            bool
	turnAt                                                    time.Time
	finishedAt, seenAt                                        *time.Time
}

// keptKinds are bus kinds whose news always reaches the manager, even from an archived worker.
var keptKinds = []string{"result", "question", "blocker"}

// urgentKinds are bus kinds that wake their recipient immediately, without waiting for debounce.
var urgentKinds = []string{"question", "blocker"}

// urgentKind reports whether a bus post of kind wakes its recipient without debounce.
func urgentKind(kind string) bool { return slices.Contains(urgentKinds, kind) }

func (s *Service) reconcileWorkers(ctx context.Context, tx pgx.Tx, sess Session) (bool, error) {
	rows, err := tx.Query(ctx, `SELECT w.name, w.role, w.provider, w.model, w.status, w.agent_id, w.command_id::text,
		w.resume_command_id::text, w.resume_attempts, w.seen_running, w.result_posted, w.turn_at, w.finished_at, w.seen_at,
		coalesce(a.status, ''), a.id IS NOT NULL, coalesce(h.connected, false)
		FROM grimm_workers w LEFT JOIN agents a ON a.host = w.host AND a.id = w.agent_id AND w.agent_id <> ''
		LEFT JOIN hosts h ON h.name = w.host
		WHERE w.session_id = $1 AND (w.status IN ('starting', 'running', 'idle') OR (w.status = 'archived' AND w.agent_id = '' AND w.command_id IS NOT NULL))`, sess.ID)
	if err != nil {
		return false, err
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (liveWorker, error) {
		var x liveWorker
		return x, r.Scan(&x.name, &x.role, &x.provider, &x.model, &x.status, &x.agentID, &x.cmd,
			&x.resumeCmd, &x.resumeAttempts, &x.seenRunning, &x.resultPosted, &x.turnAt, &x.finishedAt, &x.seenAt,
			&x.agentStatus, &x.reported, &x.connected)
	})
	if err != nil {
		return false, err
	}
	changed := false
	for _, w := range list {
		ok, err := s.reconcileWorker(ctx, tx, sess, w)
		if err != nil {
			return false, err
		}
		changed = changed || ok
	}
	return changed, nil
}

func (s *Service) reconcileWorker(ctx context.Context, tx pgx.Tx, sess Session, w liveWorker) (bool, error) {
	set := func(q string, args ...any) error {
		_, err := tx.Exec(ctx, `UPDATE grimm_workers SET `+q+` WHERE session_id = $1 AND name = $2`, append([]any{sess.ID, w.name}, args...)...)
		return err
	}
	if w.agentID == "" {
		c, err := commandState(ctx, tx, w.cmd)
		if err != nil {
			return false, err
		}
		switch {
		case c.status == hostclient.CommandSucceeded && c.result.AgentID != "":
			if w.status == "archived" { // archived while it started: do not strand it
				if _, err := s.agentCmd(ctx, tx, sess, hostclient.ArchiveAgentKind, hostclient.AgentArgs{AgentID: c.result.AgentID}); err != nil {
					return false, err
				}
				return true, set(`agent_id = $3`, c.result.AgentID)
			}
			// its grace for showing up on the host runs from now, not from the hire: an agent can take
			// over a minute to start
			if err := set(`agent_id = $3, status = 'running', seen_at = $4`, c.result.AgentID, s.now()); err != nil {
				return false, err
			}
			return true, event(ctx, tx, sess, "intelligence", "worker_started", "info", w.name+" started on "+w.provider+"/"+w.model, map[string]string{"worker": w.name, "agentId": c.result.AgentID})
		case c.failed() && w.status != "archived":
			why := c.err
			if why == "" {
				why = "the host did not answer in time"
			}
			if err := set(`status = 'failed', finished_at = $3, last_response = $4`, s.now(), "Could not start: "+why); err != nil {
				return false, err
			}
			if err := s.wake(ctx, tx, sess, w.name, w.name+" failed to start", fmt.Sprintf("%s (%s) failed to start: %s", w.name, w.role, cut(why, 500))); err != nil {
				return false, err
			}
			if err := s.reparentChildren(ctx, tx, sess, w.name); err != nil {
				return false, err
			}
			return true, event(ctx, tx, sess, "intelligence", "worker_failed", "warn", w.name+" failed to start: "+cut(why, 200), map[string]string{"worker": w.name})
		}
		return false, nil
	}
	if w.resumeCmd != nil {
		c, err := commandState(ctx, tx, w.resumeCmd)
		if err != nil {
			return false, err
		}
		switch {
		case c.status == hostclient.CommandSucceeded:
			// resume_attempts resets only once the agent is reported again (below).
			if err := set(`resume_command_id = NULL`); err != nil {
				return false, err
			}
			return true, event(ctx, tx, sess, "intelligence", "worker_resumed", "info", "Resumed "+w.name+"'s session on "+sess.Host, map[string]string{"worker": w.name, "agentId": w.agentID})
		case c.failed():
			if c.result.AgentGone || w.resumeAttempts >= maxWorkerResumeAttempts {
				if err := s.markWorkerGone(ctx, tx, sess, w, set); err != nil {
					return false, err
				}
				return true, event(ctx, tx, sess, "intelligence", "worker_gone", "warn", w.name+"'s agent is gone from "+sess.Host+"; marked archived", map[string]string{"worker": w.name})
			}
			if err := set(`resume_command_id = NULL`); err != nil {
				return false, err
			}
			return true, nil
		default:
			return false, nil
		}
	}
	changed := false
	if w.reported && w.resumeAttempts > 0 {
		if err := set(`resume_attempts = 0`); err != nil {
			return false, err
		}
		w.resumeAttempts, changed = 0, true
	}
	switch {
	case w.agentStatus == "running" || w.agentStatus == "initializing":
		if w.status != "running" || !w.seenRunning {
			return true, set(`status = 'running', seen_running = true`)
		}
	case (w.agentStatus == "idle" || w.agentStatus == "error") && w.status == "running" &&
		(w.seenRunning || s.now().Sub(w.turnAt) > startGrace):
		reply, err := lastReply(ctx, tx, sess.Host, w.agentID)
		if err != nil {
			return false, err
		}
		if err := set(`status = 'idle', finished_at = $3, last_response = $4, seen_running = false`, s.now(), reply); err != nil {
			return false, err
		}
		if err := event(ctx, tx, sess, "intelligence", "worker_finished", "info", fmt.Sprintf("%s (%s/%s) finished: %s", w.name, w.provider, w.model, w.agentStatus),
			map[string]string{"worker": w.name}); err != nil {
			return false, err
		}
		if w.resultPosted {
			return true, set(`result_posted = false`) // it already reported to the manager on the bus
		}
		// a parent that ends its turn to wait for its sub-workers is not news: they will wake it.
		// A turn that ended in an error is a failure, which always is.
		waiting := false
		if w.agentStatus != "error" {
			var err error
			if waiting, err = s.waitingOnChildren(ctx, tx, sess, w.name); err != nil {
				return false, err
			}
		}
		if waiting {
			return true, s.foldUpdate(ctx, tx, sess, "tree:"+w.name, w.name+" is waiting on its sub-workers",
				fmt.Sprintf("%s ended its turn to wait on its sub-workers: %s", w.name, cut(oneLine(reply), 200)))
		}
		if err := s.dropWaitingLine(ctx, tx, sess, w.name); err != nil {
			return false, err
		}
		shown := strings.TrimSpace(reply)
		if shown == "" {
			shown = "(no text reply)"
		}
		if len(shown) > 2500 {
			shown = cut(shown, 2500) + " (truncated; `" + ctlCmd + " result " + w.name + "` has all of it)"
		}
		return true, s.wake(ctx, tx, sess, w.name, w.name+" finished",
			fmt.Sprintf("Worker **%s** (%s, %s/%s) finished its turn (status: %s). Its final reply:\n\n%s", w.name, w.role, w.provider, w.model, w.agentStatus, shown))
	case !w.reported && w.connected && w.status != "archived" && s.now().Sub(w.aliveSince()) > 3*startGrace:
		if w.resumeAttempts >= maxWorkerResumeAttempts {
			if err := s.markWorkerGone(ctx, tx, sess, w, set); err != nil {
				return false, err
			}
			return true, event(ctx, tx, sess, "intelligence", "worker_gone", "warn", w.name+"'s agent is gone from "+sess.Host+"; marked archived", map[string]string{"worker": w.name})
		}
		// Missing from a connected host (e.g., parked/closed in Paseo after restart): try
		// refresh_agent first to resume the same Paseo agent before marking it gone.
		cmd, err := s.agentCmd(ctx, tx, sess, hostclient.RefreshAgentKind, hostclient.AgentArgs{AgentID: w.agentID})
		if err != nil {
			return false, err
		}
		if err := set(`resume_command_id = $3, resume_attempts = resume_attempts + 1`, cmd.ID); err != nil {
			return false, err
		}
		return true, event(ctx, tx, sess, "intelligence", "worker_resuming", "info", "Resuming "+w.name+"'s session on "+sess.Host, map[string]string{"worker": w.name, "agentId": w.agentID})
	case w.status == "idle" && w.finishedAt != nil && IdleWorkerArchiveAfter > 0 && s.now().Sub(*w.finishedAt) >= IdleWorkerArchiveAfter:
		var hasPending bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM grimm_wakeups WHERE session_id = $1 AND (worker = $2 OR recipient = $2) AND delivered_at IS NULL)`, sess.ID, w.name).Scan(&hasPending); err != nil {
			return false, err
		}
		if hasPending {
			return false, nil
		}
		// a parent waiting on its sub-workers stays, so their results have somewhere to go
		if parent, err := hasLiveDescendant(ctx, tx, sess.ID, w.name, false); err != nil || parent {
			return false, err
		}
		if w.agentID != "" {
			if _, err := s.agentCmd(ctx, tx, sess, hostclient.ArchiveAgentKind, hostclient.AgentArgs{AgentID: w.agentID}); err != nil {
				return false, err
			}
		}
		if err := set(`status = 'archived', archived_at = $3`, s.now()); err != nil {
			return false, err
		}
		return true, event(ctx, tx, sess, "intelligence", "worker_auto_archived", "info", "Auto-archived idle worker "+w.name, map[string]string{"worker": w.name})
	}
	return changed, nil
}

// markWorkerGone archives a worker whose agent vanished from a connected host (archived outside
// Grimm, and not resumable). It keeps what the agent last said.
func (s *Service) markWorkerGone(ctx context.Context, tx pgx.Tx, sess Session, w liveWorker, set func(string, ...any) error) error {
	reply, err := lastReply(ctx, tx, sess.Host, w.agentID)
	if err != nil {
		return err
	}
	if err := set(`status = 'archived', archived_at = $3, gone_at = $3, archive_reason = 'gone', resume_command_id = NULL,
		last_response = CASE WHEN $4 <> '' THEN $4 ELSE last_response END`, s.now(), reply); err != nil {
		return err
	}
	return s.reparentChildren(ctx, tx, sess, w.name)
}

// dropWaitingLine drops a parent's undelivered folded "waiting on its sub-workers" line once it has
// real news (its result, or a turn end with nothing left to wait for), so the manager never reads
// the two side by side.
func (s *Service) dropWaitingLine(ctx context.Context, tx pgx.Tx, sess Session, name string) error {
	_, err := tx.Exec(ctx, `UPDATE grimm_wakeups SET dropped = true, delivered_at = $3
		WHERE session_id = $1 AND fold_key = $2 AND delivered_at IS NULL AND NOT wakes_manager`, sess.ID, "tree:"+name, s.now())
	return err
}

// waitingOnChildren reports whether a worker that ended its turn will be woken by its sub-workers:
// one is still working, or news for it is waiting.
func (s *Service) waitingOnChildren(ctx context.Context, tx pgx.Tx, sess Session, name string) (bool, error) {
	var pending bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM grimm_wakeups WHERE session_id = $1 AND recipient = $2 AND delivered_at IS NULL AND wakes_manager)`,
		sess.ID, name).Scan(&pending); err != nil || pending {
		return pending, err
	}
	return hasLiveDescendant(ctx, tx, sess.ID, name, true)
}

// aliveSince is when the worker was last known alive: its turn began, its agent started or it
// posted on the bus, whichever is latest.
func (w liveWorker) aliveSince() time.Time {
	if w.seenAt != nil && w.seenAt.After(w.turnAt) {
		return *w.seenAt
	}
	return w.turnAt
}

// lastReply is an agent's newest assistant message, from the server's copy of its transcript (the
// host copies it before reporting the agent idle, so the reply is there when the turn ends).
func lastReply(ctx context.Context, tx pgx.Tx, host, agent string) (string, error) {
	var text string
	err := tx.QueryRow(ctx, `SELECT text FROM transcript_entries WHERE host = $1 AND agent_id = $2 AND kind = 'assistant_message'
		ORDER BY seq_start DESC LIMIT 1`, host, agent).Scan(&text)
	if err == pgx.ErrNoRows {
		return "", nil
	}
	return text, err
}

// flushUpdates delivers the session's pending news to each recipient: the manager, and every
// parent worker whose sub-workers have news for it. When news is still settling it returns the
// shortest remaining wait so Run can arm a timer instead of waiting for RunEvery.
func (s *Service) flushUpdates(ctx context.Context, tx pgx.Tx, sess Session) (bool, time.Duration, error) {
	rows, err := tx.Query(ctx, `SELECT DISTINCT u.recipient, coalesce(w.status, '') FROM grimm_wakeups u
		LEFT JOIN grimm_workers w ON w.session_id = u.session_id AND w.name = u.recipient
		WHERE u.session_id = $1 AND u.delivered_at IS NULL AND u.recipient <> '' ORDER BY 1`, sess.ID)
	if err != nil {
		return false, 0, err
	}
	type rc struct{ name, status string }
	recips, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (rc, error) {
		var x rc
		return x, r.Scan(&x.name, &x.status)
	})
	if err != nil {
		return false, 0, err
	}
	changed := false
	var wait time.Duration
	soonest := func(d time.Duration) {
		if d > 0 && (wait == 0 || d < wait) {
			wait = d
		}
	}
	for _, r := range recips {
		if !liveStatus(r.status) { // gone or failed since: its news goes up the tree
			moved, err := s.readdressWakeups(ctx, tx, sess, r.name)
			if err != nil {
				return false, 0, err
			}
			changed = changed || moved
			continue
		}
		ok, d, err := s.flushWorkerUpdates(ctx, tx, sess, r.name)
		if err != nil {
			return false, 0, err
		}
		changed = changed || ok
		soonest(d)
	}
	ok, d, err := s.flushManagerUpdates(ctx, tx, sess)
	if err != nil {
		return false, 0, err
	}
	soonest(d)
	return changed || ok, wait, nil
}

// flushWorkerUpdates wakes an idle parent worker with its sub-workers' pending news, once it has
// settled, in one "[Grimm update from your sub-workers]" message.
func (s *Service) flushWorkerUpdates(ctx context.Context, tx pgx.Tx, sess Session, name string) (bool, time.Duration, error) {
	w, err := worker(ctx, tx, sess.ID, name)
	if err != nil || w.AgentID == "" {
		return false, 0, err
	}
	var pending int
	var urgent bool
	var newest *time.Time
	if err := tx.QueryRow(ctx, `SELECT count(*), coalesce(bool_or(kind = ANY($3)), false), max(created_at)
		FROM grimm_wakeups WHERE session_id = $1 AND recipient = $2 AND delivered_at IS NULL AND wakes_manager`,
		sess.ID, name, urgentKinds).Scan(&pending, &urgent, &newest); err != nil {
		return false, 0, err
	}
	if pending == 0 || newest == nil {
		return false, 0, nil
	}
	if !urgent {
		debounce := updateDebounceFor(w.Provider)
		if elapsed := s.now().Sub(*newest); elapsed < debounce {
			return false, debounce - elapsed, nil
		}
	}
	var agentStatus string
	var busy bool
	if err := tx.QueryRow(ctx, `SELECT coalesce((SELECT status FROM agents WHERE host = $1 AND id = $2), ''),
		EXISTS (SELECT 1 FROM commands WHERE host = $1 AND kind = 'send_message' AND args->>'agentId' = $2 AND status IN ('queued', 'sent', 'running'))`,
		sess.Host, w.AgentID).Scan(&agentStatus, &busy); err != nil {
		return false, 0, err
	}
	if agentStatus != "idle" || busy {
		return false, 0, nil
	}
	// as for the manager: news of a sub-worker the parent archived since is dropped, except a
	// result, question or blocker
	rows, err := tx.Query(ctx, `SELECT u.id, u.summary, u.detail,
			coalesce(x.status = 'archived' AND x.gone_at IS NULL AND x.archive_reason <> 'gone' AND u.kind <> ALL($3), false)
		FROM grimm_wakeups u LEFT JOIN grimm_workers x ON x.session_id = u.session_id AND x.name = u.worker
		WHERE u.session_id = $1 AND u.recipient = $2 AND u.delivered_at IS NULL ORDER BY u.id`, sess.ID, name, keptKinds)
	if err != nil {
		return false, 0, err
	}
	type wk struct {
		id              int64
		summary, detail string
		archived        bool
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (wk, error) {
		var x wk
		return x, r.Scan(&x.id, &x.summary, &x.detail, &x.archived)
	})
	if err != nil {
		return false, 0, err
	}
	var ids, dropped []int64
	var summaries, details []string
	for _, u := range list {
		if u.archived {
			dropped = append(dropped, u.id)
			continue
		}
		ids = append(ids, u.id)
		summaries = append(summaries, u.summary)
		details = append(details, u.detail)
	}
	if len(dropped) > 0 {
		if _, err := tx.Exec(ctx, `UPDATE grimm_wakeups SET dropped = true, delivered_at = $2 WHERE id = ANY($1)`, dropped, s.now()); err != nil {
			return false, 0, err
		}
	}
	if len(details) == 0 {
		return len(dropped) > 0, 0, nil
	}
	cmdID, err := s.tell(ctx, tx, sess, w, subUpdateText(details))
	if err != nil {
		return false, 0, err
	}
	if _, err := tx.Exec(ctx, `UPDATE grimm_wakeups SET delivered_at = $2, command_id = $3 WHERE id = ANY($1)`, ids, s.now(), cmdID); err != nil {
		return false, 0, err
	}
	return true, 0, event(ctx, tx, sess, "intelligence", "subtree_update", "info", "Woke "+name+": "+cut(strings.Join(summaries, "; "), 200),
		map[string]any{"worker": name, "summaries": summaries})
}

// flushManagerUpdates wakes an idle manager with its pending news, once it has settled for
// updateDebounceFor(manager.Provider) (or immediately for urgentKinds such as question/blocker),
// in one "[Grimm update]" message.
func (s *Service) flushManagerUpdates(ctx context.Context, tx pgx.Tx, sess Session) (bool, time.Duration, error) {
	var pending int
	var urgent bool
	var newest *time.Time
	if err := tx.QueryRow(ctx, `SELECT count(*), coalesce(bool_or(kind = ANY($2)), false), max(created_at)
		FROM grimm_wakeups WHERE session_id = $1 AND recipient = '' AND delivered_at IS NULL AND wakes_manager`,
		sess.ID, urgentKinds).Scan(&pending, &urgent, &newest); err != nil {
		return false, 0, err
	}
	if pending == 0 || newest == nil {
		return false, 0, nil
	}
	m, ok, err := currentManager(ctx, tx, sess.ID)
	if err != nil || !ok || m.Status != "live" || m.AgentID == "" {
		return false, 0, err
	}
	if !urgent {
		debounce := updateDebounceFor(m.Provider)
		if elapsed := s.now().Sub(*newest); elapsed < debounce {
			return false, debounce - elapsed, nil
		}
	}
	var agentStatus string
	var busy bool
	if err := tx.QueryRow(ctx, `SELECT coalesce((SELECT status FROM agents WHERE host = $1 AND id = $2), ''),
		EXISTS (SELECT 1 FROM commands WHERE host = $1 AND kind = 'send_message' AND args->>'agentId' = $2 AND status IN ('queued', 'sent', 'running'))
		OR EXISTS (SELECT 1 FROM grimm_messages WHERE session_id = $3 AND kind = 'human' AND delivered_at IS NULL)`, sess.Host, m.AgentID, sess.ID).Scan(&agentStatus, &busy); err != nil {
		return false, 0, err
	}
	if agentStatus != "idle" || busy {
		return false, 0, nil
	}
	// News of a worker the manager archived since is dropped (it already wrapped it up), except a
	// result, question or blocker, and except news of a worker that was only marked gone.
	rows, err := tx.Query(ctx, `SELECT u.id, u.summary, u.detail, u.wakes_manager, u.fold_key,
			coalesce(w.status = 'archived' AND w.gone_at IS NULL AND w.archive_reason <> 'gone' AND u.kind <> ALL($2), false),
			u.message_id
		FROM grimm_wakeups u LEFT JOIN grimm_workers w ON w.session_id = u.session_id AND w.name = u.worker
		WHERE u.session_id = $1 AND u.recipient = '' AND u.delivered_at IS NULL ORDER BY u.id`, sess.ID, keptKinds)
	if err != nil {
		return false, 0, err
	}
	type wk struct {
		id              int64
		summary, detail string
		wakes           bool
		foldKey         string
		archived        bool
		msgID           *int64
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (wk, error) {
		var x wk
		return x, r.Scan(&x.id, &x.summary, &x.detail, &x.wakes, &x.foldKey, &x.archived, &x.msgID)
	})
	if err != nil {
		return false, 0, err
	}
	var ids, dropped []int64
	var summaries, details, folded []string
	var reuseMsgID int64
	extraMsgIDs := map[int64]bool{}
	trackMsgID := func(id *int64) {
		if id == nil || *id == 0 {
			return
		}
		if reuseMsgID == 0 {
			reuseMsgID = *id
		} else if *id != reuseMsgID {
			extraMsgIDs[*id] = true
		}
	}
	actionableKeys := map[string]bool{}
	for _, u := range list {
		if u.archived {
			dropped = append(dropped, u.id)
			continue
		}
		if u.wakes {
			ids = append(ids, u.id)
			summaries = append(summaries, u.summary)
			details = append(details, u.detail)
			trackMsgID(u.msgID)
			if u.foldKey != "" {
				actionableKeys[u.foldKey] = true
			}
		}
	}
	for _, u := range list {
		if u.archived || u.wakes {
			continue
		}
		if u.foldKey != "" && actionableKeys[u.foldKey] {
			dropped = append(dropped, u.id)
			continue
		}
		ids = append(ids, u.id)
		folded = append(folded, u.detail)
		trackMsgID(u.msgID)
	}
	if len(dropped) > 0 {
		if _, err := tx.Exec(ctx, `UPDATE grimm_wakeups SET dropped = true, delivered_at = $2 WHERE id = ANY($1)`, dropped, s.now()); err != nil {
			return false, 0, err
		}
	}
	if len(details) == 0 {
		return len(dropped) > 0, 0, nil
	}
	unanswered, err := unansweredBusQuestions(ctx, tx, sess.ID, details)
	if err != nil {
		return false, 0, err
	}
	text := updateTextWithSections(details, folded, unanswered)
	c, err := s.agentCmd(ctx, tx, sess, hostclient.SendMessageKind, hostclient.AgentArgs{AgentID: m.AgentID, Text: text, Behavior: hostclient.Steer})
	if err != nil {
		return false, 0, err
	}
	var row int64
	if reuseMsgID != 0 {
		dataBytes, _ := json.Marshal(map[string]any{"summaries": summaries, "commandId": c.ID})
		if _, err := tx.Exec(ctx, `UPDATE grimm_messages SET body = $2, data = $3, created_at = $4 WHERE id = $1`,
			reuseMsgID, text, dataBytes, s.now()); err != nil {
			return false, 0, err
		}
		for extraID := range extraMsgIDs {
			if _, err := tx.Exec(ctx, `DELETE FROM grimm_messages WHERE id = $1 AND kind = 'update'`, extraID); err != nil {
				return false, 0, err
			}
		}
		row = reuseMsgID
	} else {
		row, err = threadRow(ctx, tx, sess, "update", "intelligence", text, map[string]any{"summaries": summaries, "commandId": c.ID})
		if err != nil {
			return false, 0, err
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE grimm_wakeups SET delivered_at = $2, message_id = $3, command_id = $4 WHERE id = ANY($1)`, ids, s.now(), row, c.ID); err != nil {
		return false, 0, err
	}
	return true, 0, nil
}
