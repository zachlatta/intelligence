package db_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/dbtest"
)

// candidateRow is what the stale-meter tests read of a model_group_candidates row.
type candidateRow struct {
	Host, Login, Reason string
	Eligible            bool
	Score               *float64
}

func candidateRows(t *testing.T, tx pgx.Tx) []candidateRow {
	t.Helper()
	rows, err := tx.Query(ctx, `SELECT host, login, reason, eligible, score FROM model_group_candidates
		ORDER BY eligible DESC, score DESC NULLS LAST, position, host`)
	if err != nil {
		t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowToStructByPos[candidateRow])
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// frozen is an owner transaction on a clean database, rolled back at the test's end: now() stands
// still in it, so readings can sit exactly on a boundary.
func frozen(t *testing.T) (pgx.Tx, func(q string, args ...any)) {
	t.Helper()
	d := dbtest.New(t)
	twoAccounts(t, d)
	tx, err := d.Owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tx.Rollback(ctx) }) //nolint:errcheck
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := tx.Exec(ctx, q, args...); err != nil {
			t.Fatalf("%v\n%s", err, q)
		}
	}
	exec(`INSERT INTO model_groups(account_id,name,token) VALUES (1,'Example','example_model')`)
	exec(`UPDATE hosts SET connected=true, providers='[{"name":"claude","available":true,"models":[{"id":"claude-opus-5-5"},{"id":"claude-fable-5-2"}]}]'
		WHERE name='ann-host'`)
	exec(`INSERT INTO usage_sources(host,provider,account,ok,received_at,gateway) VALUES ('ann-host','claude','',true,now(),true)`)
	return tx, exec
}

const freshReason, fallbackReason, staleReason = "", "Stale meter fallback", "Meter unknown or stale"

