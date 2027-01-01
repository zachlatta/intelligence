package gateway

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// flaky is a store whose database can be taken down and brought back.
type flaky struct {
	Store
	down   atomic.Bool
	writes atomic.Int64
}

var errDown = errors.New("database unreachable")

func (f *flaky) Write(ctx context.Context, recs []Record) (int, error) {
	f.writes.Add(1)
	if f.down.Load() {
		return 0, errDown
	}
	return f.Store.Write(ctx, recs)
}

func countRows(t *testing.T, f dbFixture) int {
	t.Helper()
	var n int
	if err := f.d.Owner.QueryRow(context.Background(), `SELECT count(*) FROM gateway_requests`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func spoolLines(t *testing.T, dir string) int {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, spoolFile))
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(b), "\n")
}

func rec(login string, out int64) Record {
	ttfb, dur := 12, 340
	return Record{AccountID: 1, Host: "host-a", Provider: "claude", LoginID: login, Path: "/v1/messages", Status: 200,
		Usage:   Usage{Model: "claude-opus-5-5", InputTokens: 2, CacheWriteTokens: 7156, CacheWrite5mTokens: 156, CacheWrite1hTokens: 7000, CacheReadTokens: 11837, OutputTokens: out, ReasoningTokens: 1},
		BytesUp: 100, BytesDown: 2000, StartedAt: time.Now().UTC().Truncate(time.Millisecond), TTFB: &ttfb, Duration: &dur,
		Quota: map[string]string{"anthropic-ratelimit-unified-7d-utilization": "0.79"}}
}

func TestRecorderWritesBatches(t *testing.T) {
	t.Parallel()
	f := newDBFixture(t)
	login := f.enrollClaude(t, "a@example.com", "access-a-0", f.clk.now().Add(time.Hour))
	r := &Recorder{Store: &DBStore{DB: f.pool(t)}, SpoolDir: t.TempDir(), FlushEvery: 20 * time.Millisecond, Logf: t.Logf}
	runUntilCleanup(t, func(c context.Context) { r.Run(c) })
	for i := range 3 {
		r.Record(rec(login.ID, int64(244+i)))
	}
	eventually(t, "three rows", func() bool { return countRows(t, f) == 3 })
	var (
		in, cw, cr, out, reason, up, down int64
		model, path, host, provider       string
		ttfb, dur                         int
		credNull, runNull                 bool
	)
	if err := f.d.Owner.QueryRow(context.Background(), `SELECT input_tokens, cache_write_tokens, cache_read_tokens, output_tokens,
		reasoning_tokens, bytes_up, bytes_down, model, path, host, provider, ttfb_ms, duration_ms, credential_id IS NULL, run_id IS NULL
		FROM gateway_requests WHERE output_tokens = 244`).Scan(&in, &cw, &cr, &out, &reason, &up, &down, &model, &path, &host, &provider,
		&ttfb, &dur, &credNull, &runNull); err != nil {
		t.Fatal(err)
	}
	if in != 2 || cw != 7156 || cr != 11837 || out != 244 || reason != 1 || up != 100 || down != 2000 || model != "claude-opus-5-5" ||
		path != "/v1/messages" || host != "host-a" || provider != "claude" || ttfb != 12 || dur != 340 || !credNull || !runNull {
		t.Errorf("row: %d %d %d %d %d %d %d %s %s %s %s %d %d %v %v", in, cw, cr, out, reason, up, down, model, path, host, provider, ttfb, dur, credNull, runNull)
	}
	var cw5m, cw1h int64
	if err := f.d.Owner.QueryRow(context.Background(), `SELECT cache_write_5m_tokens, cache_write_1h_tokens FROM gateway_requests
		WHERE output_tokens = 244`).Scan(&cw5m, &cw1h); err != nil || cw5m != 156 || cw1h != 7000 {
		t.Errorf("cache writes by TTL: 5m %d 1h %d (%v), want 156 and 7000", cw5m, cw1h, err)
	}
	// The newest quota headers become the login's state.
	var util string
	var status int
	if err := f.d.Owner.QueryRow(context.Background(), `SELECT last_headers->>'anthropic-ratelimit-unified-7d-utilization', last_status
		FROM gateway_login_state WHERE login_id = $1`, login.ID).Scan(&util, &status); err != nil {
		t.Fatal(err)
	}
	if util != "0.79" || status != 200 {
		t.Errorf("login state %q %d", util, status)
	}
}

