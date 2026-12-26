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
	accountID int64
	msg       webpush.Message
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
		// the change they announce has committed: send them even if its caller has gone
		e.pushBestEffort(context.WithoutCancel(ctx), c.items...)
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
		_, _, err := e.Push.SendAccount(bounded, item.accountID, item.msg)
		if err != nil && ctx.Err() == nil {
			log.Printf("web push (%s): %v", item.msg.Tag, err)
		}
	}
}

// recordRunNotification records a standalone workflow stream notification event. It returns true
// ONLY when the event was recorded cleanly, so callers know whether it is safe to suppress
// duplicate Android Chrome Web Push. It works in a savepoint, so a
// failed lookup or insert is logged and rolled back without aborting the caller's transaction. ev has
// the event's kind, and the ask it is about; the rest is filled in from label and msg. An ask's saved event is
// linked to its card, and msg gets the card's key, so that both notices close when the ask is settled.
func (e *Engine) recordRunNotification(ctx context.Context, tx pgx.Tx, accountID int64, runID, label string, msg *webpush.Message, ev webpush.NotificationEvent) bool {
	if accountID == 0 {
		return false
	}
	sp, err := tx.Begin(ctx)
	if err != nil {
		log.Printf("workflow notification event (%s): savepoint: %v", ev.Kind, err)
		return false
	}
	emitted, err := e.recordRunNotificationIn(ctx, sp, accountID, runID, label, msg, ev)
	if err == nil {
		err = sp.Commit(ctx)
	}
	if err != nil {
		_ = sp.Rollback(ctx)
		log.Printf("workflow notification event (%s): %v", ev.Kind, err)
		return false
	}
	return emitted
}

func (e *Engine) recordRunNotificationIn(ctx context.Context, tx pgx.Tx, accountID int64, runID, label string, msg *webpush.Message, ev webpush.NotificationEvent) (bool, error) {
	convTitle := webpush.PlainTitle(label)
	if convTitle == "" {
		convTitle = "Workflow run"
	}
	ev.ConversationID, ev.ConversationTitle = "workflow-"+runID, clipRunes(convTitle, 60)
	ev.Title, ev.Body, ev.URL, ev.Tag, ev.Actions, ev.CreatedAt = msg.Title, msg.Body, msg.URL, msg.Tag, msg.Actions, e.Now()
	event, err := webpush.RecordEvent(ctx, tx, accountID, ev)
	if err != nil {
		return false, err
	}
	if ev.Kind == "workflow_ask" {
		msg.CardKey, err = webpush.LinkCard(ctx, tx, accountID, event, "run", runID, "")
		if err != nil {
			return false, err
		}
	}
	return true, nil
}

func runPushLabel(summary, title string) string {
	if s := strings.TrimSpace(summary); s != "" {
		return s
	}
	return strings.TrimSpace(title)
}

func cleanPushNote(note string) string {
	return webpush.PlainTitle(note)
}

func askPush(accountID int64, runID, label, note string) pendingPush {
	label = webpush.PlainTitle(label)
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
	label = webpush.PlainTitle(label)
	title := "Workflow run failed"
	if label != "" {
		title += ": " + label
	}
	return pendingPush{
		accountID: accountID,
		msg: webpush.Message{
			Title: clipRunes(title, 60),
			Body:  clipRunes(webpush.PlainTitle(plainFailureError(errMsg)), 200),
			URL:   "/workflow-runs/" + runID,
			Tag:   "run-failed-" + runID,
		},
	}
}

// stallPush is failPush for a run that is still open but waits for someone to resume it.
func stallPush(accountID int64, runID, label, reason string) pendingPush {
	p := failPush(accountID, runID, label, reason)
	p.msg.Title = clipRunes(strings.Replace(p.msg.Title, "Workflow run failed", "Workflow run stalled", 1), 60)
	p.msg.Body = clipRunes(webpush.PlainTitle(upperFirst(strings.TrimPrefix(reason, stalledPrefix))), 200)
	p.msg.Tag = "run-stalled-" + runID
	return p
}

// nothingRanPush is failPush for a run that failed before any agent started: it says in plain
// words that nothing ran, gives the cause without the host's CPU or memory figures, and offers a
// Retry button that starts the run again (POST /api/workflow-runs/{id}/retry) in one tap.
func nothingRanPush(accountID int64, runID, label, errMsg string) pendingPush {
	label = webpush.PlainTitle(label)
	title := "Nothing ran"
	if label != "" {
		title += ": " + label
	}
	return pendingPush{
		accountID: accountID,
		msg: webpush.Message{
			Title: clipRunes(title, 60),
			Body:  clipRunes(webpush.PlainTitle(nothingRanText(errMsg))+" Tap Retry to start it again.", 200),
			URL:   "/workflow-runs/" + runID,
			Tag:   "run-failed-" + runID,
			Actions: []webpush.Action{{Action: "retry", Title: "Retry",
				URL: "/api/workflow-runs/" + runID + "/retry"}},
		},
	}
}