// A login whose meter went quiet is offered, last, on its last reading for up to 2 hours: only when
// every window that limits the model was well over the reserve and has not reset since, and nothing
// says the login is broken or cooling.
func TestStaleMeterFallback(t *testing.T) {
	t.Parallel()
	tx, exec := frozen(t)
	exec(`INSERT INTO host_keys(host,account_id,key_hash,created_at) VALUES ('ann-other',1,'k',now())`)
	exec(`INSERT INTO hosts(name,last_seen) VALUES ('ann-other',now())`)

	type window struct {
		id         string
		used       float64
		age, reset string // reset "" is unknown
	}
	week := func(used float64, age string) window { return window{"7d", used, age, "3 days"} }
	short := func(used float64, age string) window { return window{"5h", used, age, "1 hour"} }
	poolWeek := func(used float64) []window {
		return []window{{"pool/5h", 20, "1 hour", "1 hour"}, {"pool/7d", used, "1 minute", "3 days"}}
	}
	cases := []struct {
		name    string
		windows []window
		fable   bool
		pool    bool   // the member's own window is pool/5h
		also    string // SQL about login $1
		want    string
	}{
		{name: "fresh at exactly 15 minutes", windows: []window{week(20, "15 minutes")}, want: freshReason},
		{name: "stale just past 15 minutes", windows: []window{week(20, "15 minutes 1 second")}, want: fallbackReason},
		{name: "exactly 2 hours", windows: []window{week(20, "2 hours")}, want: fallbackReason},
		{name: "past 2 hours", windows: []window{week(20, "2 hours 1 second")}, want: staleReason},
		{name: "exactly at the threshold", windows: []window{week(85, "1 hour")}, want: staleReason},
		{name: "just over the threshold", windows: []window{week(84.5, "1 hour")}, want: fallbackReason},
		{name: "low but fresh", windows: []window{week(90, "1 minute")}, want: freshReason},
		{name: "reset as of now", windows: []window{{"7d", 20, "1 hour", "0"}}, want: staleReason},
		{name: "reset passed", windows: []window{{"7d", 20, "1 hour", "-10 minutes"}}, want: staleReason},
		{name: "reset ahead by a second", windows: []window{{"7d", 20, "1 hour", "1 second"}}, want: fallbackReason},
		{name: "reset unknown", windows: []window{{"7d", 20, "1 hour", ""}}, want: staleReason},
		{name: "never observed", want: staleReason},

		{name: "both windows quiet", windows: []window{week(20, "1 hour"), short(20, "1 hour")}, want: fallbackReason},
		{name: "only the short window quiet", windows: []window{week(20, "1 minute"), short(20, "1 hour")}, want: fallbackReason},
		{name: "short window quiet and low", windows: []window{week(20, "1 hour"), short(85, "1 hour")}, want: staleReason},
		{name: "short window quiet and low, week fresh", windows: []window{week(20, "1 minute"), short(85, "1 hour")}, want: "Short-window quota unavailable"},
		{name: "short window quiet too long", windows: []window{week(20, "1 minute"), short(20, "3 hours")}, want: "Short-window quota unavailable"},
		{name: "short window reset since", windows: []window{week(20, "1 hour"), {"5h", 20, "1 hour", "-1 minute"}}, want: staleReason},
		{name: "week quiet, short window fresh and low", windows: []window{week(20, "1 hour"), short(90, "1 minute")}, want: staleReason},
		{name: "both fresh, short window low", windows: []window{week(20, "1 minute"), short(90, "1 minute")}, want: freshReason},
		{name: "another pool's window does not count", windows: []window{week(20, "1 hour"), {"pool/5h", 99, "9 hours", "1 hour"}}, want: fallbackReason},

		{name: "fable: shared week quiet", fable: true, windows: []window{week(20, "1 hour"), {"fable/7d", 20, "1 minute", "3 days"}}, want: fallbackReason},
		{name: "fable: shared week quiet and low", fable: true, windows: []window{week(86, "1 hour"), {"fable/7d", 20, "1 minute", "3 days"}},
			want: "Fable or shared weekly meter unknown or stale"},
		{name: "fable: own week quiet too long", fable: true, windows: []window{week(20, "1 minute"), {"fable/7d", 20, "3 hours", "3 days"}}, want: staleReason},
		{name: "fable: shared week never read", fable: true, windows: []window{{"fable/7d", 20, "1 hour", "3 days"}},
			want: "Fable or shared weekly meter unknown or stale"},

		{name: "cooling", windows: []window{week(20, "1 hour")}, want: staleReason,
			also: `INSERT INTO gateway_login_state(login_id,account_id,cooling_until) SELECT id,account_id,now()+interval '1 minute' FROM broker_provider_logins WHERE login=$1`},
		{name: "cooled", windows: []window{week(20, "1 hour")}, want: fallbackReason,
			also: `INSERT INTO gateway_login_state(login_id,account_id,cooling_until) SELECT id,account_id,now() FROM broker_provider_logins WHERE login=$1`},
		// The member's own window is the pool's 5 hours, so only a hold of the group says its week is used up.
		{name: "group's week used up, not held", windows: poolWeek(100), pool: true, want: fallbackReason},
		{name: "group held", windows: poolWeek(100), pool: true, want: staleReason,
			also: `INSERT INTO gateway_login_holds(login_id,account_id,scope,name,held_until,source,window_id) SELECT id,account_id,'group','pool',now()+interval '1 hour','meter','pool/7d' FROM broker_provider_logins WHERE login=$1`},
		{name: "group's hold no longer confirmed", windows: poolWeek(60), pool: true, want: fallbackReason,
			also: `INSERT INTO gateway_login_holds(login_id,account_id,scope,name,held_until,source,window_id) SELECT id,account_id,'group','pool',now()+interval '1 hour','meter','pool/7d' FROM broker_provider_logins WHERE login=$1`},
		{name: "group's hold over", windows: poolWeek(100), pool: true, want: fallbackReason,
			also: `INSERT INTO gateway_login_holds(login_id,account_id,scope,name,held_until,source,window_id) SELECT id,account_id,'group','pool',now(),'meter','pool/7d' FROM broker_provider_logins WHERE login=$1`},
		{name: "another group held", windows: poolWeek(100), pool: true, want: fallbackReason,
			also: `INSERT INTO gateway_login_holds(login_id,account_id,scope,name,held_until,source,window_id) SELECT id,account_id,'group','other',now()+interval '1 hour','meter','pool/7d' FROM broker_provider_logins WHERE login=$1`},
		{name: "only a model of the group held", windows: poolWeek(100), pool: true, want: fallbackReason,
			also: `INSERT INTO gateway_login_holds(login_id,account_id,scope,name,held_until,source,window_id) SELECT id,account_id,'model','claude-opus-5-5',now()+interval '1 hour','upstream','' FROM broker_provider_logins WHERE login=$1`},
		{name: "needs a new sign-in", windows: []window{week(20, "1 hour")}, want: "Login broken",
			also: `UPDATE broker_provider_logins SET status='needs_enroll' WHERE login=$1`},
		{name: "refresh failing", windows: []window{week(20, "1 hour")}, want: staleReason,
			also: `UPDATE broker_provider_logins SET status='refresh_failing' WHERE login=$1`},
		{name: "refresh failing, meter fresh", windows: []window{week(20, "1 minute")}, want: freshReason,
			also: `UPDATE broker_provider_logins SET status='refresh_failing' WHERE login=$1`},
		{name: "sign-in ended", windows: []window{week(20, "1 hour")}, want: staleReason,
			also: `UPDATE broker_provider_logins SET login_expires_at=now() WHERE login=$1`},
		{name: "incident here", windows: []window{week(20, "1 hour")}, want: "Login broken",
			also: `INSERT INTO login_incidents(host,provider,login,reason,source,opened_at,last_seen_at) VALUES ('ann-host','claude',$1,'login_expired','meter',now(),now())`},
		{name: "incident on another of the account's hosts", windows: []window{week(20, "1 hour")}, want: staleReason,
			also: `INSERT INTO login_incidents(host,provider,login,reason,source,opened_at,last_seen_at) VALUES ('ann-other','claude',$1,'login_expired','meter',now(),now())`},
		{name: "incident on another account's host", windows: []window{week(20, "1 hour")}, want: fallbackReason,
			also: `INSERT INTO login_incidents(host,provider,login,reason,source,opened_at,last_seen_at) VALUES ('bob-host','claude',$1,'login_expired','meter',now(),now())`},
		{name: "incident over", windows: []window{week(20, "1 hour")}, want: fallbackReason,
			also: `INSERT INTO login_incidents(host,provider,login,reason,source,opened_at,last_seen_at,resolved_at,resolved_by) VALUES ('ann-host','claude',$1,'login_expired','meter',now(),now(),now(),'reading')`},
	}
	names := map[string]int{}
	for i, c := range cases {
		login := fmt.Sprintf("case-%d@example.com", i)
		names[login] = i
		exec(`INSERT INTO usage_accounts(provider,account,first_seen,last_seen) VALUES ('claude',$1,now(),now())`, login)
		exec(`INSERT INTO broker_provider_logins(account_id,provider,login,sealed,status,enabled,access_expires_at,enrolled_at,updated_at)
			VALUES (1,'claude',$1,'\x00','active',true,now()+interval '1 hour',now(),now())`, login)
		model, long := "claude-opus-5-5", "7d"
		if c.fable {
			model, long = "claude-fable-5-2", "fable/7d"
		}
		if c.pool {
			long = "pool/5h"
		}
		exec(`INSERT INTO model_group_members(account_id,group_id,position,provider,model,thinking,login,long_window)
			SELECT 1,id,$1,'claude',$2,'',$3,$4 FROM model_groups`, i, model, login, long)
		for _, w := range c.windows {
			seconds := 604800
			if w.id == "5h" || w.id == "pool/5h" {
				seconds = 18000
			}
			exec(`INSERT INTO usage_readings(provider,account,window_id,window_seconds,used_pct,resets_at,first_observed,last_observed)
				VALUES ('claude',$1,$2,$3,$4,now()+nullif($5,'')::interval,now()-$6::interval,now()-$6::interval)`,
				login, w.id, seconds, w.used, w.reset, w.age)
		}
		if c.also != "" {
			exec(c.also, login)
		}
	}
	seen, fallbacks := 0, 0
	for _, r := range candidateRows(t, tx) {
		i, ok := names[r.Login]
		if !ok || r.Host != "ann-host" {
			continue
		}
		seen++
		c := cases[i]
		if r.Reason != c.want || r.Eligible != (c.want == freshReason || c.want == fallbackReason) {
			t.Errorf("%s: eligible=%t reason=%q, want reason %q", c.name, r.Eligible, r.Reason, c.want)
		}
		switch {
		case r.Reason == fallbackReason:
			fallbacks++
		case r.Eligible && fallbacks > 0:
			t.Errorf("%s: fresh, but ranked after a stale-meter fallback", c.name)
		}
	}
	if seen != len(cases) || fallbacks == 0 {
		t.Fatalf("saw %d candidates (%d fallbacks), want %d", seen, fallbacks, len(cases))
	}
	// Plans still sees the plain 15-minute flag.
	var stale bool
	if err := tx.QueryRow(ctx, `SELECT stale FROM usage_current WHERE account='case-1@example.com'`).Scan(&stale); err != nil || !stale {
		t.Fatalf("usage_current.stale = %t, %v", stale, err)
	}
}

