package subbroker

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/dbtest"
)

func near(a, b float64) bool { return math.Abs(a-b) < 1e-6 }

func unix(t time.Time) string { return strconv.FormatInt(t.Unix(), 10) }

func TestHeaderQuota(t *testing.T) {
	t.Parallel()
	const day = 24 * time.Hour
	now := time.Unix(1_800_000_000, 0)
	past := unix(now.Add(-time.Hour))
	claude := func(kv ...string) map[string]string {
		h := map[string]string{}
		for i := 0; i+1 < len(kv); i += 2 {
			h["anthropic-ratelimit-unified-"+kv[i]] = kv[i+1]
		}
		return h
	}
	codex := func(kv ...string) map[string]string {
		h := map[string]string{}
		for i := 0; i+1 < len(kv); i += 2 {
			h["x-codex-"+kv[i]] = kv[i+1]
		}
		return h
	}
	for _, c := range []struct {
		name, provider string
		h              map[string]string
		want           Quota
		spent          bool
	}{
		{"nothing read: not held back, on pace", Claude, nil, Quota{Left: 100, Pace: 0}, false},
		{"claude: a week with half its time to run", Claude, claude("7d-utilization", "0.35", "7d-reset", unix(now.Add(84*time.Hour))), Quota{Left: 65, Pace: 15}, false},
		{"claude: the lowest pace and the lowest left are from different windows", Claude,
			claude("5h-utilization", "0.3", "5h-reset", unix(now.Add(5*time.Hour)), "7d-utilization", "0.55", "7d-reset", unix(now.Add(84*time.Hour))), Quota{Left: 45, Pace: -30}, false},
		{"claude: exactly the reserve", Claude, claude("7d-utilization", "0.95", "7d-reset", unix(now.Add(84*time.Hour))), Quota{Left: 5, Pace: -45}, true},
		{"claude: over its limit", Claude, claude("5h-utilization", "1.2"), Quota{Left: 0, Pace: 0}, true},
		{"claude: no reset, so no pace", Claude, claude("5h-utilization", "0.35"), Quota{Left: 65, Pace: 0}, false},
		{"claude: a passed reset is full, and the other window paces", Claude,
			claude("5h-utilization", "1", "5h-reset", past, "7d-utilization", "0.35", "7d-reset", unix(now.Add(84*time.Hour))), Quota{Left: 65, Pace: 15}, false},
		{"claude: a reset now has passed", Claude, claude("5h-utilization", "1", "5h-reset", unix(now)), Quota{Left: 100, Pace: 0}, false},
		{"claude: unreadable", Claude, claude("5h-utilization", "NaN", "7d-utilization", "-1"), Quota{Left: 100, Pace: 0}, false},
		{"codex: both windows", Codex, codex("primary-used-percent", "45", "primary-window-minutes", "300", "primary-reset-at", unix(now.Add(time.Hour)),
			"secondary-used-percent", "70", "secondary-window-minutes", "10080", "secondary-reset-at", unix(now.Add(84*time.Hour))), Quota{Left: 30, Pace: -20}, false},
		{"codex: a passed week", Codex, codex("primary-used-percent", "45", "primary-window-minutes", "300", "primary-reset-at", unix(now.Add(time.Hour)),
			"secondary-used-percent", "99", "secondary-window-minutes", "10080", "secondary-reset-at", past), Quota{Left: 55, Pace: 35}, false},
		{"codex: the week as primary, an unused secondary", Codex, codex("primary-used-percent", "10", "primary-window-minutes", "10080", "primary-reset-at", unix(now.Add(7*day)),
			"secondary-used-percent", "0", "secondary-window-minutes", "0", "secondary-reset-at", ""), Quota{Left: 90, Pace: -10}, false},
	} {
		got := QuotaHeaders{Headers: c.h}.HeaderQuota(c.provider, now)
		if !near(got.Left, c.want.Left) || !near(got.Pace, c.want.Pace) || got.Spent() != c.spent {
			t.Errorf("%s: %+v spent %v, want %+v %v", c.name, got, got.Spent(), c.want, c.spent)
		}
	}
}

