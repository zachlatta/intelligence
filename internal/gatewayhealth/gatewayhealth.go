// Package gatewayhealth is the agent API gateway's freshness probe (V2): the gateway beats, and
// the server alerts when the beat goes stale.
//
// Each gateway process with a database writes its gateway_heartbeats row every HeartbeatEvery
// (RunHeartbeat). The server's Watcher reads the newest row every minute; once it is older than
// StaleAfter (DefaultStaleAfter) it opens one notice of kind gateway_down for each account holding a
// live gateway token, records a notification event and sends one push, never repeated while the
// gateway stays down; a fresh heartbeat closes them, with one more push each. Before any gateway
// has beaten (none deployed) nothing alerts. All of it is in Postgres, so every server instance
// and a restarted server agree on what was sent.
package gatewayhealth

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/webpush"
)

// HeartbeatEvery is well under DefaultStaleAfter, so a few missed beats never alert.
const HeartbeatEvery = 30 * time.Second

// DefaultStaleAfter is how old the newest heartbeat may be before the server alerts: six missed
// beats, so a redeploy or a slow database does not alert.
const DefaultStaleAfter = 3 * time.Minute

// lockKey serializes Check across server instances (pg_advisory_xact_lock).
const lockKey = 0x67776865616c7468 // "gwhealth"

// Execer lets the gateway beat on its pool and a test on a transaction.
type Execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// Beat records that the gateway instance (version, started at started) is alive at at. A late
// write never moves its row back. It takes the pushes of V2 runs, as every gateway of this version does.
func Beat(ctx context.Context, db Execer, instance, version string, started, at time.Time) error {
	_, err := db.Exec(ctx, `INSERT INTO gateway_heartbeats (instance, version, started_at, last_seen_at, takes_pushes) VALUES ($1, $2, $3, $4, true)
		ON CONFLICT (instance) DO UPDATE SET version = EXCLUDED.version, started_at = EXCLUDED.started_at, takes_pushes = true,
			last_seen_at = greatest(gateway_heartbeats.last_seen_at, EXCLUDED.last_seen_at)`, instance, version, started, at)
	return err
}

