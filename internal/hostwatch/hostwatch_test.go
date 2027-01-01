package hostwatch_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/hostwatch"
	"github.com/zachlatta/intelligence/internal/webpush"
)

type recorder struct {
	mu   sync.Mutex
	sent []hostwatch.Notice
	fail error
}

func (r *recorder) Notify(_ context.Context, n hostwatch.Notice) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.fail != nil {
		return r.fail
	}
	r.sent = append(r.sent, n)
	return nil
}

func (r *recorder) notices() []hostwatch.Notice {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]hostwatch.Notice(nil), r.sent...)
}

var t0 = time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC) // 07:00 in New York

type fixture struct {
	t    *testing.T
	d    dbtest.DB
	user string
	flow string
}

func setup(t *testing.T) *fixture {
	t.Helper()
	d := dbtest.New(t)
	f := &fixture{t: t, d: d}
	ctx := context.Background()
	for _, h := range []string{"box-busy", "box-idle"} {
		f.exec(`INSERT INTO hosts (name, last_seen) VALUES ($1, $2)`, h, t0)
		dbtest.Reader(t, d, h)
	}
	if err := d.Owner.QueryRow(ctx, `SELECT a.username FROM accounts a JOIN host_keys k ON k.account_id = a.id WHERE k.host = 'box-busy'`).Scan(&f.user); err != nil {
		t.Fatal(err)
	}
	// box-idle belongs to the same account, holds no runs and keeps reporting (idle_test.go has the idle
	// hosts that go silent)
	f.exec(`UPDATE hosts SET last_seen = $1 WHERE name = 'box-idle'`, t0.Add(30*24*time.Hour))
	f.exec(`UPDATE host_keys SET account_id = (SELECT account_id FROM host_keys WHERE host = 'box-busy') WHERE host = 'box-idle'`)
	if err := d.Owner.QueryRow(ctx, `INSERT INTO workflows (account_id, name, version, created_at, updated_at)
		SELECT account_id, 'Task', 1, now(), now() FROM host_keys WHERE host = 'box-busy' RETURNING id`).Scan(&f.flow); err != nil {
		t.Fatal(err)
	}
	f.exec(`INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at)
		SELECT $1, 1, account_id, '{"trigger":"task"}', now() FROM host_keys WHERE host = 'box-busy'`, f.flow)
	for _, st := range []string{"running", "waiting", "queued", "succeeded"} {
		f.exec(`INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at)
			SELECT account_id, $1, 1, 'box-busy', 'Run', 'do it', $2, $3, $3 FROM host_keys WHERE host = 'box-busy'`, f.flow, st, t0.Add(-time.Hour))
	}
	// the probe saw the box run out of memory just before it went quiet, and once long before
	f.exec(`INSERT INTO oom_kills (host, at, pid, comm) VALUES ('box-busy', $1, 10, 'ffmpeg'), ('box-busy', $2, 11, 'python3'),
		('box-busy', $3, 12, 'old')`, t0.Add(-3*time.Minute), t0.Add(-time.Minute), t0.Add(-5*time.Hour))
	return f
}

func (f *fixture) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.d.Owner.Exec(context.Background(), sql, args...); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) watcher(n hostwatch.Notifier, now *time.Time) *hostwatch.Watcher {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		f.t.Fatal(err)
	}
	return &hostwatch.Watcher{DB: f.d.Owner, Notify: n, Account: f.user, Location: ny,
		Started: t0.Add(-24 * time.Hour), Now: func() time.Time { return *now }}
}

