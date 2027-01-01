package gateway

import (
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/subbroker"
)

func TestPlanLimitWindowObservations(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"batch", "separate", "replay", "meter", "partial", "partial batch", "partial replay", "legacy partial", "invalid partial", "partial meter", "weekly cap", "empty", "lower", "reset", "expired", "late first byte"} {
		t.Run(mode, func(t *testing.T) {
			f := newPaceFixture(t, "claude")
			ctx := t.Context()
			if _, err := f.d.Owner.Exec(ctx, "INSERT INTO plan_fees(account_id,provider,login,currency,limit_pct) VALUES($1,'claude',$2,'USD',30)", f.acct, f.login("a")); err != nil {
				t.Fatal(err)
			}
			store := &DBStore{DB: f.pool(t)}
			seed := func(sql string, args ...any) {
				t.Helper()
				if _, err := f.d.Owner.Exec(ctx, sql, args...); err != nil {
					t.Fatal(err)
				}
			}
			seed("INSERT INTO host_keys(host,account_id,key_hash,created_at) VALUES('host-1',$1,'k',now())", f.acct)
			seed(`INSERT INTO hosts(name,last_seen,connected,providers) VALUES('host-1',now(),true,'[{"name":"claude","available":true,"models":[{"id":"claude-opus-5-5"}]}]')`)
			seed("INSERT INTO usage_sources(host,provider,account,ok,received_at,gateway) VALUES ('host-1','claude','',true,now(),true)")
			seed("INSERT INTO model_groups(account_id,name,token) VALUES ($1,'Example','example_model')", f.acct)
			seed("INSERT INTO usage_accounts(provider,account,first_seen,last_seen) VALUES('claude',$1,now(),now())", f.login("a"))
			seed("INSERT INTO model_group_members(account_id,group_id,position,provider,model,thinking,login,long_window) SELECT account_id,id,1,'claude','claude-opus-5-5','',$1,'7d' FROM model_groups", f.login("a"))
			now := f.clk.now()
			record := func(start, dur int, short, week string) Record {
				r := rec(f.id["a"], 1)
				r.StartedAt = now.Add(time.Duration(start) * time.Millisecond)
				r.AccountID = f.acct
				r.Host = f.key("probe").Host
				r.Duration = &dur
				r.Quota = map[string]string{}
				for id, used := range map[string]string{"5h": short, "7d": week} {
					if used != "" {
						key := "anthropic-ratelimit-unified-" + id + "-"
						r.Quota[key+"utilization"] = used
						r.Quota[key+"reset"] = strconv.FormatInt(now.Add(time.Hour).Unix(), 10)
					}
				}
				return r
			}
			write := func(rs ...Record) {
				t.Helper()
				if n, err := store.Write(ctx, rs); err != nil || n != 0 {
					t.Fatalf("write n=%d err=%v", n, err)
				}
			}
			replay := func(r Record) {
				t.Helper()
				recorder := Recorder{Store: store, SpoolDir: t.TempDir()}
				recorder.spool([]Record{r})
				if err := recorder.replay(ctx); err != nil {
					t.Fatal(err)
				}
			}
			check := func(short, week int, shortAt time.Time) {
				t.Helper()
				var used, weekly int
				var at *time.Time
				if err := f.d.Owner.QueryRow(ctx, `SELECT coalesce(max(used_pct) FILTER (WHERE window_id='5h'), -1),
    coalesce(max(used_pct) FILTER (WHERE window_id='7d'), -1),max(last_observed) FILTER (WHERE window_id='5h')
    FROM plan_windows($1) WHERE account=$2`, f.acct, f.login("a")).Scan(&used, &weekly, &at); err != nil {
					t.Fatal(err)
				}
				if used != short || weekly != week || short >= 0 && (at == nil || !at.Equal(shortAt)) {
					t.Errorf("5h=%d at %v, week=%d, want %d at %v and %d", used, at, weekly, short, shortAt, week)
				}
				live, err := subbroker.LoginQuotas(ctx, f.d.Owner, f.acct, "claude", now)
				if err != nil {
					t.Fatal(err)
				}
				if short >= 0 {
					var found bool
					for _, l := range live {
						if l.Login != f.login("a") {
							continue
						}
						for _, w := range l.Windows {
							if w.ID == "5h" && w.UsedPct == float64(short) && w.ObservedAt.Equal(shortAt) {
								found = true
							}
						}
					}
					if !found {
						t.Errorf("live quota missing 5h %d at %v: %+v", short, shortAt, live)
					}
				}
				var eligible bool
				var reason string
				allowed := short < 30 && week < 30
				if err := f.d.Owner.QueryRow(ctx, "SELECT eligible,reason FROM model_group_candidates WHERE host='host-1' AND login=$1", f.login("a")).Scan(&eligible, &reason); err != nil {
					t.Fatal(err)
				}
				if eligible != allowed {
					t.Errorf("eligible=%v reason=%q, want %v", eligible, reason, allowed)
				}
				up, err := f.router.Pick(ctx, f.key("probe"), f.id["b"])
				if !allowed && !errors.Is(err, ErrNoLogin) || allowed && (err != nil || up.LoginID != f.id["a"]) {
					t.Errorf("allowed=%v, served=%v, error=%v", allowed, up.LoginID == f.id["a"], err)
				}
			}
			old := record(-60000, 59500, "0.20", "0.20")
			capped := record(-2000, 1100, "0.30", "0.10")
			weekly := record(-600, 300, "", "0.10")
			short := record(-600, 300, "0.20", "")
			at := capped.StartedAt.Add(12 * time.Millisecond)
			switch mode {
			case "batch":
				write(capped, old)
			case "separate":
				write(capped)
				write(old)
			case "replay":
				write(capped)
				replay(old)
			case "meter":
				at = now.Add(-time.Second)
				f.reading(t, "a", window{"5h", 30, time.Hour}, at)
				write(old)
				check(30, 20, at)
				return
			case "partial":
				write(capped)
				write(weekly)
			case "legacy partial":
				seed("INSERT INTO gateway_login_state(login_id,account_id,last_headers,last_seen_at) VALUES ($1,$2,$3,$4)", capped.LoginID, f.acct, capped.Quota, at)
				write(weekly)
				replay(old)
			case "invalid partial":
				weekly.Quota["anthropic-ratelimit-unified-5h-utilization"] = "invalid"
				write(capped, weekly)
			case "partial meter":
				write(old)
				at = now.Add(-time.Second)
				f.reading(t, "a", window{"5h", 30, time.Hour}, at)
				write(weekly)
			case "partial batch":
				write(capped, weekly)
			case "partial replay":
				write(weekly)
				replay(capped)
			case "weekly cap":
				write(record(-2000, 1100, "0.10", "0.30"), short)
				check(20, 30, short.StartedAt.Add(12*time.Millisecond))
				return
			case "empty":
				write(capped)
				write(record(-600, 300, "", ""))
				var seen, headers time.Time
				if err := f.d.Owner.QueryRow(ctx, "SELECT last_seen_at,headers_at FROM gateway_login_state WHERE login_id=$1", capped.LoginID).Scan(&seen, &headers); err != nil || !headers.Equal(at) || !seen.Equal(now.Add(-300*time.Millisecond)) {
					t.Errorf("empty response: seen=%v headers=%v err=%v", seen, headers, err)
				}
			case "lower":
				write(capped)
				check(30, 10, at)
				write(short)
				check(20, 10, short.StartedAt.Add(12*time.Millisecond))
				return
			case "reset", "expired":
				capped.Quota["anthropic-ratelimit-unified-5h-reset"] = strconv.FormatInt(now.Add(-time.Second).Unix(), 10)
				write(capped)
				write(weekly)
				check(-1, 10, time.Time{})
				if mode == "reset" {
					write(short)
					check(20, 10, short.StartedAt.Add(12*time.Millisecond))
				}
				return
			case "late first byte":
				delay := 59000
				old.TTFB = &delay
				write(old, capped)
				check(20, 20, now.Add(-time.Second))
				return
			}
			check(30, 10, at)
		})
	}
}

