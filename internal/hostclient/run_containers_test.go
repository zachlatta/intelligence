package hostclient

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/runner"
)

const rcRun = "0123abcd-0000-4000-8000-000000000001"

type fakeRunContainers struct {
	created    []runner.CreateSpec
	execs      [][]string
	cps        []string
	removed    []bool
	removeReqs []runner.RemoveRequest
	gates      []string
	gateCmds   []string
	lands      []string
	landReqs   []runner.LandRequest
	verifies   []string
	verifyCmds []string
	failNext   error
	work       string // RunWorkDir's answer
}

func (f *fakeRunContainers) RunWorkDir(string) (string, error) {
	if f.work == "" {
		return "", runner.ErrNoRun
	}
	return f.work, nil
}

func (f *fakeRunContainers) Land(_ context.Context, q runner.LandRequest) (runner.LandResult, error) {
	f.lands = append(f.lands, q.Sha+"/"+q.Attested)
	f.landReqs = append(f.landReqs, q)
	return runner.LandResult{Outcome: runner.LandLanded, Sha: q.Sha, Landed: q.Sha, Attempts: 1}, f.failNext
}

func (f *fakeRunContainers) Verify(_ context.Context, _ string, cmdID, sha, base string) (runner.VerifyResult, error) {
	f.verifies = append(f.verifies, sha+"/"+base)
	f.verifyCmds = append(f.verifyCmds, cmdID)
	return runner.VerifyResult{Outcome: runner.VerifyVerified, Sha: sha, Polls: 1}, f.failNext
}

