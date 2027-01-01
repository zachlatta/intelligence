package hostclient

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/runner"
)

type fakeDirectRunner struct {
	turnSpec  runner.DirectTurnSpec
	checkSpec runner.DirectCheckSpec
	pushSpec  runner.MergePushSpec
}

func (f *fakeDirectRunner) Create(context.Context, runner.CreateSpec) (runner.CreateResult, error) {
	return runner.CreateResult{}, nil
}
func (f *fakeDirectRunner) Exec(context.Context, string, []string) (runner.ExecResult, error) {
	return runner.ExecResult{}, nil
}
func (f *fakeDirectRunner) Checkpoint(context.Context, string, string, *int) (runner.CheckpointResult, error) {
	return runner.CheckpointResult{}, nil
}
func (f *fakeDirectRunner) Remove(context.Context, string, bool) (runner.RemoveResult, error) {
	return runner.RemoveResult{}, nil
}
func (f *fakeDirectRunner) RemoveCommand(context.Context, runner.RemoveRequest) (runner.RemoveResult, error) {
	return runner.RemoveResult{}, nil
}
func (f *fakeDirectRunner) Gate(context.Context, string, string, string, []string, []string) (runner.GateResult, error) {
	return runner.GateResult{}, nil
}
func (f *fakeDirectRunner) Land(context.Context, runner.LandRequest) (runner.LandResult, error) {
	return runner.LandResult{}, nil
}
func (f *fakeDirectRunner) Verify(context.Context, string, string, string, string) (runner.VerifyResult, error) {
	return runner.VerifyResult{}, nil
}
func (f *fakeDirectRunner) Paseo(context.Context, string) (*paseo.Client, error) { return nil, nil }
func (f *fakeDirectRunner) RunWorkDir(string) (string, error)                    { return "", runner.ErrNoRun }
func (f *fakeDirectRunner) DirectTurn(_ context.Context, spec runner.DirectTurnSpec) (runner.DirectTurnResult, error) {
	f.turnSpec = spec
	return runner.DirectTurnResult{AgentID: "ag-direct-1", Status: "idle", Head: strings.Repeat("a", 40), Ahead: 1}, nil
}
func (f *fakeDirectRunner) DirectCheck(_ context.Context, spec runner.DirectCheckSpec) (runner.DirectCheckResult, error) {
	f.checkSpec = spec
	return runner.DirectCheckResult{Head: spec.Sha, Passed: true}, nil
}
func (f *fakeDirectRunner) MergePush(_ context.Context, spec runner.MergePushSpec) (runner.MergePushResult, error) {
	f.pushSpec = spec
	return runner.MergePushResult{Sha: spec.Sha, Ref: "refs/heads/merge/" + spec.Target + "/" + spec.RunID, Pushed: true}, nil
}

func TestDirectRunContainerCommandsParseAndExecute(t *testing.T) {
	t.Parallel()
	const runID = "11111111-2222-3333-4444-555555555555"
	sha := strings.Repeat("a", 40)

	// Invalid payloads fail closed.
	for _, tc := range []struct {
		kind string
		args string
	}{
		{RunContainerDirectTurnKind, `{"runId":"` + runID + `","role":"reviewer","reuseAgentId":"ag-1","prompt":"check"}`},
		{RunContainerDirectTurnKind, `{"runId":"` + runID + `","role":"builder","prompt":"build"}`},
		{RunContainerDirectTurnKind, `{"runId":"` + runID + `","role":"unknown","provider":"claude","prompt":"build"}`},
		{RunContainerDirectCheckKind, `{"runId":"` + runID + `","sha":"HEAD"}`},
		{RunContainerMergePushKind, `{"runId":"` + runID + `","sha":"` + sha + `","target":"../main"}`},
	} {
		if _, err := ParseCommand(tc.kind, json.RawMessage(tc.args)); err == nil {
			t.Errorf("ParseCommand(%s, %s) succeeded, want error", tc.kind, tc.args)
		}
	}

	rc := &fakeDirectRunner{}
	w := &Watcher{RunContainers: rc}

	turnRes, err := w.Execute(t.Context(), Command{
		ID:   "cmd-turn-1",
		Kind: RunContainerDirectTurnKind,
		Args: json.RawMessage(`{"runId":"` + runID + `","role":"builder","provider":"claude","model":"claude-opus-5-6","prompt":"Build it"}`),
	})
	if err != nil || turnRes.RunContainer == nil || turnRes.RunContainer.DirectTurn == nil || turnRes.RunContainer.DirectTurn.AgentID != "ag-direct-1" {
		t.Fatalf("DirectTurn execute: %+v, %v", turnRes, err)
	}
	if rc.turnSpec.CommandID != "cmd-turn-1" || rc.turnSpec.Role != runner.DirectRoleBuilder {
		t.Errorf("unexpected turn spec: %+v", rc.turnSpec)
	}

	checkRes, err := w.Execute(t.Context(), Command{
		ID:   "cmd-check-1",
		Kind: RunContainerDirectCheckKind,
		Args: json.RawMessage(`{"runId":"` + runID + `","sha":"` + sha + `"}`),
	})
	if err != nil || checkRes.RunContainer == nil || checkRes.RunContainer.DirectCheck == nil || !checkRes.RunContainer.DirectCheck.Passed {
		t.Fatalf("DirectCheck execute: %+v, %v", checkRes, err)
	}

	pushRes, err := w.Execute(t.Context(), Command{
		ID:   "cmd-push-1",
		Kind: RunContainerMergePushKind,
		Args: json.RawMessage(`{"runId":"` + runID + `","sha":"` + sha + `","target":"main"}`),
	})
	if err != nil || pushRes.RunContainer == nil || pushRes.RunContainer.MergePush == nil || !pushRes.RunContainer.MergePush.Pushed {
		t.Fatalf("MergePush execute: %+v, %v", pushRes, err)
	}
}