func TestPlanLimitNoStartingLease(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	if _, err := f.d.Owner.Exec(t.Context(), `INSERT INTO plan_fees(account_id,provider,login,currency,limit_pct)
 SELECT account_id,provider,login,'USD',0 FROM broker_provider_logins`); err != nil {
		t.Fatal(err)
	}
	check := func(want int) {
		t.Helper()
		leases, err := f.broker.Issue(t.Context(), f.acct, "devbox-1", f.clock.Now().Add(time.Hour))
		if err != nil || len(leases) != want {
			t.Fatalf("got %d starting leases, want %d: %v", len(leases), want, err)
		}
	}
	check(0)
	if _, err := f.d.Owner.Exec(t.Context(), "UPDATE plan_fees SET limit_pct=NULL"); err != nil {
		t.Fatal(err)
	}
	check(3)
}

func (f *fixture) reading(t *testing.T, provider, login, window string, used float64, resets, at time.Time) {
	t.Helper()
	if _, err := f.d.Owner.Exec(t.Context(), `INSERT INTO usage_accounts (provider, account, label, first_seen, last_seen)
		VALUES ($1, $2, $2, $3, $3) ON CONFLICT DO NOTHING`, provider, login, at); err != nil {
		t.Fatal(err)
	}
	seconds := map[string]int{"5h": 5 * 3600, "7d": 7 * 86400}[window]
	if _, err := f.d.Owner.Exec(t.Context(), `INSERT INTO usage_readings (provider, account, window_id, window_seconds, used_pct, resets_at, first_observed, last_observed)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $7)`, provider, login, window, seconds, used, resets, at); err != nil {
		t.Fatal(err)
	}
}

