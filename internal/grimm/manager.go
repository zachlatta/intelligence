package grimm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/attachment"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

const (
	// managerRetryBase is the initial backoff after a failed manager start before the supervisor retries.
	managerRetryBase = 5 * time.Second
	// managerRetryMax caps exponential backoff between automatic manager start retries.
	managerRetryMax = 5 * time.Minute
)

// managerRetryDelay returns exponential backoff (5s, 10s, 20s, ..., capped at 5m) after consecutiveFailures.
func managerRetryDelay(consecutiveFailures int) time.Duration {
	if consecutiveFailures <= 0 {
		return 0
	}
	d := managerRetryBase
	for i := 1; i < consecutiveFailures && d < managerRetryMax; i++ {
		d *= 2
	}
	if d > managerRetryMax {
		d = managerRetryMax
	}
	return d
}

// postStartFailureNotice appends a thread notice for a manager start failure unless the latest
// thread notice/human row is already the exact same failure notice (preventing retry spam).
func (s *Service) postStartFailureNotice(ctx context.Context, tx pgx.Tx, sess Session, body string) error {
	var lastKind, lastBody string
	err := tx.QueryRow(ctx, `SELECT kind, body FROM grimm_messages
		WHERE session_id = $1 AND channel = 'thread' AND kind IN ('notice', 'human')
		ORDER BY id DESC LIMIT 1`, sess.ID).Scan(&lastKind, &lastBody)
	if err == nil && lastKind == "notice" && lastBody == body {
		return nil
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	_, err = s.threadRow(ctx, tx, sess, "notice", "intelligence", body, map[string]string{"level": "error"})
	return err
}

// manager is the newest grimm_managers row: an ended or failed one means the next message starts another.
type manager struct {
	Epoch          int
	Host           string
	AgentID        string
	Command        *string
	Provider       string
	Model          string
	Thinking       string
	ServiceTier    string
	Status         string
	PromptHash     string
	PromptVersion  int
	ResumeCommand  *string
	ResumeAttempts int
	CreatedAt      time.Time
}

func currentManager(ctx context.Context, tx pgx.Tx, id string) (manager, bool, error) {
	var m manager
	err := tx.QueryRow(ctx, `SELECT epoch, host, agent_id, command_id::text, provider, model, thinking, service_tier, status,
		prompt_hash, prompt_version, resume_command_id::text, resume_attempts, created_at
		FROM grimm_managers WHERE session_id = $1
		ORDER BY epoch DESC LIMIT 1`, id).Scan(
		&m.Epoch, &m.Host, &m.AgentID, &m.Command, &m.Provider, &m.Model, &m.Thinking, &m.ServiceTier, &m.Status,
		&m.PromptHash, &m.PromptVersion, &m.ResumeCommand, &m.ResumeAttempts, &m.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return m, false, nil
	}
	return m, err == nil, err
}

func (m manager) running() bool { return m.Status == "starting" || m.Status == "live" }

// SendToManager adds a human message to the thread and sends it to the manager, which folds it
// into a running turn (steer) or starts one; a session with no manager yet starts one with it.
func (s *Service) SendToManager(ctx context.Context, tx pgx.Tx, sess Session, text string) (int64, error) {
	return s.sendToManagerWithOrigin(ctx, tx, sess, text, MessageOrigin{})
}

func (s *Service) sendToManagerWithOrigin(ctx context.Context, tx pgx.Tx, sess Session, text string, origin MessageOrigin) (int64, error) {
	devID := strings.TrimSpace(origin.DeviceID)
	if len(devID) > 128 {
		devID = devID[:128]
	}
	var subID *string
	if rawSub := strings.TrimSpace(origin.SubscriptionID); rawSub != "" && ValidID(rawSub) {
		var owns bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM push_subscriptions WHERE id = $1::uuid AND account_id = $2)`,
			rawSub, sess.Account).Scan(&owns); err != nil {
			return 0, err
		}
		if owns {
			subID = &rawSub
		}
	}
	b, _ := json.Marshal(map[string]int{"attachments": len(attachment.Reference.FindAllString(text, -1))})
	var id int64
	if err := tx.QueryRow(ctx, `INSERT INTO grimm_messages
		(session_id, account_id, channel, sender, kind, body, data, created_at, origin_device_id, origin_subscription_id, origin_is_phone)
		VALUES ($1, $2, 'thread', 'human', 'human', $3, $4, $5, $6, $7::uuid, $8) RETURNING id`,
		sess.ID, sess.Account, text, b, s.now(), devID, subID, origin.IsPhone).Scan(&id); err != nil {
		return 0, err
	}
	if !origin.IsPhone {
		// Desktop took over the conversation: cancel any pending phone push for this session.
		if _, err := tx.Exec(ctx, `UPDATE grimm_push_state
			SET pending_subscription_id = NULL, pending_kind = '', pending_title = '', pending_body = '',
			    pending_url = '', pending_count = 0, pending_since = NULL, pending_send_after = NULL
			WHERE session_id = $1 AND pending_send_after IS NOT NULL`, sess.ID); err != nil {
			return 0, err
		}
	}
	if err := s.deliverHuman(ctx, tx, sess, true); err != nil {
		return 0, err
	}
	return id, notify(ctx, tx, sess.ID)
}

// deliverHuman sends the thread's undelivered human messages to the manager, starting one when
// there is none and the session's worktree is ready. When immediate is false (supervisor pass),
// repeated manager start failures back off exponentially so a broken provider cannot cause a retry storm.
func (s *Service) deliverHuman(ctx context.Context, tx pgx.Tx, sess Session, immediate bool) error {
	if sess.inContainer() && sess.Host == "" {
		return nil // its container waits to be placed (again): the messages wait for it
	}
	rows, err := tx.Query(ctx, `SELECT id, body FROM grimm_messages WHERE session_id = $1 AND kind = 'human' AND delivered_at IS NULL ORDER BY id`, sess.ID)
	if err != nil {
		return err
	}
	type msg struct {
		id   int64
		body string
	}
	pending, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (msg, error) {
		var m msg
		return m, r.Scan(&m.id, &m.body)
	})
	if err != nil || len(pending) == 0 {
		return err
	}
	m, ok, err := currentManager(ctx, tx, sess.ID)
	if err != nil {
		return err
	}
	if ok && m.Status == "starting" {
		return nil // goes once it runs
	}
	if ok && m.Status == "live" && m.AgentID != "" {
		for _, p := range pending {
			c, err := s.agentCmd(ctx, tx, sess, hostclient.SendMessageKind, hostclient.AgentArgs{AgentID: m.AgentID, Text: p.body, Behavior: hostclient.Steer})
			if err != nil {
				return s.undeliverable(ctx, tx, sess, p.id, err)
			}
			if _, err := tx.Exec(ctx, `UPDATE grimm_messages SET delivered_at = $2, command_id = $3 WHERE id = $1`, p.id, s.now(), c.ID); err != nil {
				return err
			}
		}
		return nil
	}
	if sess.WorkspaceID == "" || !sess.sandboxReady() {
		return nil // wait for the worktree (and sandbox container, if enabled) to be ready
	}
	if !immediate && ok && m.Status == "failed" {
		var failCount int
		var lastFailed *time.Time
		if err := tx.QueryRow(ctx, `SELECT count(*), max(coalesce(ended_at, created_at))
			FROM grimm_managers
			WHERE session_id = $1 AND status = 'failed'
			  AND epoch > coalesce((SELECT max(epoch) FROM grimm_managers WHERE session_id = $1 AND status <> 'failed'), 0)
			  AND coalesce(ended_at, created_at) >= coalesce((SELECT max(created_at) FROM grimm_messages WHERE session_id = $1 AND kind = 'human'), 'epoch'::timestamptz)`,
			sess.ID).Scan(&failCount, &lastFailed); err != nil {
			return err
		}
		if failCount > 0 && lastFailed != nil && s.now().Sub(*lastFailed) < managerRetryDelay(failCount) {
			return nil
		}
	}
	texts := make([]string, len(pending))
	for i, p := range pending {
		texts[i] = p.body
	}
	var rebuilt *RebuiltContext
	if sess.NeedsContextRebuild {
		rebuilt, err = loadRebuiltContext(ctx, tx, sess, sess.ContextRebuildReason)
		if err != nil {
			return err
		}
	}
	command, err := s.startManagerWithContext(ctx, tx, sess, texts, rebuilt)
	if err != nil || command == "" {
		return err
	}
	for _, p := range pending {
		if _, err := tx.Exec(ctx, `UPDATE grimm_messages SET delivered_at = $2, command_id = $3 WHERE id = $1`, p.id, s.now(), command); err != nil {
			return err
		}
	}
	return nil
}

// undeliverable marks a human message that cannot go (a credential in it, a missing attachment),
// so it does not block the ones after it, and says why in the thread.
func (s *Service) undeliverable(ctx context.Context, tx pgx.Tx, sess Session, id int64, cause error) error {
	var e *Error
	if !errors.As(cause, &e) || e.Status != 400 {
		return cause
	}
	if _, err := tx.Exec(ctx, `UPDATE grimm_messages SET delivered_at = $2, data = data || '{"undelivered": true}' WHERE id = $1`, id, s.now()); err != nil {
		return err
	}
	_, err := threadRow(ctx, tx, sess, "notice", "intelligence", "That message did not go to Grimm: "+e.Msg, map[string]string{"level": "error"})
	return err
}

// startManager starts the session's next manager with first as its first message (or a silent
// warm-up when first is empty), on the plan pickManager chooses. It returns the create_agent
// command, or "" when no plan could take it (for a human message the thread says why, and the next
// message tries again).
func (s *Service) startManager(ctx context.Context, tx pgx.Tx, sess Session, first []string) (string, error) {
	return s.startManagerWithContext(ctx, tx, sess, first, nil)
}

// loadRebuiltContext collects stored thread history, worker roster, recent bus messages, and
// linked workflow runs/pending cards so a replacement manager can continue without losing context.
func loadRebuiltContext(ctx context.Context, tx pgx.Tx, sess Session, reason string) (*RebuiltContext, error) {
	rc := &RebuiltContext{Reason: reason}

	// Recent thread turns (newest 30, then reversed to chronological order, capped to ~8 KiB).
	tRows, err := tx.Query(ctx, `SELECT kind, sender, body FROM grimm_thread
		WHERE session_id = $1 AND kind IN ('human', 'assistant_message', 'update', 'notice') AND trim(body) <> ''
		ORDER BY at DESC, item_id DESC LIMIT 30`, sess.ID)
	if err != nil {
		return nil, err
	}
	type tEntry struct{ kind, sender, body string }
	tList, err := pgx.CollectRows(tRows, func(r pgx.CollectableRow) (tEntry, error) {
		var x tEntry
		return x, r.Scan(&x.kind, &x.sender, &x.body)
	})
	if err != nil {
		return nil, err
	}
	slices.Reverse(tList)
	totalBytes := 0
	const maxThreadBytes = 8000
	for _, x := range tList {
		label := x.sender
		switch x.kind {
		case "human":
			label = "Human"
		case "assistant_message":
			label = "Grimm"
		case "update":
			label = "System update"
		case "notice":
			label = "Notice"
		}
		line := fmt.Sprintf("[%s] %s", label, cut(strings.TrimSpace(x.body), 600))
		if totalBytes+len(line) > maxThreadBytes && len(rc.Thread) > 0 {
			break
		}
		rc.Thread = append(rc.Thread, line)
		totalBytes += len(line)
	}

	// Worker roster (all non-archived, plus up to 10 most recent archived/failed).
	wRows, err := tx.Query(ctx, `SELECT name, role, provider, model, status, task, last_response
		FROM grimm_workers WHERE session_id = $1
		ORDER BY status IN ('starting', 'running', 'idle') DESC, created_at DESC LIMIT 25`, sess.ID)
	if err != nil {
		return nil, err
	}
	type wEntry struct{ name, role, provider, model, status, task, resp string }
	wList, err := pgx.CollectRows(wRows, func(r pgx.CollectableRow) (wEntry, error) {
		var x wEntry
		return x, r.Scan(&x.name, &x.role, &x.provider, &x.model, &x.status, &x.task, &x.resp)
	})
	if err != nil {
		return nil, err
	}
	for _, w := range wList {
		line := fmt.Sprintf("%s (%s, %s/%s, status: %s) — task: %s", w.name, w.role, w.provider, w.model, w.status, cut(strings.TrimSpace(w.task), 200))
		if strings.TrimSpace(w.resp) != "" {
			line += " | last reply: " + cut(strings.TrimSpace(w.resp), 250)
		}
		rc.Workers = append(rc.Workers, line)
	}

	// Recent bus messages.
	bRows, err := tx.Query(ctx, `SELECT id, sender, recipient, kind, body
		FROM grimm_messages WHERE session_id = $1 AND channel = 'bus'
		ORDER BY id DESC LIMIT 15`, sess.ID)
	if err != nil {
		return nil, err
	}
	type bEntry struct {
		id                         int64
		sender, recipient, kind, b string
	}
	bList, err := pgx.CollectRows(bRows, func(r pgx.CollectableRow) (bEntry, error) {
		var x bEntry
		return x, r.Scan(&x.id, &x.sender, &x.recipient, &x.kind, &x.b)
	})
	if err != nil {
		return nil, err
	}
	slices.Reverse(bList)
	for _, m := range bList {
		rc.Bus = append(rc.Bus, fmt.Sprintf("#%d %s -> %s (%s): %s", m.id, m.sender, m.recipient, m.kind, cut(strings.TrimSpace(m.b), 250)))
	}

	// Linked workflow runs and pending proposals/cards.
	wfRows, err := tx.Query(ctx, `SELECT proposal_id::text, coalesce(workflow_name, ''), coalesce(proposal_status, ''),
		coalesce(run_id::text, ''), coalesce(run_status, ''), coalesce(run_title, ''), coalesce(summary, '')
		FROM grimm_workflow_run_status WHERE session_id = $1 ORDER BY created_at DESC LIMIT 20`, sess.ID)
	if err != nil {
		return nil, err
	}
	type wfEntry struct{ pid, wfName, pStatus, rid, rStatus, title, summary string }
	wfList, err := pgx.CollectRows(wfRows, func(r pgx.CollectableRow) (wfEntry, error) {
		var x wfEntry
		return x, r.Scan(&x.pid, &x.wfName, &x.pStatus, &x.rid, &x.rStatus, &x.title, &x.summary)
	})
	if err != nil {
		return nil, err
	}
	for _, wf := range wfList {
		shortPID := wf.pid
		if len(shortPID) > 8 {
			shortPID = shortPID[:8]
		}
		line := fmt.Sprintf("proposal %s (%s, status: %s)", shortPID, wf.wfName, wf.pStatus)
		if wf.rid != "" {
			shortRID := wf.rid
			if len(shortRID) > 8 {
				shortRID = shortRID[:8]
			}
			line += fmt.Sprintf(" -> run %s (%s", shortRID, wf.rStatus)
			if wf.title != "" {
				line += ", " + cut(wf.title, 80)
			}
			line += ")"
		}
		if strings.TrimSpace(wf.summary) != "" {
			line += " — " + cut(strings.TrimSpace(wf.summary), 200)
		}
		rc.WorkflowRuns = append(rc.WorkflowRuns, line)
	}

	return rc, nil
}

func (s *Service) startManagerWithContext(ctx context.Context, tx pgx.Tx, sess Session, first []string, rebuilt *RebuiltContext) (string, error) {
	m, _, err := currentManager(ctx, tx, sess.ID)
	if err != nil {
		return "", err
	}
	epoch := m.Epoch + 1
	c, err := pickManager(ctx, tx, sess)
	if err != nil {
		var e *Error
		if !errors.As(err, &e) {
			return "", err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO grimm_managers (session_id, account_id, epoch, host, status, error, created_at, ended_at)
			VALUES ($1, $2, $3, $4, 'failed', $5, $6, $6)`, sess.ID, sess.Account, epoch, sess.Host, e.Msg, s.now()); err != nil {
			return "", err
		}
		if len(first) > 0 {
			if err := s.postStartFailureNotice(ctx, tx, sess, "Could not start Grimm: "+e.Msg+". Your next message tries again."); err != nil {
				return "", err
			}
		}
		return "", event(ctx, tx, sess, "intelligence", "manager_failed", "warn", "Could not start the manager: "+e.Msg, nil)
	}
	directives, err := activeDirectives(ctx, tx, sess.ID)
	if err != nil {
		return "", err
	}
	texts := make([]string, len(directives))
	for i, d := range directives {
		texts[i] = d.Text
	}
	pHash := s.promptHash()
	pVer := s.promptVersion()
	tier := ""
	if c.Provider == "codex" {
		tier = sess.ManagerServiceTier
	}
	cmd, err := s.agentCmd(ctx, tx, sess, hostclient.CreateAgentKind, hostclient.CreateAgentArgs{
		WorkspaceID: sess.WorkspaceID, Provider: c.Provider, Model: c.Model, Thinking: c.Thinking, ServiceTier: tier, Mode: c.Mode(),
		Title: "Grimm manager", Prompt: managerPromptWithContext(sess, texts, first, rebuilt),
		Labels: map[string]string{SessionLabel: sess.ID, RoleLabel: "manager", NameLabel: ManagerName, LiveLabel: hostclient.LiveFast},
		Login:  agentLogin(sess, c), // the balancer's pick: on a broker host, its own RAM credentials
	})
	if err != nil {
		return "", err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO grimm_managers (session_id, account_id, epoch, host, command_id, provider, model, thinking, login, long_window, score, status, prestarted, prompt_hash, prompt_version, created_at, service_tier)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, 'starting', $12, $13, $14, $15, $16)`, sess.ID, sess.Account, epoch, sess.Host, cmd.ID,
		c.Provider, c.Model, c.Thinking, c.Login, c.LongWindow, c.Score, len(first) == 0 && rebuilt == nil, pHash, pVer, s.now(), tier); err != nil {
		return "", err
	}
	spec := c.Spec()
	if tier != "" {
		spec += " at " + tier
	}
	msg := "Starting Grimm on " + spec
	if c.Login != "" {
		msg += " (" + c.Login + ")"
	}
	if rebuilt != nil {
		msg = "Rebuilding Grimm on " + spec
		if c.Login != "" {
			msg += " (" + c.Login + ")"
		}
	} else if len(first) == 0 {
		msg = "Warming up Grimm on " + spec
		if c.Login != "" {
			msg += " (" + c.Login + ")"
		}
	}
	return cmd.ID, event(ctx, tx, sess, "intelligence", "manager_start", "info",
		msg, map[string]any{"epoch": epoch, "candidate": c, "prestart": len(first) == 0 && rebuilt == nil, "rebuilt": rebuilt != nil})
}

// prestartManager starts the session's first manager as soon as the worktree is ready, so agent
// spawn and turn-1 bootstrap complete before the human's first message. It also resumes a deferred
// context rebuild once the worktree and sandbox become ready.
func (s *Service) prestartManager(ctx context.Context, tx pgx.Tx, sess Session) (bool, error) {
	if sess.WorkspaceID == "" || sess.WorkspaceError != "" || !sess.sandboxReady() || sess.SandboxError != "" {
		return false, nil
	}
	m, ok, err := currentManager(ctx, tx, sess.ID)
	if err != nil {
		return false, err
	}
	if ok {
		if !sess.NeedsContextRebuild || m.Status != "ended" {
			return false, nil
		}
		rc, err := loadRebuiltContext(ctx, tx, sess, sess.ContextRebuildReason)
		if err != nil {
			return false, err
		}
		_, err = s.startManagerWithContext(ctx, tx, sess, nil, rc)
		return err == nil, err
	}
	// With no plan, startManager records a failed manager (a change too); the first message retries.
	_, err = s.startManager(ctx, tx, sess, nil)
	return err == nil, err
}

// Interrupt cancels the manager's running turn (cancel_agent); the agent and its conversation stay.
func (s *Service) Interrupt(ctx context.Context, account int64, id string) error {
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		sess, err := activeSession(ctx, tx, account, id)
		if err != nil {
			return err
		}
		return s.interrupt(ctx, tx, sess)
	})
}

func (s *Service) interrupt(ctx context.Context, tx pgx.Tx, sess Session) error {
	m, ok, err := currentManager(ctx, tx, sess.ID)
	if err != nil {
		return err
	}
	if !ok || m.Status != "live" || m.AgentID == "" {
		return conflict("Grimm is not running")
	}
	if _, err := s.agentCmd(ctx, tx, sess, hostclient.CancelAgentKind, hostclient.AgentArgs{AgentID: m.AgentID}); err != nil {
		return err
	}
	if _, err := threadRow(ctx, tx, sess, "notice", "intelligence", "Interrupted Grimm's turn.", nil); err != nil {
		return err
	}
	if err := event(ctx, tx, sess, "human", "interrupt", "info", "Interrupted the manager", nil); err != nil {
		return err
	}
	return notify(ctx, tx, sess.ID)
}

// NewManager ends the manager's conversation: the next message starts a fresh one. The thread keeps its history.
func (s *Service) NewManager(ctx context.Context, account int64, id string) error {
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		sess, err := activeSession(ctx, tx, account, id)
		if err != nil {
			return err
		}
		return s.newManager(ctx, tx, sess)
	})
}

func (s *Service) newManager(ctx context.Context, tx pgx.Tx, sess Session) error {
	if err := s.endManager(ctx, tx, sess, false); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE grimm_sessions SET needs_context_rebuild = false, context_rebuild_reason = '' WHERE id = $1`, sess.ID); err != nil {
		return err
	}
	if _, err := threadRow(ctx, tx, sess, "divider", "intelligence", "Fresh manager conversation", nil); err != nil {
		return err
	}
	if err := event(ctx, tx, sess, "human", "new_manager", "info", "Started a fresh manager conversation", nil); err != nil {
		return err
	}
	return notify(ctx, tx, sess.ID)
}

// endManager archives the current manager agent, if any. When stopFirst is true, it also cancels
// any active turn before archiving.
func (s *Service) endManager(ctx context.Context, tx pgx.Tx, sess Session, stopFirst bool) error {
	m, ok, err := currentManager(ctx, tx, sess.ID)
	if err != nil || !ok || !m.running() {
		return err
	}
	if m.AgentID != "" {
		if stopFirst {
			if _, err := s.agentCmd(ctx, tx, sess, hostclient.CancelAgentKind, hostclient.AgentArgs{AgentID: m.AgentID}); err != nil {
				return err
			}
		}
		if _, err := s.agentCmd(ctx, tx, sess, hostclient.ArchiveAgentKind, hostclient.AgentArgs{AgentID: m.AgentID}); err != nil {
			return err
		}
	}
	_, err = tx.Exec(ctx, `UPDATE grimm_managers SET status = 'ended', ended_at = $3 WHERE session_id = $1 AND epoch = $2`, sess.ID, m.Epoch, s.now())
	return err
}
