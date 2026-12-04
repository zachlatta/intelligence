package subbroker

import (
	"errors"
	"sync"
	"testing"
)

func TestRefreshIfStaleRefreshesOnlyTheTokenStillHeld(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	var id string
	if err := f.d.Owner.QueryRow(ctx, `SELECT id::text FROM broker_provider_logins WHERE provider = 'claude' AND login = $1`, claudeA).Scan(&id); err != nil {
		t.Fatal(err)
	}
	current := func() string {
		t.Helper()
		c, err := f.broker.open(ctx, f.d.Owner, Claude, claudeA, f.acct)
		if err != nil {
			t.Fatal(err)
		}
		return c.AccessToken
	}

	calls := func() int { f.claudeA.mu.Lock(); defer f.claudeA.mu.Unlock(); return f.claudeA.calls }

	// Many callers holding the same rejected token, at once: one refresh.
	var wg sync.WaitGroup
	results := make(chan bool, 5)
	for range 5 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, err := f.broker.RefreshIfStale(ctx, f.acct, id, "claude-access-0")
			if err != nil {
				t.Error(err)
			}
			results <- ok
		}()
	}
	wg.Wait()
	close(results)
	refreshed := 0
	for ok := range results {
		if ok {
			refreshed++
		}
	}
	if refreshed != 1 || calls() != 1 {
		t.Fatalf("%d refreshed, %d calls to the token endpoint: want 1 and 1", refreshed, calls())
	}
	if got := current(); got != "access-1" {
		t.Fatalf("token after refresh %q", got)
	}
	// The token already replaced is not refreshed again; the current one is.
	if ok, err := f.broker.RefreshIfStale(ctx, f.acct, id, "claude-access-0"); ok || err != nil || calls() != 1 {
		t.Fatalf("stale holder: %v %v (%d calls)", ok, err, calls())
	}
	if ok, err := f.broker.RefreshIfStale(ctx, f.acct, id, "access-1"); !ok || err != nil || calls() != 2 {
		t.Fatalf("current holder: %v %v (%d calls)", ok, err, calls())
	}
	// Another account's login, or one waiting for a new sign-in, is refused.
	if _, err := f.broker.RefreshIfStale(ctx, f.acct+1000, id, "access-2"); !errors.Is(err, ErrNoLogin) {
		t.Fatalf("other account: %v", err)
	}
	if _, err := f.d.Owner.Exec(ctx, `UPDATE broker_provider_logins SET status = 'needs_enroll' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	if ok, err := f.broker.RefreshIfStale(ctx, f.acct, id, "access-2"); ok || err == nil || calls() != 2 {
		t.Fatalf("needs_enroll: %v %v (%d calls)", ok, err, calls())
	}
}