// The headers' pace is usage_pace's for the same reading, a rolling reset included, and the
// reserve is the one model groups keep.
func TestQuotaIsTheUsagePaceRule(t *testing.T) {
	t.Parallel()
	f := &fixture{d: dbtest.New(t)}
	ctx := t.Context()
	var reserve float64
	if err := f.d.Owner.QueryRow(ctx, `SELECT model_group_reserve_pct()`).Scan(&reserve); err != nil || reserve != ReservePct {
		t.Fatalf("model_group_reserve_pct() %v (%v), want %v", reserve, err, ReservePct)
	}
	// The view reads the database's clock, so take now from it.
	var now time.Time
	if err := f.d.Owner.QueryRow(ctx, `SELECT now()`).Scan(&now); err != nil {
		t.Fatal(err)
	}
	reset := now.Add(40 * time.Hour).Truncate(time.Second)
	headers := QuotaHeaders{SeenAt: now, Headers: map[string]string{
		"anthropic-ratelimit-unified-7d-utilization": "0.45", "anthropic-ratelimit-unified-7d-reset": unix(reset)}}
	f.reading(t, Claude, "fixed@example.com", "7d", 45, reset, now.Add(-time.Minute))
	// Two readings minutes apart, the reset moved on by as much: a rolling window.
	f.reading(t, Claude, "rolling@example.com", "7d", 44, reset.Add(-5*time.Minute), now.Add(-6*time.Minute))
	f.reading(t, Claude, "rolling@example.com", "7d", 45, reset, now.Add(-time.Minute))
	for _, login := range []string{"fixed@example.com", "rolling@example.com"} {
		var pace float64
		if err := f.d.Owner.QueryRow(ctx, `SELECT pace::double precision FROM usage_pace WHERE account = $1`, login).Scan(&pace); err != nil {
			t.Fatal(err)
		}
		for source, h := range map[string]QuotaHeaders{"headers": headers, "usage_pace": {}} {
			q, err := Quotas(ctx, f.d.Owner, Claude, map[string]QuotaHeaders{login: h}, now, time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			// the view was read moments after now: a hundredth of a point is a minute of a week
			if got := q[login]; !near(got.Left, 55) || math.Abs(got.Pace-pace) > 0.05 {
				t.Errorf("%s by %s: %+v, want 55 left and pace %v", login, source, got, pace)
			}
		}
	}
}

// A devbox starts on the Claude and the Codex login the gateway would give a new session. The cases
// share a database, one after another: each has an account, a clock, a devbox and logins of its own,
// named after the account, as usage readings are kept by login name.
func TestLeasesStartOnTheLoginWhoseQuotaExpiresFirst(t *testing.T) {
	t.Parallel()
	const day = 24 * time.Hour
	f := newFixture(t)
	for _, provider := range []string{Claude, Codex} {
		for _, c := range []struct {
			name  string
			setup func(t *testing.T, first, second string, now time.Time)
			want  string // "first" or "second"
		}{
			{"first at custom limit", func(t *testing.T, first, second string, now time.Time) {
				f.reading(t, provider, first, "7d", 25, now.Add(day), now)
				if _, err := f.d.Owner.Exec(t.Context(), `INSERT INTO plan_fees(account_id,provider,login,currency,limit_pct)
 SELECT account_id,provider,login,'USD',25 FROM broker_provider_logins WHERE provider=$1 AND login=$2`, provider, first); err != nil {
					t.Fatal(err)
				}
			}, "second"},
			{"equal left: the sooner reset", func(t *testing.T, first, second string, now time.Time) {
				f.reading(t, provider, first, "7d", 35, now.Add(3*day), now)
				f.reading(t, provider, second, "7d", 35, now.Add(day), now)
			}, "second"},
			{"near reset at the reserve", func(t *testing.T, first, second string, now time.Time) {
				f.reading(t, provider, first, "7d", 96, now.Add(time.Hour), now)
				f.reading(t, provider, second, "7d", 55, now.Add(6*day), now)
			}, "second"},
			{"5h at the reserve", func(t *testing.T, first, second string, now time.Time) {
				f.reading(t, provider, first, "7d", 35, now.Add(day), now)
				f.reading(t, provider, first, "5h", 97, now.Add(2*time.Minute), now)
				f.reading(t, provider, second, "7d", 55, now.Add(6*day), now)
			}, "second"},
			{"cooling", func(t *testing.T, first, second string, now time.Time) {
				f.reading(t, provider, first, "7d", 35, now.Add(day), now)
				if _, err := f.d.Owner.Exec(t.Context(), `INSERT INTO gateway_login_state (login_id, account_id, cooling_until)
					SELECT id, account_id, $3 FROM broker_provider_logins WHERE provider = $1 AND login = $2`, provider, first, now.Add(time.Hour)); err != nil {
					t.Fatal(err)
				}
			}, "second"},
			{"access token ended", func(t *testing.T, first, second string, now time.Time) {
				if _, err := f.d.Owner.Exec(t.Context(), `UPDATE broker_provider_logins SET access_expires_at = $3 WHERE provider = $1 AND login = $2`,
					provider, first, now.Add(-time.Minute)); err != nil {
					t.Fatal(err)
				}
			}, "second"},
			{"unknown before one spending too fast", func(t *testing.T, first, second string, now time.Time) {
				f.reading(t, provider, first, "7d", 55, now.Add(6*day), now)
			}, "second"},
			{"headers, with no usage reading", func(t *testing.T, first, second string, now time.Time) {
				h := map[string]string{"anthropic-ratelimit-unified-5h-utilization": "0.1", "anthropic-ratelimit-unified-5h-reset": unix(now.Add(time.Hour)),
					"x-codex-primary-used-percent": "10", "x-codex-primary-window-minutes": "300", "x-codex-primary-reset-at": unix(now.Add(time.Hour))}
				b, _ := json.Marshal(h)
				if _, err := f.d.Owner.Exec(t.Context(), `INSERT INTO gateway_login_state (login_id, account_id, last_headers, last_seen_at)
					SELECT id, account_id, $3, $4 FROM broker_provider_logins WHERE provider = $1 AND login = $2`, provider, second, b, now); err != nil {
					t.Fatal(err)
				}
			}, "second"},
			{"neither is known: the first by name", func(*testing.T, string, string, time.Time) {}, "first"},
		} {
			t.Run(provider+"/"+c.name, func(t *testing.T) {
				f, devbox := f.anotherAccount(t)
				first, second := fmt.Sprintf("first-%d@example.com", f.acct), fmt.Sprintf("second-%d@example.com", f.acct)
				f.enrollFirst(t, first, fmt.Sprintf("agy-%d@example.com", f.acct))
				want := map[string]string{"first": first, "second": second}[c.want]
				now := f.clock.Now()
				if provider == Claude {
					f.enroll(t, Claude, second, claudeFile("claude-b-refresh-0", now.Add(8*time.Hour), now.Add(29*day)))
				} else {
					f.enroll(t, Codex, second, `{"auth_mode":"chatgpt","tokens":{"id_token":"id-1","access_token":"`+
						fakeJWT(t, map[string]any{"exp": now.Add(10 * day).Unix()})+`","refresh_token":"codex-refresh-1","account_id":"acct-2"}}`)
				}
				c.setup(t, first, second, now)
				check := func(when string, until time.Duration) {
					t.Helper()
					leases, err := f.broker.Issue(t.Context(), f.acct, devbox, now.Add(until))
					if err != nil {
						t.Fatal(err)
					}
					var active, listed []string
					for _, l := range leases {
						if l.Provider == provider {
							listed = append(listed, l.Login)
							if l.Active {
								active = append(active, l.Login)
							}
						}
					}
					if len(listed) != 2 || len(active) != 1 || active[0] != want {
						t.Fatalf("%s: active %v of %v, want %s", when, active, listed, want)
					}
					// a devbox's top-level Codex file is the first lease's
					if provider == Codex && listed[0] != want {
						t.Fatalf("%s: %s listed first, want %s", when, listed[0], want)
					}
				}
				check("first lease", 8*time.Hour)
				// Extending the leases keeps the starting login, whatever has been spent since.
				f.reading(t, provider, want, "7d", 99, now.Add(6*day), now.Add(time.Minute))
				check("extended", 9*time.Hour)
			})
		}
	}
}

// anotherAccount is f with an account and a clock of its own, and that account's devbox.
func (f *fixture) anotherAccount(t *testing.T) (another *fixture, devbox string) {
	t.Helper()
	g := *f
	g.reader = nil // the first account's
	g.clock = &clock{t: time.Now().UTC().Truncate(time.Second)}
	g.start = g.clock.Now()
	g.broker = &Broker{DB: f.broker.DB, Box: f.broker.Box, Endpoints: f.broker.Endpoints, Now: g.clock.Now, Logf: t.Logf, QuotaWait: f.broker.QuotaWait}
	if err := f.d.Owner.QueryRow(t.Context(), `INSERT INTO accounts (id, username, password_hash, role_name)
		SELECT max(id) + 1, 'case-' || max(id) + 1, '-', 'role_case_' || max(id) + 1 FROM accounts RETURNING id`).Scan(&g.acct); err != nil {
		t.Fatal(err)
	}
	devbox = fmt.Sprintf("devbox-of-%d", g.acct)
	if _, err := f.d.Owner.Exec(t.Context(), `INSERT INTO host_keys (host, account_id, key_hash, created_at) VALUES ($1, $2, md5($1), now())`, devbox, g.acct); err != nil {
		t.Fatal(err)
	}
	return &g, devbox
}

// A usage_pace read that stalls or fails never fails a lease, nor the transaction it is issued in:
// the devbox starts on the best login by headers alone.
func TestLeasesAreIssuedWithoutUsagePace(t *testing.T) {
	t.Parallel()
	const second = "second@example.com"
	for name, stall := range map[string]bool{"stall": true, "error": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			now := f.clock.Now()
			f.enroll(t, Claude, second, claudeFile("claude-b-refresh-0", now.Add(8*time.Hour), now.Add(29*24*time.Hour)))
			h, _ := json.Marshal(map[string]string{"anthropic-ratelimit-unified-7d-utilization": "0.35", "anthropic-ratelimit-unified-7d-reset": unix(now.Add(24 * time.Hour))})
			if _, err := f.d.Owner.Exec(t.Context(), `INSERT INTO gateway_login_state (login_id, account_id, last_headers, last_seen_at)
				SELECT id, account_id, $2, $3 FROM broker_provider_logins WHERE provider = 'claude' AND login = $1`, second, h, now); err != nil {
				t.Fatal(err)
			}
			tx, err := f.d.Owner.Begin(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(context.Background()) }()
			if _, err := tx.Exec(t.Context(), `LOCK TABLE usage_readings IN ACCESS EXCLUSIVE MODE`); err != nil {
				t.Fatal(err)
			}
			if stall {
				f.broker.QuotaWait = 50 * time.Millisecond
			} else {
				cfg := f.broker.DB.Config().Copy()
				cfg.ConnConfig.RuntimeParams["lock_timeout"] = "50"
				p, err := pgxpool.NewWithConfig(t.Context(), cfg)
				if err != nil {
					t.Fatal(err)
				}
				defer p.Close()
				f.broker.DB = p
			}
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			leases, err := f.broker.Issue(ctx, f.acct, "devbox-1", now.Add(8*time.Hour))
			if err != nil || len(leases) != 4 {
				t.Fatalf("%d leases: %v", len(leases), err)
			}
			for _, l := range leases {
				if l.Provider == Claude && l.Active != (l.Login == second) {
					t.Errorf("%s active %v, want only %s", l.Login, l.Active, second)
				}
			}
		})
	}
}