func TestSilentHostWithRunsAlertsOnceAndRecoversOnce(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx := context.Background()
	rec := &recorder{}
	now := t0.Add(7 * time.Minute)
	w := f.watcher(rec, &now)

	check := func() {
		t.Helper()
		if err := w.Check(ctx); err != nil {
			t.Fatal(err)
		}
	}
	check()
	if got := rec.notices(); len(got) != 0 {
		t.Fatalf("7 minutes is not silent yet: %+v", got)
	}

	now = t0.Add(8*time.Minute + time.Second)
	check()
	got := rec.notices()
	if len(got) != 1 {
		t.Fatalf("want one alert, got %+v", got)
	}
	a := got[0]
	t.Logf("alert: %s | %s", a.Title, a.Body)
	for _, want := range []string{"box-busy"} {
		if !strings.Contains(a.Title, want) {
			t.Errorf("title %q lacks %q", a.Title, want)
		}
	}
	for _, want := range []string{"8 min", "07:00", "3 runs", "1 running", "1 waiting", "1 queued", "Last recorded: 2 OOM kills up to 06:59", "python3", "ffmpeg"} {
		if !strings.Contains(a.Body, want) {
			t.Errorf("body %q lacks %q", a.Body, want)
		}
	}
	if strings.Contains(a.Body, "old") {
		t.Errorf("body %q names an OOM kill from hours before", a.Body)
	}

	// it stays down: no repeat, however long, and box-idle (still reporting) never alerts
	for _, d := range []time.Duration{11 * time.Minute, 30 * time.Minute, 3 * time.Hour} {
		now = t0.Add(d)
		check()
	}
	if got := rec.notices(); len(got) != 1 {
		t.Fatalf("a host that stays down alerts once: %+v", got)
	}
	var open int
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM notices WHERE host = 'box-idle'`).Scan(&open); err != nil || open != 0 {
		t.Fatalf("a reporting host alerts: %d %v", open, err)
	}

	// a second server instance (or a restart) sees the alert in Postgres and does not repeat it
	other := f.watcher(rec, &now)
	other.DB = dbtest.Pool(t, f.d)
	if err := other.Check(ctx); err != nil {
		t.Fatal(err)
	}
	if got := rec.notices(); len(got) != 1 {
		t.Fatalf("a restart repeats the alert: %+v", got)
	}

	// it reports again: one recovery notice
	back := t0.Add(3*time.Hour + 5*time.Minute)
	f.exec(`UPDATE hosts SET last_seen = $1 WHERE name = 'box-busy'`, back)
	now = back.Add(30 * time.Second)
	check()
	check()
	got = rec.notices()
	if len(got) != 2 {
		t.Fatalf("want alert and one recovery, got %+v", got)
	}
	r := got[1]
	t.Logf("recovery: %s | %s", r.Title, r.Body)
	if !strings.Contains(r.Title, "box-busy") || !strings.Contains(r.Body, "3 h 5 min") || !strings.Contains(r.Body, "10:05") {
		t.Errorf("recovery %+v", r)
	}

	// the state is readable with read-only SQL, as the owning account
	reader := dbtest.Reader(t, f.d, "box-busy")
	var host string
	var sent, recovered, recoverySent bool
	if err := reader.QueryRow(ctx, `SELECT host, sent_at IS NOT NULL, cleared_at IS NOT NULL, data->>'recovery_sent_at' IS NOT NULL
		FROM notices WHERE kind = 'host_silent'`).Scan(&host, &sent, &recovered, &recoverySent); err != nil {
		t.Fatal(err)
	}
	if host != "box-busy" || !sent || !recovered || !recoverySent {
		t.Fatalf("row: %s %v %v %v", host, sent, recovered, recoverySent)
	}
	if banners := bannerOf(t, reader); len(banners) != 0 {
		t.Fatalf("a recovered host still shows: %v", banners)
	}
	if err := db.CheckContract(ctx, f.d.Owner, f.d.Readonly); err != nil {
		t.Fatal(err)
	}
}

func TestBannerShowsOpenAlertToItsAccountOnly(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx := context.Background()
	now := t0.Add(25 * time.Minute)
	if err := f.watcher(&recorder{}, &now).Check(ctx); err != nil {
		t.Fatal(err)
	}
	reader := dbtest.Reader(t, f.d, "box-busy")
	banners := bannerOf(t, reader)
	if len(banners) != 1 || banners[0][0] != "box-busy" || banners[0][3] != int32(3) || banners[0][4] != int32(2) {
		t.Fatalf("banners: %v, want box-busy with 3 runs and 2 OOM kills", banners)
	}
	stranger := dbtest.Reader(t, f.d, "someone-elses-box")
	var n int
	if err := stranger.QueryRow(ctx, `SELECT count(*) FROM notices`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("another account reads the alert: %d %v", n, err)
	}
}

// The probe often cannot upload while the host is wedged, so the kills it last managed to record
// can be hours old: they still say what the host went through.
func TestAlertNamesTheLastOOMKillsHoweverOld(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.exec(`DELETE FROM oom_kills WHERE comm <> 'old'`)
	rec := &recorder{}
	now := t0.Add(11 * time.Minute)
	if err := f.watcher(rec, &now).Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := rec.notices()
	if len(got) != 1 || !strings.Contains(got[0].Body, "Last recorded: 1 OOM kill up to Nov 19 02:00") || !strings.Contains(got[0].Body, "(old)") {
		t.Fatalf("%+v", got)
	}
	f.exec(`DELETE FROM oom_kills`)
	f.exec(`DELETE FROM notices`)
	rec = &recorder{}
	if err := f.watcher(rec, &now).Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := rec.notices(); len(got) != 1 || !strings.Contains(got[0].Body, "No OOM kills recorded.") {
		t.Fatalf("%+v", got)
	}
}

func TestServerStartIsNotSilence(t *testing.T) {
	t.Parallel()
	f := setup(t)
	rec := &recorder{}
	now := t0.Add(time.Hour)
	w := f.watcher(rec, &now)
	w.Started = now.Add(-2 * time.Minute) // the server was down itself; hosts have not dialed back yet
	if err := w.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := rec.notices(); len(got) != 0 {
		t.Fatalf("alerted right after a server start: %+v", got)
	}
}

func TestFailedSendIsRetriedNotLost(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx := context.Background()
	rec := &recorder{fail: errors.New("PDW HTTP 502")}
	now := t0.Add(11 * time.Minute)
	w := f.watcher(rec, &now)
	if err := w.Check(ctx); err != nil {
		t.Fatal(err)
	}
	var msg string
	if err := f.d.Owner.QueryRow(ctx, `SELECT data->>'send_error' FROM notices WHERE kind = 'host_silent'`).Scan(&msg); err != nil || !strings.Contains(msg, "502") {
		t.Fatalf("error not kept: %q %v", msg, err)
	}
	rec.mu.Lock()
	rec.fail = nil
	rec.mu.Unlock()
	now = now.Add(time.Minute)
	if err := w.Check(ctx); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	if err := w.Check(ctx); err != nil {
		t.Fatal(err)
	}
	if got := rec.notices(); len(got) != 1 {
		t.Fatalf("want the alert once after a retry, got %+v", got)
	}
}

// pushSpy keeps every Web Push the watcher sends, with the account it went to.
type pushSpy struct {
	mu       sync.Mutex
	accounts []int64
	msgs     []webpush.Message
}

func (p *pushSpy) SendAccount(_ context.Context, account int64, msg webpush.Message) (int, int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.accounts = append(p.accounts, account)
	p.msgs = append(p.msgs, msg)
	return 1, 0, nil
}

func (p *pushSpy) sent() ([]int64, []webpush.Message) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]int64(nil), p.accounts...), append([]webpush.Message(nil), p.msgs...)
}

func TestSilentHostWebPushesItsOwnerOnceAndOnRecovery(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx := context.Background()
	var owner int64
	if err := f.d.Owner.QueryRow(ctx, `SELECT account_id FROM host_keys WHERE host = 'box-busy'`).Scan(&owner); err != nil {
		t.Fatal(err)
	}
	spy := &pushSpy{}
	now := t0.Add(10*time.Minute + time.Second)
	w := f.watcher(nil, &now)
	w.Account = "" // Web Push goes to the host's owner, with or without the PDW phone alert
	w.Push = spy
	for range 2 {
		if err := w.Check(ctx); err != nil {
			t.Fatal(err)
		}
	}
	accounts, msgs := spy.sent()
	if len(msgs) != 1 || accounts[0] != owner || !strings.Contains(msgs[0].Title, "box-busy") ||
		msgs[0].URL != "/resources" || msgs[0].Tag != "host-silent-box-busy" || !strings.Contains(msgs[0].Body, "3 runs") {
		t.Fatalf("want one silence push to account %d, got %v %+v", owner, accounts, msgs)
	}

	back := t0.Add(time.Hour)
	f.exec(`UPDATE hosts SET last_seen = $1 WHERE name = 'box-busy'`, back)
	now = back.Add(30 * time.Second)
	for range 2 {
		if err := w.Check(ctx); err != nil {
			t.Fatal(err)
		}
	}
	accounts, msgs = spy.sent()
	if len(msgs) != 2 || accounts[1] != owner || !strings.Contains(msgs[1].Title, "box-busy") || msgs[1].Tag != "host-silent-box-busy" {
		t.Fatalf("want one recovery push, got %v %+v", accounts, msgs)
	}
}

func TestOtherAccountsHostsGetBannerButNoPush(t *testing.T) {
	t.Parallel()
	f := setup(t)
	rec := &recorder{}
	now := t0.Add(15 * time.Minute)
	w := f.watcher(rec, &now)
	w.Account = "someone-else"
	if err := w.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := rec.notices(); len(got) != 0 {
		t.Fatalf("pushed for a host outside the notified account: %+v", got)
	}
	var n int
	if err := f.d.Owner.QueryRow(context.Background(), `SELECT count(*) FROM notices WHERE kind = 'host_silent' AND status = 'suppressed'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("banner state: %d %v", n, err)
	}
}