func TestCodexQuotaWindowsSurviveSlotChanges(t *testing.T) {
	t.Parallel()
	f := newPaceFixture(t, "codex")
	ctx := t.Context()
	now := f.clk.now()
	record := func(age time.Duration, slot, minutes, used string) Record {
		pre := "x-codex-" + slot + "-"
		r := codexRecord(f.id["a"], now.Add(-age), map[string]string{
			pre + "used-percent": used, pre + "window-minutes": minutes, pre + "reset-at": strconv.FormatInt(now.Add(time.Hour).Unix(), 10),
		})
		r.AccountID = f.acct
		return r
	}
	store := &DBStore{DB: f.pool(t)}
	short := record(3*time.Second, "primary", "300", "30")
	week := record(2*time.Second, "primary", "10080", "10")
	older := record(time.Minute, "secondary", "300", "20")
	dur := 59900
	older.Duration = &dur
	write := func(rs ...Record) {
		t.Helper()
		if n, err := store.Write(ctx, rs); n != 0 || err != nil {
			t.Fatalf("dropped %d, %v", n, err)
		}
	}
	check := func(want float64, at time.Time) {
		t.Helper()
		var used, weekly float64
		var seen time.Time
		if err := f.d.Owner.QueryRow(ctx, `SELECT max(used_pct) FILTER(WHERE window_id='5h'),max(used_pct) FILTER(WHERE window_id='7d'),max(last_observed) FILTER(WHERE window_id='5h') FROM usage_current WHERE account=$1`, f.login("a")).Scan(&used, &weekly, &seen); err != nil || used != want || weekly != 10 || !seen.Equal(at) {
			t.Errorf("5h=%v at %v, week=%v, err=%v", used, seen, weekly, err)
		}
	}
	write(short, week, older)
	check(30, short.StartedAt.Add(40*time.Millisecond))
	newer := record(time.Second, "secondary", "300", "5")
	write(newer)
	check(5, newer.StartedAt.Add(40*time.Millisecond))
}
