package grimm

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// MaxTrackedRunsPerSession bounds how many runs a session may link to with `workflow track` or
// `workflow steer` (released links do not count; the session's own requests never do).
const MaxTrackedRunsPerSession = 10

// Link access, as predicates on grimm_workflow_run_status columns. A session reads a run it
// requested, tracks, or asked to steer (pending or denied) until it releases it; it writes
// (input, cancel) only while it is the run's active steerer (can_steer).
const linkReadable = `(mode = 'requested' OR link_status IN ('active', 'pending', 'denied'))`

// runLink is one row of grimm_workflow_run_status for a session's link.
type runLink struct {
	ID         int64
	ProposalID string
	RunID      string
	WfName     string
	Host       string
	Mode       string
	Status     string
	CanSteer   bool
	RunStatus  string
	HolderID   string
	HolderName string
	HolderMode string
}

// linkLabel describes a link's mode and status for the manager.
func linkLabel(mode, status string) string {
	switch {
	case mode == "requested" && status == "released":
		return "requested (released)"
	case mode == "requested":
		return "requested"
	case mode == "steer" && status == "active":
		return "steer"
	case mode == "steer" && status == "pending":
		return "tracked; steer pending approval"
	case status == "denied":
		return "tracked (read-only; steer denied)"
	case status == "released":
		return "released"
	default:
		return "tracked (read-only)"
	}
}

// resolveAccountRun finds a run of account by full UUID or unique prefix.
func resolveAccountRun(ctx context.Context, tx pgx.Tx, account int64, ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", badRequest("a workflow run id is required")
	}
	rows, err := tx.Query(ctx, `SELECT id::text FROM workflow_runs
		WHERE account_id = $1 AND (id::text = $2 OR id::text LIKE $2 || '%')
		ORDER BY id::text = $2 DESC, created_at DESC LIMIT 2`, account, strings.ToLower(ref))
	if err != nil {
		return "", err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return "", err
	}
	switch {
	case len(ids) == 0:
		return "", refuse(404, "no workflow run matching %q", ref)
	case len(ids) > 1 && ids[0] != ref:
		return "", conflict("multiple runs match prefix %q; pass a longer id or the full UUID", ref)
	}
	return ids[0], nil
}

// sessionRunLink is sessionID's link to runID (its own request's run included), if any.
func sessionRunLink(ctx context.Context, tx pgx.Tx, sessionID, runID string) (runLink, bool, error) {
	var l runLink
	err := tx.QueryRow(ctx, `SELECT link_id, coalesce(proposal_id::text, ''), run_id::text, workflow_name, host,
		mode, link_status, can_steer, run_status,
		coalesce(steer_holder_session_id::text, ''), steer_holder_title, coalesce(steer_holder_mode, '')
		FROM grimm_workflow_run_status WHERE session_id = $1 AND run_id = $2`, sessionID, runID).Scan(
		&l.ID, &l.ProposalID, &l.RunID, &l.WfName, &l.Host, &l.Mode, &l.Status, &l.CanSteer, &l.RunStatus,
		&l.HolderID, &l.HolderName, &l.HolderMode)
	if errors.Is(err, pgx.ErrNoRows) {
		return l, false, nil
	}
	return l, err == nil, err
}

// pendingSteerLink is sessionID's pending steer request matching ref (its link id, or its run's
// id or id prefix), with the manager's reason.
func pendingSteerLink(ctx context.Context, tx pgx.Tx, sessionID, ref string) (runLink, string, bool, error) {
	var l runLink
	var reason string
	err := tx.QueryRow(ctx, `SELECT link_id, coalesce(proposal_id::text, ''), coalesce(run_id::text, ''), workflow_name, host,
		mode, link_status, can_steer, run_status,
		coalesce(steer_holder_session_id::text, ''), steer_holder_title, coalesce(steer_holder_mode, ''), link_reason
		FROM grimm_workflow_run_status
		WHERE session_id = $1 AND mode = 'steer' AND link_status = 'pending'
		  AND (link_id::text = $2 OR run_id::text = $2 OR run_id::text LIKE $2 || '%')
		ORDER BY link_id::text = $2 DESC, created_at DESC LIMIT 1`, sessionID, strings.ToLower(strings.TrimSpace(ref))).Scan(
		&l.ID, &l.ProposalID, &l.RunID, &l.WfName, &l.Host, &l.Mode, &l.Status, &l.CanSteer, &l.RunStatus,
		&l.HolderID, &l.HolderName, &l.HolderMode, &reason)
	if errors.Is(err, pgx.ErrNoRows) {
		return l, "", false, nil
	}
	return l, reason, err == nil, err
}