func (f *fakeRunContainers) Gate(_ context.Context, _ string, cmdID, sha string, _, _ []string) (runner.GateResult, error) {
	f.gates = append(f.gates, sha)
	f.gateCmds = append(f.gateCmds, cmdID)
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

func (f *fakeRunContainers) RemoveCommand(ctx context.Context, req runner.RemoveRequest) (runner.RemoveResult, error) {
	f.removeReqs = append(f.removeReqs, req)
	return f.Remove(ctx, req.RunID, req.Collect)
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
		RunContainerRemoveKind: {
			`{}`,
			`{"runId":"` + rcRun + `","abandoned":true}`,                                                                  // missing containerId & generation
			`{"runId":"` + rcRun + `","containerId":"ir-0123abcd0000-g0"}`,                                                // missing generation
			`{"runId":"` + rcRun + `","generation":0}`,                                                                    // missing containerId
			`{"runId":"` + rcRun + `","containerId":"ir-0123abcd0000-g1","generation":0,"abandoned":true}`,                // containerId/generation mismatch
			`{"runId":"` + rcRun + `","containerId":"ir-0123abcd0000-g0","generation":-1,"abandoned":true}`,               // negative generation
			`{"runId":"` + rcRun + `","containerId":"ir-0123abcd0000-g0","generation":0,"abandoned":true,"collect":true}`, // abandoned + collect refused
		},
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
	if err != nil || res.RunContainer.Gate == nil || res.RunContainer.Gate.Head != sha || !res.RunContainer.Gate.Passed() || f.gates[0] != sha || f.gateCmds[0] != "c5" {
		t.Fatalf("gate: %+v %v (cmds %v)", res, err, f.gateCmds)
	}
	res, err = w.Execute(t.Context(), Command{ID: "c6", Kind: RunContainerLandKind, Args: json.RawMessage(`{"runId":"` + rcRun + `","sha":"` + sha + `","requestId":3}`)})
	if err != nil || res.RunContainer.Land == nil || res.RunContainer.Land.Outcome != runner.LandLanded || f.lands[0] != sha+"/" {
		t.Fatalf("land: %+v %v", res, err)
	}
	// The land is bound to its command, and to the generation and repository it was granted for.
	if q := f.landReqs[0]; q.CommandID != "c6" || q.RequestID != 3 || q.RunID != rcRun || q.Generation != nil || q.Repo != "" {
		t.Fatalf("land request %+v", q)
	}
	_, err = w.Execute(t.Context(), Command{ID: "c8", Kind: RunContainerLandKind, Args: json.RawMessage(`{"runId":"` + rcRun + `","sha":"` + sha +
		`","requestId":4,"generation":0,"repo":"https://github.com/acme/app"}`)})
	if q := f.landReqs[1]; err != nil || q.CommandID != "c8" || q.Generation == nil || *q.Generation != 0 || q.Repo != "https://github.com/acme/app" ||
		q.Redelivery {
		t.Fatalf("bound land request %+v %v", q, err)
	}
	// The second delivery of a command says so.
	_, err = w.Execute(t.Context(), Command{ID: "c8", Kind: RunContainerLandKind, Attempt: 2, Args: json.RawMessage(`{"runId":"` + rcRun + `","sha":"` + sha +
		`","requestId":4,"generation":0}`)})
	if q := f.landReqs[2]; err != nil || !q.Redelivery {
		t.Fatalf("redelivered land request %+v %v", q, err)
	}
	if _, err := w.Execute(t.Context(), Command{ID: "c9", Kind: RunContainerLandKind, Args: json.RawMessage(`{"runId":"` + rcRun + `","sha":"` + sha +
		`","requestId":5,"generation":-1}`)}); err == nil {
		t.Fatal("a negative generation was taken")
	}
	res, err = w.Execute(t.Context(), Command{ID: "c7", Kind: RunContainerVerifyKind, Args: json.RawMessage(`{"runId":"` + rcRun + `","sha":"` + sha + `","base":"` + strings.Repeat("b", 40) + `","verificationId":4}`)})
	if err != nil || res.RunContainer.Verify == nil || res.RunContainer.Verify.Outcome != runner.VerifyVerified || f.verifies[0] != sha+"/"+strings.Repeat("b", 40) || f.verifyCmds[0] != "c7" {
		t.Fatalf("verify: %+v %v (cmds %v)", res, err, f.verifyCmds)
	}
	// Unsafe command IDs are rejected before calling into the container runner.
	badIDs := []string{"", ".", "..", "../escape", "a/b", `a\b`, "a..b", ".hidden", "-flag", "id with space", "id\x00nul", "id;rm", "id$(x)", strings.Repeat("a", 129)}
	for _, badID := range badIDs {
		for _, tc := range []struct {
			kind string
			args string
		}{
			{RunContainerGateKind, `{"runId":"` + rcRun + `","sha":"` + sha + `","step":1}`},
			{RunContainerLandKind, `{"runId":"` + rcRun + `","sha":"` + sha + `","requestId":9}`},
			{RunContainerVerifyKind, `{"runId":"` + rcRun + `","sha":"` + sha + `","verificationId":9}`},
		} {
			if _, err := w.Execute(t.Context(), Command{ID: badID, Kind: tc.kind, Args: json.RawMessage(tc.args)}); err == nil {
				t.Errorf("%s accepted unsafe command ID %q", tc.kind, badID)
			}
		}
	}
	img := "ghcr.io/acme/intelligence-runtime@sha256:" + strings.Repeat("1", 64)
	res, err = w.Execute(t.Context(), Command{ID: "c4", Kind: RunContainerCreateKind, Args: json.RawMessage(`{"runId":"` + rcRun + `","generation":2,"image":"` + img + `","repo":"https://github.com/acme/app","branch":"wf-1","ttlSeconds":3600}`)})
	if err != nil || res.RunContainer.Create.Container != "ir-x-g0" || f.created[0].Generation != 2 || f.created[0].TTL.Hours() != 1 {
		t.Fatalf("create: %+v %v", res, err)
	}
}

func (f *fakeRunContainers) Paseo(context.Context, string) (*paseo.Client, error) {
	return nil, runner.ErrNoRun
}

// slowCreate is a host whose run container takes clone to come up (a slow private checkout),
// unless its context ends first. It keeps the deadline each create ran with.
type slowCreate struct {
	fakeRunContainers
	clone     time.Duration
	mu        sync.Mutex
	deadlines []time.Time
}

func (f *slowCreate) Create(ctx context.Context, s runner.CreateSpec) (runner.CreateResult, error) {
	d, _ := ctx.Deadline()
	f.mu.Lock()
	f.deadlines = append(f.deadlines, d)
	f.mu.Unlock()
	select {
	case <-ctx.Done():
		return runner.CreateResult{}, ctx.Err()
	case <-time.After(f.clone):
	}
	return f.fakeRunContainers.Create(ctx, s)
}

// A V2 run's container may take as long to come up as its create command lives (less a reserve for
// its teardown and failure report), not the host's ordinary command timeout: a slow clone that
// outlasts that timeout still finishes. A shorter parent limit and cancellation still end it, and
// other commands keep the ordinary timeout.
func TestRunContainerCreateHasTheStartupBudget(t *testing.T) {
	t.Parallel()
	img := "ghcr.io/acme/intelligence-runtime@sha256:" + strings.Repeat("1", 64)
	create := json.RawMessage(`{"runId":"` + rcRun + `","generation":1,"image":"` + img + `","repo":"https://github.com/acme/app","branch":"wf-1"}`)
	const timeout = 50 * time.Millisecond // the host's ordinary command timeout, on a short test clock
	newRunner := func(f *slowCreate) *Runner {
		w := &Watcher{RunContainers: f}
		return &Runner{Exec: w.Execute, Report: (&updates{}).report, Timeout: timeout}
	}

	// The clone takes six times the ordinary timeout and finishes well within the command's life.
	f := &slowCreate{clone: 6 * timeout}
	r := newRunner(f)
	expires := time.Now().Add(10 * time.Second)
	got := r.run(t.Context(), Command{ID: "c1", Kind: RunContainerCreateKind, Args: create, ExpiresAt: expires})
	if got.Status != CommandSucceeded {
		t.Fatalf("a slow clone within the command's life: %s %q", got.Status, got.Error)
	}
	if d := f.deadlines[0]; !d.Before(expires) || expires.Sub(d) > 2*time.Second {
		t.Fatalf("create deadline %v, want shortly before its expiry %v", d, expires)
	}

	// A parent with a shorter limit still ends it.
	f = &slowCreate{clone: time.Hour}
	r = newRunner(f)
	ctx, cancel := context.WithTimeout(t.Context(), 4*timeout)
	defer cancel()
	got = r.run(ctx, Command{ID: "c2", Kind: RunContainerCreateKind, Args: create, ExpiresAt: time.Now().Add(time.Hour)})
	if got.Status != CommandFailed || !strings.Contains(got.Error, "deadline exceeded") {
		t.Fatalf("under a shorter parent limit: %s %q", got.Status, got.Error)
	}
	if pd, _ := ctx.Deadline(); !f.deadlines[0].Equal(pd) {
		t.Fatalf("create deadline %v, want the parent's %v", f.deadlines[0], pd)
	}

	// Interrupted (the host client stopping): it ends at once.
	f = &slowCreate{clone: time.Hour}
	r = newRunner(f)
	ictx, interrupt := context.WithCancel(t.Context())
	time.AfterFunc(timeout, interrupt)
	start := time.Now()
	got = r.run(ictx, Command{ID: "c3", Kind: RunContainerCreateKind, Args: create, ExpiresAt: time.Now().Add(time.Hour)})
	if got.Status != CommandFailed || !strings.Contains(got.Error, "canceled") || time.Since(start) > 5*time.Second {
		t.Fatalf("interrupted: %s %q after %v", got.Status, got.Error, time.Since(start))
	}

	// A create queued close to its expiry ends before it, though the ordinary timeout is longer.
	f = &slowCreate{clone: time.Hour}
	r = &Runner{Exec: (&Watcher{RunContainers: f}).Execute, Report: (&updates{}).report, Timeout: time.Hour}
	soon := time.Now().Add(4 * timeout)
	got = r.run(t.Context(), Command{ID: "c4", Kind: RunContainerCreateKind, Args: create, ExpiresAt: soon})
	if d := f.deadlines[0]; !d.Before(soon) || got.Status != CommandFailed {
		t.Fatalf("a create about to expire: deadline %v, expiry %v, %s", d, soon, got.Status)
	}

	// Every other run container command keeps its own limit: exec, checkpoint and remove the
	// ordinary timeout.
	var execDeadline time.Time
	r = &Runner{Exec: func(ctx context.Context, c Command) (CommandResult, error) {
		execDeadline, _ = ctx.Deadline()
		return CommandResult{}, nil
	}, Report: (&updates{}).report, Timeout: time.Minute}
	r.run(t.Context(), Command{ID: "c5", Kind: RunContainerExecKind, ExpiresAt: time.Now().Add(time.Hour),
		Args: json.RawMessage(`{"runId":"` + rcRun + `","argv":["make","test"]}`)})
	if time.Until(execDeadline) > time.Minute {
		t.Fatalf("exec deadline in %v, want the ordinary timeout", time.Until(execDeadline))
	}
}

// The production budget: a create queued for an hour may run 58 minutes, past the runner's 30
// minute ReadyTimeout, leaving two for its teardown and report. Whatever is left of a create's
// life, its deadline is within it.
func TestCreateDeadline(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	ordinary := now.Add(5 * time.Minute)
	for _, c := range []struct {
		expires, want time.Time
	}{
		{now.Add(time.Hour), now.Add(58 * time.Minute)},
		{now.Add(10 * time.Minute), now.Add(9 * time.Minute)},
		// Queued close to its expiry: still within it, with its reserve, never the ordinary
		// five minutes past it.
		{now.Add(4 * time.Minute), now.Add(4*time.Minute - 24*time.Second)},
		{now.Add(time.Minute), now.Add(54 * time.Second)},
		{now.Add(30 * time.Second), now.Add(27 * time.Second)},
		{time.Time{}, ordinary}, // no expiry: the ordinary timeout
	} {
		if got := createDeadline(now, ordinary, c.expires); !got.Equal(c.want) {
			t.Errorf("expiring %v: deadline %v, want %v", c.expires, got, c.want)
		}
	}
}

type fakeTrainContainers struct {
	fakeRunContainers
	trainCmds     []string
	trainAttempts []int
	trainArgs     []ContainerTrainArgs
	trainResult   ContainerTrainResult
	trainErr      error
}

func (f *fakeTrainContainers) Train(_ context.Context, cmdID string, attempt int, args ContainerTrainArgs) (ContainerTrainResult, error) {
	f.trainCmds = append(f.trainCmds, cmdID)
	f.trainAttempts = append(f.trainAttempts, attempt)
	f.trainArgs = append(f.trainArgs, args)
	return f.trainResult, f.trainErr
}

var _ TrainContainers = (*fakeTrainContainers)(nil)

func TestRunContainerTrainParseAndExecute(t *testing.T) {
	img := "ghcr.io/acme/intelligence-runtime@sha256:" + strings.Repeat("1", 64)
	sha := strings.Repeat("a", 40)
	base := strings.Repeat("b", 40)
	bsha := strings.Repeat("c", 64)
	trainID := "0123abcd-0000-4000-8000-000000009001"
	validJSON := `{"trainId":"` + trainID + `","repo":"https://github.com/acme/app","branch":"main","image":"` + img + `","rules":{"Branch":"main"},"items":[{"requestId":11,"runId":"` + rcRun + `","bundleId":"b-1","bundleSha":"` + bsha + `","bundleBytes":128,"baseSha":"` + base + `","headSha":"` + sha + `","title":"feat"}]}`

	parsed, err := ParseCommand(RunContainerTrainKind, json.RawMessage(validJSON))
	if err != nil {
		t.Fatalf("ParseCommand valid train: %v", err)
	}
	gotArgs, ok := parsed.(ContainerTrainArgs)
	if !ok || gotArgs.TrainID != trainID || len(gotArgs.Items) != 1 || gotArgs.Items[0].RequestID != 11 {
		t.Fatalf("unexpected parsed train args: %#v", parsed)
	}

	for _, bad := range []string{
		`{"trainId":"not-a-uuid","repo":"https://github.com/acme/app","branch":"main","image":"` + img + `","items":[{"runId":"` + rcRun + `","bundleId":"b1","bundleSha":"` + bsha + `","bundleBytes":10,"headSha":"` + sha + `"}]}`,
		`{"trainId":"` + trainID + `","repo":"https://github.com/acme/app","branch":"main","image":"ghcr.io/acme/runtime:latest","items":[{"runId":"` + rcRun + `","bundleId":"b1","bundleSha":"` + bsha + `","bundleBytes":10,"headSha":"` + sha + `"}]}`,
		`{"trainId":"` + trainID + `","repo":"https://github.com/acme/app","branch":"--bad","image":"` + img + `","items":[{"runId":"` + rcRun + `","bundleId":"b1","bundleSha":"` + bsha + `","bundleBytes":10,"headSha":"` + sha + `"}]}`,
		`{"trainId":"` + trainID + `","repo":"https://github.com/acme/app","branch":"main","image":"` + img + `","items":[]}`,
		`{"trainId":"` + trainID + `","repo":"https://github.com/acme/app","branch":"main","image":"` + img + `","items":[{"runId":"` + rcRun + `","bundleId":"../bad","bundleSha":"` + bsha + `","bundleBytes":10,"headSha":"` + sha + `"}]}`,
		`{"trainId":"` + trainID + `","repo":"https://github.com/acme/app","branch":"main","image":"` + img + `","items":[{"runId":"` + rcRun + `","bundleId":"b1","bundleSha":"notsha","bundleBytes":10,"headSha":"` + sha + `"}]}`,
		`{"trainId":"` + trainID + `","repo":"https://github.com/acme/app","branch":"main","image":"` + img + `","items":[{"runId":"` + rcRun + `","bundleId":"b1","bundleSha":"` + bsha + `","bundleBytes":0,"headSha":"` + sha + `"}]}`,
		`{"trainId":"` + trainID + `","repo":"https://github.com/acme/app","branch":"main","image":"` + img + `","items":[{"runId":"` + rcRun + `","bundleId":"b1","bundleSha":"` + bsha + `","bundleBytes":10,"headSha":"HEAD"}]}`,
		`{"trainId":"` + trainID + `","repo":"https://github.com/acme/app","branch":"main","image":"` + img + `","items":[{"runId":"` + rcRun + `","bundleId":"b1","bundleSha":"` + bsha + `","bundleBytes":10,"headSha":"` + sha + `"}],"extra":true}`,
	} {
		if _, err := ParseCommand(RunContainerTrainKind, json.RawMessage(bad)); err == nil {
			t.Errorf("accepted invalid train args: %s", bad)
		}
	}

	// Host with RunContainers that does not implement TrainContainers returns a clean error.
	w := &Watcher{RunContainers: &fakeRunContainers{}}
	if _, err := w.Execute(t.Context(), Command{ID: "cmd-train-1", Attempt: 1, Kind: RunContainerTrainKind, Args: json.RawMessage(validJSON)}); err == nil {
		t.Fatal("expected error when RunContainers does not implement TrainContainers")
	}

	// Host implementing TrainContainers dispatches with cmdID, attempt and parsed args.
	ft := &fakeTrainContainers{
		trainResult: ContainerTrainResult{Outcome: runner.TrainOutcomePushed, Base: base, Tip: sha, ReceiptDigest: bsha},
	}
	w.RunContainers = ft
	res, err := w.Execute(t.Context(), Command{ID: "cmd-train-2", Attempt: 2, Kind: RunContainerTrainKind, Args: json.RawMessage(validJSON)})
	if err != nil {
		t.Fatalf("Execute train: %v", err)
	}
	if res.RunContainer == nil || res.RunContainer.Train == nil || res.RunContainer.Train.Outcome != runner.TrainOutcomePushed {
		t.Fatalf("unexpected result: %+v", res)
	}
	if len(ft.trainCmds) != 1 || ft.trainCmds[0] != "cmd-train-2" || ft.trainAttempts[0] != 2 || ft.trainArgs[0].TrainID != trainID {
		t.Fatalf("unexpected dispatch: cmds=%v attempts=%v args=%+v", ft.trainCmds, ft.trainAttempts, ft.trainArgs)
	}
	if _, err := w.Execute(t.Context(), Command{ID: "../escape", Kind: RunContainerTrainKind, Args: json.RawMessage(validJSON)}); err == nil {
		t.Fatal("accepted unsafe command ID")
	}

	// RunContainerTrainKind gets the full ExpiresAt deadline (like land/gate).
	var gotDeadline time.Time
	r := &Runner{
		Exec: func(ctx context.Context, _ Command) (CommandResult, error) {
			gotDeadline, _ = ctx.Deadline()
			return CommandResult{}, nil
		},
		Report:  (&updates{}).report,
		Timeout: time.Minute,
	}
	expires := time.Now().Add(45 * time.Minute)
	r.run(t.Context(), Command{ID: "cmd-train-3", Kind: RunContainerTrainKind, ExpiresAt: expires, Args: json.RawMessage(validJSON)})
	if !gotDeadline.Equal(expires) {
		t.Fatalf("train deadline = %v, want %v", gotDeadline, expires)
	}
}