// The worst fresh candidate (all but at the reserve, its reset a whole window away) still ranks
// ahead of the best stale one (untouched quota about to reset).
func TestStaleMeterFallbackRanksBelowTheWorstFreshCandidate(t *testing.T) {
	t.Parallel()
	tx, exec := frozen(t)
	for i, l := range []struct {
		login, age, reset string
		used              float64
	}{{"stale@example.com", "16 minutes", "1 minute", 0}, {"fresh@example.com", "0", "7 days", 94.9}} {
		exec(`INSERT INTO usage_accounts(provider,account,first_seen,last_seen) VALUES ('claude',$1,now(),now())`, l.login)
		exec(`INSERT INTO broker_provider_logins(account_id,provider,login,sealed,status,enabled,access_expires_at,enrolled_at,updated_at)
			VALUES (1,'claude',$1,'\x00','active',true,now()+interval '1 hour',now(),now())`, l.login)
		exec(`INSERT INTO model_group_members(account_id,group_id,position,provider,model,thinking,login,long_window)
			SELECT 1,id,$1,'claude','claude-opus-5-5','',$2,'7d' FROM model_groups`, i, l.login)
		exec(`INSERT INTO usage_readings(provider,account,window_id,window_seconds,used_pct,resets_at,first_observed,last_observed)
			VALUES ('claude',$1,'7d',604800,$2,now()+$3::interval,now()-$4::interval,now()-$4::interval)`, l.login, l.used, l.reset, l.age)
	}
	got := candidateRows(t, tx)
	if len(got) != 2 || !got[0].Eligible || !got[1].Eligible || got[0].Login != "fresh@example.com" || got[1].Reason != fallbackReason {
		t.Fatalf("ranking: %+v", got)
	}
	// Spend the old reading cannot show is charged for as long as the reading may be used.
	exec(`UPDATE usage_readings SET last_observed=now()-interval '115 minutes', first_observed=now()-interval '115 minutes', used_pct=84 WHERE account='stale@example.com'`)
	exec(`INSERT INTO workflow_model_suggestions(account_id,group_id,token,revision,provider,login,long_window,snapshot,message,created_at,requested_by)
		SELECT 1,id,token,1,'claude','stale@example.com','7d','{}','',now()-interval '110 minutes','session' FROM model_groups, generate_series(1,22)`)
	for _, r := range candidateRows(t, tx) {
		if r.Login == "stale@example.com" && r.Reason != "Quota reserved for recent suggestions" {
			t.Fatalf("22 suggestions since the last reading: eligible=%t reason=%q", r.Eligible, r.Reason)
		}
	}
}

