package hostwatch_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

// On 2026-12-01 a host kept reporting while its Paseo daemon link was down, so it was never silent
// and nothing alerted; its runs that had not started yet wait for it to reconnect (up to
// workflow.ReconnectWaitLimit). A host with active runs whose daemon has been disconnected for After
// alerts once, as a silent host does, and once more when the daemon reconnects. A shorter
// disconnect alerts nothing.
func TestDisconnectedDaemonWithRunsAlertsOnceAndRecoversOnce(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx := context.Background()
	rec := &recorder{}
	now := t0
	w := f.watcher(rec, &now)
	// at now, box-busy reports: still up, its daemon disconnected since t0
	report := func() {
		t.Helper()
		f.exec(`UPDATE hosts SET last_seen = $1 WHERE name IN ('box-busy', 'box-idle')`, now)
		if err := w.Check(ctx); err != nil {
			t.Fatal(err)
		}
	}
	f.exec(`UPDATE hosts SET connected = false, disconnected_since = $1 WHERE name IN ('box-busy', 'box-idle')`, t0)

	for _, d := range []time.Duration{time.Minute, 9 * time.Minute} {
		now = t0.Add(d)
		report()
	}
	if got := rec.notices(); len(got) != 0 {
		t.Fatalf("9 minutes disconnected alerted: %+v", got)
	}
	now = t0.Add(10*time.Minute + time.Second)
	report()
	got := rec.notices()
	if len(got) != 1 {
		t.Fatalf("want one alert, got %+v", got)
	}
	a := got[0]
	t.Logf("alert: %s | %s", a.Title, a.Body)
	if !strings.Contains(a.Title, "box-busy") || !strings.Contains(a.Title, "Paseo daemon") {
		t.Errorf("title %q", a.Title)
	}
	for _, want := range []string{"10 min", "07:00", "still reporting", "3 runs", "1 running", "1 waiting", "1 queued"} {
		if !strings.Contains(a.Body, want) {
			t.Errorf("body %q lacks %q", a.Body, want)
		}
	}
	// it stays disconnected: no repeat; box-idle (no runs) never alerts
	for _, d := range []time.Duration{20 * time.Minute, 50 * time.Minute} {
		now = t0.Add(d)
		report()
	}
	if got := rec.notices(); len(got) != 1 {
		t.Fatalf("a daemon that stays disconnected alerts once: %+v", got)
	}

	// the daemon reconnects: one recovery notice
	back := t0.Add(55 * time.Minute)
	now = back
	f.exec(`UPDATE hosts SET connected = true, disconnected_since = NULL WHERE name = 'box-busy'`)
	report()
	report()
	got = rec.notices()
	if len(got) != 2 {
		t.Fatalf("want alert and one recovery, got %+v", got)
	}
	r := got[1]
	t.Logf("recovery: %s | %s", r.Title, r.Body)
	if !strings.Contains(r.Title, "box-busy") || !strings.Contains(r.Title, "reconnected") || !strings.Contains(r.Body, "55 min") || !strings.Contains(r.Body, "07:55") {
		t.Errorf("recovery %+v", r)
	}

	// a short drop (under After) alerts nothing
	f.exec(`UPDATE hosts SET connected = false, disconnected_since = $1 WHERE name = 'box-busy'`, back.Add(time.Minute))
	now = back.Add(6 * time.Minute)
	report()
	f.exec(`UPDATE hosts SET connected = true, disconnected_since = NULL WHERE name = 'box-busy'`)
	now = back.Add(15 * time.Minute)
	report()
	if got := rec.notices(); len(got) != 2 {
		t.Fatalf("a short disconnect alerted: %+v", got)
	}

	// the state is readable with read-only SQL, as the owning account; the silent-host banner does
	// not show it (the host was never silent)
	reader := dbtest.Reader(t, f.d, "box-busy")
	var kinds string
	if err := reader.QueryRow(ctx, `SELECT string_agg(kind || ':' || (recovery_sent_at IS NOT NULL)::text, ',' ORDER BY id) FROM host_silence_alerts`).Scan(&kinds); err != nil {
		t.Fatal(err)
	}
	if kinds != "daemon:true" {
		t.Fatalf("alerts = %q, want one recovered daemon alert", kinds)
	}
	var banners int
	if err := reader.QueryRow(ctx, `SELECT count(*) FROM host_silence_current`).Scan(&banners); err != nil || banners != 0 {
		t.Fatalf("silent-host banner shows a daemon disconnect: %d %v", banners, err)
	}
	if err := db.CheckContract(ctx, f.d.Owner, f.d.Readonly); err != nil {
		t.Fatal(err)
	}
}

// A host that stops reporting altogether alerts as silent, not also as disconnected.
func TestASilentHostDoesNotAlsoAlertForItsDaemon(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.exec(`UPDATE hosts SET connected = false, disconnected_since = $1 WHERE name = 'box-busy'`, t0.Add(-time.Hour))
	rec := &recorder{}
	now := t0.Add(30 * time.Minute)
	if err := f.watcher(rec, &now).Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := rec.notices(); len(got) != 1 || !strings.Contains(got[0].Title, "stopped reporting") {
		t.Fatalf("want one silent-host alert, got %+v", got)
	}
}
