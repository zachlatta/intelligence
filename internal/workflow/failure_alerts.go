package workflow

import (
	"context"
	"errors"
	"fmt"
	"log"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/hostwatch"
	"github.com/zachlatta/intelligence/internal/webpush"
)

// failureAlertLockKey serializes SendFailureAlerts across server instances.
const failureAlertLockKey = 0x77666661696c616c // "wffailal"

// maxFailureAlertAttempts bounds retries when PDW refuses a notification.
const maxFailureAlertAttempts = 10

// The kinds of notice that go to the phone through PDW for a run that failed, or that stalled still open.
const (
	runFailed  = "run.failed"
	runStalled = "run.stalled"
)

// phoneStatus is the status of a new notice about a run r that PDW sends: only one account's ($3) go there.
const phoneStatus = `CASE WHEN EXISTS (SELECT 1 FROM accounts a WHERE a.id = r.account_id AND a.username = $3::text AND $3::text <> '') THEN 'held' ELSE 'suppressed' END`

// phoneDue is what PDW has still to send of the notices a. $1 is maxFailureAlertAttempts.
const phoneDue = `a.status = 'held' AND coalesce((a.data->>'attempts')::int, 0) < $1`

// recordFailureAlert records one pending phone alert for a failed answer-expected run, or one that
// stalled still open (stallContinued), whose alert a later stall or failure replaces,
// and queues a Web Push notification for the owning account when Web Push is enabled.
// Bot-owned runs that were not escalated to the owner do not notify the owner.
func (e *Engine) recordFailureAlert(ctx context.Context, tx pgx.Tx, r run, errMsg string) error {
	var summary, ownerBotID, ownerBotSlug string
	var escalated bool
	_ = tx.QueryRow(ctx, `SELECT task_summary, coalesce(owner_bot_id::text, ''), owner_bot_slug, escalated_to_owner
		FROM workflow_runs WHERE id = $1`, r.ID).Scan(&summary, &ownerBotID, &ownerBotSlug, &escalated)
	if (ownerBotID != "" || ownerBotSlug != "") && !escalated {
		return nil
	}
	label := runPushLabel(summary, r.Title)
	p := failPush(r.Account, r.ID, label, errMsg)
	if strings.HasPrefix(errMsg, stalledPrefix) {
		p = stallPush(r.Account, r.ID, label, errMsg)
	} else if r.nothingRan() {
		p = nothingRanPush(r.Account, r.ID, label, errMsg)
	}
	p.msg.SuppressAndroidBrowserIfSSE = e.recordRunNotification(ctx, tx, r.Account, r.ID, label, &p.msg, webpush.NotificationEvent{Kind: "workflow_failed"})
	if e.Push != nil {
		addPush(ctx, p)
	}
	if !r.AnswerExpected {
		return nil
	}
	errMsg = strings.TrimSpace(errMsg)
	kind := runFailed
	if strings.HasPrefix(errMsg, stalledPrefix) {
		kind = runStalled
	}
	_, err := tx.Exec(ctx, `INSERT INTO notices AS n (account_id, kind, dedupe_key, status, run_id, created_at, data)
		SELECT r.account_id, $2, 'run.failed:' || r.id, `+phoneStatus+`, r.id, $4, jsonb_build_object('run_title', r.title, 'error', $5::text)
		FROM workflow_runs r
		WHERE r.id = $1 AND r.answer_expected
		ON CONFLICT (account_id, dedupe_key) DO UPDATE SET kind = excluded.kind, status = excluded.status, title = '', body = '',
			created_at = excluded.created_at, sent_at = NULL, data = excluded.data
			WHERE n.kind = '`+runStalled+`' -- the run went on since`,
		r.ID, kind, e.NotifyAccount, e.Now(), errMsg)
	return err
}

// sendFailureAlertsBestEffort sends any pending failure alerts right away, logging errors rather
// than failing the caller's completed state transition.
func (e *Engine) sendFailureAlertsBestEffort(ctx context.Context) {
	if e.Notify == nil {
		return
	}
	bounded, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := e.SendFailureAlerts(bounded); err != nil && ctx.Err() == nil {
		log.Printf("workflow failure alerts: %v", err)
	}
}

type pendingFailureAlert struct {
	id       int64
	runID    string
	title    string
	errMsg   string
	workflow string
	trigger  string
	// nothingRan: the run failed before any agent started (no project finder, no orchestrator).
	nothingRan bool
}

