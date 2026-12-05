package hostclient

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/runner"
)

const rcRun = "0123abcd-0000-4000-8000-000000000001"

type fakeRunContainers struct {
	created  []runner.CreateSpec
	execs    [][]string
	cps      []string
	removed  []bool
	gates    []string
	lands    []string
	verifies []string
	failNext error
}

func (f *fakeRunContainers) Land(_ context.Context, _ string, sha, attested string) (runner.LandResult, error) {
	f.lands = append(f.lands, sha+"/"+attested)
	return runner.LandResult{Outcome: runner.LandLanded, Sha: sha, Landed: sha, Attempts: 1}, f.failNext
}

func (f *fakeRunContainers) Verify(_ context.Context, _ string, sha, base string) (runner.VerifyResult, error) {
	f.verifies = append(f.verifies, sha+"/"+base)
	return runner.VerifyResult{Outcome: runner.VerifyVerified, Sha: sha, Polls: 1}, f.failNext
}

func (f *fakeRunContainers) Gate(_ context.Context, _ string, sha string) (runner.GateResult, error) {
	f.gates = append(f.gates, sha)
	return runner.GateResult{Head: sha, Source: runner.GatesFile, Checks: []runner.GateOutcome{{Name: "test", Result: runner.GatePass, Required: true}}}, f.failNext
}

func (f *fakeRunContainers) Create(_ context.Context, s runner.CreateSpec) (runner.CreateResult, error) {
	f.created = append(f.created, s)
	return runner.CreateResult{Container: "ir-x-g0", Head: strings.Repeat("a", 40)}, f.failNext
}

func (f *fakeRunContainers) Exec(_ context.Context, _ string, argv []string) (runner.ExecResult, error) {
	f.execs = append(f.execs, argv)
	return runner.ExecResult{Output: "ok"}, nil
}

func (f *fakeRunContainers) Checkpoint(_ context.Context, _ string, reason string, _ *int) (runner.CheckpointResult, error) {
	f.cps = append(f.cps, reason)
	return runner.CheckpointResult{CheckpointID: "cp"}, nil
}

func (f *fakeRunContainers) Remove(_ context.Context, _ string, collect bool) (runner.RemoveResult, error) {
	f.removed = append(f.removed, collect)
	return runner.RemoveResult{Container: "ir-x-g0"}, nil
}

func TestRunContainerCommandsParse(t *testing.T) {
	img := "ghcr.io/acme/intelligence-runtime@sha256:" + strings.Repeat("1", 64)
	good := map[string]string{
		RunContainerCreateKind:     `{"runId":"` + rcRun + `","generation":1,"image":"` + img + `","repo":"https://github.com/acme/app","branch":"wf-task-1","providers":["claude"],"memoryMb":4096}`,
		RunContainerExecKind:       `{"runId":"` + rcRun + `","argv":["make","test"]}`,
		RunContainerCheckpointKind: `{"runId":"` + rcRun + `","reason":"next","step":2}`,
		RunContainerRemoveKind:     `{"runId":"` + rcRun + `","collect":true}`,
		RunContainerGateKind:       `{"runId":"` + rcRun + `","sha":"` + strings.Repeat("a", 40) + `","step":1}`,
		RunContainerLandKind:       `{"runId":"` + rcRun + `","sha":"` + strings.Repeat("a", 40) + `","attested":"` + strings.Repeat("b", 40) + `","requestId":7}`,
		RunContainerVerifyKind:     `{"runId":"` + rcRun + `","sha":"` + strings.Repeat("a", 40) + `","base":"` + strings.Repeat("b", 40) + `","verificationId":3}`,
	}
	for kind, args := range good {
		if _, err := ParseCommand(kind, json.RawMessage(args)); err != nil {
			t.Errorf("%s: %v", kind, err)
		}
	}
	bad := map[string][]string{
		RunContainerCreateKind: {
			`{"runId":"` + rcRun + `","image":"ghcr.io/acme/runtime:latest","repo":"https://github.com/acme/app","branch":"b"}`, // not pinned
			`{"runId":"` + rcRun + `","image":"` + img + `","repo":"https://x:y@example.com/acme/app","branch":"b"}`,            // credentials
			`{"runId":"` + rcRun + `","image":"` + img + `","repo":"https://github.com/acme/app","branch":"--x"}`,
			`{"runId":"nope","image":"` + img + `","repo":"https://github.com/acme/app","branch":"b"}`,
			`{"runId":"` + rcRun + `","image":"` + img + `","repo":"https://github.com/acme/app","branch":"b","privileged":true}`,
		},
		RunContainerExecKind:       {`{"runId":"` + rcRun + `","argv":[]}`, `{"argv":["ls"]}`},
		RunContainerCheckpointKind: {`{"runId":"` + rcRun + `","reason":"whenever"}`, `{"runId":"` + rcRun + `","reason":"collect"}`},
		RunContainerRemoveKind:     {`{}`},
		RunContainerGateKind: {
			`{"runId":"` + rcRun + `","sha":"HEAD","step":1}`, // a ref, not a commit's id
			`{"runId":"` + rcRun + `","sha":"` + strings.Repeat("a", 40) + `","step":-1}`,
			`{"sha":"` + strings.Repeat("a", 40) + `","step":1}`,
			`{"runId":"` + rcRun + `","sha":"` + strings.Repeat("a", 40) + `","step":1,"run":"rm -rf /"}`,
		},
		RunContainerVerifyKind: {
			`{"runId":"` + rcRun + `","sha":"HEAD","verificationId":1}`,
			`{"runId":"` + rcRun + `","sha":"` + strings.Repeat("a", 40) + `","base":"main","verificationId":1}`,
			`{"runId":"` + rcRun + `","sha":"` + strings.Repeat("a", 40) + `"}`,
			`{"runId":"` + rcRun + `","sha":"` + strings.Repeat("a", 40) + `","verificationId":1,"url":"http://x"}`,
		},
		RunContainerLandKind: {
			`{"runId":"` + rcRun + `","sha":"HEAD","requestId":1}`,
			`{"runId":"` + rcRun + `","sha":"` + strings.Repeat("a", 40) + `","attested":"main","requestId":1}`,
			`{"runId":"` + rcRun + `","sha":"` + strings.Repeat("a", 40) + `"}`,
			`{"runId":"` + rcRun + `","sha":"` + strings.Repeat("a", 40) + `","requestId":1,"force":true}`,
		},
	}
	for kind, list := range bad {
		for _, args := range list {
			if _, err := ParseCommand(kind, json.RawMessage(args)); err == nil {
				t.Errorf("%s accepted %s", kind, args)
			}
		}
	}
}

