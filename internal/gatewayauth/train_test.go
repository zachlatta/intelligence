package gatewayauth

import (
	"errors"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/runcreds"
)

func TestVerifyTrainGrantAndRevocation(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.listen(t)

	var trainID string
	if err := f.d.Owner.QueryRow(ctx, `INSERT INTO repo_merge_trains
		(account_id, repo, mode, state, position, host, runtime, release_phase, created_at)
		VALUES (1, 'github.com/acme/app', 'land', 'releasing', 1, 'host-a', 'container', 'checking', now())
		RETURNING id::text`).Scan(&trainID); err != nil {
		t.Fatal(err)
	}
	_, gw := f.gateway(t, runcreds.Owner{TrainID: trainID}, runcreds.GatewaySpec{Routes: []string{"git", "land"}})

	g, err := f.v.Verify(ctx, gw, "host-a")
	if err != nil {
		t.Fatal(err)
	}
	if g.TrainID != trainID || g.RunID != "" || g.BotTurnID != "" || g.AccountID != 1 || g.Host != "host-a" || !g.AllowsGit(true) {
		t.Fatalf("unexpected train grant: %+v", g)
	}

	// Verify it's cached while listening.
	before := f.v.lookups.Load()
	if _, err := f.v.Verify(ctx, gw, "host-a"); err != nil || f.v.lookups.Load() != before {
		t.Fatalf("train grant not cached: %v", err)
	}

	// Ending the train revokes its credentials and evicts the cached grant via NOTIFY.
	other := dbtest.Pool(t, f.d)
	if _, err := other.Exec(ctx, `UPDATE repo_merge_trains SET state = 'superseded', release_phase = 'closed', ended_at = now() WHERE id = $1`, trainID); err != nil {
		t.Fatal(err)
	}
	revoked := time.Now()
	for {
		_, err := f.v.Verify(ctx, gw, "host-a")
		if errors.Is(err, ErrRevoked) {
			break
		}
		if err != nil {
			t.Fatalf("unexpected error after train end: %v", err)
		}
		if time.Since(revoked) > 2*time.Second {
			t.Fatal("train token still verified 2s after train ended")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestVerifyFallsBackWhenTrainColumnMissing(t *testing.T) {
	t.Parallel()
	f := setup(t)
	_, gw := f.gateway(t, runcreds.Owner{RunID: f.run}, runcreds.GatewaySpec{Providers: []string{"claude"}})
	if _, err := f.d.Owner.Exec(ctx, `ALTER TABLE run_credentials DROP CONSTRAINT run_credentials_one_owner`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.Owner.Exec(ctx, `ALTER TABLE run_credentials DROP COLUMN train_id CASCADE`); err != nil {
		t.Fatal(err)
	}
	var logged int
	f.v.Logf = func(string, ...any) { logged++ }
	for range 2 {
		g, err := f.v.Verify(ctx, gw, "host-a")
		if err != nil {
			t.Fatalf("Verify on pre-train schema: %v", err)
		}
		if g.RunID != f.run || g.TrainID != "" || g.Host != "host-a" || !g.AllowsProvider("claude") {
			t.Fatalf("unexpected grant: %+v", g)
		}
	}
	if logged != 1 {
		t.Fatalf("fallback logged %d times, want 1", logged)
	}
}