func TestPDWSendsThroughNotifyTool(t *testing.T) {
	t.Parallel()
	var got struct {
		path, auth string
		body       map[string]any
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.path, got.auth = r.URL.Path, r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&got.body)
		_, _ = w.Write([]byte(`{"data":{"report":{"sent":1}}}`))
	}))
	defer srv.Close()
	p := &hostwatch.PDW{URL: srv.URL, Key: "k", Client: srv.Client()}
	if err := p.Notify(context.Background(), hostwatch.Notice{Title: "t", Body: "b", ThreadID: "x", Level: "time-sensitive"}); err != nil {
		t.Fatal(err)
	}
	if got.path != "/api/tools/notify" || got.auth != "Bearer intelligence:k" || got.body["title"] != "t" || got.body["body"] != "b" ||
		got.body["thread_id"] != "x" || got.body["interruption_level"] != "time-sensitive" {
		t.Fatalf("%+v", got)
	}

	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"data":{"report":{"sent":0},"error":"no devices"}}`))
	}))
	defer failing.Close()
	p = &hostwatch.PDW{URL: failing.URL, Key: "k", Client: failing.Client()}
	if err := p.Notify(context.Background(), hostwatch.Notice{Title: "t"}); err == nil || !strings.Contains(err.Error(), "no devices") {
		t.Fatalf("tool error not surfaced: %v", err)
	}

	// PDW answers 200 without an error when no device is registered, or every device failed:
	// nothing reached the phone, so it is not sent
	for _, body := range []string{`{"data":{"report":{"devices":0,"sent":0}}}`,
		`{"data":{"report":{"devices":2,"sent":0,"failed":2,"errors":["DeviceNotRegistered"]}}}`, `{"data":{}}`} {
		none := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(body)) }))
		p = &hostwatch.PDW{URL: none.URL, Key: "k", Client: none.Client()}
		err := p.Notify(context.Background(), hostwatch.Notice{Title: "t"})
		none.Close()
		if err == nil {
			t.Fatalf("%s counted as sent", body)
		}
	}
}

// TestAnIntermittentHostThatSleepsDoesNotAlert: a host marked as one that comes and goes (a
// laptop) going quiet is expected: its runs wait for it (the queue and start retries hold), so
// it opens no alert, sends nothing and shows no banner, however long it sleeps.
func TestAnIntermittentHostThatSleepsDoesNotAlert(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.exec(`UPDATE hosts SET intermittent = true WHERE name = 'box-busy'`)
	rec := &recorder{}
	now := t0.Add(3 * time.Hour)
	if err := f.watcher(rec, &now).Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := rec.notices(); len(got) != 0 {
		t.Fatalf("an intermittent host's sleep alerted: %+v", got)
	}
	var open int
	if err := f.d.Owner.QueryRow(context.Background(), `SELECT count(*) FROM notices`).Scan(&open); err != nil || open != 0 {
		t.Fatalf("alerts opened: %d %v", open, err)
	}
}

// TestAnArchivedHostDoesNotAlert: an archived host is an old one put away on purpose: it takes no
// new work, so its silence (even with runs queued for it) opens no alert, and an alert left open
// from before it was archived shows no banner.
func TestAnArchivedHostDoesNotAlert(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.exec(`INSERT INTO notices (account_id, kind, incident_key, host, status, created_at, data)
		SELECT account_id, 'host_silent', 'host_silent:box-idle', host, 'suppressed', $1, jsonb_build_object('last_seen', $1::timestamptz) FROM host_keys WHERE host = 'box-idle'`, t0)
	f.exec(`UPDATE hosts SET archived_at = $1, last_seen = $1 WHERE name IN ('box-busy', 'box-idle')`, t0)
	rec := &recorder{}
	now := t0.Add(3 * time.Hour)
	if err := f.watcher(rec, &now).Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := rec.notices(); len(got) != 0 {
		t.Fatalf("an archived host's silence alerted: %+v", got)
	}
	var opened int
	if err := f.d.Owner.QueryRow(context.Background(), `SELECT count(*) FROM notices WHERE host = 'box-busy'`).Scan(&opened); err != nil || opened != 0 {
		t.Fatalf("alerts opened: %d %v", opened, err)
	}
	if shown := bannerOf(t, f.d.Owner); len(shown) != 0 {
		t.Fatalf("banners for archived hosts: %v", shown)
	}
}

var bannerQuery = regexp.MustCompile("(?s)querySQLRowsOrNull\\(`(.*?)`\\)")

// bannerOf is what the red banner shows p's account, with the query of its own script (host, last seen, opened, runs,
// OOM kills and so on).
func bannerOf(t *testing.T, p *pgxpool.Pool) [][]any {
	t.Helper()
	script, err := os.ReadFile("../web/ts/hostalerts.ts")
	if err != nil {
		t.Fatal(err)
	}
	query := bannerQuery.FindSubmatch(script)
	if query == nil {
		t.Fatal("hostalerts.ts has no query")
	}
	rows, err := p.Query(context.Background(), string(query[1]))
	if err != nil {
		t.Fatal(err)
	}
	found, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) ([]any, error) { return row.Values() })
	if err != nil {
		t.Fatal(err)
	}
	return found
}

func TestCheckSkipsWhenAdvisoryLockHeldAndHandlesCancel(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx := context.Background()
	other := dbtest.Pool(t, f.d)
	tx, err := other.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, int64(0x686f737477617463)); err != nil {
		t.Fatal(err)
	}
	rec := &recorder{}
	now := t0.Add(11 * time.Minute)
	w := f.watcher(rec, &now)
	if err := w.Check(ctx); err != nil {
		t.Fatalf("Check under advisory lock: %v", err)
	}
	if got := rec.notices(); len(got) != 0 {
		t.Fatalf("Check alerted while another instance held the lock: %+v", got)
	}
	// Canceled context surfaces an error from Check and exits Run cleanly.
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := w.Check(canceled); err == nil {
		t.Fatal("Check with canceled context succeeded; want error")
	}
	w.Run(canceled)

	// Closed pool exercises Run's non-canceled error logging and default Now() clock.
	closed := dbtest.Pool(t, f.d)
	closed.Close()
	rctx, rcancel := context.WithTimeout(ctx, 15*time.Millisecond)
	defer rcancel()
	(&hostwatch.Watcher{DB: closed}).Run(rctx)
}

// TestSilentHostAlertExcludesBotHandledWaitingRuns (M2): a waiting run currently handled by its
// bot owner is not counted as "waiting on you" in host silence alerts, while a bot-owned run
// that fell back to Zach (e.g. paused bot) IS counted as "waiting on you".
func TestSilentHostAlertExcludesBotHandledWaitingRuns(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.exec(`DELETE FROM workflow_runs WHERE host = 'box-busy'`)
	var acctID int64
	if err := f.d.Owner.QueryRow(context.Background(), `SELECT account_id FROM host_keys WHERE host = 'box-busy'`).Scan(&acctID); err != nil {
		t.Fatal(err)
	}
	var botID string
	if err := f.d.Owner.QueryRow(context.Background(), `INSERT INTO bots (account_id, slug, name, status, provider, model, bg_provider, bg_model)
		VALUES ($1, 'watch-bot', 'Watch Bot', 'active', 'claude', 'm', 'claude', 'm') RETURNING id::text`, acctID).Scan(&botID); err != nil {
		t.Fatal(err)
	}
	f.exec(`INSERT INTO agent_approval_tokens (account_id, requested_host, requested_agent_id, reason, requested_scope, requested_scope_value,
		requested_actions, requested_ttl_seconds, claim_hash, created_at, request_expires_at, status, scope, scope_value, actions,
		ttl_seconds, decided_at, claimed_at, expires_at, token_hash, bot_id)
		VALUES ($1, 'box-busy', 'bot:watch-bot', 'manage', 'workflow', $2, ARRAY['input','approve'], 86400, 'h', now(), now() + interval '1h',
		'approved', 'workflow', $2, ARRAY['input','approve'], 86400, now(), now(), now() + interval '24h', 'th', $3::uuid)`, acctID, f.flow, botID)
	f.exec(`INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at, owner_bot_id, owner_bot_slug)
		VALUES ($1, $2, 1, 'box-busy', 'Bot wait', 'do it', 'waiting', now() - interval '10m', now() - interval '5m', $3::uuid, 'watch-bot')`, acctID, f.flow, botID)
	f.exec(`INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at)
		VALUES ($1, $2, 1, 'box-busy', 'Running', 'do it', 'running', now() - interval '10m', now() - interval '5m')`, acctID, f.flow)

	now := t0.Add(16 * time.Minute)
	rec := &recorder{}
	w := f.watcher(rec, &now)
	if err := w.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	notices := rec.notices()
	if len(notices) != 1 {
		t.Fatalf("got %d notices, want 1", len(notices))
	}
	if strings.Contains(notices[0].Body, "waiting on you") {
		t.Errorf("bot-handled waiting run counted as 'waiting on you': %q", notices[0].Body)
	}
	if !strings.Contains(notices[0].Body, "1 waiting on bot") {
		t.Errorf("expected '1 waiting on bot' in body: %q", notices[0].Body)
	}

	// Now pause the bot and silence box-idle with a run owned by that paused bot -> counts as "1 waiting on you".
	f.exec(`UPDATE bots SET status = 'paused' WHERE id = $1::uuid`, botID)
	f.exec(`UPDATE hosts SET last_seen = $1 WHERE name = 'box-idle'`, t0)
	f.exec(`INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at, owner_bot_id, owner_bot_slug)
		VALUES ($1, $2, 1, 'box-idle', 'Fallback wait', 'do it', 'waiting', now() - interval '10m', now() - interval '5m', $3::uuid, 'watch-bot')`, acctID, f.flow, botID)
	if err := w.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	notices = rec.notices()
	if len(notices) != 2 {
		t.Fatalf("got %d notices after fallback host, want 2", len(notices))
	}
	if !strings.Contains(notices[1].Body, "1 waiting on you") {
		t.Errorf("fallback bot-owned run not counted as '1 waiting on you': %q", notices[1].Body)
	}
}

// TestSilentHostAlertCountsParkedSignoffByOwner (M2-R1): parked_signoff runs owned by Zach are
// counted as "waiting on you" (not "waiting on bot"), while parked_signoff runs handled by an
// active bot are counted as "waiting on bot" (not "waiting on you").
func TestSilentHostAlertCountsParkedSignoffByOwner(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.exec(`DELETE FROM workflow_runs WHERE host IN ('box-busy', 'box-idle')`)
	var acctID int64
	if err := f.d.Owner.QueryRow(context.Background(), `SELECT account_id FROM host_keys WHERE host = 'box-busy'`).Scan(&acctID); err != nil {
		t.Fatal(err)
	}
	var botID string
	if err := f.d.Owner.QueryRow(context.Background(), `INSERT INTO bots (account_id, slug, name, status, provider, model, bg_provider, bg_model)
		VALUES ($1, 'signoff-bot', 'Signoff Bot', 'active', 'claude', 'm', 'claude', 'm') RETURNING id::text`, acctID).Scan(&botID); err != nil {
		t.Fatal(err)
	}
	f.exec(`INSERT INTO agent_approval_tokens (account_id, requested_host, requested_agent_id, reason, requested_scope, requested_scope_value,
		requested_actions, requested_ttl_seconds, claim_hash, created_at, request_expires_at, status, scope, scope_value, actions,
		ttl_seconds, decided_at, claimed_at, expires_at, token_hash, bot_id)
		VALUES ($1, 'box-idle', 'bot:signoff-bot', 'manage', 'workflow', $2, ARRAY['input','approve'], 86400, 'h-so', now(), now() + interval '1h',
		'approved', 'workflow', $2, ARRAY['input','approve'], 86400, now(), now(), now() + interval '24h', 'th-so', $3::uuid)`, acctID, f.flow, botID)

	// 1. box-busy has a parked_signoff run owned by Zach -> must count as "1 waiting on you", NOT "waiting on bot".
	f.exec(`INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at)
		VALUES ($1, $2, 1, 'box-busy', 'Human signoff', 'do it', 'parked_signoff', now() - interval '10m', now() - interval '5m')`, acctID, f.flow)
	// 2. box-idle has a parked_signoff run handled by Signoff Bot -> must count as "1 waiting on bot", NOT "waiting on you".
	f.exec(`UPDATE hosts SET last_seen = $1 WHERE name = 'box-idle'`, t0)
	f.exec(`INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at, owner_bot_id, owner_bot_slug)
		VALUES ($1, $2, 1, 'box-idle', 'Bot signoff', 'do it', 'parked_signoff', now() - interval '10m', now() - interval '5m', $3::uuid, 'signoff-bot')`, acctID, f.flow, botID)

	now := t0.Add(16 * time.Minute)
	rec := &recorder{}
	w := f.watcher(rec, &now)
	if err := w.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	notices := rec.notices()
	if len(notices) != 2 {
		t.Fatalf("got %d notices, want 2: %+v", len(notices), notices)
	}
	byHost := map[string]string{}
	for _, n := range notices {
		if strings.HasPrefix(n.Title, "box-busy") {
			byHost["box-busy"] = n.Body
		} else if strings.HasPrefix(n.Title, "box-idle") {
			byHost["box-idle"] = n.Body
		}
	}
	if !strings.Contains(byHost["box-busy"], "1 waiting on you") || strings.Contains(byHost["box-busy"], "waiting on bot") {
		t.Errorf("Zach-owned parked_signoff alert = %q, want '1 waiting on you' and no 'waiting on bot'", byHost["box-busy"])
	}
	if !strings.Contains(byHost["box-idle"], "1 waiting on bot") || strings.Contains(byHost["box-idle"], "waiting on you") {
		t.Errorf("Bot-handled parked_signoff alert = %q, want '1 waiting on bot' and no 'waiting on you'", byHost["box-idle"])
	}
}
