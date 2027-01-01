package hostwatch_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/hostwatch"
)

type feedRow struct {
	Account                              int64
	Kind, Conversation, Title, Body, URL string
}

// feed is the notification feed the phone app streams, oldest first.
func (f *fixture) feed() []feedRow {
	f.t.Helper()
	rows, err := f.d.Owner.Query(context.Background(), `SELECT account_id, kind, conversation, title, body, url FROM notices WHERE stream_id IS NOT NULL ORDER BY stream_id`)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	var out []feedRow
	for rows.Next() {
		var r feedRow
		if err := rows.Scan(&r.Account, &r.Kind, &r.Conversation, &r.Title, &r.Body, &r.URL); err != nil {
			f.t.Fatal(err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		f.t.Fatal(err)
	}
	return out
}

func (f *fixture) count(sql string, args ...any) int {
	f.t.Helper()
	var n int
	if err := f.d.Owner.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

func (f *fixture) check(w *hostwatch.Watcher) {
	f.t.Helper()
	if err := w.Check(context.Background()); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) owner() int64 {
	f.t.Helper()
	return int64(f.count(`SELECT account_id FROM host_keys WHERE host = 'box-busy'`))
}

func (r *recorder) setFail(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.fail = err
}

// counted counts every try, refused or not, and answers as its recorder does.
type counted struct {
	recorder
	n     int
	times []time.Time
	now   *time.Time
}

func (c *counted) Notify(ctx context.Context, n hostwatch.Notice) error {
	c.mu.Lock()
	c.n++
	c.times = append(c.times, *c.now)
	c.mu.Unlock()
	return c.recorder.Notify(ctx, n)
}

// PDW refusing every try leaves exactly one feed row for the alert and one for the recovery.
func TestFeedGetsAlertAndRecoveryOnceWhilePDWFails(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"silent", "daemon"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			f := setup(t)
			now := t0.Add(11 * time.Minute)
			rec := &recorder{fail: errors.New("PDW notify request failed")}
			w := f.watcher(rec, &now)
			tick := func(d time.Duration) {
				now = t0.Add(d)
				if kind == "daemon" || d >= 90*time.Minute { // silent: back, and staying back
					f.exec(`UPDATE hosts SET last_seen = $1 WHERE name = 'box-busy'`, now)
				}
				f.check(w)
			}
			if kind == "daemon" {
				f.exec(`UPDATE hosts SET connected = false, disconnected_since = $1 WHERE name = 'box-busy'`, t0)
			}
			for m := 11; m < 90; m++ {
				tick(time.Duration(m) * time.Minute)
			}
			got := f.feed()
			if len(got) != 1 {
				t.Fatalf("want one alert row, got %+v", got)
			}
			a := got[0]
			if a.Account != f.owner() || a.Kind != "host_alert" || !strings.Contains(a.Title, "box-busy") || !strings.Contains(a.Body, "3 runs") {
				t.Errorf("alert row %+v", a)
			}
			// The bots-only phone app shows only bot kinds and links under /bots, and drops the rest.
			if a.URL != "/bots" {
				t.Errorf("url %q would be dropped by the bots-only app", a.URL)
			}
			f.exec(`UPDATE hosts SET last_seen = $1, connected = true, disconnected_since = NULL WHERE name = 'box-busy'`, t0.Add(90*time.Minute))
			for m := 90; m < 180; m++ {
				tick(time.Duration(m) * time.Minute)
			}
			got = f.feed()
			if len(got) != 2 {
				t.Fatalf("want one alert and one recovery row, got %+v", got)
			}
			r := got[1]
			if r.Kind != "host_recovered" || r.Conversation != a.Conversation || r.URL != "/bots" || !strings.Contains(r.Title, "box-busy") {
				t.Errorf("recovery row %+v", r)
			}
			if n := f.count(`SELECT count(*) FROM notices a JOIN notices x ON x.id = (a.data->>'event_id')::bigint
				JOIN notices y ON y.id = (a.data->>'recovery_event_id')::bigint WHERE a.kind IN ('host_silent', 'host_engine_down') AND x.kind = 'host_alert' AND y.kind = 'host_recovered'`); n != 1 {
				t.Errorf("the alert does not name its feed rows: %d", n)
			}
			if len(rec.notices()) != 0 {
				t.Errorf("PDW refused everything, yet %+v", rec.notices())
			}
		})
	}
}

// The feed needs neither PDW nor Web Push configured, and goes to the host's own account.
func TestFeedNeedsNoPDWAndGoesToTheHostsAccount(t *testing.T) {
	t.Parallel()
	f := setup(t)
	now := t0.Add(11 * time.Minute)
	w := f.watcher(nil, &now)
	w.Notify, w.Account = nil, "someone-else"
	f.check(w)
	if got := f.feed(); len(got) != 1 || got[0].Account != f.owner() {
		t.Fatalf("feed %+v", got)
	}
}

