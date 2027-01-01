// Package gatewaybudget is the server's side of gateway token caps (V2): it sends one push for
// each time the gateway refused a scope for being over its cap.
//
// The gateway records the signal as a gateway_budget_events row (after moving a V2 run to
// waiting_budget, or as an alert for a host-scoped or session token) and announces it with NOTIFY
// gateway_budget_exceeded. The Notifier, in the server, picks each new row up, records a
// notice for native clients, stamps notified_at and sends a Web Push to the
// account's devices. It also polls, so a notification missed while not listening is sent late,
// never twice.
package gatewaybudget

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/webpush"
)

// Channel is the NOTIFY channel the gateway announces a new gateway_budget_events row on.
const Channel = "gateway_budget_exceeded"

// Notifier pushes gateway budget events, as the database owner.
type Notifier struct {
	DB   *pgxpool.Pool
	Push webpush.Sender // nil: notification events only
	Now  func() time.Time
	Logf func(format string, args ...any)

	listening atomic.Bool
}

func (n *Notifier) now() time.Time {
	if n.Now != nil {
		return n.Now()
	}
	return time.Now()
}

func (n *Notifier) logf(format string, args ...any) {
	if n.Logf != nil {
		n.Logf(format, args...)
		return
	}
	log.Printf(format, args...)
}

// Listening: while false, a new event waits for the next poll instead of being sent at once.
func (n *Notifier) Listening() bool { return n.listening.Load() }

type event struct {
	id                    int64
	account               int64
	runID, host, provider string
	action, title         string
	used, capTokens       int64
	bots                  bool // the run is a bot's, which is woken for it and can raise its cap (bot.wakeForRuns)
}

func (e event) message() webpush.Message {
	tag := fmt.Sprintf("gateway-budget-%d", e.id)
	if e.runID != "" {
		title := strings.TrimSpace(e.title)
		if title == "" {
			title = "A run"
		}
		next := "Raise its cap or cancel it."
		if e.action == "waiting_budget" {
			next = "It is waiting on its budget: raise its cap or cancel it."
		}
		return webpush.Message{Title: "Run over its token budget",
			Body: fmt.Sprintf("%s used %d of its %d gateway tokens. %s", title, e.used, e.capTokens, next),
			URL:  "/workflow-runs/" + e.runID, Tag: tag}
	}
	provider := ""
	if e.provider != "" {
		provider = " (" + e.provider + ")"
	}
	return webpush.Message{Title: "Gateway token over its budget",
		Body: fmt.Sprintf("The gateway token for %s%s used %d of its %d tokens and is refused until it is replaced.", e.host, provider, e.used, e.capTokens),
		URL:  "/", Tag: tag}
}

// sendLimit is how many events one Send takes at most.
const sendLimit = 100

// Send pushes every event not yet notified, and returns how many it took. Each is stamped
// notified_at in the transaction that records its notice, before the push; a push
// that fails keeps its error in notify_error and is not sent again.
func (n *Notifier) Send(ctx context.Context) (int, error) {
	var evs []event
	var err error
	for len(evs) < sendLimit {
		var e event
		if e, err = n.take(ctx); err != nil {
			break
		}
		evs = append(evs, e)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		err = nil
	}
	if n.Push == nil {
		return len(evs), err
	}
	bounded, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	for _, e := range evs {
		if e.bots {
			continue
		}
		if _, _, perr := n.Push.SendAccount(bounded, e.account, e.message()); perr != nil {
			n.logf("gateway budget push (event %d): %v", e.id, perr)
			msg := perr.Error()
			if r := []rune(msg); len(r) > 500 {
				msg = string(r[:499]) + "…"
			}
			if _, err := n.DB.Exec(bounded, `UPDATE gateway_budget_events SET notify_error = $2 WHERE id = $1`, e.id, msg); err != nil {
				n.logf("gateway budget push (event %d): record the error: %v", e.id, err)
			}
		}
	}
	return len(evs), err
}

// take records the notice of the oldest event not yet notified, and stamps it. pgx.ErrNoRows: there is none. Each event
// has a transaction of its own: its notice waits for its run while the workflow engine holds that, and no other notice
// may have its place in the stream and be uncommitted meanwhile (webpush.RecordEvent).
func (n *Notifier) take(ctx context.Context) (event, error) {
	var e event
	err := pgx.BeginFunc(ctx, n.DB, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT e.id, e.account_id, coalesce(e.run_id::text, ''), e.host, e.provider, e.action,
				coalesce(r.title, ''), e.used_tokens, e.cap_tokens,
				e.action = 'waiting_budget' AND EXISTS (SELECT 1 FROM bots b WHERE b.id = r.owner_bot_id AND b.status = 'active' AND b.deleted_at IS NULL)
			FROM gateway_budget_events e LEFT JOIN workflow_runs r ON r.id = e.run_id
			WHERE e.notified_at IS NULL
			ORDER BY e.id
			LIMIT 1
			FOR UPDATE OF e SKIP LOCKED`).
			Scan(&e.id, &e.account, &e.runID, &e.host, &e.provider, &e.action, &e.title, &e.used, &e.capTokens, &e.bots); err != nil {
			return err
		}
		now := n.now()
		if !e.bots { // else its bot's to settle
			msg := e.message()
			ev := webpush.NotificationEvent{Kind: "gateway_budget", RunID: e.runID, ConversationTitle: e.title,
				Title: msg.Title, Body: msg.Body, URL: msg.URL, Tag: msg.Tag, CreatedAt: now}
			if e.runID == "" {
				ev.ConversationID, ev.ConversationTitle = "gateway-"+e.host, "Gateway"
			}
			if _, err := webpush.RecordEvent(ctx, tx, e.account, ev); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, `UPDATE gateway_budget_events SET notified_at = $2 WHERE id = $1`, e.id, now)
		return err
	})
	return e, err
}

// Run sends on each NOTIFY gateway_budget_exceeded and every interval (default a minute) until
// ctx ends.
func (n *Notifier) Run(ctx context.Context, every time.Duration) {
	if every <= 0 {
		every = time.Minute
	}
	wake := make(chan struct{}, 1)
	listener := make(chan struct{})
	defer func() { <-listener }()
	go func() {
		defer close(listener)
		for ctx.Err() == nil {
			if err := n.listen(ctx, wake); err != nil && ctx.Err() == nil {
				n.logf("gateway budget: listen: %v", err)
			}
			n.listening.Store(false)
			select {
			case <-ctx.Done():
			case <-time.After(time.Second):
			}
		}
	}()
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		if _, err := n.Send(ctx); err != nil && ctx.Err() == nil {
			n.logf("gateway budget: send: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-wake:
		}
	}
}

func (n *Notifier) listen(ctx context.Context, wake chan<- struct{}) error {
	pc, err := n.DB.Acquire(ctx)
	if err != nil {
		return err
	}
	// The connection keeps its LISTEN: it never goes back to the pool.
	conn := pc.Hijack()
	defer conn.Close(context.Background())
	if _, err := conn.Exec(ctx, "LISTEN "+Channel); err != nil {
		return err
	}
	n.listening.Store(true)
	// Anything recorded before the LISTEN was missed: send it now.
	select {
	case wake <- struct{}{}:
	default:
	}
	for {
		if _, err := conn.WaitForNotification(ctx); err != nil {
			return err
		}
		select {
		case wake <- struct{}{}:
		default:
		}
	}
}
