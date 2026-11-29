package workflow

import (
	"context"
	"log"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/webpush"
)

type pendingPush struct {
	accountID   int64
	excludeSubs []string
	msg         webpush.Message
}

type accountExceptSender interface {
	SendAccountExcept(ctx context.Context, accountID int64, excludeIDs []string, msg webpush.Message) (sent, expired int, err error)
}

type pushCollector struct {
	items []pendingPush
}

type pushCollectorKey struct{}

// CollectPushes attaches a transaction- or savepoint-scoped push collector to ctx and returns
// a flush function to call only after the enclosing transaction or savepoint commits.
// When nested inside an outer CollectPushes (a savepoint), flush merges the savepoint's pushes
// into the outer collector; if the savepoint rolls back and flush is not called, its pushes
// are discarded. At the top level, flush sends the collected pushes via e.Push.
func (e *Engine) CollectPushes(ctx context.Context) (context.Context, func()) {
	if e == nil || e.Push == nil {
		return ctx, func() {}
	}
	c := &pushCollector{}
	childCtx := context.WithValue(ctx, pushCollectorKey{}, c)
	if outer, ok := ctx.Value(pushCollectorKey{}).(*pushCollector); ok {
		return childCtx, func() {
			outer.items = append(outer.items, c.items...)
		}
	}
	return childCtx, func() {
		e.pushBestEffort(ctx, c.items...)
	}
}

func addPush(ctx context.Context, item pendingPush) {
	if c, ok := ctx.Value(pushCollectorKey{}).(*pushCollector); ok {
		c.items = append(c.items, item)
	}
}

func (e *Engine) pushBestEffort(ctx context.Context, items ...pendingPush) {
	if e.Push == nil || len(items) == 0 {
		return
	}
	bounded, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	for _, item := range items {
		if item.accountID == 0 {
			continue
		}
		var err error
		if len(item.excludeSubs) > 0 {
			if es, ok := e.Push.(accountExceptSender); ok {
				_, _, err = es.SendAccountExcept(bounded, item.accountID, item.excludeSubs, item.msg)
			} else {
				_, _, err = e.Push.SendAccount(bounded, item.accountID, item.msg)
			}
		} else {
			_, _, err = e.Push.SendAccount(bounded, item.accountID, item.msg)
		}
		if err != nil && ctx.Err() == nil {
			log.Printf("web push (%s): %v", item.msg.Tag, err)
		}
	}
}

// grimmPhonePushSubs returns the originating phone push subscription IDs of any active Grimm
// session linked to runID (its own request's run, or one it tracks or steers, until it releases
// it) whose account has grimm_phone_notifications enabled and whose latest human message came
// from that phone. Those subscriptions receive Grimm's own debounced,
// visibility-aware notification instead of a duplicate workflow-engine push.
func grimmPhonePushSubs(ctx context.Context, tx pgx.Tx, runID string) []string {
	rows, err := tx.Query(ctx, `SELECT DISTINCT m.origin_subscription_id::text
		FROM grimm_workflow_runs g
		LEFT JOIN workflow_proposals p ON p.id = g.proposal_id
		JOIN grimm_sessions s ON s.id = g.session_id AND s.status = 'active'
		JOIN accounts a ON a.id = s.account_id AND a.grimm_phone_notifications = true
		JOIN LATERAL (
			SELECT origin_is_phone, origin_subscription_id
			FROM grimm_messages
			WHERE session_id = s.id AND channel = 'thread' AND kind = 'human'
			ORDER BY id DESC LIMIT 1
		) m ON true
		WHERE coalesce(g.run_id, p.started_run_id) = $1::uuid
		  AND g.link_status <> 'released'
		  AND m.origin_is_phone = true
		  AND m.origin_subscription_id IS NOT NULL`, runID)
	if err != nil {
		return nil
	}
	subs, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil
	}
	return subs
}

func runPushLabel(summary, title string) string {
	if s := strings.TrimSpace(summary); s != "" {
		return s
	}
	return strings.TrimSpace(title)
}

func cleanPushNote(note string) string {
	fields := strings.Fields(note)
	return strings.Join(fields, " ")
}

func askPush(accountID int64, runID, label, note string) pendingPush {
	title := "Needs your reply"
	if label != "" {
		title += ": " + label
	}
	return pendingPush{
		accountID: accountID,
		msg: webpush.Message{
			Title: clipRunes(title, 60),
			Body:  clipRunes(cleanPushNote(note), 200),
			URL:   "/workflow-runs/" + runID,
			Tag:   "run-ask-" + runID,
		},
	}
}

func failPush(accountID int64, runID, label, errMsg string) pendingPush {
	title := "Workflow run failed"
	if label != "" {
		title += ": " + label
	}
	return pendingPush{
		accountID: accountID,
		msg: webpush.Message{
			Title: clipRunes(title, 60),
			Body:  clipRunes(plainFailureError(errMsg), 200),
			URL:   "/workflow-runs/" + runID,
			Tag:   "run-failed-" + runID,
		},
	}
}