// RunHeartbeat beats for instance now and every HeartbeatEvery until ctx ends, logging failures.
func RunHeartbeat(ctx context.Context, db Execer, instance, version string, logf func(string, ...any)) {
	if logf == nil {
		logf = log.Printf
	}
	started := time.Now()
	t := time.NewTicker(HeartbeatEvery)
	defer t.Stop()
	for {
		bounded, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := Beat(bounded, db, instance, version, started, time.Now())
		cancel()
		if err != nil && ctx.Err() == nil {
			logf("gateway heartbeat: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Watcher alerts the accounts that depend on the gateway when its heartbeat goes stale.
type Watcher struct {
	DB         *pgxpool.Pool
	Push       webpush.Sender // nil: notification events only
	StaleAfter time.Duration  // zero: DefaultStaleAfter
	Now        func() time.Time
	Logf       func(format string, args ...any)
}

func (w *Watcher) now() time.Time {
	if w.Now != nil {
		return w.Now()
	}
	return time.Now()
}

func (w *Watcher) logf(format string, args ...any) {
	if w.Logf != nil {
		w.Logf(format, args...)
		return
	}
	log.Printf(format, args...)
}

func (w *Watcher) staleAfter() time.Duration {
	if w.StaleAfter > 0 {
		return w.StaleAfter
	}
	return DefaultStaleAfter
}

// Run checks every interval (default a minute) until ctx ends.
func (w *Watcher) Run(ctx context.Context, every time.Duration) {
	if every <= 0 {
		every = time.Minute
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		bounded, cancel := context.WithTimeout(ctx, 45*time.Second)
		err := w.Check(bounded)
		cancel()
		if err != nil && ctx.Err() == nil {
			w.logf("gateway health: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

type notice struct {
	alertID, account int64
	msg              webpush.Message
}

// Check opens an alert for each dependent account when the newest heartbeat is stale, or closes
// the open ones when it is fresh, records their notification events and pushes them. One server
// instance at a time does it.
func (w *Watcher) Check(ctx context.Context) error {
	now := w.now()
	var notices []notice
	err := pgx.BeginFunc(ctx, w.DB, func(tx pgx.Tx) error {
		var got bool
		if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock($1)`, int64(lockKey)).Scan(&got); err != nil || !got {
			return err // another instance is checking
		}
		var newest *time.Time
		if err := tx.QueryRow(ctx, `SELECT max(last_seen_at) FROM gateway_heartbeats`).Scan(&newest); err != nil {
			return err
		}
		if newest == nil {
			return nil // no gateway has ever beaten: none is deployed
		}
		var rows pgx.Rows
		var err error
		stale := now.Sub(*newest) > w.staleAfter()
		if stale {
			// ON CONFLICT: the account already has an open alert (notices_one_open).
			rows, err = tx.Query(ctx, `INSERT INTO notices (account_id, kind, incident_key, status, created_at, sent_at, data)
				SELECT d.account_id, 'gateway_down', 'gateway-down', 'sent', $1, $1,
					jsonb_build_object('last_heartbeat_at', $2::timestamptz, 'live_tokens', count(*)) FROM derived_credentials d
				WHERE d.kind = 'gateway' AND d.revoked_at IS NULL AND (d.expires_at IS NULL OR d.expires_at > $1)
				GROUP BY d.account_id
				ON CONFLICT DO NOTHING
				RETURNING id, account_id, (data->>'last_heartbeat_at')::timestamptz, (data->>'live_tokens')::int`, now, *newest)
		} else {
			rows, err = tx.Query(ctx, `UPDATE notices SET cleared_at = $1 WHERE kind = 'gateway_down' AND cleared_at IS NULL
				RETURNING id, account_id, (data->>'last_heartbeat_at')::timestamptz, (data->>'live_tokens')::int`, now)
		}
		if err != nil {
			return err
		}
		type alert struct {
			id, account int64
			lastBeat    time.Time
			tokens      int
		}
		alerts, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (alert, error) {
			var a alert
			return a, r.Scan(&a.id, &a.account, &a.lastBeat, &a.tokens)
		})
		if err != nil {
			return err
		}
		for _, a := range alerts {
			msg := webpush.Message{URL: "/", Tag: fmt.Sprintf("gateway-health-%d", a.id)}
			if stale {
				msg.Title = "Agent gateway is down"
				msg.Body = fmt.Sprintf("No gateway heartbeat for %s: %s cannot reach the model providers until it is back.",
					now.Sub(a.lastBeat).Round(time.Minute), tokens(a.tokens))
			} else {
				msg.Title = "Agent gateway is back"
				msg.Body = fmt.Sprintf("The gateway is beating again after %s without a heartbeat.", newest.Sub(a.lastBeat).Round(time.Minute))
			}
			if _, err := webpush.RecordEvent(ctx, tx, a.account, webpush.NotificationEvent{Kind: "gateway_health",
				ConversationID: "gateway-health", ConversationTitle: "Gateway", Title: msg.Title, Body: msg.Body, URL: msg.URL,
				Tag: msg.Tag, CreatedAt: now}); err != nil {
				return err
			}
			notices = append(notices, notice{alertID: a.id, account: a.account, msg: msg})
		}
		return nil
	})
	if err != nil || w.Push == nil || len(notices) == 0 {
		return err
	}
	bounded, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	for _, n := range notices {
		if _, _, perr := w.Push.SendAccount(bounded, n.account, n.msg); perr != nil {
			w.logf("gateway health push (alert %d): %v", n.alertID, perr)
			msg := perr.Error()
			if r := []rune(msg); len(r) > 500 {
				msg = string(r[:499]) + "…"
			}
			if _, err := w.DB.Exec(bounded, `UPDATE notices SET data = data || jsonb_build_object('send_error', $2::text) WHERE id = $1`, n.alertID, msg); err != nil {
				w.logf("gateway health push (alert %d): record the error: %v", n.alertID, err)
			}
		}
	}
	return nil
}

func tokens(n int) string {
	if n == 1 {
		return "your live gateway token"
	}
	return fmt.Sprintf("your %d live gateway tokens", n)
}
