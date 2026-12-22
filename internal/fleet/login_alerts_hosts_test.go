package fleet

import (
	"slices"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/usage"
)

// alertingHosts gives one account active-host and each of the named hosts, all with one broken
// login and one whose sign-in ends soon, and a broken and a soon-ending broker login.
func alertingHosts(t *testing.T, hosts ...string) (dbtest.DB, *Registry) {
	t.Helper()
	d := dbtest.New(t)
	r := New(d.Owner)
	now := time.Now().UTC().Truncate(time.Second)
	for _, host := range append([]string{"active-host"}, hosts...) {
		rep := full()
		rep.Name = host
		record(t, r, rep, now)
		soon := ada(true, week(1, now.Add(72*time.Hour)))
		soon.LoginExpiresAt, soon.AuthSource = now.Add(2*24*time.Hour), usage.AuthCswap
		broken := grace(false)
		broken.Error, broken.AuthSource = "cswap usage status: relogin_required", usage.AuthCswap
		recordUsage(t, r, host, claudeRead(now, soon, broken))
	}
	dbtest.Reader(t, d, "active-host") // makes the account
	for _, host := range hosts {
		execSQL(t, d, `INSERT INTO host_keys (host, account_id, key_hash, created_at)
			SELECT $1, account_id, md5($1), now() FROM host_keys WHERE host = 'active-host'`, host)
	}
	execSQL(t, d, `INSERT INTO broker_provider_logins (account_id, provider, login, status, sealed, last_error,
			access_expires_at, login_expires_at, enrolled_at, updated_at)
		SELECT account_id, 'claude', v.login, v.status, '', v.err, now() + interval '1 hour', now() + v.ends, now(), now()
		FROM host_keys, (VALUES ('broken@example.com', 'needs_enroll', 'refused', interval '20 days'),
			('soon@example.com', 'active', '', interval '2 days')) v(login, status, err, ends)
		WHERE host = 'active-host'`)
	return d, r
}

func execSQL(t *testing.T, d dbtest.DB, sql string, args ...any) {
	t.Helper()
	if _, err := d.Owner.Exec(ctx, sql, args...); err != nil {
		t.Fatal(err)
	}
}

// wantAlerts checks that exactly these hosts' logins alert, both kinds each, beside the broker's.
func wantAlerts(t *testing.T, d dbtest.DB, when string, hosts ...string) {
	t.Helper()
	want := []string{"broken broker claude broken@example.com", "expiring broker claude soon@example.com"}
	for _, h := range hosts {
		want = append(want, "broken "+h+" claude grace@example.com", "expiring "+h+" claude ada@example.com")
	}
	slices.Sort(want)
	got := alertsOn(t, d, "active-host")
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("%s:\n got %v\nwant %v", when, got, want)
	}
}

// An archived host's logins raise no alert, broken or expiring; the others' and the broker's still
// do, nothing the host reported is deleted, and unarchiving it brings its alerts back.
func TestAnArchivedHostRaisesNoLoginAlert(t *testing.T) {
	t.Parallel()
	d, r := alertingHosts(t, "archived-host")
	wantAlerts(t, d, "before", "active-host", "archived-host")
	if err := r.SetArchived(ctx, "archived-host", true, time.Now()); err != nil {
		t.Fatal(err)
	}
	wantAlerts(t, d, "archived", "active-host")
	var incidents, sources int
	if err := d.Owner.QueryRow(ctx, `SELECT (SELECT count(*) FROM login_incidents WHERE host = 'archived-host' AND resolved_at IS NULL),
		(SELECT count(*) FROM usage_sources WHERE host = 'archived-host' AND account <> '')`).Scan(&incidents, &sources); err != nil || incidents != 1 || sources != 2 {
		t.Fatalf("kept %d open incidents and %d logins: %v", incidents, sources, err)
	}
	if err := r.SetArchived(ctx, "archived-host", false, time.Now()); err != nil {
		t.Fatal(err)
	}
	wantAlerts(t, d, "unarchived", "active-host", "archived-host")
}

// A burst devbox whose teardown has begun, or that is gone, raises no login alert though it is not
// archived; one still in use (draining included: its runs are finishing) does.
func TestARetiredBurstDevboxRaisesNoLoginAlert(t *testing.T) {
	t.Parallel()
	d, _ := alertingHosts(t, "burst-devbox")
	execSQL(t, d, `UPDATE hosts SET ephemeral = true WHERE name = 'burst-devbox'`)
	execSQL(t, d, `INSERT INTO devbox_instances (account_id, host_name, provider, hourly_usd, hard_expires_at)
		SELECT account_id, host, 'fake', 1, now() + interval '1 hour' FROM host_keys WHERE host = 'burst-devbox'`)
	for _, c := range []struct {
		state  string
		alerts bool
	}{
		{"provisioning", true}, {"bootstrapping", true}, {"verifying", true}, {"ready", true}, {"draining", true},
		{"wiping", false}, {"deleting", false}, {"deleted", false}, {"failed", false},
	} {
		execSQL(t, d, `UPDATE devbox_instances SET state = $1 WHERE host_name = 'burst-devbox'`, c.state)
		if c.alerts {
			wantAlerts(t, d, c.state, "active-host", "burst-devbox")
		} else {
			wantAlerts(t, d, c.state, "active-host")
		}
	}

	// the host's own lifecycle says retired
	execSQL(t, d, `UPDATE devbox_instances SET state = 'ready' WHERE host_name = 'burst-devbox'`)
	execSQL(t, d, `UPDATE hosts SET lifecycle = 'retired' WHERE name = 'burst-devbox'`)
	wantAlerts(t, d, "lifecycle retired", "active-host")

	// a long-lived host later enrolled under a gone box's name is not that box
	execSQL(t, d, `UPDATE hosts SET lifecycle = 'ready', ephemeral = false WHERE name = 'burst-devbox'`)
	execSQL(t, d, `UPDATE devbox_instances SET state = 'failed' WHERE host_name = 'burst-devbox'`)
	wantAlerts(t, d, "name reused by a long-lived host", "active-host", "burst-devbox")
}
