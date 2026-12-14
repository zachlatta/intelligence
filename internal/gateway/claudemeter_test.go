package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// A Claude login the router sends no traffic to (it prefers the other one, or every run waits on
// quota) still needs a fresh week meter, or no run is ever offered it: the gateway reads each
// broker login's meter on a timer, with the login's own token, whatever the traffic.
func TestClaudeMeterKeepsAnIdleLoginsWeekFresh(t *testing.T) {
	t.Parallel()
	f := newDBFixture(t)
	ctx := context.Background()
	f.enrollClaude(t, "a@example.com", "access-a", f.clk.now().Add(time.Hour))
	off := f.enrollClaude(t, "off@example.com", "access-off", f.clk.now().Add(time.Hour))
	if _, err := f.d.Owner.Exec(ctx, `UPDATE broker_provider_logins SET enabled = false WHERE id = $1`, off.ID); err != nil {
		t.Fatal(err)
	}
	f.enrollCodex(t, "c@example.com", codexAccountID, f.clk.now().Add(time.Hour))

	var mu sync.Mutex
	var seen []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Method+" "+r.URL.Path+" "+r.Header.Get("Authorization")+" "+r.Header.Get("Anthropic-Beta"))
		mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer access-a" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write(fixture(t, "anthropic/oauth-usage.json"))
	}))
	t.Cleanup(upstream.Close)

	m := &ClaudeMeter{DB: f.pool(t), Box: f.box, URL: upstream.URL + "/api/oauth/usage", Now: f.clk.now, Logf: t.Logf}
	m.Poll(ctx)
	t0 := f.clk.now()
	f.clk.add(5 * time.Minute)
	m.Poll(ctx)

	mu.Lock()
	if len(seen) != 2 || seen[0] != "GET /api/oauth/usage Bearer access-a oauth-2025-04-20" || seen[1] != seen[0] {
		t.Errorf("upstream saw %q: want only the enabled Claude login's meter, once a poll", seen)
	}
	mu.Unlock()

	// The fixture's week: 80% used (fable's scoped week 1%), resetting at its seven_day.resets_at.
	reset := time.Date(2026, 12, 4, 11, 0, 0, 0, time.UTC)
	rs := weekReadings(t, f, "claude", "a@example.com")
	if len(rs) != 1 || rs[0].used != 80 || rs[0].seconds != 604800 || !rs[0].resets.Equal(reset) || rs[0].source != "gateway" ||
		!rs[0].first.Equal(t0) || !rs[0].last.Equal(f.clk.now()) || rs[0].observations != 2 {
		t.Fatalf("7d readings %+v: want one run, kept current by each poll", rs)
	}
	var used float64
	var resets time.Time
	if err := f.d.Owner.QueryRow(ctx, `SELECT used_pct, resets_at FROM usage_readings
		WHERE provider = 'claude' AND account = 'a@example.com' AND window_id = 'fable/7d'`).Scan(&used, &resets); err != nil ||
		used != 1 || !resets.Equal(reset) {
		t.Errorf("fable/7d reading %v %v: %v", used, resets, err)
	}
	var n int
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM usage_readings WHERE account <> 'a@example.com' OR window_id = '5h'`).Scan(&n); err != nil || n != 0 {
		t.Errorf("%d readings for other logins or a 5h window: %v", n, err)
	}
}

func TestClaudeUsageWindows(t *testing.T) {
	t.Parallel()
	ws, err := claudeUsageWindows(fixture(t, "anthropic/oauth-usage.json"))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, w := range ws {
		got = append(got, w.ID)
	}
	if strings.Join(got, ",") != "7d,fable/7d" {
		t.Errorf("windows %v", got)
	}
	if _, err := claudeUsageWindows([]byte(`{"seven_day":null}`)); err == nil {
		t.Error("an answer with no week read as a meter")
	}
	if _, err := claudeUsageWindows([]byte(`not json`)); err == nil {
		t.Error("an unreadable answer read as a meter")
	}
}
