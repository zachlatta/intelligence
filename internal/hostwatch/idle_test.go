package hostwatch_test

import (
	"strings"
	"testing"
	"time"
)

// pin attaches a bot to a host, in the hosts' account.
func (f *fixture) pin(host, name, status string) {
	f.t.Helper()
	f.exec(`INSERT INTO bots (account_id, slug, name, provider, model, bg_provider, bg_model, host, status)
		VALUES ($1, $2, $3, 'claude', 'm', 'claude', 'm', $4, $5)`, f.owner(), strings.ToLower(strings.ReplaceAll(name, " ", "-")), name, host, status)
}

// A host with no active runs alerts too, naming the bots pinned to it, and tells its recovery.
func TestAnIdleHostAlertsNamingItsBots(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.exec(`UPDATE hosts SET last_seen = $1 WHERE name = 'box-idle'`, t0)
	f.exec(`UPDATE hosts SET last_seen = $1 WHERE name = 'box-busy'`, t0.Add(30*24*time.Hour))
	f.pin("box-idle", "Scout", "active")
	f.pin("box-idle", "Archivist", "paused")
	f.pin("box-idle", "Retired", "archived")
	f.pin("box-busy", "Elsewhere", "active")
	rec := &recorder{}
	now := t0.Add(11 * time.Minute)
	w := f.watcher(rec, &now)
	f.check(w)
	f.check(w)
	got := rec.notices()
	if len(got) != 1 || !strings.Contains(got[0].Title, "box-idle stopped reporting") {
		t.Fatalf("want one alert, got %+v", got)
	}
	t.Logf("%s | %s", got[0].Title, got[0].Body)
	for _, want := range []string{"No active runs.", "Archivist (paused); Scout"} {
		if !strings.Contains(got[0].Body, want) {
			t.Errorf("body %q lacks %q", got[0].Body, want)
		}
	}
	for _, not := range []string{"Retired", "Elsewhere", "affected"} {
		if strings.Contains(got[0].Body, not) {
			t.Errorf("body %q names %q", got[0].Body, not)
		}
	}
	if feed := f.feed(); len(feed) != 1 || feed[0].Body != got[0].Body {
		t.Fatalf("feed %+v", feed)
	}
	f.exec(`UPDATE hosts SET last_seen = $1 WHERE name = 'box-idle'`, now)
	f.check(w)
	got = rec.notices()
	if len(got) != 2 || !strings.Contains(got[1].Title, "reporting again") || strings.Contains(got[1].Body, "runs") || !strings.Contains(got[1].Body, "Scout") {
		t.Fatalf("recovery %+v", got)
	}
}

func TestABusyHostsAlertNamesItsRunsAndBots(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.pin("box-busy", "Scout", "active")
	rec := &recorder{}
	now := t0.Add(11 * time.Minute)
	f.check(f.watcher(rec, &now))
	got := rec.notices()
	if len(got) != 1 || !strings.Contains(got[0].Body, "3 runs affected") || !strings.Contains(got[0].Body, "Scout") {
		t.Fatalf("%+v", got)
	}
}

func TestAnIdleHostsDisconnectedDaemonAlerts(t *testing.T) {
	t.Parallel()
	f := setup(t)
	now := t0.Add(11 * time.Minute)
	f.exec(`UPDATE hosts SET connected = false, disconnected_since = $1, last_seen = $2 WHERE name = 'box-idle'`, t0, now)
	f.exec(`UPDATE hosts SET connected = true, last_seen = $1 WHERE name = 'box-busy'`, now)
	rec := &recorder{}
	f.check(f.watcher(rec, &now))
	if got := rec.notices(); len(got) != 1 || !strings.Contains(got[0].Title, "box-idle's Paseo daemon") || strings.Contains(got[0].Body, "Runs not yet started") {
		t.Fatalf("%+v", got)
	}
}

// Hosts that go away on purpose stay quiet, silent or with their daemon down, with runs or without.
func TestHostsGoneOnPurposeDoNotAlert(t *testing.T) {
	t.Parallel()
	for name, set := range map[string]string{
		"archived":     `archived_at = '2024-01-02T03:04:05Z'`,
		"intermittent": `intermittent = true`,
		"ephemeral":    `ephemeral = true`,
		"draining":     `lifecycle = 'draining'`,
	} {
		for _, kind := range []string{"silent", "daemon"} {
			t.Run(name+" "+kind, func(t *testing.T) {
				t.Parallel()
				f := setup(t)
				now := t0.Add(11 * time.Minute)
				f.exec(`UPDATE hosts SET last_seen = $1`, t0)
				if kind == "daemon" {
					f.exec(`UPDATE hosts SET last_seen = $1, connected = false, disconnected_since = $2`, now, t0)
				}
				f.exec(`UPDATE hosts SET ` + set)
				rec := &recorder{}
				w := f.watcher(rec, &now)
				f.check(w)
				if n := f.count(`SELECT count(*) FROM notices WHERE stream_id IS NULL`); n != 0 || len(rec.notices()) != 0 || len(f.feed()) != 0 {
					t.Fatalf("%d alerts, sent %+v, feed %+v", n, rec.notices(), f.feed())
				}
				// the same hosts alert once they are ordinary ones
				f.exec(`UPDATE hosts SET archived_at = NULL, intermittent = false, ephemeral = false, lifecycle = 'ready'`)
				f.check(w)
				if n := f.count(`SELECT count(*) FROM notices WHERE stream_id IS NULL`); n != 2 {
					t.Fatalf("%d alerts for two ordinary hosts", n)
				}
			})
		}
	}
}

// An idle host gone for over a day (as when this rule is first deployed) is not newly silent. One
// that runs still depend on alerts however long it has been gone.
func TestAnIdleHostGoneForLongDoesNotAlert(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.exec(`UPDATE hosts SET last_seen = $1`, t0.Add(-25*time.Hour))
	rec := &recorder{}
	now := t0
	f.check(f.watcher(rec, &now))
	if got := rec.notices(); len(got) != 1 || !strings.Contains(got[0].Title, "box-busy") {
		t.Fatalf("%+v", got)
	}
}

// A container-only host has no Paseo daemon to lose.
func TestAContainerOnlyHostHasNoDaemonAlert(t *testing.T) {
	t.Parallel()
	f := setup(t)
	now := t0.Add(11 * time.Minute)
	f.exec(`UPDATE hosts SET last_seen = $1, connected = false, disconnected_since = $2, runtime = 'container'`, now, t0)
	rec := &recorder{}
	f.check(f.watcher(rec, &now))
	if got := rec.notices(); len(got) != 0 {
		t.Fatalf("%+v", got)
	}
}