// A fallback charges each window that limits the model, at its own rate, for every suggestion made
// since that window's own reading, whichever host or model it was for. It ends once any of them is
// down to the reserve, and says when the oldest of those windows was read.
func TestStaleMeterFallbackChargesEachWindow(t *testing.T) {
	t.Parallel()
	const reserved = "Quota reserved for recent suggestions"
	type window struct {
		id       string
		used, at int // percent, minutes ago
	}
	for _, c := range []struct {
		name, model string
		windows     []window
		spent       string // the long_window of the suggestions
		n, at       int    // how many, minutes ago
		want        string
		read        int // minutes ago, as last_observed says
	}{
		{"short stale, week fresh: over the reserve", "", []window{{"7d", 20, 1}, {"5h", 83, 110}}, "7d", 5, 30, fallbackReason, 110},
		{"short stale, week fresh: at the reserve", "", []window{{"7d", 20, 1}, {"5h", 83, 110}}, "7d", 6, 30, reserved, 110},
		{"short stale, week fresh: far past it", "", []window{{"7d", 20, 1}, {"5h", 83, 110}}, "7d", 190, 30, reserved, 110},
		{"both stale: the short window goes first", "", []window{{"7d", 20, 110}, {"5h", 83, 100}}, "7d", 6, 30, reserved, 110},
		{"both stale: over the reserve", "", []window{{"7d", 20, 110}, {"5h", 83, 100}}, "7d", 5, 30, fallbackReason, 110},
		{"both stale: the week goes first", "", []window{{"7d", 84, 110}, {"5h", 0, 20}}, "7d", 22, 30, reserved, 110},
		{"week stale, short fresh: over the reserve", "", []window{{"7d", 84, 110}, {"5h", 0, 1}}, "7d", 21, 30, fallbackReason, 110},
		{"week stale, short fresh: at the reserve", "", []window{{"7d", 84, 110}, {"5h", 0, 1}}, "7d", 22, 30, reserved, 110},
		{"week stale, short fresh and spent since", "", []window{{"7d", 20, 110}, {"5h", 83, 10}}, "7d", 6, 5, reserved, 110},
		{"made before the short window's reading", "", []window{{"7d", 20, 1}, {"5h", 83, 20}}, "7d", 40, 30, fallbackReason, 20},
		{"another model of the login", "", []window{{"7d", 20, 1}, {"5h", 83, 110}}, "fable/7d", 6, 30, reserved, 110},
		{"another pool of the login", "", []window{{"a/7d", 20, 1}, {"a/5h", 83, 110}}, "b/7d", 40, 30, fallbackReason, 110},
		{"the model's own pool", "", []window{{"a/7d", 20, 1}, {"a/5h", 83, 110}}, "a/7d", 6, 30, reserved, 110},
		{"fable: the shared week", "claude-fable-5-2", []window{{"fable/7d", 0, 1}, {"7d", 84, 110}}, "7d", 22, 30, reserved, 110},
		{"length unknown: over the reserve", "", []window{{"7d", 20, 1}, {"null", 83, 110}}, "7d", 5, 30, fallbackReason, 110},
		{"length unknown: at the reserve", "", []window{{"7d", 20, 1}, {"null", 83, 110}}, "7d", 6, 30, reserved, 110},
		{"length zero: over the reserve", "", []window{{"7d", 20, 1}, {"zero", 83, 110}}, "7d", 5, 30, fallbackReason, 110},
		{"length zero: at the reserve", "", []window{{"7d", 20, 1}, {"zero", 83, 110}}, "7d", 6, 30, reserved, 110},
		{"all fresh: only the long window is charged", "", []window{{"7d", 20, 10}, {"5h", 83, 10}}, "7d", 40, 5, freshReason, 10},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			tx, exec := frozen(t)
			model := c.model
			if model == "" {
				model = "claude-opus-5-5"
			}
			const login = "user@example.com"
			exec(`INSERT INTO usage_accounts(provider,account,first_seen,last_seen) VALUES ('claude',$1,now(),now())`, login)
			exec(`INSERT INTO broker_provider_logins(account_id,provider,login,sealed,status,enabled,access_expires_at,enrolled_at,updated_at)
				VALUES (1,'claude',$1,'\x00','active',true,now()+interval '1 hour',now(),now())`, login)
			exec(`INSERT INTO model_group_members(account_id,group_id,position,provider,model,thinking,login,long_window)
				SELECT 1,id,0,'claude',$1,'',$2,$3 FROM model_groups`, model, login, c.windows[0].id)
			for _, w := range c.windows {
				var seconds any = 604800
				switch {
				case strings.HasSuffix(w.id, "5h"):
					seconds = 18000
				case w.id == "null":
					seconds = nil
				case w.id == "zero":
					seconds = 0
				}
				exec(`INSERT INTO usage_readings(provider,account,window_id,window_seconds,used_pct,resets_at,first_observed,last_observed)
					VALUES ('claude',$1,$2,$3,$4,now()+interval '1 hour',now()-make_interval(mins=>$5),now()-make_interval(mins=>$5))`, login, w.id, seconds, w.used, w.at)
			}
			exec(`INSERT INTO workflow_model_suggestions(account_id,group_id,token,revision,provider,login,long_window,snapshot,message,created_at,requested_by,host)
				SELECT 1,id,token,1,'claude',$1,$2,'{}','',now()-make_interval(mins=>$3),'session','elsewhere' FROM model_groups, generate_series(1,$4::int)`, login, c.spent, c.at, c.n)
			var reason string
			var eligible bool
			var read int
			if err := tx.QueryRow(ctx, `SELECT reason, eligible, (extract(epoch FROM now()-last_observed)/60)::int FROM model_group_candidates WHERE host='ann-host'`).
				Scan(&reason, &eligible, &read); err != nil {
				t.Fatal(err)
			}
			if reason != c.want || eligible != (c.want != reserved) || read != c.read {
				t.Fatalf("eligible=%t reason=%q read %d min ago, want reason %q read %d min ago", eligible, reason, read, c.want, c.read)
			}
		})
	}
}

