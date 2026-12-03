package subbroker

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// liveLeases is host's live leases as "provider login", sorted.
func (f *fixture) liveLeases(t *testing.T, host string) []string {
	t.Helper()
	rows, err := f.reader.Query(t.Context(), `SELECT provider || ' ' || login FROM devbox_credential_leases
		WHERE host = $1 AND revoked_at IS NULL ORDER BY 1`, host)
	if err != nil {
		t.Fatal(err)
	}
	got, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func (f *fixture) addHost(t *testing.T, host string) {
	t.Helper()
	if _, err := f.d.Owner.Exec(t.Context(), `INSERT INTO host_keys (host, account_id, key_hash, created_at)
		SELECT $1, account_id, $1 || '-hash', now() FROM host_keys WHERE host = 'devbox-1'`, host); err != nil {
		t.Fatal(err)
	}
}

// Every provider takes any number of logins: two of each are all leased to a host at once, each
// with its own file, and none of them is "the active one" but by the legacy single-slot pick.
func TestMultipleLoginsPerProvider(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	now := f.clock.Now()
	f.enroll(t, Claude, claudeB, claudeFile("claude-b-refresh-0", now.Add(8*time.Hour), now.Add(29*24*time.Hour)))
	f.enroll(t, Codex, "second@example.com", `{"auth_mode":"chatgpt","tokens":{"id_token":"id-0","access_token":"`+
		fakeJWT(t, map[string]any{"exp": now.Add(10 * 24 * time.Hour).Unix()})+`","refresh_token":"codex-b-refresh-0","account_id":"acct-2"}}`)
	f.enroll(t, Antigravity, "agy2@example.com", `{"token":{"access_token":"agy-b","refresh_token":"agy-b-refresh","expiry":"`+
		now.Add(time.Hour).Format(time.RFC3339)+`"}}`)
	ls, err := f.broker.Issue(ctx, f.acct, "devbox-1", now.Add(8*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(ls) != 6 {
		t.Fatalf("%d leases", len(ls))
	}
	files, err := f.broker.Sync(ctx, f.acct, "devbox-1")
	if err != nil || len(files) != 6 {
		t.Fatalf("synced %d %v", len(files), err)
	}
	per := map[string]int{}
	for _, l := range files {
		per[l.Provider]++
		if len(l.File) == 0 {
			t.Fatalf("%s %s: no file", l.Provider, l.Login)
		}
	}
	if per[Claude] != 2 || per[Codex] != 2 || per[Antigravity] != 2 {
		t.Fatalf("per provider %v", per)
	}
}

// A disabled login keeps refreshing but leaves every host at once; a removed one is gone with its
// leases; a forced refresh runs now.
func TestManageLogins(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	if _, err := f.broker.Issue(ctx, f.acct, "devbox-1", f.clock.Now().Add(8*time.Hour)); err != nil {
		t.Fatal(err)
	}
	var codexID, agyID string
	_ = f.d.Owner.QueryRow(ctx, `SELECT id::text FROM broker_provider_logins WHERE provider = 'codex'`).Scan(&codexID)
	_ = f.d.Owner.QueryRow(ctx, `SELECT id::text FROM broker_provider_logins WHERE provider = 'antigravity'`).Scan(&agyID)

	if _, err := f.broker.SetEnabled(ctx, f.acct+1000, codexID, false); !errors.Is(err, ErrNoLogin) {
		t.Fatalf("another account disabled it: %v", err)
	}
	l, err := f.broker.SetEnabled(ctx, f.acct, codexID, false)
	if err != nil || l.Enabled {
		t.Fatalf("disable: %+v %v", l, err)
	}
	if got := f.liveLeases(t, "devbox-1"); slices.Contains(got, "codex "+codexL) || len(got) != 2 {
		t.Fatalf("after disable: %v", got)
	}
	files, _ := f.broker.Sync(ctx, f.acct, "devbox-1")
	for _, x := range files {
		if x.Provider == Codex {
			t.Fatal("a disabled login synced")
		}
	}
	if again, _ := f.broker.Issue(ctx, f.acct, "devbox-1", f.clock.Now().Add(8*time.Hour)); len(again) != 2 {
		t.Fatalf("issued a disabled login: %d", len(again))
	}
	var health string
	if err := f.reader.QueryRow(ctx, `SELECT health FROM broker_login_health WHERE id = $1`, codexID).Scan(&health); err != nil || health != "disabled" {
		t.Fatalf("health %q %v", health, err)
	}
	if _, err := f.broker.SetEnabled(ctx, f.acct, codexID, true); err != nil {
		t.Fatal(err)
	}
	if again, _ := f.broker.Issue(ctx, f.acct, "devbox-1", f.clock.Now().Add(8*time.Hour)); len(again) != 3 {
		t.Fatalf("re-enabled login not leased: %d", len(again))
	}

	// a forced refresh runs at once, though the login is not due
	before := f.google.calls
	l, err = f.broker.RefreshNow(ctx, f.acct, agyID)
	if err != nil || f.google.calls != before+1 || l.LastRefreshedAt.IsZero() {
		t.Fatalf("refresh now: %+v %v (%d calls)", l, err, f.google.calls)
	}
	if err := f.reader.QueryRow(ctx, `SELECT health FROM broker_login_health WHERE id = $1 AND last_attempt_ok`, agyID).Scan(&health); err != nil || health != "ok" {
		t.Fatalf("health after refresh %q %v", health, err)
	}
	// a refused refresh says so
	f.google.live = "something-else"
	if _, err := f.broker.RefreshNow(ctx, f.acct, agyID); err == nil || !strings.Contains(err.Error(), "enroll") {
		t.Fatalf("refused refresh: %v", err)
	}

	if err := f.broker.Remove(ctx, f.acct, agyID); err != nil {
		t.Fatal(err)
	}
	if err := f.broker.Remove(ctx, f.acct, agyID); !errors.Is(err, ErrNoLogin) {
		t.Fatalf("removed twice: %v", err)
	}
	if got := f.liveLeases(t, "devbox-1"); slices.Contains(got, "antigravity "+agyL) {
		t.Fatalf("removed login still leased: %v", got)
	}
}

// A host the broker leases to on its own gets its providers' logins on its first sync and keeps
// them renewed; a host not in broker_lease_hosts gets nothing it was not issued by hand. A
// long-lived host takes no Antigravity lease by default: it keeps its own Google grant.
func TestLeaseHosts(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	f.addHost(t, "linux-1")
	if _, err := f.broker.SetLeaseHost(ctx, f.acct, LeaseHost{Host: "someone-elses-host", Kind: "host"}); !errors.Is(err, ErrNotYours) {
		t.Fatalf("another account's host: %v", err)
	}
	if _, err := f.broker.SetLeaseHost(ctx, f.acct, LeaseHost{Host: "linux-1", Kind: "host", Providers: []string{"gemini"}}); err == nil {
		t.Fatal("took a disabled provider")
	}
	h, err := f.broker.SetLeaseHost(ctx, f.acct, LeaseHost{Host: "linux-1", Kind: "host"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(h.Providers, []string{Claude, Codex}) || h.LeaseHours != 24 || !h.Enabled {
		t.Fatalf("defaults %+v", h)
	}
	files, err := f.broker.Sync(ctx, f.acct, "linux-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 2 {
		t.Fatalf("first sync %d files", len(files))
	}
	// the run loop renews each lease well before it ends
	var end1, end2 time.Time
	_ = f.d.Owner.QueryRow(ctx, `SELECT max(expires_at) FROM devbox_credential_leases WHERE host = 'linux-1' AND revoked_at IS NULL`).Scan(&end1)
	f.clock.add(13 * time.Hour)
	if _, err := f.broker.RenewHosts(ctx); err != nil {
		t.Fatal(err)
	}
	_ = f.d.Owner.QueryRow(ctx, `SELECT max(expires_at) FROM devbox_credential_leases WHERE host = 'linux-1' AND revoked_at IS NULL`).Scan(&end2)
	if !end2.After(end1) {
		t.Fatalf("not renewed: %s then %s", end1, end2)
	}
	// dropping a provider ends its leases
	if _, err := f.broker.SetLeaseHost(ctx, f.acct, LeaseHost{Host: "linux-1", Kind: "host", Providers: []string{Claude}}); err != nil {
		t.Fatal(err)
	}
	if got := f.liveLeases(t, "linux-1"); !slices.Equal(got, []string{"claude " + claudeA}) {
		t.Fatalf("after dropping codex: %v", got)
	}
	// and turning the host off ends them all
	if err := f.broker.RemoveLeaseHost(ctx, f.acct, "linux-1"); err != nil {
		t.Fatal(err)
	}
	if got := f.liveLeases(t, "linux-1"); len(got) != 0 {
		t.Fatalf("after removing the host: %v", got)
	}
	// a host not leased to automatically syncs nothing new
	if files, err := f.broker.Sync(ctx, f.acct, "linux-1"); err != nil || len(files) != 0 {
		t.Fatalf("removed host synced %d %v", len(files), err)
	}
}

// A devbox is leased every provider when it turns ready and loses them when its teardown starts,
// in the reconciler's own transactions.
func TestDevboxLeaseLifecycle(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	now := f.clock.Now()
	tx, err := f.d.Owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := EnableDevboxTx(ctx, tx, f.acct, "devbox-1", now); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	files, err := f.broker.Sync(ctx, f.acct, "devbox-1")
	if err != nil || len(files) != 3 {
		t.Fatalf("ready devbox synced %d %v", len(files), err)
	}
	tx, _ = f.d.Owner.Begin(ctx)
	n, err := RevokeHostTx(ctx, tx, "devbox-1", "teardown", now)
	if err != nil || n != 3 {
		t.Fatalf("teardown revoked %d %v", n, err)
	}
	_ = tx.Commit(ctx)
	if files, _ := f.broker.Sync(ctx, f.acct, "devbox-1"); len(files) != 0 {
		t.Fatalf("torn-down devbox synced %d", len(files))
	}
	var hosts int
	_ = f.reader.QueryRow(ctx, `SELECT count(*) FROM broker_lease_hosts`).Scan(&hosts)
	if hosts != 0 {
		t.Fatalf("%d lease hosts left after teardown", hosts)
	}
}

// One lease ends by hand without the host's others.
func TestRevokeOneLease(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	ls, err := f.broker.Issue(ctx, f.acct, "devbox-1", f.clock.Now().Add(8*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.broker.RevokeLease(ctx, f.acct+1000, ls[0].ID); !errors.Is(err, ErrNoLease) {
		t.Fatalf("another account revoked it: %v", err)
	}
	if err := f.broker.RevokeLease(ctx, f.acct, ls[0].ID); err != nil {
		t.Fatal(err)
	}
	if got := f.liveLeases(t, "devbox-1"); len(got) != 2 {
		t.Fatalf("left %v", got)
	}
	if err := f.broker.RevokeLease(ctx, f.acct, ls[0].ID); !errors.Is(err, ErrNoLease) {
		t.Fatalf("revoked twice: %v", err)
	}
}
