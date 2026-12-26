package gatewayauth

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/runcreds"
)

func TestMain(m *testing.M) {
	os.Exit(dbtest.RunWithTemplate(m))
}

var ctx = context.Background()

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type fixture struct {
	d     dbtest.DB
	store *runcreds.Store
	v     *Verifier
	clk   *clock
	run   string
}

func setup(t *testing.T) fixture {
	t.Helper()
	d := dbtest.New(t)
	clk := &clock{t: time.Now()}
	f := fixture{d: d, clk: clk, store: &runcreds.Store{DB: d.Owner, Now: clk.now}}
	// The gateway's own pool, as a separate process would have.
	f.v = &Verifier{DB: dbtest.Pool(t, d), Now: clk.now}
	exec := func(q string, dst *string, args ...any) {
		t.Helper()
		var err error
		if dst == nil {
			_, err = d.Owner.Exec(ctx, q, args...)
		} else {
			err = d.Owner.QueryRow(ctx, q, args...).Scan(dst)
		}
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	var wf string
	exec(`INSERT INTO accounts (id, username, password_hash, role_name) VALUES (1, 'ann', 'x', 'role_1')`, nil)
	exec(`INSERT INTO workflows (account_id, name, version, created_at, updated_at) VALUES (1, 'task', 1, now(), now()) RETURNING id::text`, &wf)
	exec(`INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at) VALUES ($1, 1, 1, '{"steps":[]}'::jsonb, now())`, nil, wf)
	exec(`INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at, runtime)
		VALUES (1, $1, 1, 'host-a', 'Run', 'in', 'running', now(), now(), 'container') RETURNING id::text`, &f.run, wf)
	return f
}

// gateway mints a root for owner and an igt_ from it.
func (f fixture) gateway(t *testing.T, owner runcreds.Owner, spec runcreds.GatewaySpec) (root, gw string) {
	t.Helper()
	r, _, err := f.store.Mint(ctx, runcreds.MintRequest{AccountID: 1, Host: "host-a", Owner: owner, ContainerID: "c1"})
	if err != nil {
		t.Fatal(err)
	}
	g, _, err := f.store.MintGateway(ctx, r.Reveal(), runcreds.Binding{Host: "host-a", ContainerID: "c1"}, spec)
	if err != nil {
		t.Fatal(err)
	}
	return r.Reveal(), g.Reveal()
}

func (f fixture) listen(t *testing.T) {
	t.Helper()
	c, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); _ = f.v.Run(c) }()
	t.Cleanup(func() { cancel(); <-done })
	deadline := time.Now().Add(10 * time.Second)
	for !f.v.Listening() {
		if time.Now().After(deadline) {
			t.Fatal("verifier never listened")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestVerifyGrant(t *testing.T) {
	t.Parallel()
	f := setup(t)
	budget := 3.25
	_, gw := f.gateway(t, runcreds.Owner{RunID: f.run}, runcreds.GatewaySpec{Providers: []string{"claude"}, Routes: []string{"pdw"}, BudgetUSD: &budget})
	g, err := f.v.Verify(ctx, gw, "host-a")
	if err != nil {
		t.Fatal(err)
	}
	if g.RunID != f.run || g.AccountID != 1 || g.Host != "host-a" || !g.AllowsProvider("claude") || g.AllowsProvider("codex") ||
		!g.AllowsRoute("pdw") || g.BudgetUSD == nil || *g.BudgetUSD != budget || g.RunCredentialID == "" {
		t.Fatalf("grant %+v", g)
	}
	// From another host it is refused, cached or not.
	for range 2 {
		if _, err := f.v.Verify(ctx, gw, "host-b"); !errors.Is(err, ErrWrongHost) {
			t.Errorf("other host: %v", err)
		}
		if _, err := f.v.Verify(ctx, gw, ""); !errors.Is(err, ErrWrongHost) {
			t.Errorf("no host: %v", err)
		}
	}
}

func TestVerifyRefusesTamperedAndRootTokens(t *testing.T) {
	t.Parallel()
	f := setup(t)
	root, gw := f.gateway(t, runcreds.Owner{RunID: f.run}, runcreds.GatewaySpec{Providers: []string{"claude"}})
	last := gw[len(gw)-1]
	swap := byte('A')
	if last == 'A' {
		swap = 'B'
	}
	for name, tok := range map[string]string{
		"flipped":   gw[:len(gw)-1] + string(swap),
		"truncated": gw[:len(gw)-1],
		"the root":  root,
		"root body": "igt_" + root[4:],
		"empty":     "",
	} {
		if _, err := f.v.Verify(ctx, tok, "host-a"); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestVerifyExpiry(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.listen(t)
	_, gw := f.gateway(t, runcreds.Owner{RunID: f.run}, runcreds.GatewaySpec{Providers: []string{"claude"}, TTL: time.Hour})
	if _, err := f.v.Verify(ctx, gw, "host-a"); err != nil {
		t.Fatal(err)
	}
	// The root's idle deadline (30 minutes without a heartbeat) ends it first, cached or not.
	f.clk.add(31 * time.Minute)
	if _, err := f.v.Verify(ctx, gw, "host-a"); !errors.Is(err, ErrExpired) {
		t.Errorf("after the root's idle timeout: %v", err)
	}
	h, _, err := f.store.MintHostGateway(ctx, 1, "host-a", runcreds.GatewaySpec{Providers: []string{"claude"}, TTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.v.Verify(ctx, h.Reveal(), "host-a"); err != nil {
		t.Fatal(err)
	}
	f.clk.add(time.Hour)
	if _, err := f.v.Verify(ctx, h.Reveal(), "host-a"); !errors.Is(err, ErrExpired) {
		t.Errorf("host token past its expiry: %v", err)
	}
}

func TestCacheOnlyWhileListening(t *testing.T) {
	t.Parallel()
	f := setup(t)
	root, gw := f.gateway(t, runcreds.Owner{RunID: f.run}, runcreds.GatewaySpec{Providers: []string{"claude"}})
	for range 3 {
		if _, err := f.v.Verify(ctx, gw, "host-a"); err != nil {
			t.Fatal(err)
		}
	}
	if n := f.v.lookups.Load(); n != 3 {
		t.Fatalf("%d lookups before listening, want 3 (no cache)", n)
	}
	f.listen(t)
	for range 5 {
		if _, err := f.v.Verify(ctx, gw, "host-a"); err != nil {
			t.Fatal(err)
		}
	}
	if n := f.v.lookups.Load(); n != 4 {
		t.Fatalf("%d lookups, want 4 (one more, then cached)", n)
	}
	// The cache TTL bounds a grant's life in memory.
	f.clk.add(31 * time.Second)
	if _, err := f.store.Heartbeat(ctx, root, runcreds.Binding{Host: "host-a", ContainerID: "c1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.v.Verify(ctx, gw, "host-a"); err != nil {
		t.Fatal(err)
	}
	if n := f.v.lookups.Load(); n != 5 {
		t.Fatalf("%d lookups after the cache TTL, want 5", n)
	}
}

// Revocation by any path reaches a verifier with a cached grant in under 2 seconds. A token is
// revoked once the statement that revokes it has committed: how long a loaded database takes to run
// the statement is not counted.
func TestRevocationSeenWithinTwoSeconds(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.listen(t)
	other := dbtest.Pool(t, f.d) // the server revoking, as another process
	for _, tc := range []struct {
		name   string
		mint   func() string
		revoke func(t *testing.T)
		want   error
	}{
		{"run ends", func() string {
			_, gw := f.gateway(t, runcreds.Owner{RunID: f.run}, runcreds.GatewaySpec{Providers: []string{"claude"}})
			return gw
		}, func(t *testing.T) {
			if _, err := other.Exec(ctx, `UPDATE workflow_runs SET status = 'canceled', finished_at = now() WHERE id = $1`, f.run); err != nil {
				t.Fatal(err)
			}
		}, ErrRevoked},
		{"host token revoked", func() string {
			h, _, err := f.store.MintHostGateway(ctx, 1, "host-a", runcreds.GatewaySpec{Providers: []string{"claude"}})
			if err != nil {
				t.Fatal(err)
			}
			return h.Reveal()
		}, func(t *testing.T) {
			if _, err := other.Exec(ctx, `UPDATE derived_credentials SET revoked_at = now(), revoke_result = 'ok' WHERE run_credential_id IS NULL`); err != nil {
				t.Fatal(err)
			}
		}, ErrRevoked},
		{"host token deleted", func() string {
			h, _, err := f.store.MintHostGateway(ctx, 1, "host-a", runcreds.GatewaySpec{Providers: []string{"codex"}})
			if err != nil {
				t.Fatal(err)
			}
			return h.Reveal()
		}, func(t *testing.T) {
			if _, err := other.Exec(ctx, `DELETE FROM derived_credentials WHERE 'codex' = ANY(providers)`); err != nil {
				t.Fatal(err)
			}
		}, ErrInvalid},
	} {
		gw := tc.mint()
		if _, err := f.v.Verify(ctx, gw, "host-a"); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		before := f.v.lookups.Load()
		if _, err := f.v.Verify(ctx, gw, "host-a"); err != nil || f.v.lookups.Load() != before {
			t.Fatalf("%s: grant not cached (%v)", tc.name, err)
		}
		tc.revoke(t)
		revoked := time.Now()
		for {
			_, err := f.v.Verify(ctx, gw, "host-a")
			if errors.Is(err, tc.want) {
				break
			}
			if err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			if time.Since(revoked) > 2*time.Second {
				t.Fatalf("%s: still verified 2 s after revocation", tc.name)
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Logf("%s: revocation seen after %v", tc.name, time.Since(revoked).Round(time.Millisecond))
	}
}

// A dropped LISTEN connection empties and bypasses the cache until it is back.
func TestDroppedListenerBypassesCache(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.listen(t)
	_, gw := f.gateway(t, runcreds.Owner{RunID: f.run}, runcreds.GatewaySpec{Providers: []string{"claude"}})
	if _, err := f.v.Verify(ctx, gw, "host-a"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.Owner.Exec(ctx, `SELECT pg_terminate_backend(pid) FROM pg_stat_activity
		WHERE datname = current_database() AND query LIKE 'LISTEN%'`); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for f.v.Listening() {
		if time.Now().After(deadline) {
			t.Fatal("verifier did not notice its connection drop")
		}
		time.Sleep(5 * time.Millisecond)
	}
	// Revoked while nobody listens: the next Verify reads the database.
	if _, err := f.d.Owner.Exec(ctx, `UPDATE workflow_runs SET status = 'failed', finished_at = now() WHERE id = $1`, f.run); err != nil {
		t.Fatal(err)
	}
	if _, err := f.v.Verify(ctx, gw, "host-a"); !errors.Is(err, ErrRevoked) {
		t.Fatalf("after revocation while not listening: %v", err)
	}
	// And it reconnects.
	deadline = time.Now().Add(10 * time.Second)
	for !f.v.Listening() {
		if time.Now().After(deadline) {
			t.Fatal("verifier did not reconnect")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// When the gateway deploys before the server runs the migration adding
// derived_credentials.bot_turn_id, Verify falls back to the pre-migration query (logged once)
// so live tokens keep working.
func TestVerifyFallsBackWhenBotTurnColumnMissing(t *testing.T) {
	t.Parallel()
	f := setup(t)
	_, gw := f.gateway(t, runcreds.Owner{RunID: f.run}, runcreds.GatewaySpec{Providers: []string{"claude"}})
	if _, err := f.d.Owner.Exec(ctx, `ALTER TABLE derived_credentials DROP COLUMN bot_turn_id CASCADE`); err != nil {
		t.Fatal(err)
	}
	var logged int
	f.v.Logf = func(string, ...any) { logged++ }
	for range 2 {
		g, err := f.v.Verify(ctx, gw, "host-a")
		if err != nil {
			t.Fatalf("Verify on pre-migration schema: %v", err)
		}
		if g.RunID != f.run || g.Host != "host-a" || !g.AllowsProvider("claude") || g.BotTurnID != "" {
			t.Fatalf("unexpected grant %+v", g)
		}
	}
	if logged != 1 {
		t.Fatalf("fallback logged %d times, want 1", logged)
	}
}
