package runcreds

import (
	"errors"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
)

func mergeTrain(t *testing.T, d dbtest.DB, account int64, repo, host, state, runtime string) string {
	t.Helper()
	var endedAt any
	var phase any
	if state == "releasing" {
		phase = "checking"
	} else {
		endedAt = time.Now().UTC()
	}
	var id string
	if err := d.Owner.QueryRow(ctx, `INSERT INTO repo_merge_trains
		(account_id, repo, mode, state, position, host, runtime, release_phase, created_at, ended_at)
		VALUES ($1, $2, 'land', $3, 1, $4, $5, $6, now(), $7) RETURNING id::text`,
		account, repo, state, host, runtime, phase, endedAt).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestMintForAContainerMergeTrain(t *testing.T) {
	t.Parallel()
	f := setup(t)
	train := mergeTrain(t, f.d, 1, "github.com/acme/app", "host-a", "releasing", "container")
	tok, c := f.mint(t, Owner{TrainID: train}, "it-1-g0", 0)
	if c.Owner.TrainID != train || c.Owner.RunID != "" || c.Owner.BotTurnID != "" {
		t.Fatalf("owner %+v", c.Owner)
	}
	var runID, turnID, trainCol *string
	if err := f.d.Owner.QueryRow(ctx, `SELECT run_id::text, bot_turn_id::text, train_id::text FROM run_credentials WHERE id = $1`, c.ID).
		Scan(&runID, &turnID, &trainCol); err != nil {
		t.Fatal(err)
	}
	if runID != nil || turnID != nil || trainCol == nil || *trainCol != train {
		t.Fatalf("row run_id=%v bot_turn_id=%v train_id=%v", runID, turnID, trainCol)
	}
	// Authenticates bound to host, container, and train; refuses wrong train or run owner.
	b := Binding{Host: "host-a", ContainerID: "it-1-g0"}
	if got, err := f.s.Authenticate(ctx, tok.Reveal(), b); err != nil || got.Owner.TrainID != train {
		t.Fatalf("authenticate: %+v %v", got, err)
	}
	b.Owner = Owner{TrainID: train}
	if _, err := f.s.Authenticate(ctx, tok.Reveal(), b); err != nil {
		t.Fatalf("bound to its train: %v", err)
	}
	otherTrain := mergeTrain(t, f.d, 1, "github.com/acme/other", "host-a", "releasing", "container")
	for _, o := range []Owner{{TrainID: otherTrain}, {RunID: f.run}} {
		b.Owner = o
		if _, err := f.s.Authenticate(ctx, tok.Reveal(), b); !errors.Is(err, ErrWrongRun) {
			t.Fatalf("bound to %+v: %v", o, err)
		}
	}
	// A run's credential does not match a train binding.
	runTok, _ := f.mint(t, Owner{RunID: f.run}, "c1", 0)
	if _, err := f.s.Authenticate(ctx, runTok.Reveal(), Binding{Host: "host-a", ContainerID: "c1", Owner: Owner{TrainID: train}}); !errors.Is(err, ErrWrongRun) {
		t.Fatalf("run credential as a train's: %v", err)
	}
	// Deriving a gateway token works with default cap, and ending the train revokes both.
	_, g, err := f.s.MintGateway(ctx, tok.Reveal(), Binding{Host: "host-a", ContainerID: "it-1-g0"}, GatewaySpec{Routes: []string{"git", "land"}})
	if err != nil || g.CapSource != CapDefault {
		t.Fatalf("gateway: %+v %v", g, err)
	}
	if _, err := f.d.Owner.Exec(ctx, `UPDATE repo_merge_trains SET state = 'superseded', release_phase = 'closed', ended_at = now() WHERE id = $1`, train); err != nil {
		t.Fatal(err)
	}
	if r := f.reason(t, c.ID); r != "run_ended" {
		t.Fatalf("revoke reason %q", r)
	}
	var live bool
	if err := f.d.Owner.QueryRow(ctx, `SELECT revoked_at IS NULL FROM derived_credentials WHERE id = $1`, g.ID).Scan(&live); err != nil || live {
		t.Fatalf("gateway token live=%v err=%v", live, err)
	}
	if _, err := f.s.Authenticate(ctx, tok.Reveal(), Binding{Host: "host-a", ContainerID: "it-1-g0"}); !errors.Is(err, ErrRevoked) {
		t.Fatalf("after train ended: %v", err)
	}
}

func TestMintRefusesMergeTrainsItShouldNot(t *testing.T) {
	t.Parallel()
	f := setup(t)
	hostRuntime := mergeTrain(t, f.d, 1, "github.com/acme/h1", "host-a", "releasing", "host")
	emptyRuntime := mergeTrain(t, f.d, 1, "github.com/acme/h2", "host-a", "releasing", "")
	elsewhere := mergeTrain(t, f.d, 1, "github.com/acme/h3", "host-b", "releasing", "container")
	ended := mergeTrain(t, f.d, 1, "github.com/acme/h4", "host-a", "failed", "container")
	otherAccount := mergeTrain(t, f.d, 2, "github.com/acme/h5", "host-a", "releasing", "container")
	live := mergeTrain(t, f.d, 1, "github.com/acme/live", "host-a", "releasing", "container")

	for _, tc := range []struct {
		owner Owner
		want  error
	}{
		{Owner{TrainID: hostRuntime}, ErrNotContainer},
		{Owner{TrainID: emptyRuntime}, ErrNotContainer},
		{Owner{TrainID: elsewhere}, ErrNotPlaced},
		{Owner{TrainID: ended}, ErrEnded},
		{Owner{TrainID: otherAccount}, ErrNotFound},
		{Owner{TrainID: "not-a-uuid"}, ErrNotFound},
		{Owner{TrainID: "00000000-0000-4000-8000-000000000000"}, ErrNotFound},
		{Owner{TrainID: live, RunID: f.run}, ErrBadRequest},
	} {
		_, _, err := f.s.Mint(ctx, MintRequest{AccountID: 1, Host: "host-a", Owner: tc.owner, ContainerID: "it-x-g0"})
		if !errors.Is(err, tc.want) {
			t.Errorf("%+v: %v, want %v", tc.owner, err, tc.want)
		}
	}

	// Concurrent/different container at same generation is rejected; newer generation replaces it.
	_, c0 := f.mint(t, Owner{TrainID: live}, "it-l-g0", 0)
	if _, _, err := f.s.Mint(ctx, MintRequest{AccountID: 1, Host: "host-a", Owner: Owner{TrainID: live}, ContainerID: "it-l-other", Generation: 0}); !errors.Is(err, ErrStaleGeneration) {
		t.Fatalf("second container at same generation: %v", err)
	}
	_, c1 := f.mint(t, Owner{TrainID: live}, "it-l-g1", 1)
	if r := f.reason(t, c0.ID); r != "generation" || c1.Generation != 1 {
		t.Fatalf("replaced: reason=%q gen=%d", r, c1.Generation)
	}
	if _, _, err := f.s.Mint(ctx, MintRequest{AccountID: 1, Host: "host-a", Owner: Owner{TrainID: live}, ContainerID: "it-l-g0", Generation: 0}); !errors.Is(err, ErrStaleGeneration) {
		t.Fatalf("older generation: %v", err)
	}
}