// An incident whose login is not known may be of any login of its provider: it ends the provider's
// fallbacks on every host of the account, and no fresh candidate.
func TestStaleMeterFallbackStopsForAnIncidentOfAnUnknownLogin(t *testing.T) {
	t.Parallel()
	tx, exec := frozen(t)
	exec(`INSERT INTO host_keys(host,account_id,key_hash,created_at) VALUES ('ann-other',1,'k',now())`)
	exec(`INSERT INTO hosts(name,last_seen) VALUES ('ann-other',now())`)
	for i, l := range []struct{ login, age string }{{"quiet@example.com", "1 hour"}, {"fresh@example.com", "1 minute"}} {
		exec(`INSERT INTO usage_accounts(provider,account,first_seen,last_seen) VALUES ('claude',$1,now(),now())`, l.login)
		exec(`INSERT INTO broker_provider_logins(account_id,provider,login,sealed,status,enabled,access_expires_at,enrolled_at,updated_at)
			VALUES (1,'claude',$1,'\x00','active',true,now()+interval '1 hour',now(),now())`, l.login)
		exec(`INSERT INTO model_group_members(account_id,group_id,position,provider,model,thinking,login,long_window)
			SELECT 1,id,$1,'claude','claude-opus-5-5','',$2,'7d' FROM model_groups`, i, l.login)
		exec(`INSERT INTO usage_readings(provider,account,window_id,window_seconds,used_pct,resets_at,first_observed,last_observed)
			VALUES ('claude',$1,'7d',604800,20,now()+interval '3 days',now()-$2::interval,now()-$2::interval)`, l.login, l.age)
	}
	reasons := func() map[string]string {
		out := map[string]string{}
		for _, r := range candidateRows(t, tx) {
			if r.Host == "ann-host" {
				out[r.Login] = r.Reason
			}
		}
		return out
	}
	incident := func(host, provider string) {
		exec(`INSERT INTO login_incidents(host,provider,login,reason,source,opened_at,last_seen_at) VALUES ($1,$2,'','login_expired','transcript',now(),now())`, host, provider)
	}
	incident("bob-host", "claude")
	incident("ann-other", "codex")
	if got := reasons(); got["quiet@example.com"] != fallbackReason {
		t.Fatalf("another account's or provider's incident: %v", got)
	}
	incident("ann-other", "claude")
	if got := reasons(); got["quiet@example.com"] != staleReason || got["fresh@example.com"] != freshReason {
		t.Fatalf("an incident of an unknown login: %v", got)
	}
}