func linkByID(ctx context.Context, tx pgx.Tx, linkID int64) (runLink, error) {
	var l runLink
	err := tx.QueryRow(ctx, `SELECT link_id, coalesce(proposal_id::text, ''), coalesce(run_id::text, ''), workflow_name, host,
		mode, link_status, can_steer, run_status,
		coalesce(steer_holder_session_id::text, ''), steer_holder_title, coalesce(steer_holder_mode, '')
		FROM grimm_workflow_run_status WHERE link_id = $1`, linkID).Scan(
		&l.ID, &l.ProposalID, &l.RunID, &l.WfName, &l.Host, &l.Mode, &l.Status, &l.CanSteer, &l.RunStatus,
		&l.HolderID, &l.HolderName, &l.HolderMode)
	return l, err
}

// holderLabel names a run's current steerer for a card or the manager.
func holderLabel(l runLink) string {
	if l.HolderID == "" {
		return ""
	}
	if t := strings.TrimSpace(l.HolderName); t != "" {
		return fmt.Sprintf("%q (%s)", t, shortID(l.HolderID))
	}
	return "session " + shortID(l.HolderID)
}

// baselineLink records the run's current state on a new or re-activated link so the next
// reconcile reports only what happens from now on.
func (s *Service) baselineLink(ctx context.Context, tx pgx.Tx, linkID int64) error {
	var runStatus, queueReason string
	if err := tx.QueryRow(ctx, `SELECT run_status, queue_reason FROM grimm_workflow_run_status WHERE link_id = $1`, linkID).Scan(&runStatus, &queueReason); err != nil {
		return err
	}
	var queuedAt *time.Time
	cat := ""
	if runStatus == "queued" {
		now := s.now()
		queuedAt, cat = &now, queueReasonCategory(queueReason)
	}
	_, err := tx.Exec(ctx, `UPDATE grimm_workflow_runs g
		SET last_proposal_status = s.proposal_status, last_run_status = s.run_status, last_run_step = s.run_step,
		    last_run_note = s.run_note, last_queue_reason = s.queue_reason, last_queue_category = $2,
		    queued_since = $3, last_queue_notified_at = $3,
		    last_back_event_id = s.last_back_event_id, last_ask_event_id = s.ask_event_id
		FROM grimm_workflow_run_status s
		WHERE s.link_id = g.id AND g.id = $1`, linkID, cat, queuedAt)
	return err
}

// managerSession is the caller's active session, refusing anyone but its manager.
func managerSession(ctx context.Context, tx pgx.Tx, account int64, host, agent, what string) (Session, error) {
	who, err := whoIs(ctx, tx, account, host, agent)
	if err != nil {
		return Session{}, err
	}
	if who.Role != "manager" {
		return Session{}, refuse(403, "only the Grimm manager can %s; post to grimm on the bus instead", what)
	}
	return activeSession(ctx, tx, 0, who.Session)
}

// countTracked is how many runs sess tracks or steers (not its own requests, not released).
func countTracked(ctx context.Context, tx pgx.Tx, sessionID string) (int, error) {
	var n int
	err := tx.QueryRow(ctx, `SELECT count(*) FROM grimm_workflow_runs
		WHERE session_id = $1 AND mode IN ('watch', 'steer') AND proposal_id IS NULL AND link_status <> 'released'`, sessionID).Scan(&n)
	return n, err
}

// addRunLink makes or re-activates sess's link to runID in mode (watch, or steer pending).
func (s *Service) addRunLink(ctx context.Context, tx pgx.Tx, sess Session, agent, runID, mode, status, reason string) (int64, error) {
	l, ok, err := sessionRunLink(ctx, tx, sess.ID, runID)
	if err != nil {
		return 0, err
	}
	now := s.now()
	if ok {
		if _, err := tx.Exec(ctx, `UPDATE grimm_workflow_runs SET mode = $2, link_status = $3, link_reason = $4,
			link_updated_at = $5, link_decided_at = NULL, run_id = coalesce(run_id, $6::uuid) WHERE id = $1`,
			l.ID, mode, status, reason, now, runID); err != nil {
			return 0, err
		}
		if l.Status == "released" {
			return l.ID, s.baselineLink(ctx, tx, l.ID)
		}
		return l.ID, nil
	}
	n, err := countTracked(ctx, tx, sess.ID)
	if err != nil {
		return 0, err
	}
	if n >= MaxTrackedRunsPerSession {
		return 0, refuse(429, "this session already tracks %d runs, at most %d: `%s workflow untrack <run>` one it no longer needs", n, MaxTrackedRunsPerSession, ctlCmd)
	}
	var id int64
	if err := tx.QueryRow(ctx, `INSERT INTO grimm_workflow_runs
		(session_id, account_id, requested_by, run_id, mode, link_status, link_reason, last_proposal_status, link_updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, 'applied', $8) RETURNING id`,
		sess.ID, sess.Account, agent, runID, mode, status, reason, now).Scan(&id); err != nil {
		return 0, err
	}
	return id, s.baselineLink(ctx, tx, id)
}