// hanging is a PDW that never answers: it holds each call until the check's time runs out.
type hanging struct {
	f    *fixture
	seen chan error // for each call, what was wrong with the feed while it was held, or nil
}

func (h *hanging) Notify(ctx context.Context, _ hostwatch.Notice) error {
	// what another connection sees while the call is held: only what is committed
	var n int
	err := h.f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM notices WHERE stream_id IS NOT NULL`).Scan(&n)
	if err == nil && n != 1 {
		err = fmt.Errorf("%d feed rows committed, want 1", n)
	}
	h.seen <- err
	<-ctx.Done()
	return ctx.Err()
}

func TestAHangingPDWNeitherDelaysNorRollsBackTheFeed(t *testing.T) {
	t.Parallel()
	f := setup(t)
	now := t0.Add(11 * time.Minute)
	h := &hanging{f: f, seen: make(chan error, 8)}
	// The check's time runs out once PDW has been called, however long a loaded machine takes to
	// get there. The outer limit only ends a check that would never call it.
	ctx, runOut := context.WithTimeout(context.Background(), 2*time.Minute)
	defer runOut()
	w := f.watcher(h, &now)
	checked := make(chan error, 1)
	go func() { checked <- w.Check(ctx) }()
	select {
	case err := <-h.seen:
		if err != nil {
			t.Fatalf("the feed while PDW was being called: %v", err)
		}
	case err := <-checked:
		t.Fatalf("the check ended without calling PDW: %v", err)
	}
	runOut()
	if err := <-checked; !errors.Is(err, context.Canceled) {
		t.Fatalf("the check whose time ran out: %v", err)
	}
	if got := f.feed(); len(got) != 1 {
		t.Fatalf("feed after PDW hung: %+v", got)
	}
	if n := f.count(`SELECT count(*) FROM notices WHERE kind = 'host_silent' AND sent_at IS NULL AND data->>'attempts' = '1' AND data->>'send_error' <> ''`); n != 1 {
		t.Fatal("the try that ran out of time was not recorded")
	}
}

func TestPDWIsRetriedPastTenTimesWithAGrowingDelay(t *testing.T) {
	t.Parallel()
	f := setup(t)
	now := t0.Add(11 * time.Minute)
	pdw := &counted{now: &now}
	pdw.fail = errors.New("PDW notify request failed")
	w := f.watcher(pdw, &now)
	for range 8 * 60 {
		f.check(w)
		now = now.Add(time.Minute)
	}
	if pdw.n <= 10 || pdw.n > 30 {
		t.Fatalf("%d tries in 8 hours, want more than 10 but not one a minute", pdw.n)
	}
	last := time.Duration(0)
	for i := 1; i < len(pdw.times); i++ {
		gap := pdw.times[i].Sub(pdw.times[i-1])
		if gap < last || gap > 30*time.Minute {
			t.Fatalf("gap %d is %s after %s", i, gap, last)
		}
		last = gap
	}
	if last != 30*time.Minute {
		t.Fatalf("the delay grew to %s, want 30 minutes", last)
	}
	pdw.setFail(nil)
	for range 60 {
		f.check(w)
		now = now.Add(time.Minute)
	}
	if got := pdw.notices(); len(got) != 1 || !strings.Contains(got[0].Title, "stopped reporting") {
		t.Fatalf("want the alert once PDW is back, got %+v", got)
	}
}

// A host back before PDW ever took the alert: one PDW message covers both, soon after PDW answers.
func TestRecoveryBeforePDWAcceptsSendsOneMessageForBoth(t *testing.T) {
	t.Parallel()
	f := setup(t)
	now := t0.Add(11 * time.Minute)
	rec := &recorder{fail: errors.New("PDW notify request failed")}
	w := f.watcher(rec, &now)
	for range 120 {
		f.check(w)
		now = now.Add(time.Minute)
	}
	f.exec(`UPDATE hosts SET last_seen = $1 WHERE name = 'box-busy'`, now)
	f.check(w)
	rec.setFail(nil)
	for range 60 {
		now = now.Add(time.Minute)
		f.exec(`UPDATE hosts SET last_seen = $1 WHERE name = 'box-busy'`, now)
		f.check(w)
	}
	got := rec.notices()
	if len(got) != 1 {
		t.Fatalf("want one message, got %+v", got)
	}
	t.Logf("combined: %s | %s", got[0].Title, got[0].Body)
	for _, want := range []string{"07:00", "09:11", "2 h 11 min", "3 runs"} {
		if !strings.Contains(got[0].Body, want) {
			t.Errorf("body %q lacks %q", got[0].Body, want)
		}
	}
	if n := f.count(`SELECT count(*) FROM notices WHERE kind = 'host_silent' AND sent_at IS NULL AND data->>'recovery_sent_at' IS NOT NULL`); n != 1 {
		t.Error("the row does not say only the combined message went out")
	}
	if got := f.feed(); len(got) != 2 {
		t.Errorf("feed %+v", got)
	}
}

// An outage that ended over a day ago is not news: an old unsent alert (one from before this rule
// existed, too) is never sent late.
func TestAnOldRecoveredAlertIsNotSentLate(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.exec(`UPDATE hosts SET last_seen = $1`, t0.Add(30*24*time.Hour))
	f.exec(`INSERT INTO notices (account_id, kind, incident_key, host, status, created_at, cleared_at, data)
		SELECT account_id, 'host_silent', 'host_silent:box-busy', host, 'held', $1, $2, jsonb_build_object('last_seen', $1::timestamptz, 'active_runs', 1, 'attempts', 10)
		FROM host_keys WHERE host = 'box-busy'`, t0.Add(-72*time.Hour), t0.Add(-70*time.Hour))
	now := t0
	rec := &recorder{}
	f.check(f.watcher(rec, &now))
	if got := rec.notices(); len(got) != 0 {
		t.Fatalf("sent %+v", got)
	}
	if got := f.feed(); len(got) != 0 {
		t.Fatalf("feed %+v", got)
	}
}

func TestAnAlertStopsRetryingOnceItsHostIsArchived(t *testing.T) {
	t.Parallel()
	f := setup(t)
	now := t0.Add(11 * time.Minute)
	pdw := &counted{now: &now}
	pdw.fail = errors.New("PDW notify request failed")
	w := f.watcher(pdw, &now)
	f.check(w)
	f.exec(`UPDATE hosts SET archived_at = $1 WHERE name = 'box-busy'`, now)
	now = now.Add(time.Hour)
	f.check(w)
	if pdw.n != 1 {
		t.Fatalf("%d tries, want none after archiving", pdw.n)
	}
}

// Two server instances checking at the same moments write and send one of each.
func TestTwoServersSendOnce(t *testing.T) {
	t.Parallel()
	f := setup(t)
	rec := &recorder{}
	var mu sync.Mutex
	at := t0.Add(11 * time.Minute)
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return at }
	servers := []*hostwatch.Watcher{f.watcher(rec, nil), f.watcher(rec, nil)}
	servers[1].DB = dbtest.Pool(t, f.d)
	round := func() {
		t.Helper()
		var wg sync.WaitGroup
		errs := make([]error, len(servers))
		for i, w := range servers {
			w.Now = clock
			wg.Add(1)
			go func() { defer wg.Done(); errs[i] = w.Check(context.Background()) }()
		}
		wg.Wait()
		if err := errors.Join(errs...); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		at = at.Add(time.Minute)
		mu.Unlock()
	}
	for range 10 {
		round()
	}
	f.exec(`UPDATE hosts SET last_seen = $1 WHERE name = 'box-busy'`, clock())
	for range 8 { // less than hostwatch.After: it is not silent again
		round()
	}
	if got := rec.notices(); len(got) != 2 {
		t.Fatalf("PDW got %+v, want one alert and one recovery", got)
	}
	if got := f.feed(); len(got) != 2 {
		t.Fatalf("feed %+v, want one alert and one recovery", got)
	}
	if err := db.CheckContract(context.Background(), f.d.Owner, f.d.Readonly); err != nil {
		t.Fatal(err)
	}
}

// slow is a PDW that accepts its first call only once the test lets it.
type slow struct {
	recorder
	started, finish chan struct{}
	once            sync.Once
}

func (s *slow) Notify(ctx context.Context, n hostwatch.Notice) error {
	s.once.Do(func() { close(s.started); <-s.finish })
	return s.recorder.Notify(ctx, n)
}

// The host comes back while one server's call to PDW is in flight: the other server neither repeats
// the alert nor sends the message covering both, and the recovery follows on its own.
func TestRecoveryDuringASendInFlightIsNotDoubled(t *testing.T) {
	t.Parallel()
	f := setup(t)
	pdw := &slow{started: make(chan struct{}), finish: make(chan struct{})}
	at := t0.Add(11 * time.Minute)
	first := make(chan error, 1)
	early := at
	go func() { first <- f.watcher(pdw, &early).Check(context.Background()) }()
	<-pdw.started
	now := at.Add(30 * time.Second)
	f.exec(`UPDATE hosts SET last_seen = $1 WHERE name = 'box-busy'`, now)
	second := f.watcher(pdw, &now)
	f.check(second)
	if got := pdw.notices(); len(got) != 0 {
		t.Fatalf("sent while the alert was in flight: %+v", got)
	}
	close(pdw.finish)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	f.check(second)
	f.check(second)
	got := pdw.notices()
	if len(got) != 2 || !strings.Contains(got[0].Title, "stopped reporting") || !strings.HasPrefix(got[1].Body, "Back at") {
		t.Fatalf("want the alert then its recovery, got %+v", got)
	}
}
