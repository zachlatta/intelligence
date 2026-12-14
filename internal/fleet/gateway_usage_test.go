package fleet

import (
	"slices"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/usage"
)

func alertsOn(t *testing.T, d dbtest.DB, host string) []string {
	t.Helper()
	rows, err := dbtest.Reader(t, d, host).Query(ctx, `SELECT kind || ' ' || host || ' ' || provider || ' ' || login FROM login_alerts ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}

// A host whose Claude agents run through Intelligence's gateway stops reading its own Claude
// sign-ins (usage.Source.Gateway): its open incidents on them close (resolved_by 'gateway'), a
// sign-in it last saw ending soon warns no more, the host's provider row says it is on the gateway,
// and a leased broker login it reports is kept. Its other providers still alert as before, and
// once it reads its own sign-in again (the client gateway switched off) a broken one alerts again.
func TestAGatewayRoutedHostRaisesNoAlertForItsOwnLogins(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	r := New(d.Owner)
	record(t, r, full(), t1)
	now := time.Now().UTC().Truncate(time.Second)
	soon := ada(true, week(1, now.Add(72*time.Hour)))
	soon.LoginExpiresAt, soon.AuthSource = now.Add(2*24*time.Hour), usage.AuthCswap
	broken := grace(false)
	broken.Error, broken.AuthSource = "cswap usage status: relogin_required", usage.AuthCswap
	codexSoon := usage.Account{ID: "ada@example.com", Label: "ada@example.com", Active: true, AuthSource: usage.AuthCodex,
		ObservedAt: now, LoginExpiresAt: now.Add(24 * time.Hour)}
	rep := claudeRead(now, soon, broken)
	rep.Sources = append(rep.Sources, usage.Source{Provider: usage.Codex, Accounts: []usage.Account{codexSoon}})
	recordUsage(t, r, "host-1", rep)
	want := []string{"broken host-1 claude grace@example.com", "expiring host-1 claude ada@example.com", "expiring host-1 codex ada@example.com"}
	if got := alertsOn(t, d, "host-1"); !slices.Equal(got, want) {
		t.Fatalf("before: %v", got)
	}

	later := now.Add(5 * time.Minute)
	leased := usage.Account{ID: "lin@example.com", Label: "lin@example.com", AuthSource: usage.AuthBroker, ObservedAt: later,
		LoginExpiresAt: later.Add(24 * time.Hour)}
	gw := usage.Report{CollectedAt: later, Sources: []usage.Source{
		{Provider: usage.Claude, Gateway: true, Accounts: []usage.Account{leased}},
		{Provider: usage.Codex, Accounts: []usage.Account{codexSoon}},
	}}
	recordUsage(t, r, "host-1", gw)
	if got := alertsOn(t, d, "host-1"); !slices.Equal(got, []string{"expiring host-1 codex ada@example.com"}) {
		t.Fatalf("on the gateway: %v", got)
	}
	inc := incidents(t, r)
	if len(inc) != 1 || inc[0].Resolved == nil || inc[0].By != "gateway" || !inc[0].Resolved.Equal(later) {
		t.Fatalf("incidents = %+v", inc)
	}
	var onGateway bool
	var note string
	if err := dbtest.Reader(t, d, "host-1").QueryRow(ctx, `SELECT gateway, note FROM usage_sources
		WHERE host = 'host-1' AND provider = 'claude' AND account = ''`).Scan(&onGateway, &note); err != nil || !onGateway || note == "" {
		t.Fatalf("provider row: %v %q %v", onGateway, note, err)
	}
	var src string
	if err := r.p.QueryRow(ctx, `SELECT auth_source FROM usage_sources WHERE host = 'host-1' AND account = 'lin@example.com'`).Scan(&src); err != nil || src != usage.AuthBroker {
		t.Fatalf("leased login: %q %v", src, err)
	}
	// a later transcript failure on the host's own login is closed by the next gateway read too
	recordUsage(t, r, "host-1", usage.Report{CollectedAt: later.Add(5 * time.Minute), Sources: gw.Sources})
	if got := alertsOn(t, d, "host-1"); len(got) != 1 {
		t.Fatalf("still on the gateway: %v", got)
	}

	// the client gateway switched off: the host reads its own sign-ins again, and a broken one alerts
	back := later.Add(10 * time.Minute)
	stillBroken := broken
	stillBroken.ObservedAt = back
	recordUsage(t, r, "host-1", claudeRead(back, stillBroken))
	if err := r.p.QueryRow(ctx, `SELECT gateway FROM usage_sources WHERE host = 'host-1' AND provider = 'claude' AND account = ''`).Scan(&onGateway); err != nil || onGateway {
		t.Fatalf("provider row after: %v %v", onGateway, err)
	}
	if got := alertsOn(t, d, "host-1"); !slices.Contains(got, "broken host-1 claude grace@example.com") {
		t.Fatalf("off the gateway: %v", got)
	}
}

// A leased broker login a gateway host still reports keeps its own incident: the host's own
// login's incident closes and leaves login_alerts, but a broken lease beside it still shows.
func TestAGatewayRoutedHostStillAlertsOnABrokenLease(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	r := New(d.Owner)
	record(t, r, full(), t1)
	now := time.Now().UTC().Truncate(time.Second)
	own := grace(false)
	own.Error, own.AuthSource = "cswap usage status: relogin_required", usage.AuthCswap
	recordUsage(t, r, "host-1", claudeRead(now, own))

	later := now.Add(5 * time.Minute)
	lease := usage.Account{ID: "lin@example.com", Label: "lin@example.com", AuthSource: usage.AuthBroker, ObservedAt: later,
		Error: "cswap usage status: relogin_required"}
	recordUsage(t, r, "host-1", usage.Report{CollectedAt: later, Sources: []usage.Source{
		{Provider: usage.Claude, Gateway: true, Accounts: []usage.Account{lease}},
	}})
	if got := alertsOn(t, d, "host-1"); !slices.Equal(got, []string{"broken host-1 claude lin@example.com"}) {
		t.Fatalf("alerts = %v", got)
	}
	open := map[string]bool{}
	for _, i := range incidents(t, r) {
		open[i.Login] = i.Resolved == nil
	}
	if open["grace@example.com"] || !open["lin@example.com"] {
		t.Fatalf("incidents open = %v", open)
	}
}