// The fallback's threshold follows the reserve up, and never drops to 15 percent or less.
func TestStaleMeterFallbackThresholdFollowsTheReserve(t *testing.T) {
	t.Parallel()
	tx, exec := frozen(t)
	left := map[string]float64{"15@example.com": 85, "16@example.com": 84, "30@example.com": 70, "31@example.com": 69}
	for login, used := range left {
		exec(`INSERT INTO usage_accounts(provider,account,first_seen,last_seen) VALUES ('claude',$1,now(),now())`, login)
		exec(`INSERT INTO broker_provider_logins(account_id,provider,login,sealed,status,enabled,access_expires_at,enrolled_at,updated_at)
			VALUES (1,'claude',$1,'\x00','active',true,now()+interval '1 hour',now(),now())`, login)
		exec(`INSERT INTO model_group_members(account_id,group_id,position,provider,model,thinking,login,long_window)
			SELECT 1,id,$1,'claude','claude-opus-5-5','',$2,'7d' FROM model_groups`, int(used), login)
		exec(`INSERT INTO usage_readings(provider,account,window_id,window_seconds,used_pct,resets_at,first_observed,last_observed)
			VALUES ('claude',$1,'7d',604800,$2,now()+interval '3 days',now()-interval '1 hour',now()-interval '1 hour')`, login, used)
	}
	for _, c := range []struct {
		reserve string
		want    []string
	}{
		{"5", []string{"16@example.com", "30@example.com", "31@example.com"}},
		{"20", []string{"31@example.com"}},
		{"0", []string{"16@example.com", "30@example.com", "31@example.com"}},
	} {
		exec(`CREATE OR REPLACE FUNCTION model_group_reserve_pct() RETURNS double precision LANGUAGE sql IMMUTABLE PARALLEL SAFE AS 'SELECT ` + c.reserve + `::double precision'`)
		var got []string
		for _, r := range candidateRows(t, tx) {
			if r.Eligible {
				got = append(got, r.Login)
			}
		}
		slices.Sort(got)
		if !slices.Equal(got, c.want) {
			t.Errorf("reserve %s: eligible %v, want %v", c.reserve, got, c.want)
		}
	}
}