// trackWorkflow links a run the session did not propose, read-only: status, events, peek,
// prefill and [Grimm update] wakeups. Several sessions may track one run; no approval is needed.
func (s *Service) trackWorkflow(ctx context.Context, account int64, host, agent string, c Call) (string, error) {
	if len(c.Args) < 2 {
		return "", badRequest("workflow track <run>")
	}
	var out string
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		sess, err := managerSession(ctx, tx, account, host, agent, "track workflow runs")
		if err != nil {
			return err
		}
		runID, err := resolveAccountRun(ctx, tx, sess.Account, c.Args[1])
		if err != nil {
			return err
		}
		l, ok, err := sessionRunLink(ctx, tx, sess.ID, runID)
		if err != nil {
			return err
		}
		if ok && l.Status != "released" {
			out = fmt.Sprintf("already linked to %s (run %s): %s", l.WfName, shortID(runID), linkLabel(l.Mode, l.Status))
			return nil
		}
		id, err := s.addRunLink(ctx, tx, sess, agent, runID, "watch", "active", "")
		if err != nil {
			return err
		}
		l, err = linkByID(ctx, tx, id)
		if err != nil {
			return err
		}
		notice := fmt.Sprintf("Tracking **%s** (run `%s`, %s), read-only: Grimm gets its updates and can draft answers for its asks.", l.WfName, shortID(runID), l.RunStatus)
		if _, err := threadRow(ctx, tx, sess, "notice", "intelligence", notice, map[string]any{"linkId": id, "runId": runID}); err != nil {
			return err
		}
		if err := event(ctx, tx, sess, ManagerName, "workflow_tracked", "info",
			fmt.Sprintf("Tracking %s (%s)", l.WfName, shortID(runID)), map[string]any{"linkId": id, "runId": runID}); err != nil {
			return err
		}
		out = fmt.Sprintf("tracking %s (run %s, %s) read-only: you get its [Grimm update]s, and workflow status/events/peek/prefill work on it. To send input or cancel, ask the human with `%s workflow steer %s --reason \"<why>\"`.",
			l.WfName, shortID(runID), l.RunStatus, ctlCmd, shortID(runID))
		return notify(ctx, tx, sess.ID)
	})
	return out, err
}

