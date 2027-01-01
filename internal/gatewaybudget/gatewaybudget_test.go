package gatewaybudget

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/webpush"
)

var ctx = context.Background()

type pushes struct {
	mu   sync.Mutex
	sent []webpush.Message
	fail error
}

func (p *pushes) SendAccount(_ context.Context, account int64, msg webpush.Message) (int, int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.fail != nil {
		return 0, 0, p.fail
	}
	if account != 1 {
		return 0, 0, errors.New("wrong account")
	}
	p.sent = append(p.sent, msg)
	return 1, 0, nil
}

func (p *pushes) all() []webpush.Message {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]webpush.Message(nil), p.sent...)
}

// Each budget event the gateway records becomes one push and one notification event, once: a
// V2 run's waiting_budget names the run; a host-scoped token's alert names the host.
func TestSendPushesEachEventOnce(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	exec := func(q string, dst *string, args ...any) {
		t.Helper()
		var err error
		if dst == nil {
			_, err = d.Owner.Exec(ctx, q, args...)
		} else {
			err = d.Owner.QueryRow(ctx, q, args...).Scan(dst)
		}
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	var wf, run, rc, runTok, hostTok string
	exec(`INSERT INTO accounts (id, username, password_hash, role_name) VALUES (1, 'ann', 'x', 'role_1')`, nil)
	exec(`INSERT INTO workflows (account_id, name, version, created_at, updated_at) VALUES (1, 'task', 1, now(), now()) RETURNING id::text`, &wf)
	exec(`INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at) VALUES ($1, 1, 1, '{"steps":[]}'::jsonb, now())`, nil, wf)
	exec(`INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at, runtime)
		VALUES (1, $1, 1, 'host-a', 'Write the report', 'in', 'waiting_budget', now(), now(), 'container') RETURNING id::text`, &run, wf)
	exec(`INSERT INTO run_credentials (account_id, run_id, host, container_id, token_hash, hard_expires_at)
		VALUES (1, $1, 'host-a', 'c1', sha256('\x01'::bytea), now() + interval '1 hour') RETURNING id::text`, &rc, run)
	exec(`INSERT INTO derived_credentials (account_id, run_credential_id, kind, host, token_hash, delivery, cap_tokens, cap_source)
		VALUES (1, $1, 'gateway', 'host-a', sha256('\x02'::bytea), 'exec_env', 600, 'workflow_median') RETURNING id::text`, &runTok, rc)
	exec(`INSERT INTO derived_credentials (account_id, kind, host, token_hash, delivery, cap_tokens, cap_source)
		VALUES (1, 'gateway', 'host-a', sha256('\x03'::bytea), 'exec_env', 1000, 'default') RETURNING id::text`, &hostTok)
	exec(`INSERT INTO gateway_budget_events (account_id, credential_id, run_id, host, provider, action, used_tokens, cap_tokens)
		VALUES (1, $1, $2, 'host-a', 'claude', 'waiting_budget', 612, 600)`, nil, runTok, run)
	exec(`INSERT INTO gateway_budget_events (account_id, credential_id, host, provider, action, used_tokens, cap_tokens)
		VALUES (1, $1, 'host-a', 'codex', 'alert', 1500, 1000)`, nil, hostTok)

	p := &pushes{fail: errors.New("push service down")}
	n := &Notifier{DB: d.Owner, Push: p, Logf: t.Logf}
	// A failed push is not retried forever: the event is stamped and the error kept.
	sent, err := n.Send(ctx)
	if err != nil || sent != 2 {
		t.Fatalf("Send: %d %v", sent, err)
	}
	var errs int
	if err := d.Owner.QueryRow(ctx, `SELECT count(*) FROM gateway_budget_events WHERE notified_at IS NOT NULL AND notify_error <> ''`).Scan(&errs); err != nil || errs != 2 {
		t.Fatalf("%d events kept their push error (%v), want 2", errs, err)
	}

	// Two new events (as on a raised cap): pushed, and once only.
	exec(`UPDATE gateway_budget_events SET notified_at = NULL, notify_error = ''`, nil)
	p.fail = nil
	if sent, err := n.Send(ctx); err != nil || sent != 2 {
		t.Fatalf("Send: %d %v", sent, err)
	}
	if sent, err := n.Send(ctx); err != nil || sent != 0 {
		t.Fatalf("Send again: %d %v, want nothing", sent, err)
	}
	msgs := p.all()
	if len(msgs) != 2 {
		t.Fatalf("pushes %+v", msgs)
	}
	var runMsg, hostMsg webpush.Message
	for _, m := range msgs {
		if strings.Contains(m.URL, run) {
			runMsg = m
		} else {
			hostMsg = m
		}
	}
	if runMsg.URL != "/workflow-runs/"+run || !strings.Contains(runMsg.Title, "budget") || !strings.Contains(runMsg.Body, "Write the report") ||
		!strings.Contains(runMsg.Body, "612") || !strings.Contains(runMsg.Body, "600") {
		t.Errorf("run push %+v", runMsg)
	}
	if !strings.Contains(hostMsg.Body, "host-a") || !strings.Contains(hostMsg.Body, "1500") {
		t.Errorf("host push %+v", hostMsg)
	}
	var events int
	if err := d.Owner.QueryRow(ctx, `SELECT count(*) FROM notices WHERE account_id = 1 AND kind = 'gateway_budget'`).Scan(&events); err != nil || events != 4 {
		t.Errorf("%d notification events (%v), want 4 (two per Send)", events, err)
	}

	// A bot's run is the bot's to settle (bot_run_wakes): the owner hears of the host's token only.
	var bot string
	exec(`INSERT INTO bots (account_id, slug, name, provider, model, bg_provider, bg_model) VALUES (1, 'painter', 'Painter', 'claude', 'm', 'claude', 'm') RETURNING id::text`, &bot)
	exec(`UPDATE workflow_runs SET owner_bot_id = $1 WHERE id = $2`, nil, bot, run)
	exec(`UPDATE gateway_budget_events SET notified_at = NULL`, nil)
	if sent, err := n.Send(ctx); err != nil || sent != 2 {
		t.Fatalf("Send: %d %v", sent, err)
	}
	if msgs := p.all(); len(msgs) != 3 || strings.Contains(msgs[2].URL, run) {
		t.Errorf("pushes %+v", msgs[2:])
	}
	exec(`UPDATE bots SET status = 'paused'`, nil)
	exec(`UPDATE gateway_budget_events SET notified_at = NULL`, nil)
	if _, err := n.Send(ctx); err != nil || len(p.all()) != 5 {
		t.Errorf("with its bot paused: %d pushes, %v", len(p.all()), err)
	}
}

// The phone's stream never goes back to a lower place. So no notice has its place while Send waits for a run that the
// workflow engine holds: not that run's, and not the one before it.
func TestANoticeHasNoPlaceWhileItsRunIsHeld(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	scan := func(dst any, q string, args ...any) {
		t.Helper()
		if err := d.Owner.QueryRow(ctx, q, args...).Scan(dst); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	var wf, tok string
	scan(new(int64), `INSERT INTO accounts (id, username, password_hash, role_name) VALUES (1, 'ann', 'x', 'role_1') RETURNING id`)
	scan(&wf, `INSERT INTO workflows (account_id, name, version, created_at, updated_at) VALUES (1, 'task', 1, now(), now()) RETURNING id::text`)
	scan(new(int), `INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at) VALUES ($1, 1, 1, '{"steps":[]}', now()) RETURNING version`, wf)
	scan(&tok, `INSERT INTO derived_credentials (account_id, kind, host, token_hash, delivery, cap_tokens, cap_source)
		VALUES (1, 'gateway', 'host-a', sha256('\x03'::bytea), 'exec_env', 1000, 'default') RETURNING id::text`)
	runs := make([]string, 3)
	for i := range runs {
		scan(&runs[i], `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at, runtime)
			VALUES (1, $1, 1, 'host-a', 'T', 'in', 'waiting_budget', now(), now(), 'container') RETURNING id::text`, wf)
		scan(new(int64), `INSERT INTO gateway_budget_events (account_id, credential_id, run_id, host, provider, action, used_tokens, cap_tokens)
			VALUES (1, $1, $2, 'host-a', 'claude', 'waiting_budget', 612, 600) RETURNING id`, tok, runs[i])
	}
	engine, err := d.Owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = engine.Rollback(context.Background()) }()
	if _, err := engine.Exec(ctx, `SELECT FROM workflow_runs WHERE id = $1 FOR UPDATE`, runs[1]); err != nil {
		t.Fatal(err)
	}
	type result struct {
		n   int
		err error
	}
	done := make(chan result, 1)
	go func() {
		n, err := (&Notifier{DB: d.Owner, Logf: t.Logf}).Send(ctx)
		done <- result{n, err}
	}()
	waits := false
	for until := time.Now().Add(4 * time.Second); !waits; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(until) {
			t.Fatal("Send does not wait for the run")
		}
		scan(&waits, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock')`)
	}
	var seen []int64 // what a phone has now
	rest, err := webpush.RecordEvent(ctx, d.Owner, 1, webpush.NotificationEvent{Kind: "bot_alert", ConversationID: "other", Title: "Another"})
	if err != nil {
		t.Fatal(err)
	}
	scan(&seen, `SELECT array_agg(stream_id) FROM notices`)
	if err := engine.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if got := <-done; got.err != nil || got.n != 3 {
		t.Fatalf("Send: %+v", got)
	}
	var passed, kept int
	scan(&passed, `SELECT count(*) FROM notices WHERE stream_id < $1 AND NOT stream_id = ANY ($2)`, rest, seen)
	scan(&kept, `SELECT count(*) FROM notices WHERE kind = 'gateway_budget'`)
	if passed != 0 || kept != 3 {
		t.Errorf("%d of %d notices came before one that the phone had already", passed, kept)
	}
}

// Run sends on the gateway's NOTIFY, well before its poll.
func TestRunWakesOnNotify(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	p := &pushes{}
	n := &Notifier{DB: dbtest.Pool(t, d), Push: p, Logf: t.Logf}
	c, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); n.Run(c, time.Hour) }()
	t.Cleanup(func() { cancel(); <-done })
	if _, err := d.Owner.Exec(ctx, `INSERT INTO accounts (id, username, password_hash, role_name) VALUES (1, 'ann', 'x', 'role_1')`); err != nil {
		t.Fatal(err)
	}
	var tok string
	if err := d.Owner.QueryRow(ctx, `INSERT INTO derived_credentials (account_id, kind, host, token_hash, delivery, cap_tokens)
		VALUES (1, 'gateway', 'host-a', sha256('\x03'::bytea), 'exec_env', 1000) RETURNING id::text`).Scan(&tok); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for !n.Listening() {
		if time.Now().After(deadline) {
			t.Fatal("never listened")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, err := d.Owner.Exec(ctx, `WITH e AS (INSERT INTO gateway_budget_events (account_id, credential_id, host, action, used_tokens, cap_tokens)
		VALUES (1, $1, 'host-a', 'alert', 1001, 1000) RETURNING id) SELECT pg_notify('gateway_budget_exceeded', id::text) FROM e`, tok); err != nil {
		t.Fatal(err)
	}
	for len(p.all()) != 1 {
		if time.Now().After(deadline) {
			t.Fatal("the notified event was not pushed")
		}
		time.Sleep(5 * time.Millisecond)
	}
}
