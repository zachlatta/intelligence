package schedule

import (
	"strings"
	"testing"
	"time"
)

// With V1 off a schedule of a V1 workflow is not saved or changed, one from before records each slot as
// refused with what to do, and one moved to a V2 workflow runs.
func TestV1OffRefusesSchedulesOfV1Workflows(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	v2 := f.containerWorkflow()
	id := f.create(browser, Spec{Every: "1h"})
	f.svc.Engine.HostRuntimeOff = true
	refused := func(what string, err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), "V1 is off") || !strings.Contains(err.Error(), "Choose a V2 workflow") {
			t.Errorf("%s = %v", what, err)
		}
	}
	_, err := f.svc.Create(f.ctx, f.account, browser, Spec{WorkflowID: f.workflow, Name: "New", Input: "go", Every: "1h"})
	refused("a new schedule", err)
	refused("an edit", f.svc.Update(f.ctx, f.account, browser, id, Patch{Name: ptr("Renamed")}))

	f.clock.Set(f.clock.Now().Add(time.Hour))
	f.tick()
	if got := f.firings(id); len(got) != 1 || got[0].outcome != "refused" || !strings.Contains(got[0].reason, "V1 is off") || !strings.Contains(got[0].reason, "Use a V2 workflow") {
		t.Errorf("the slot: %+v", got)
	}
	if n := f.runs(id); n != 0 {
		t.Errorf("%d runs, want none", n)
	}

	if err := f.svc.Update(f.ctx, f.account, browser, id, Patch{WorkflowID: &v2}); err != nil {
		t.Fatalf("move to a V2 workflow: %v", err)
	}
	f.clock.Set(f.clock.Now().Add(time.Hour))
	f.tick()
	if n := f.runs(id); n != 1 {
		t.Errorf("%d runs on V2, want 1: %+v", n, f.firings(id))
	}
}