func TestRecorderSpoolsThroughADatabaseOutageAndReplays(t *testing.T) {
	t.Parallel()
	f := newDBFixture(t)
	login := f.enrollClaude(t, "a@example.com", "access-a-0", f.clk.now().Add(time.Hour))
	dir := t.TempDir()
	store := &flaky{Store: &DBStore{DB: f.pool(t)}}
	store.down.Store(true)
	ctx, cancel := context.WithCancel(context.Background())
	r := &Recorder{Store: store, SpoolDir: dir, FlushEvery: 20 * time.Millisecond, Logf: t.Logf}
	done := make(chan struct{})
	go func() { defer close(done); r.Run(ctx) }()
	for i := range 5 {
		r.Record(rec(login.ID, int64(i)))
	}
	eventually(t, "five spooled records", func() bool { return spoolLines(t, dir) == 5 })
	if n := countRows(t, f); n != 0 {
		t.Fatalf("%d rows while the database is down", n)
	}
	// Still down at shutdown: the last records spool too, and the spool outlives the process.
	r.Record(rec(login.ID, 5))
	cancel()
	<-done
	if n := spoolLines(t, dir); n != 6 {
		t.Fatalf("%d spooled after shutdown, want 6", n)
	}

	// A new process with the database back replays the spool, then empties it.
	store.down.Store(false)
	r2 := &Recorder{Store: store, SpoolDir: dir, FlushEvery: 20 * time.Millisecond, Logf: t.Logf}
	runUntilCleanup(t, func(c context.Context) { r2.Run(c) })
	r2.Record(rec(login.ID, 6))
	eventually(t, "seven rows", func() bool { return countRows(t, f) == 7 })
	eventually(t, "an empty spool", func() bool { return spoolLines(t, dir) == 0 })
	var distinct int
	if err := f.d.Owner.QueryRow(context.Background(), `SELECT count(DISTINCT output_tokens) FROM gateway_requests`).Scan(&distinct); err != nil {
		t.Fatal(err)
	}
	if distinct != 7 {
		t.Errorf("%d distinct records, want 7 (no duplicates, none lost)", distinct)
	}
}

func TestRecorderSpoolIsBounded(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store := &flaky{}
	store.down.Store(true)
	var logs lockedBuffer
	r := &Recorder{Store: store, SpoolDir: dir, SpoolMax: 2048, FlushEvery: 10 * time.Millisecond, Logf: logs.logf}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); r.Run(ctx) }()
	for i := range 100 {
		r.Record(rec("", int64(i)))
	}
	cancel()
	<-done
	info, err := os.Stat(filepath.Join(dir, spoolFile))
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() > 2048 {
		t.Errorf("spool is %d bytes, over its 2048 limit", info.Size())
	}
	if n := spoolLines(t, dir); n == 0 || n == 100 {
		t.Errorf("%d spooled: want some, not all", n)
	}
	if !strings.Contains(logs.String(), "dropped") {
		t.Errorf("dropping records was not logged: %q", logs.String())
	}
}

