package scheduler

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/repolimit"
)

const (
	limitedRepo  = "https://github.com/example-org/app"
	limitedToken = "00000000-0000-4000-8000-000000000001"
)

// fullRepository is a pool with a host, and limitedRepo full: it takes four and has four open. It
// returns one of those.
func fullRepository(t *testing.T, on bool) (f *fixture, open string) {
	t.Helper()
	f = setup(t)
	f.s.RepositoryLimit = on
	f.host("box-1", hostSpec{})
	f.exec(`UPDATE workflow_versions SET definition = '{"steps": [{"id": "build"}, {"id": "land"}]}' WHERE workflow_id = $1`, f.wf)
	landed := f.run("paseo", "h1", "landed", time.Hour)
	f.exec(`UPDATE workflow_runs SET status = 'succeeded', repo = $2, finished_at = $3 WHERE id = $1`, landed, limitedRepo, f.now)
	f.exec(`INSERT INTO workflow_run_events (run_id, account_id, at, kind, text) VALUES ($1, 1, $2, 'landed', '')`, landed, f.now)
	for range 4 {
		open = f.run("paseo", "h1", "open", time.Hour)
		f.exec(`UPDATE workflow_runs SET status = 'running', repo = $2, orchestrator_id = 'o' WHERE id = $1`, open, limitedRepo)
	}
	f.exec(`INSERT INTO agent_approval_tokens (id, account_id, requested_host, requested_scope, requested_actions, requested_ttl_seconds, claim_hash, request_expires_at)
		VALUES ($1, 1, 'box-1', 'all', '{launch}', 3600, 'x', now())`, limitedToken)
	return f, open
}

// launch enqueues a container run an agent launched on repo ("" while its finder is to choose one).
func (f *fixture) launch(repo string) string {
	f.t.Helper()
	id := f.enqueue("new", Request{}, time.Minute)
	f.exec(`UPDATE workflow_runs SET repo = $2, agent_token_id = $3 WHERE id = $1`, id, repo, limitedToken)
	return id
}

func (f *fixture) holds(run string) int64 {
	f.t.Helper()
	return f.num(`SELECT count(*) FROM repository_limit_holds WHERE run_id = $1`, run)
}

// A new container run that an agent launched waits in its pool while its repository is full; with the
// switch off it is placed, and recorded.
func TestANewContainerRunWaitsWhileItsRepositoryIsFull(t *testing.T) {
	t.Parallel()
	for _, on := range []bool{true, false} {
		f, open := fullRepository(t, on)
		id := f.launch(limitedRepo)
		f.pass()
		status, reason := f.str(`SELECT status FROM workflow_runs WHERE id = $1`, id), f.str(`SELECT queue_reason FROM workflow_runs WHERE id = $1`, id)
		if !on {
			if status != "starting" {
				t.Errorf("switched off: %s (%s), want it placed", status, reason)
			}
			if n := f.num(`SELECT count(*) FROM repository_limit_holds WHERE run_id = $1 AND NOT enforced AND repository = 'example-org/app'`, id); n != 1 {
				t.Errorf("switched off: %d records of it, want one", n)
			}
			continue
		}
		if status != "queued" || !strings.Contains(reason, "example-org/app already has 4 open runs still to land") {
			t.Fatalf("switched on: %s (%s), want it to wait for its repository", status, reason)
		}
		f.exec(`UPDATE workflow_runs SET status = 'failed', finished_at = $2 WHERE id = $1`, open, f.now)
		f.pass()
		if status := f.str(`SELECT status FROM workflow_runs WHERE id = $1`, id); status != "starting" {
			t.Errorf("one ended: %s, want it placed", status)
		}
	}
}

