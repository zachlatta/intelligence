package subbroker

import (
	"strconv"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
)

func TestLoginQuotas(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	now := time.Now().UTC().Truncate(time.Second)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := d.Owner.Exec(t.Context(), sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	exec(`INSERT INTO accounts (id, username, password_hash, role_name) VALUES (1, 'ann', 'x', 'role_ann') ON CONFLICT DO NOTHING`)
	for _, n := range []string{"cooling", "cooled", "unread"} {
		exec(`INSERT INTO broker_provider_logins (account_id, provider, login, sealed, access_expires_at, enrolled_at, updated_at) VALUES (1, 'claude', $1, '\x00', $2, $2, $2)`, n+"@example.com", now)
	}
	reset := now.Add(3 * time.Hour)
	headers := map[string]string{"anthropic-ratelimit-unified-5h-utilization": "0.25", "anthropic-ratelimit-unified-5h-reset": strconv.FormatInt(reset.Unix(), 10),
		"anthropic-ratelimit-unified-7d-utilization": "0.9", "anthropic-ratelimit-unified-7d-reset": strconv.FormatInt(reset.Unix(), 10)}
	for n, until := range map[string]time.Time{"cooling": now.Add(time.Hour), "cooled": now.Add(-time.Hour)} {
		exec(`INSERT INTO gateway_login_state (login_id, account_id, cooling_until, last_headers, last_seen_at) SELECT id, account_id, $2, $3, $4 FROM broker_provider_logins WHERE login = $1`,
			n+"@example.com", until, headers, now)
	}
	exec(`INSERT INTO usage_accounts (provider, account, first_seen, last_seen) VALUES ('claude', 'cooling@example.com', $1, $1)`, now)
	exec(`INSERT INTO usage_readings (provider, account, window_id, window_seconds, used_pct, resets_at, first_observed, last_observed)
		VALUES ('claude', 'cooling@example.com', '7d', 604800, 40, $1, $2, $2)`, reset, now.Add(-time.Hour))

	all, err := LoginQuotas(t.Context(), d.Owner, 1, "claude", now)
	if err != nil || len(all) != 3 {
		t.Fatalf("%+v, %v", all, err)
	}
	got := map[string]LoginQuota{}
	for _, l := range all {
		got[l.Login] = l
	}
	if l := got["cooling@example.com"]; !l.CoolingUntil.Equal(now.Add(time.Hour)) || len(l.Windows) != 2 ||
		l.Windows[0].ID != "7d" || l.Windows[0].UsedPct != 40 || !l.Windows[0].Stale || // the kept reading's own time, not the headers'
		l.Windows[1].ID != "5h" || l.Windows[1].UsedPct != 25 || l.Windows[1].Stale || !l.Windows[1].ResetsAt.Equal(reset) {
		t.Errorf("cooling: %+v", l)
	}
	if l := got["cooled@example.com"]; !l.CoolingUntil.IsZero() || len(l.Windows) != 2 || l.Windows[0].UsedPct != 90 {
		t.Errorf("cooled: %+v", l)
	}
	if l := got["unread@example.com"]; !l.CoolingUntil.IsZero() || len(l.Windows) != 0 || !l.Enabled || l.NeedsSignIn {
		t.Errorf("unread: %+v", l)
	}
	if other, err := LoginQuotas(t.Context(), d.Owner, 999, "claude", now); err != nil || len(other) != 0 {
		t.Errorf("another account's: %+v, %v", other, err)
	}

	exec(`INSERT INTO usage_readings(provider,account,window_id,window_seconds,used_pct,resets_at,first_observed,last_observed)
 VALUES ('claude','cooling@example.com','5h',18000,10,$1,$2,$2)`, reset, now.Add(-time.Minute))
	all, err = LoginQuotas(t.Context(), d.Owner, 1, "claude", now)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range all {
		if l.Login == "cooling@example.com" && (len(l.Windows) != 2 || l.Windows[1].UsedPct != 25) {
			t.Errorf("newer five-hour header ignored: %+v", l)
		}
	}

	// 15 minutes with no response from the provider: the headers are old, and a window that has reset says nothing
	all, err = LoginQuotas(t.Context(), d.Owner, 1, "claude", now.Add(4*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range all {
		for _, w := range l.Windows {
			if !w.Stale {
				t.Errorf("%s %+v is not stale", l.Login, w)
			}
		}
	}
}