// untrackWorkflow releases the session's link to a run: no more reads, wakeups or steering.
func (s *Service) untrackWorkflow(ctx context.Context, account int64, host, agent string, c Call) (string, error) {
	if len(c.Args) < 2 {
		return "", badRequest("workflow untrack <run>")
	}
	var out string
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		sess, err := managerSession(ctx, tx, account, host, agent, "untrack workflow runs")
		if err != nil {
			return err
		}
		runID, err := resolveAccountRun(ctx, tx, sess.Account, c.Args[1])
		if err != nil {
			return err
		}
		l, ok, err := sessionRunLink(ctx, tx, sess.ID, runID)
		if err != nil {
			return err
		}
		if !ok || l.Status == "released" {
			return refuse(404, "this session does not track run %s", shortID(runID))
		}
		now := s.now()
		if _, err := tx.Exec(ctx, `UPDATE grimm_workflow_runs SET link_status = 'released', link_updated_at = $2 WHERE id = $1`, l.ID, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE grimm_wakeups SET dropped = true, delivered_at = $3
			WHERE session_id = $1 AND fold_key = $2 AND delivered_at IS NULL AND NOT wakes_manager`, sess.ID, "run:"+runID, now); err != nil {
			return err
		}
		if err := event(ctx, tx, sess, ManagerName, "workflow_untracked", "info",
			fmt.Sprintf("Stopped tracking %s (%s)", l.WfName, shortID(runID)), map[string]any{"linkId": l.ID, "runId": runID}); err != nil {
			return err
		}
		out = fmt.Sprintf("untracked %s (run %s): no more updates from it", l.WfName, shortID(runID))
		if l.CanSteer {
			out += "; this session no longer steers it"
		}
		return notify(ctx, tx, sess.ID)
	})
	return out, err
}

// steerWorkflow asks the human to let the session steer a run (send input, cancel). It makes a
// pending link and an inline Approve/Deny card; only the human decides, in the browser.
func (s *Service) steerWorkflow(ctx context.Context, account int64, host, agent string, c Call) (string, error) {
	if len(c.Args) < 2 {
		return "", badRequest("workflow steer <run> [--reason <why>]")
	}
	reason := strings.TrimSpace(c.Reason)
	if len(reason) > 2000 {
		return "", badRequest("steer reason is longer than 2000 bytes")
	}
	if strings.ContainsRune(reason, 0) {
		return "", badRequest("steer reason cannot contain NUL characters")
	}
	var out string
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		sess, err := managerSession(ctx, tx, account, host, agent, "ask to steer workflow runs")
		if err != nil {
			return err
		}
		runID, err := resolveAccountRun(ctx, tx, sess.Account, c.Args[1])
		if err != nil {
			return err
		}
		l, ok, err := sessionRunLink(ctx, tx, sess.ID, runID)
		if err != nil {
			return err
		}
		if ok && l.CanSteer {
			out = fmt.Sprintf("this session already steers %s (run %s)", l.WfName, shortID(runID))
			return nil
		}
		if ok && l.Mode == "steer" && l.Status == "pending" {
			out = fmt.Sprintf("a steer request for %s (run %s) is already pending (link %d): `%s attach %s` re-posts its Approve/Deny card", l.WfName, shortID(runID), l.ID, ctlCmd, shortID(runID))
			return nil
		}
		// A run of the session's own request, released or taken over, may be asked for again.
		id, err := s.addRunLink(ctx, tx, sess, agent, runID, "steer", "pending", reason)
		if err != nil {
			return err
		}
		l, err = linkByID(ctx, tx, id)
		if err != nil {
			return err
		}
		itemKey := l.ProposalID
		if itemKey == "" {
			itemKey = runID
		}
		data := map[string]any{
			"itemKey":      itemKey,
			"linkId":       id,
			"runId":        runID,
			"workflowName": l.WfName,
			"reason":       reason,
			"targetKind":   "steer",
		}
		if l.ProposalID != "" {
			data["proposalId"] = l.ProposalID
		}
		if l.HolderID != "" {
			data["holderSessionId"] = l.HolderID
			data["holderTitle"] = l.HolderName
		}
		msgID, err := threadRow(ctx, tx, sess, "workflow_steer", ManagerName, reason, data)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE grimm_workflow_runs SET steer_message_id = $2 WHERE id = $1`, id, msgID); err != nil {
			return err
		}
		if err := event(ctx, tx, sess, ManagerName, "workflow_steer_requested", "info",
			fmt.Sprintf("Asked to steer %s (%s)", l.WfName, shortID(runID)), map[string]any{"linkId": id, "runId": runID}); err != nil {
			return err
		}
		pushBody := fmt.Sprintf("Let Grimm steer %s", l.WfName)
		if reason != "" {
			pushBody += ": " + reason
		}
		if err := s.queuePhonePush(ctx, tx, sess, "steer", s.sessionPushTitle(sess), StripMarkdownForPush(pushBody, maxPushBodyRunes), fmt.Sprintf("/grimm/%s#item-m%d", sess.ID, msgID)); err != nil {
			return err
		}
		out = fmt.Sprintf("asked the human to let this session steer %s (run %s): link %d is pending approval in the chat; until then the run is tracked read-only", l.WfName, shortID(runID), id)
		if h := holderLabel(l); h != "" {
			out += fmt.Sprintf(". It is steered now by %s, which approval downgrades to read-only", h)
		}
		return notify(ctx, tx, sess.ID)
	})
	return out, err
}