// The owner overrode the blocked dependency of a container run: it goes to its pool, and never waits there
// for its repository.
func TestAContainerRunStartedAnywayNeverWaitsForItsRepository(t *testing.T) {
	t.Parallel()
	for _, on := range []bool{true, false} {
		f, open := fullRepository(t, on)
		id := f.launch(limitedRepo)
		f.exec(`INSERT INTO workflow_run_dependencies (account_id, run_id, depends_on_run_id, condition, created_at, overridden_at) VALUES (1, $1, $2, 'on_success', $3, $3)`, id, open, f.now)
		f.pass()
		if status := f.str(`SELECT status FROM workflow_runs WHERE id = $1`, id); status != "starting" || f.holds(id) != 0 {
			t.Errorf("limit on %v: %s with %d records, want it placed with none", on, status, f.holds(id))
		}
	}
}

// A container run whose finder chooses a full repository has begun, in its container: it is neither held
// nor recorded, and counts as open from then on.
func TestAContainerRunWhoseFinderChoosesHasBegun(t *testing.T) {
	t.Parallel()
	for _, on := range []bool{true, false} {
		f, _ := fullRepository(t, on)
		id := f.launch("")
		f.pass()
		if status := f.str(`SELECT status FROM workflow_runs WHERE id = $1`, id); status != "starting" {
			t.Fatalf("limit on %v: %s, want it placed: its repository is not known", on, status)
		}
		f.exec(`UPDATE workflow_runs SET status = 'finding_project', repo = $2 WHERE id = $1`, id, limitedRepo)
		if err := pgx.BeginFunc(ctx, f.d.Owner, func(tx pgx.Tx) error {
			if h, err := repolimit.At(ctx, tx, id, "box-1", limitedRepo, f.now); err != nil || h != nil {
				t.Errorf("limit on %v: held once its finder chose: %v %v", on, h, err)
			}
			return repolimit.Record(ctx, tx, id, "box-1", limitedRepo, f.now)
		}); err != nil {
			t.Fatal(err)
		}
		if n := f.holds(id); n != 0 {
			t.Errorf("limit on %v: %d records of it, want none", on, n)
		}
		if n := f.num(`SELECT open_runs FROM repository_open_runs WHERE repository = 'example-org/app'`); n != 5 {
			t.Errorf("limit on %v: %d open runs, want it counted: 5", on, n)
		}
	}
}

// With the switch off, a run whose launch fails stays in its pool: it did not start, so it is not recorded.
func TestAContainerRunWhoseLaunchFailsIsNotRecorded(t *testing.T) {
	t.Parallel()
	f, _ := fullRepository(t, false)
	id := f.launch(limitedRepo)
	f.s.Launch = func(context.Context, pgx.Tx, Placement) error { return errors.New("launch refused") }
	if err := f.s.Pass(ctx); err == nil || f.placedOn(id) != "" || f.holds(id) != 0 {
		t.Errorf("launch refused: %v, on %q with %d records, want it back in its pool with none", err, f.placedOn(id), f.holds(id))
	}
	f.s.Launch = nil
	f.pass()
	if f.placedOn(id) != "box-1" || f.holds(id) != 1 {
		t.Errorf("launched: on %q with %d records, want it placed with one", f.placedOn(id), f.holds(id))
	}
}

// Settle never waits for a run that a pass has locked: a pass locks many at once, so each could wait
// for the other. The next Settle records the run.
func TestSettleNeverWaitsForALockedRun(t *testing.T) {
	t.Parallel()
	f, _ := fullRepository(t, true)
	locked, other := f.launch(limitedRepo), f.launch(limitedRepo)
	settle := func() {
		t.Helper()
		short, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if err := repolimit.Settle(short, f.d.Owner, true, f.now); err != nil {
			t.Fatal(err)
		}
	}
	if err := pgx.BeginFunc(ctx, f.d.Owner, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT 1 FROM workflow_runs WHERE id = $1 FOR UPDATE`, locked); err != nil {
			return err
		}
		settle()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if f.holds(locked) != 0 || f.holds(other) != 1 {
		t.Errorf("one locked: %d records of it and %d of the other, want 0 and 1", f.holds(locked), f.holds(other))
	}
	settle()
	if f.holds(locked) != 1 || f.holds(other) != 1 {
		t.Errorf("then: %d and %d records, want one each", f.holds(locked), f.holds(other))
	}
}
