package devbox_test

import (
	"errors"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/devbox"
)

// endRig is a box in the middle of its life, with a run at work on it.
func endRig(t *testing.T) *capRig {
	t.Helper()
	r := newCapRig(t)
	r.now = t0.Add(time.Hour)
	return r
}

// One action of the owner's: the run's work is saved and the run goes home, then the box is wiped and returned.
func TestTheOwnerEndsABoxWithWorkOnIt(t *testing.T) {
	t.Parallel()
	r := endRig(t)
	r.tick(0)
	r.want("running on devbox-cap-1", "ready")
	inst, err := r.rec.RequestEnd(t.Context(), r.accountID, "owner", r.inst.HostName)
	if err != nil || inst.ID != r.inst.ID || inst.State != "draining" {
		t.Fatalf("end = %+v, %v", inst, err)
	}
	if got := r.str(`SELECT draining FROM hosts WHERE name = $1`, r.inst.HostName); got != "true" {
		t.Error("it still takes new work")
	}
	r.tick(5 * time.Second)
	r.want("running on devbox-cap-1", "draining")
	// Unlike at a cap, a save that is slow or fails has time to work.
	r.failed(r.run, r.now)
	r.tick(5 * time.Minute)
	r.want("running on devbox-cap-1", "draining")
	if _, err := r.rec.RequestEnd(t.Context(), r.accountID, "owner", r.inst.ID); err != nil {
		t.Errorf("asked again: %v", err)
	}
	r.saved(r.run, r.saveCommand(r.run), "", r.now)
	r.tick(30 * time.Second)
	r.want("queued on seed-host", "deleted")
	r.wantIn("the move", r.lastEvent("moved"), "ended by the owner")
	if got := r.str(`SELECT delete_reason || ' ' || (SELECT count(*) FROM workflow_run_events WHERE run_id = $2 AND kind = 'cancel') FROM devbox_instances WHERE id = $1`, r.inst.ID, r.run); got != "manual 0" {
		t.Errorf("reason and cancels = %q", got)
	}
	if got := r.str(`SELECT count(*) FROM audit_events WHERE action = 'devbox.end'`); got != "1" {
		t.Errorf("%s audit events, want one", got)
	}
	if _, err := r.rec.RequestEnd(t.Context(), r.accountID, "owner", r.inst.ID); err != nil {
		t.Errorf("asked once it is gone: %v", err)
	}
}

// A container run cannot move to another host: the box takes nothing new and waits for it.
func TestAnEndedBoxWaitsForItsContainerRuns(t *testing.T) {
	t.Parallel()
	r := endRig(t)
	r.exec(`UPDATE workflow_runs SET runtime = 'container' WHERE id = $1`, r.run)
	if _, err := r.rec.RequestEnd(t.Context(), r.accountID, "owner", r.inst.ID); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		r.tick(time.Minute)
		r.want("running on devbox-cap-1", "draining")
	}
	if got := r.str(`SELECT draining FROM hosts WHERE name = $1`, r.inst.HostName); got != "true" {
		t.Error("it takes new work again")
	}
	r.exec(`UPDATE workflow_runs SET status = 'succeeded', finished_at = $2 WHERE id = $1`, r.run, r.now)
	r.tick(time.Minute)
	r.want("succeeded on devbox-cap-1", "deleted")
}

func TestOnlyABoxThatIsUpCanBeEnded(t *testing.T) {
	t.Parallel()
	r := endRig(t)
	for _, state := range []string{"provisioning", "bootstrapping", "wiping", "deleting", "deleted", "failed"} {
		r.exec(`UPDATE devbox_instances SET state = $2 WHERE id = $1`, r.inst.ID, state)
		if _, err := r.rec.RequestEnd(t.Context(), r.accountID, "owner", r.inst.ID); !errors.Is(err, devbox.ErrDevboxNotActive) {
			t.Errorf("%s: %v", state, err)
		}
	}
	r.exec(`UPDATE devbox_instances SET state = 'ready' WHERE id = $1`, r.inst.ID)
	if _, err := r.rec.RequestEnd(t.Context(), r.accountID+1, "owner", r.inst.ID); !errors.Is(err, devbox.ErrDevboxNotFound) {
		t.Errorf("another account: %v", err)
	}
	if got := r.str(`SELECT count(*) FROM devbox_instances WHERE end_requested_at IS NOT NULL`); got != "0" {
		t.Errorf("%s boxes asked to end", got)
	}
}
