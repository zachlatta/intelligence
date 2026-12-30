package workflow

import (
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/runner"
)

// A V1 run that asks to land again while it holds the branch itself hears so, and what to do. It never waits for itself,
// and no word of its own frees what it holds.
func TestAV1RunThatHoldsTheBranchItself(t *testing.T) {
	t.Parallel()
	r := newContainerTrainRig(t)
	r.checkAndConfirmLand()
	v1 := func(name string) string {
		return r.one(`INSERT INTO workflow_runs (account_id, workflow_id, version, host, runtime, repo, title, input, status, step, orchestrator_id, created_at, updated_at)
			VALUES (1, $1, 1, 'worker-a', 'paseo', '/srv/app', $2, 'x', 'running', 2, 'orch-1', $3, $3) RETURNING id::text`, r.wf, name, r.now)
	}
	mine, theirs := v1("mine"), v1("theirs")
	base, head, other := r.base, strings.Repeat("b", 40), strings.Repeat("d", 40)
	ask := func(id, base, head string) (string, error) {
		t.Helper()
		var said string
		err := pgx.BeginFunc(t.Context(), r.p, func(tx pgx.Tx) error {
			run, err := r.e.lockRun(t.Context(), tx, 1, id)
			if err != nil {
				return err
			}
			said, err = r.e.reserveWorker(t.Context(), tx, r.k, run, runner.LandCheck{Base: base, Head: head, Branch: "main", Tested: true})
			return err
		})
		return said, err
	}
	leases := func() string {
		return r.one(`SELECT string_agg(worker_run_id || ' ' || worker_base || '..' || worker_head || ' ' || expires_at || ' ' || (released_at IS NULL), ',' ORDER BY acquired_at) FROM repo_land_leases`)
	}
	refused := func(what string, err error, words ...string) {
		t.Helper()
		if err == nil {
			t.Fatalf("%s: not refused", what)
		}
		for _, w := range words {
			if !strings.Contains(err.Error(), w) {
				t.Fatalf("%s: %q lacks %q", what, err, w)
			}
		}
	}

	if _, err := ask(mine, base, head); err != nil {
		t.Fatal(err)
	}
	first := leases()
	r.now = r.now.Add(20 * time.Minute) // longer than anybody waits for another's reservation
	said, err := ask(mine, base, head)
	if err != nil || !strings.Contains(said, "holds the branch already") || !strings.Contains(said, base+".."+head) {
		t.Fatalf("the same push again: %q %v", said, err)
	}
	if got := leases(); got != first {
		t.Fatalf("the reservation changed:\n%s\n%s", first, got)
	}
	_, err = ask(mine, base, other)
	refused("another commit", err, "holds the branch itself", "may still be on its way", "Do not push", "git merge-base --is-ancestor "+head)
	_, err = ask(mine, other, strings.Repeat("e", 40))
	refused("another base", err, "holds the branch itself")
	_, err = ask(mine, head, head)
	refused("after the push landed", err, "Do not push again", "intelligence workflow landed --run "+mine+" --range "+base+".."+head)
	_, err = ask(mine, head, other)
	refused("the next commit after the push landed", err, "Do not push again", "--range "+base+".."+head)
	_, err = ask(theirs, base, other)
	refused("somebody else's reservation", err, "occupied")
	if strings.Contains(err.Error(), "itself") {
		t.Fatalf("it says that the run holds it: %v", err)
	}
	if got := leases(); got != first {
		t.Fatalf("a refusal changed the reservation:\n%s\n%s", first, got)
	}
}