func TestReplayDropsRowsTheDatabaseRefuses(t *testing.T) {
	t.Parallel()
	f := newDBFixture(t)
	dir := t.TempDir()
	store := &flaky{Store: &DBStore{DB: f.pool(t)}}
	store.down.Store(true)
	ctx, cancel := context.WithCancel(context.Background())
	var logs lockedBuffer
	r := &Recorder{Store: store, SpoolDir: dir, FlushEvery: 10 * time.Millisecond, Logf: logs.logf}
	done := make(chan struct{})
	go func() { defer close(done); r.Run(ctx) }()
	good, gone := rec("", 1), rec("", 2)
	gone.AccountID = 999 // deleted while spooled
	r.Record(good)
	r.Record(gone)
	eventually(t, "two spooled", func() bool { return spoolLines(t, dir) == 2 })
	cancel()
	<-done
	store.down.Store(false)
	r2 := &Recorder{Store: store, SpoolDir: dir, FlushEvery: 10 * time.Millisecond, Logf: logs.logf}
	runUntilCleanup(t, func(c context.Context) { r2.Run(c) })
	eventually(t, "the good row", func() bool { return countRows(t, f) == 1 })
	eventually(t, "an empty spool", func() bool { return spoolLines(t, dir) == 0 })
	if !strings.Contains(logs.String(), "dropped") {
		t.Errorf("dropping a refused row was not logged: %q", logs.String())
	}
}

func TestPlanLimitBatchedHeaders(t *testing.T) {
	t.Parallel()
	f := newDBFixture(t)
	login := f.enrollClaude(t, "a@example.com", "access-a-0", f.clk.now().Add(time.Hour))
	first := rec(login.ID, 1)
	next := first
	next.StartedAt = first.StartedAt.Add(time.Minute)
	next.Quota = nil
	store := &DBStore{DB: f.pool(t)}
	if _, err := store.Write(t.Context(), []Record{first, next}); err != nil {
		t.Fatal(err)
	}
	var used string
	if err := f.d.Owner.QueryRow(t.Context(), `SELECT last_headers->>'anthropic-ratelimit-unified-7d-utilization' FROM gateway_login_state WHERE login_id=$1`, login.ID).Scan(&used); err != nil || used != "0.79" {
		t.Fatalf("header lost: %q %v", used, err)
	}
}

func TestPlanLimitReplayedHeader(t *testing.T) {
	t.Parallel()
	f := newDBFixture(t)
	login := f.enrollClaude(t, "a@example.com", "access-a-0", f.clk.now().Add(time.Hour))
	write := func(age time.Duration, headers string) {
		t.Helper()
		if _, err := f.d.Owner.Exec(t.Context(), upsertLoginState, login.ID, f.acct, 200, headers, f.clk.now().Add(-age), f.clk.now().Add(-age), "{}"); err != nil {
			t.Fatal(err)
		}
	}
	write(0, "{}")
	write(time.Minute, `{"anthropic-ratelimit-unified-5h-utilization":"0.30"}`)
	write(2*time.Minute, `{"anthropic-ratelimit-unified-5h-utilization":"0.20"}`)
	var got string
	if err := f.d.Owner.QueryRow(t.Context(), `SELECT last_headers->>'anthropic-ratelimit-unified-5h-utilization' FROM gateway_login_state WHERE login_id=$1`, login.ID).Scan(&got); err != nil || got != "0.30" {
		t.Errorf("newest quota header: %q %v", got, err)
	}
}

func TestPlanLimitOnlyShortHeader(t *testing.T) {
	t.Parallel()
	f := newDBFixture(t)
	login := f.enrollClaude(t, "a@example.com", "access-a-0", f.clk.now().Add(time.Hour))
	if _, err := f.d.Owner.Exec(t.Context(), `INSERT INTO plan_fees(account_id,provider,login,currency,limit_pct) VALUES($1,'claude','a@example.com','USD',30)`, f.acct); err != nil {
		t.Fatal(err)
	}
	r := rec(login.ID, 1)
	r.Quota = map[string]string{"anthropic-ratelimit-unified-5h-utilization": "0.30"}
	store := &DBStore{DB: f.pool(t)}
	if _, err := store.Write(t.Context(), []Record{r}); err != nil {
		t.Fatal(err)
	}
	var used float64
	if err := f.d.Owner.QueryRow(t.Context(), `SELECT used_pct FROM plan_windows($1) WHERE window_id='5h'`, f.acct).Scan(&used); err != nil || used != 30 {
		t.Fatalf("plan without a week: %v %v", used, err)
	}
}