func TestPlanLimitInitialLease(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	if _, err := f.d.Owner.Exec(t.Context(), `INSERT INTO plan_fees(account_id,provider,login,currency,limit_pct)
 SELECT account_id,provider,login,'USD',30 FROM broker_provider_logins WHERE provider='antigravity';
 INSERT INTO usage_accounts(provider,account,first_seen,last_seen) SELECT provider,login,now(),now() FROM broker_provider_logins WHERE provider='antigravity';
 INSERT INTO usage_readings(provider,account,window_id,window_seconds,used_pct,resets_at,first_observed,last_observed)
 SELECT provider,login,'claude-gpt/5h',18000,30,now()+interval '1 hour',now(),now() FROM broker_provider_logins WHERE provider='antigravity'`); err != nil {
		t.Fatal(err)
	}
	check := func(want bool) {
		t.Helper()
		leases, err := f.broker.Issue(t.Context(), f.acct, "devbox-1", f.clock.Now().Add(time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		got := false
		for _, l := range leases {
			if l.Provider == Antigravity {
				got = true
			}
		}
		if got != want {
			t.Errorf("implicit lease present=%v, want %v", got, want)
		}
	}
	check(false)
	if _, err := f.d.Owner.Exec(t.Context(), "UPDATE plan_fees SET limit_pct=31"); err != nil {
		t.Fatal(err)
	}
	check(true)
	// Reissuing after a limit change must not leave the capped login first.
	if _, err := f.d.Owner.Exec(t.Context(), "UPDATE plan_fees SET limit_pct=30"); err != nil {
		t.Fatal(err)
	}
	syncs, err := f.broker.Sync(t.Context(), f.acct, "devbox-1")
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range syncs {
		if l.Provider == Antigravity && (!l.NoDefault || l.Active) {
			t.Error("sync promoted a capped lease")
		}
	}
	f.enrollFirst(t, "next@example.com", "z@example.com")
	leases, err := f.broker.Issue(t.Context(), f.acct, "devbox-1", f.clock.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range leases {
		if l.Provider == Antigravity {
			if l.Login != "z@example.com" {
				t.Errorf("default is %s", l.Login)
			}
			return
		}
	}
	t.Fatal("no alternative lease")
}