// SendFailureAlerts pushes pending phone notifications for failed answer-expected runs through
// Notify (PDW). One server instance at a time runs it.
func (e *Engine) SendFailureAlerts(ctx context.Context) error {
	if e.Notify == nil {
		return nil
	}
	now := e.Now()
	return pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		var got bool
		if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock($1)`, int64(failureAlertLockKey)).Scan(&got); err != nil || !got {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT a.id, a.run_id::text, a.data->>'run_title', a.data->>'error', w.name, coalesce(v.definition->>'trigger', ''),
			r.orchestrator_id = '' AND r.project_agent_id = '' AND r.fixed_action = '' AND NOT EXISTS (SELECT 1 FROM workflow_direct_runs dr WHERE dr.run_id = r.id AND dr.builder_agent_id <> '')
			FROM notices a
			JOIN workflow_runs r ON r.id = a.run_id
			JOIN workflows w ON w.id = r.workflow_id
			JOIN workflow_versions v ON v.workflow_id = r.workflow_id AND v.version = r.version
			WHERE `+phoneDue+` AND (a.kind = '`+runFailed+`' OR a.kind = '`+runStalled+`' AND r.status = $2) -- no alert for a stall that is over
			ORDER BY a.created_at, a.run_id`, maxFailureAlertAttempts, Stalled)
		if err != nil {
			return err
		}
		alerts, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (pendingFailureAlert, error) {
			var a pendingFailureAlert
			err := r.Scan(&a.id, &a.runID, &a.title, &a.errMsg, &a.workflow, &a.trigger, &a.nothingRan)
			return a, err
		})
		if err != nil {
			return err
		}
		for _, a := range alerts {
			n := failureNotice(a)
			sendErr := e.Notify.Notify(ctx, n)
			if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(ctx.Err(), context.Canceled) {
				return ctx.Err()
			}
			if err := hostwatch.Tried(ctx, tx, a.id, n, now, sendErr); err != nil {
				return err
			}
			if sendErr != nil {
				log.Printf("workflow failure alert %s: %v", a.runID, sendErr)
			}
		}
		return nil
	})
}

var workspaceWrapperRe = regexp.MustCompile(`made workspace [^,]+, but its agent:\s*`)

// plainFailureError turns internal command wrappers into a plain-English explanation of why the run failed.
func plainFailureError(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "The run stopped with an error."
	}
	s = workspaceWrapperRe.ReplaceAllString(s, "")
	s = strings.ReplaceAll(s, "agent.create.request: ", "")
	s = strings.ReplaceAll(s, "workspace.create.request: ", "")
	s = strings.TrimPrefix(s, "could not start the orchestrator: ")
	s = strings.TrimPrefix(s, "could not start the project finder: ")
	s = strings.TrimSpace(s)
	if s == "" {
		return "The run could not start."
	}
	if strings.HasPrefix(raw, "could not start the orchestrator:") {
		s = "Couldn't start the orchestrator: " + s
	} else if strings.HasPrefix(raw, "could not start the project finder:") {
		s = "Couldn't start the project finder: " + s
	}
	s = clipRunes(s, 260)
	if !strings.HasSuffix(s, ".") && !strings.HasSuffix(s, "…") && !strings.HasSuffix(s, "!") && !strings.HasSuffix(s, "?") {
		s += "."
	}
	return s
}

func failureNotice(a pendingFailureAlert) hostwatch.Notice {
	noun := "Workflow run"
	switch a.trigger {
	case TriggerVoiceMemo:
		noun = "Voice memo"
	case TriggerEmail:
		noun = "Email"
	}
	stall, stalled := strings.CutPrefix(a.errMsg, stalledPrefix)
	title := noun + " failed"
	if stalled {
		title = noun + " stalled"
	}
	if a.nothingRan {
		title = "Nothing ran"
		if noun != "Workflow run" {
			title = noun + ": nothing ran"
		}
	}
	if t := strings.TrimSpace(a.title); t != "" {
		title += ": " + t
	}
	body := fmt.Sprintf("%s: %s Fix the workflow to re-run it automatically, or open the run to retry.",
		a.workflow, plainFailureError(a.errMsg))
	switch {
	case stalled:
		body = fmt.Sprintf("%s: %s Open the run to resume it, send it a message or cancel it.", a.workflow, upperFirst(clipRunes(stall, 260)))
	case a.nothingRan:
		body = fmt.Sprintf("%s: %s Open the run and tap Retry to start it again.", a.workflow, nothingRanText(a.errMsg))
	}
	return hostwatch.Notice{
		Title:    clipRunes(title, 60),
		Body:     clipRunes(body, 400),
		ThreadID: "intelligence-workflow-failures",
		Level:    "time-sensitive",
	}
}

var (
	// percentAside is a parenthetical that gives a figure in percent: "(host-1 is near capacity: CPU 97%)".
	percentAside = regexp.MustCompile(`\s*\([^()]*%[^()]*\)`)
	// percentFigure is a figure in percent, with what it measures: "CPU 97%", "memory: 91%", "85%".
	percentFigure    = regexp.MustCompile(`(?i)(?:\b(?:cpu|memory|ram|load)\b\s*:?\s*)?\d+(?:\.\d+)?\s*%`)
	spaceBeforePunct = regexp.MustCompile(`\s+([.,;:])`)
)

// nothingRanText says in plain words that a run failed before any agent started, and why.
func nothingRanText(errMsg string) string {
	return "It stopped before any agent started, so nothing ran and no work was done. " + nothingRanCause(errMsg)
}

// nothingRanCause is why a run failed before any agent started, in plain words, without the
// host's CPU or memory figures: a notice says what happened, the run page has the detail.
func nothingRanCause(errMsg string) string {
	lower := strings.ToLower(errMsg)
	switch {
	case strings.Contains(lower, "no room") || strings.Contains(lower, "near capacity"):
		return "Its host was too busy to start it."
	case strings.Contains(lower, "not connected") || strings.Contains(lower, "offline") || strings.Contains(lower, "to reconnect"):
		return "Its host was not connected."
	}
	s := errMsg
	for {
		next := percentAside.ReplaceAllString(s, "")
		if next == s {
			break
		}
		s = next
	}
	s = percentFigure.ReplaceAllString(s, "")
	s = spaceBeforePunct.ReplaceAllString(strings.Join(strings.Fields(s), " "), "$1")
	return clipRunes(plainFailureError(s), 120)
}

func clipRunes(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}
