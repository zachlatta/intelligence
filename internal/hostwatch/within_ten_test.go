package hostwatch_test

import (
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostwatch"
)

// A silent host, and a disconnected Paseo, is told of before 10 minutes have passed, once, whenever in
// the minute between two checks it began. The host has no runs, and gets two after half an hour: hosts
// without active runs used to be skipped, so such an alert came only once a run was put on the host.
func TestAnAlertIsOutBeforeTenMinutes(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"silent", "daemon"} {
		for _, into := range []time.Duration{0, time.Second, 59 * time.Second} {
			t.Run(kind+" "+into.String(), func(t *testing.T) {
				t.Parallel()
				f := setup(t)
				began := t0.Add(into)
				f.exec(`UPDATE hosts SET last_seen = $1`, t0.Add(30*24*time.Hour))
				if kind == "silent" {
					f.exec(`UPDATE hosts SET last_seen = $1 WHERE name = 'box-idle'`, began)
				} else {
					f.exec(`UPDATE hosts SET connected = false, disconnected_since = $1 WHERE name = 'box-idle'`, began)
				}
				rec := &recorder{}
				now := t0
				w := f.watcher(rec, &now)
				var told []time.Duration
				for m := range 32 {
					if m > 12 && m < 29 {
						continue // nothing changes, and each check costs time
					}
					now = t0.Add(time.Duration(m) * hostwatch.Every)
					if m == 30 {
						f.exec(`UPDATE workflow_runs SET host = 'box-idle' WHERE status IN ('running', 'queued')`)
					}
					before := len(rec.notices())
					f.check(w)
					for range len(rec.notices()) - before {
						told = append(told, now.Sub(began))
					}
				}
				t.Logf("told after %v", told)
				// a check may take up to 45 seconds
				if len(told) != 1 || told[0]+45*time.Second >= 10*time.Minute {
					t.Fatalf("told after %v, want once and before 10 minutes", told)
				}
			})
		}
	}
}

// A server that starts gives every host the whole time to dial back, and then tells of one that did not.
func TestARestartedServerGivesHostsTheWholeTime(t *testing.T) {
	t.Parallel()
	f := setup(t)
	rec := &recorder{}
	start := t0.Add(time.Hour)
	now := start.Add(hostwatch.After - time.Second)
	w := f.watcher(rec, &now)
	w.Started = start
	f.check(w)
	if got := rec.notices(); len(got) != 0 {
		t.Fatalf("alerted before the hosts had time to dial back: %+v", got)
	}
	now = start.Add(hostwatch.After + time.Second)
	f.check(w)
	f.check(w)
	if got := rec.notices(); len(got) != 1 {
		t.Fatalf("want one alert, got %+v", got)
	}
}