// DecideRunLink is the signed-in human approving or denying a pending steer request in the
// browser. Approval makes the link the run's one steerer and downgrades any other steerer (its
// own request's session included) to read-only tracking; denial leaves the run tracked read-only.
func (s *Service) DecideRunLink(ctx context.Context, account int64, sessionID string, linkID int64, approve bool) error {
	if !ValidID(sessionID) || linkID <= 0 {
		return ErrNotFound
	}
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		sess, err := activeSession(ctx, tx, account, sessionID)
		if err != nil {
			return err
		}
		var mode, status string
		err = tx.QueryRow(ctx, `SELECT mode, link_status FROM grimm_workflow_runs
			WHERE id = $1 AND session_id = $2 AND account_id = $3 FOR UPDATE`, linkID, sess.ID, account).Scan(&mode, &status)
		if errors.Is(err, pgx.ErrNoRows) {
			return refuse(404, "no such steer request in this session")
		}
		if err != nil {
			return err
		}
		if mode != "steer" || status != "pending" {
			return conflict("this steer request is no longer pending")
		}
		l, err := linkByID(ctx, tx, linkID)
		if err != nil {
			return err
		}
		now := s.now()
		data := map[string]any{"linkId": linkID, "runId": l.RunID}
		if !approve {
			if _, err := tx.Exec(ctx, `UPDATE grimm_workflow_runs SET mode = 'watch', link_status = 'denied',
				link_decided_at = $2, link_updated_at = $2 WHERE id = $1`, linkID, now); err != nil {
				return err
			}
			if err := s.wakeForRun(ctx, tx, sess, l.RunID, fmt.Sprintf("workflow %s steer denied", l.WfName),
				fmt.Sprintf("The human **denied** this session's request to steer **%s** (run `%s`). It stays tracked read-only (`%s workflow untrack %s` drops it).", l.WfName, shortID(l.RunID), ctlCmd, shortID(l.RunID))); err != nil {
				return err
			}
			if err := event(ctx, tx, sess, "human", "workflow_steer_denied", "info",
				fmt.Sprintf("Denied steering %s (%s)", l.WfName, shortID(l.RunID)), data); err != nil {
				return err
			}
			return notify(ctx, tx, sess.ID)
		}

		// Downgrade the run's other steerers (at most one, by the unique index) before taking over.
		rows, err := tx.Query(ctx, `UPDATE grimm_workflow_runs h SET mode = 'watch', link_updated_at = $3
			WHERE h.id IN (
				SELECT o.id FROM grimm_workflow_runs o
				LEFT JOIN workflow_proposals op ON op.id = o.proposal_id
				WHERE o.id <> $1 AND coalesce(o.run_id, op.started_run_id) = $2
				  AND o.link_status = 'active' AND o.mode IN ('requested', 'steer'))
			RETURNING h.session_id::text`, linkID, l.RunID, now)
		if err != nil {
			return err
		}
		prior, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE grimm_workflow_runs SET link_status = 'active', link_decided_at = $2, link_updated_at = $2 WHERE id = $1`, linkID, now); err != nil {
			return err
		}
		for _, id := range prior {
			if id == sess.ID {
				continue
			}
			other, err := session(ctx, tx, 0, id)
			if err != nil {
				return err
			}
			if other.Status != "active" {
				continue
			}
			who := "session " + shortID(sess.ID)
			if t := strings.TrimSpace(sess.Title); t != "" {
				who = fmt.Sprintf("session %q (%s)", t, shortID(sess.ID))
			}
			if err := s.wakeForRun(ctx, tx, other, l.RunID, fmt.Sprintf("workflow %s steering moved to another session", l.WfName),
				fmt.Sprintf("The human let %s steer **%s** (run `%s`). This session now tracks it read-only: `workflow input` and `workflow cancel` are refused (`%s workflow steer %s` asks to take it back).", who, l.WfName, shortID(l.RunID), ctlCmd, shortID(l.RunID))); err != nil {
				return err
			}
			if err := event(ctx, tx, other, "human", "workflow_steer_released", "info",
				fmt.Sprintf("Steering of %s (%s) moved to %s", l.WfName, shortID(l.RunID), who), data); err != nil {
				return err
			}
			if err := notify(ctx, tx, other.ID); err != nil {
				return err
			}
		}
		if err := s.wakeForRun(ctx, tx, sess, l.RunID, fmt.Sprintf("workflow %s steer approved", l.WfName),
			fmt.Sprintf("The human **approved** this session steering **%s** (run `%s`): `%s workflow input %s` and `%s workflow cancel %s --why` now work on it (input is still rate-limited and refused at a sign-off).", l.WfName, shortID(l.RunID), ctlCmd, shortID(l.RunID), ctlCmd, shortID(l.RunID))); err != nil {
			return err
		}
		if err := event(ctx, tx, sess, "human", "workflow_steer_approved", "info",
			fmt.Sprintf("Approved steering %s (%s)", l.WfName, shortID(l.RunID)), data); err != nil {
			return err
		}
		return notify(ctx, tx, sess.ID)
	})
}