func TestRunContainerCommandsExecute(t *testing.T) {
	w := &Watcher{}
	cmd := Command{ID: "c1", Kind: RunContainerCheckpointKind, Args: json.RawMessage(`{"runId":"` + rcRun + `","reason":"back"}`)}
	if _, err := w.Execute(t.Context(), cmd); err == nil || !strings.Contains(err.Error(), "HOST_RUNNER") {
		t.Fatalf("a host without the runner: %v", err)
	}
	f := &fakeRunContainers{}
	w.RunContainers = f
	res, err := w.Execute(t.Context(), cmd)
	if err != nil || res.RunContainer == nil || res.RunContainer.Checkpoint == nil || res.RunContainer.Checkpoint.CheckpointID != "cp" || f.cps[0] != "back" {
		t.Fatalf("checkpoint: %+v %v", res, err)
	}
	res, err = w.Execute(t.Context(), Command{ID: "c2", Kind: RunContainerExecKind, Args: json.RawMessage(`{"runId":"` + rcRun + `","argv":["make","test"]}`)})
	if err != nil || res.RunContainer.Exec.Output != "ok" || strings.Join(f.execs[0], " ") != "make test" {
		t.Fatalf("exec: %+v %v", res, err)
	}
	res, err = w.Execute(t.Context(), Command{ID: "c3", Kind: RunContainerRemoveKind, Args: json.RawMessage(`{"runId":"` + rcRun + `","collect":true}`)})
	if err != nil || res.RunContainer.Remove.Container != "ir-x-g0" || !f.removed[0] {
		t.Fatalf("remove: %+v %v", res, err)
	}
	sha := strings.Repeat("b", 40)
	res, err = w.Execute(t.Context(), Command{ID: "c5", Kind: RunContainerGateKind, Args: json.RawMessage(`{"runId":"` + rcRun + `","sha":"` + sha + `","step":2}`)})
	if err != nil || res.RunContainer.Gate == nil || res.RunContainer.Gate.Head != sha || !res.RunContainer.Gate.Passed() || f.gates[0] != sha {
		t.Fatalf("gate: %+v %v", res, err)
	}
	res, err = w.Execute(t.Context(), Command{ID: "c6", Kind: RunContainerLandKind, Args: json.RawMessage(`{"runId":"` + rcRun + `","sha":"` + sha + `","requestId":3}`)})
	if err != nil || res.RunContainer.Land == nil || res.RunContainer.Land.Outcome != runner.LandLanded || f.lands[0] != sha+"/" {
		t.Fatalf("land: %+v %v", res, err)
	}
	res, err = w.Execute(t.Context(), Command{ID: "c7", Kind: RunContainerVerifyKind, Args: json.RawMessage(`{"runId":"` + rcRun + `","sha":"` + sha + `","base":"` + strings.Repeat("b", 40) + `","verificationId":4}`)})
	if err != nil || res.RunContainer.Verify == nil || res.RunContainer.Verify.Outcome != runner.VerifyVerified || f.verifies[0] != sha+"/"+strings.Repeat("b", 40) {
		t.Fatalf("verify: %+v %v", res, err)
	}
	img := "ghcr.io/acme/intelligence-runtime@sha256:" + strings.Repeat("1", 64)
	res, err = w.Execute(t.Context(), Command{ID: "c4", Kind: RunContainerCreateKind, Args: json.RawMessage(`{"runId":"` + rcRun + `","generation":2,"image":"` + img + `","repo":"https://github.com/acme/app","branch":"wf-1","ttlSeconds":3600}`)})
	if err != nil || res.RunContainer.Create.Container != "ir-x-g0" || f.created[0].Generation != 2 || f.created[0].TTL.Hours() != 1 {
		t.Fatalf("create: %+v %v", res, err)
	}
}

// A Grimm session's container is a run_container_create with session set: the host runs it keyed
// by the session's id, on the session's routes.
func TestRunContainerCreateCarriesASession(t *testing.T) {
	img := "ghcr.io/acme/intelligence-runtime@sha256:" + strings.Repeat("1", 64)
	rc := &fakeRunContainers{}
	w := &Watcher{RunContainers: rc}
	args := `{"runId":"` + rcRun + `","image":"` + img + `","repo":"https://github.com/acme/app","branch":"grimm/0123abcd","session":true}`
	if _, err := w.Execute(t.Context(), Command{ID: "c1", Kind: RunContainerCreateKind, Args: json.RawMessage(args)}); err != nil {
		t.Fatal(err)
	}
	if len(rc.created) != 1 || !rc.created[0].Session || rc.created[0].RunID != rcRun {
		t.Fatalf("created %+v", rc.created)
	}
}

func (f *fakeRunContainers) Paseo(context.Context, string) (*paseo.Client, error) {
	return nil, runner.ErrNoRun
}
