package schedule

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

// With V1 off a schedule of a V1 workflow is not saved, changed, approved or resumed, by its owner or a host.
// One from before records each slot as refused with what to do, and one moved to a V2 workflow runs. Pausing
// and deleting one, and turning down a change of one, work.
func TestV1OffRefusesSchedulesOfV1Workflows(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	v2 := f.containerWorkflow()
	id := f.create(browser, Spec{Every: "1h"})
	paused := f.create(browser, Spec{Every: "1h", Paused: true})
	waiting, staged := f.create(agent, Spec{Every: "1h"}), f.create(agent, Spec{Every: "1h", Paused: true})
	otherHost, otherModel := f.create(browser, Spec{Every: "1h"}), f.create(browser, Spec{Every: "1h"})
	toHost, toModel := Patch{Host: ptr("host-2")}, Patch{Provider: ptr("claude"), Model: ptr("claude-opus-5-5"), Thinking: ptr("high")}
	f.ok(f.svc.Update(f.ctx, f.account, agent, otherHost, toHost))
	f.ok(f.svc.Update(f.ctx, f.account, agent, otherModel, toModel))
	all := []string{id, paused, waiting, staged, otherHost, otherModel}
	before := map[string]Schedule{}
	for _, s := range all {
		before[s] = f.get(s)
	}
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
	refused("another host asked for", f.svc.Update(f.ctx, f.account, agent, id, toHost))
	refused("another model asked for", f.svc.Update(f.ctx, f.account, agent, id, toModel))
	refused("a resume", f.svc.Resume(f.ctx, f.account, browser, paused, nil))
	for what, s := range map[string]string{"a new one": waiting, "a new paused one": staged, "another model": otherModel} {
		refused("the approval of "+what, f.svc.ApproveSeen(f.ctx, f.account, browser, s, before[s].UpdatedAt))
	}
	refused("the resume of a new one", f.svc.Resume(f.ctx, f.account, browser, waiting, ptr(before[waiting].UpdatedAt)))
	refused("the approval of another host", f.svc.ApproveHost(f.ctx, f.account, browser, otherHost, before[otherHost].HostChangeVersion()))
	for _, s := range all {
		if now := f.get(s); !reflect.DeepEqual(now, before[s]) {
			t.Errorf("a refusal changed the %s schedule to revision %d, %s", before[s].Status, now.Revision, now.Status)
		}
	}
	f.ok(f.svc.KeepHost(f.ctx, f.account, browser, otherHost, before[otherHost].HostChangeVersion()))
	f.ok(f.svc.KeepModel(f.ctx, f.account, browser, otherModel))
	f.ok(f.svc.Pause(f.ctx, f.account, browser, otherHost))
	f.ok(f.svc.Delete(f.ctx, f.account, browser, waiting))

	f.clock.Set(f.clock.Now().Add(time.Hour))
	f.tick()
	if got := f.firings(id); len(got) != 1 || got[0].outcome != "refused" || !strings.Contains(got[0].reason, "V1 is off") || !strings.Contains(got[0].reason, "Use a V2 workflow") {
		t.Errorf("the slot: %+v", got)
	}
	if n := f.runs(id); n != 0 {
		t.Errorf("%d runs, want none", n)
	}

	f.ok(f.svc.Update(f.ctx, f.account, browser, id, Patch{WorkflowID: &v2}))
	f.ok(f.svc.Update(f.ctx, f.account, browser, paused, Patch{WorkflowID: &v2}))
	f.ok(f.svc.Resume(f.ctx, f.account, browser, paused, nil))
	f.clock.Set(f.clock.Now().Add(time.Hour))
	f.tick()
	if n := f.runs(id); n != 1 {
		t.Errorf("%d runs on V2, want 1: %+v", n, f.firings(id))
	}

	// One whose V1 workflow is gone starts nothing anyway: it resumes as ever, and its slots say why.
	f.ok(f.svc.Engine.DeleteWorkflow(f.ctx, f.account, f.workflow))
	f.ok(f.svc.Resume(f.ctx, f.account, browser, otherHost, nil))
}