// How late a connected gateway-routed host's usage read is does not matter to an enabled, active
// broker login, which the gateway uses and meters itself. Everything else keeps the 15 minutes.
func TestLateUsageReadKeepsBrokerLoginsOnConnectedGatewayHosts(t *testing.T) {
	t.Parallel()
	tx, exec := frozen(t)
	exec(`DELETE FROM usage_sources WHERE host='ann-host'`)
	for i, l := range []string{"active", "off", "failing", "enroll", "quiet", "own"} {
		login := l + "@example.com"
		exec(`INSERT INTO usage_accounts(provider,account,first_seen,last_seen) VALUES ('claude',$1,now(),now())`, login)
		exec(`INSERT INTO model_group_members(account_id,group_id,position,provider,model,thinking,login,long_window)
			SELECT 1,id,$1,'claude','claude-opus-5-5','',$2,'7d' FROM model_groups`, i, login)
		age := "1 minute"
		if l == "quiet" {
			age = "3 hours"
		}
		exec(`INSERT INTO usage_readings(provider,account,window_id,window_seconds,used_pct,resets_at,first_observed,last_observed)
			VALUES ('claude',$1,'7d',604800,20,now()+interval '3 days',now()-$2::interval,now()-$2::interval)`, login, age)
		if l == "own" { // a sign-in of the host's, which the broker does not hold
			continue
		}
		status := map[string]string{"failing": "refresh_failing", "enroll": "needs_enroll"}[l]
		if status == "" {
			status = "active"
		}
		exec(`INSERT INTO broker_provider_logins(account_id,provider,login,sealed,status,enabled,access_expires_at,enrolled_at,updated_at)
			VALUES (1,'claude',$1,'\x00',$2,$3,now()+interval '1 hour',now(),now())`, login, status, l != "off")
	}
	hosts := []struct {
		name          string
		connected, ok bool
		gateway       bool
		age           string
	}{
		{"late", true, true, true, "3 hours"},
		{"gone", false, true, true, "15 minutes 1 second"},
		{"gone-just-now", false, true, true, "10 minutes"},
		{"late-direct", true, true, false, "3 hours"},
		{"late-failed", true, false, true, "3 hours"},
	}
	for _, h := range hosts {
		exec(`INSERT INTO host_keys(host,account_id,key_hash,created_at) VALUES ($1,1,$1,now())`, h.name)
		exec(`INSERT INTO hosts(name,last_seen,connected,providers) SELECT $1,now(),$2,providers FROM hosts WHERE name='ann-host'`, h.name, h.connected)
		exec(`INSERT INTO usage_sources(host,provider,account,ok,received_at,gateway) VALUES ($1,'claude','',$2,now()-$3::interval,$4)`, h.name, h.ok, h.age, h.gateway)
		exec(`INSERT INTO usage_sources(host,provider,account,ok,received_at) VALUES ($1,'claude','own@example.com',true,now()-$2::interval)`, h.name, h.age)
		exec(`INSERT INTO usage_active(host,provider,account,since,until) VALUES ($1,'claude','own@example.com',now()-interval '1 day',now()-$2::interval)`, h.name, h.age)
	}
	const inactive = "Inactive login"
	want := map[string]map[string]string{
		"late":          {"active": "", "off": inactive, "failing": inactive, "enroll": inactive, "quiet": staleReason, "own": inactive},
		"gone":          {"active": inactive, "off": inactive, "failing": inactive, "enroll": inactive, "quiet": inactive, "own": inactive},
		"gone-just-now": {"active": "", "off": inactive, "failing": "", "enroll": "Login broken", "quiet": staleReason, "own": ""},
		"late-direct":   {"active": inactive, "off": inactive, "failing": inactive, "enroll": inactive, "quiet": inactive, "own": inactive},
		"late-failed":   {"active": inactive, "off": inactive, "failing": inactive, "enroll": inactive, "quiet": inactive, "own": inactive},
	}
	seen := 0
	for _, r := range candidateRows(t, tx) {
		reasons, ok := want[r.Host]
		if !ok {
			continue
		}
		seen++
		login := r.Login[:len(r.Login)-len("@example.com")]
		if r.Reason != reasons[login] || r.Eligible != (r.Reason == "") {
			t.Errorf("%s on %s: eligible=%t reason=%q, want %q", login, r.Host, r.Eligible, r.Reason, reasons[login])
		}
	}
	if seen != 6*len(hosts) {
		t.Fatalf("saw %d candidates, want %d", seen, 6*len(hosts))
	}
}

// Server versions before and after a migration of model_group_candidates run side by side, and both
// read it by name, by position and as JSON: its columns keep their names, types and order.
func TestModelGroupCandidatesColumnsAreFixed(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	rows, err := d.Owner.Query(ctx, `SELECT attname || ' ' || format_type(atttypid, atttypmod) FROM pg_attribute
		WHERE attrelid='model_group_candidates'::regclass AND attnum > 0 AND NOT attisdropped ORDER BY attnum`)
	if err != nil {
		t.Fatal(err)
	}
	got, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"id bigint", "account_id bigint", "group_id uuid", "position integer", "provider text", "model text",
		"thinking text", "login text", "long_window text", "eligible_until timestamp with time zone",
		"enabled boolean", "penalty numeric", "token text", "group_name text", "revision integer", "host text",
		"remaining_pct double precision", "last_observed timestamp with time zone",
		"resets_at timestamp with time zone", "expected_remaining_pct numeric", "score double precision",
		"host_auth_status text", "reason text", "eligible boolean", "needs_switch boolean",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("columns:\n got %q\nwant %q", got, want)
	}
}
