package gateway

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestLoginsReadTheSealedAccessToken(t *testing.T) {
	t.Parallel()
	f := newDBFixture(t)
	ctx := context.Background()
	now := f.clk.now()
	a := f.enrollClaude(t, "a@example.com", "access-a-0", now.Add(8*time.Hour))
	l := &Logins{DB: f.pool(t), Box: f.box, Now: f.clk.now}
	up, err := l.Current(ctx, 1, "claude")
	if err != nil {
		t.Fatal(err)
	}
	if up.LoginID != a.ID || up.AccessToken != "access-a-0" {
		t.Fatalf("got login %s: want %s's token", up.LoginID, a.ID)
	}
	// Another account, provider, or a login that cannot serve: no login.
	if _, err := l.Current(ctx, 2, "claude"); !errors.Is(err, ErrNoLogin) {
		t.Errorf("other account: %v", err)
	}
	if _, err := l.Current(ctx, 1, "codex"); !errors.Is(err, ErrNoLogin) {
		t.Errorf("codex: %v", err)
	}
	for _, q := range []string{
		`UPDATE broker_provider_logins SET enabled = false`,
		`UPDATE broker_provider_logins SET enabled = true, status = 'needs_enroll'`,
		`UPDATE broker_provider_logins SET status = 'active', access_expires_at = now() - interval '1 minute'`,
	} {
		if _, err := f.d.Owner.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
		if _, err := l.Current(ctx, 1, "claude"); !errors.Is(err, ErrNoLogin) {
			t.Errorf("after %s: %v", q, err)
		}
	}
	// A refresh_failing login still has a live access token: it serves.
	if _, err := f.d.Owner.Exec(ctx, `UPDATE broker_provider_logins SET status = 'refresh_failing', access_expires_at = $1`, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Current(ctx, 1, "claude"); err != nil {
		t.Errorf("refresh_failing with a live token: %v", err)
	}
	// The wrong key cannot open it, and says so without a token.
	bad := &Logins{DB: f.pool(t), Box: newBox(t), Now: f.clk.now}
	_, err = bad.Current(ctx, 1, "claude")
	if err == nil || errors.Is(err, ErrNoLogin) || strings.Contains(err.Error(), "access-a-0") {
		t.Errorf("wrong key: %v", err)
	}
}

func TestLoginsCacheIsDroppedWhenTheBrokerRefreshes(t *testing.T) {
	t.Parallel()
	f := newDBFixture(t)
	ctx := context.Background()
	now := f.clk.now()
	f.enrollClaude(t, "a@example.com", "access-a-0", now.Add(8*time.Hour))
	l := &Logins{DB: f.pool(t), Box: f.box, Now: f.clk.now}

	// Not listening: every call reads the row.
	for range 3 {
		if _, err := l.Current(ctx, 1, "claude"); err != nil {
			t.Fatal(err)
		}
	}
	if n := l.lookups.Load(); n != 3 {
		t.Fatalf("%d lookups before listening, want 3", n)
	}
	runUntilCleanup(t, func(c context.Context) { _ = l.Run(c) })
	eventually(t, "logins listening", l.Listening)
	for range 5 {
		if _, err := l.Current(ctx, 1, "claude"); err != nil {
			t.Fatal(err)
		}
	}
	if n := l.lookups.Load(); n != 4 {
		t.Fatalf("%d lookups, want 4 (one more, then cached)", n)
	}

	// The broker refreshes (a new sealed grant): the gateway sees the new token within moments,
	// and never refreshes anything itself.
	f.enrollClaude(t, "a@example.com", "access-a-1", now.Add(16*time.Hour))
	eventually(t, "the refreshed token", func() bool {
		up, err := l.Current(ctx, 1, "claude")
		return err == nil && up.AccessToken == "access-a-1"
	})
	var refreshes int
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM broker_refreshes`).Scan(&refreshes); err != nil {
		t.Fatal(err)
	}
	if refreshes != 0 {
		t.Errorf("%d refreshes recorded: the gateway must never refresh", refreshes)
	}

	// A cached token is not used past its own expiry, even with no notification.
	before := l.lookups.Load()
	f.clk.add(17 * time.Hour)
	if _, err := l.Current(ctx, 1, "claude"); !errors.Is(err, ErrNoLogin) {
		t.Errorf("past the access token's end: %v", err)
	}
	if l.lookups.Load() == before {
		t.Error("an expired cached token was served without a read")
	}
}
