package v2web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// Host-restart redelivery of run_container_gate reuses the same command ID, rejoins the
// running in-container check with only one execution, does not burn maxGateAttempts, and cannot
// double-record gate_attestations or gate_checks events.
func TestV2GateHostRestartRedeliveryRejoinsAndDoesNotDuplicate(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	ctx := t.Context()
	d := v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo})
	d.Steps = []workflow.Step{
		{ID: "build", Kind: workflow.KindStep, Title: "Do the work", Instructions: "Do {{input}}."},
		{ID: "meets", Kind: workflow.KindGate, Title: "Meets the request", Instructions: "Review it."},
		{ID: "ship", Kind: workflow.KindStep, Title: "Ship it", Instructions: "Ship it."},
	}
	run := g.start(g.workflow("GatedRestart", d), "Add a feature")
	g.pass()
	g.deliver()

	var orch string
	if err := g.d.Owner.QueryRow(ctx, `SELECT orchestrator_id FROM workflow_runs WHERE id = $1`, run).Scan(&orch); err != nil || orch == "" {
		t.Fatalf("orchestrator %q (%v)", orch, err)
	}
	g.daemon.SetAgents(runAgent(orch, ""), runAgent("builder-1", orch))
	work := filepath.Join(g.state, strings.ReplaceAll(run, "-", "")[:12], "work", "app")
	_ = os.MkdirAll(filepath.Join(work, ".intelligence"), 0o755)
	_ = os.WriteFile(filepath.Join(work, "feature.go"), []byte("package app\n"), 0o644)
	_ = os.WriteFile(filepath.Join(work, ".intelligence", "gates.yaml"), []byte("checks:\n  - {name: feature, run: test -f feature.go}\n"), 0o644)
	e2eGit(t, work, "add", ".")
	e2eGit(t, work, "commit", "-q", "-m", "feature")
	head := e2eGit(t, work, "rev-parse", "HEAD")

	if code, msg := g.sockMove(run, orch, `{"move":"next","summary":"built it"}`); code != http.StatusOK {
		t.Fatalf("into gate: %d %s", code, msg)
	}

	// Claim and hold the run_container_gate command (first delivery).
	held := g.deliverHolding(hostclient.RunContainerGateKind)
	if len(held) != 1 {
		t.Fatalf("expected 1 run_container_gate command, got %d", len(held))
	}
	cmd1 := held[0]
	if err := g.reg.UpdateCommand(ctx, "host-a", hostclient.CommandUpdate{ID: cmd1.ID, Status: hostclient.CommandRunning}, time.Now()); err != nil {
		t.Fatal(err)
	}

	// Pause the gate inside the container so we can cancel host 1 mid-flight.
	gateStarted := make(chan struct{})
	gateRelease := make(chan struct{})
	var startOnce sync.Once
	g.eng.Mu.Lock()
	g.eng.OnAttemptStart = func(kind string) {
		if kind == "gate" {
			startOnce.Do(func() { close(gateStarted) })
			<-gateRelease
		}
	}
	g.eng.Mu.Unlock()

	ctx1, cancel1 := context.WithCancel(ctx)
	errCh := make(chan error, 1)
	go func() {
		_, err := g.w.Execute(ctx1, cmd1.Wire())
		errCh <- err
	}()
	select {
	case <-gateStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for gate attempt to start")
	}
	// Host 1 restarts while gate is still running in the container.
	cancel1()
	if err := <-errCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("host 1 Execute returned %v, want context.Canceled", err)
	}

	// While gate is still running, orchestrator's next move sees it still running and does NOT queue a second command.
	if code, msg := g.sockMove(run, orch, `{"move":"next"}`); code != http.StatusConflict || !strings.Contains(msg, "still running") {
		t.Fatalf("next while running after restart: %d %s", code, msg)
	}

	// Host 2 reconnects: fleet.Claim with Replay: true redelivers the EXACT same cmd.ID.
	replayed, err := g.reg.Claim(ctx, "host-a", fleet.ClaimOptions{Replay: true}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	var cmd2 *fleet.Command
	for i := range replayed {
		if replayed[i].Kind == hostclient.RunContainerGateKind {
			cmd2 = &replayed[i]
		}
	}
	if cmd2 == nil || cmd2.ID != cmd1.ID || cmd2.Attempts != 2 {
		t.Fatalf("redelivered gate command = %+v, want same ID %s with attempts=2", cmd2, cmd1.ID)
	}

	// Restarted host rejoins the running gate.
	w2 := g.restartedHost()
	type execOut struct {
		res hostclient.CommandResult
		err error
	}
	doneCh := make(chan execOut, 1)
	go func() {
		res, err := w2.Execute(ctx, cmd2.Wire())
		doneCh <- execOut{res, err}
	}()

	time.Sleep(80 * time.Millisecond)
	close(gateRelease)
	got := <-doneCh
	if got.err != nil || got.res.RunContainer == nil || got.res.RunContainer.Gate == nil || !got.res.RunContainer.Gate.Passed() {
		t.Fatalf("rejoined gate execute: %+v %v", got.res, got.err)
	}

	// Report completion; simulate duplicate report & CommandUpdated calls.
	u := hostclient.CommandUpdate{ID: cmd2.ID, Status: hostclient.CommandSucceeded}
	u.Result, _ = json.Marshal(got.res)
	if err := g.reg.UpdateCommand(ctx, "host-a", u, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := g.reg.UpdateCommand(ctx, "host-a", u, time.Now()); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := g.h.App.Workflows().CommandUpdated(ctx, cmd2.ID); err != nil {
			t.Fatal(err)
		}
	}

	// Only 1 in-container gate execution happened.
	if n := g.eng.Gates.Load(); n != 1 {
		t.Fatalf("gate executed %d times, want 1", n)
	}
	// Only 1 run_container_gate command row exists (did not burn maxGateAttempts).
	if n := g.count(`SELECT count(*) FROM commands WHERE kind = 'run_container_gate' AND args->>'runId' = $1 AND args->>'sha' = $2`, run, head); n != 1 {
		t.Fatalf("%d run_container_gate command rows, want 1", n)
	}
	// Exactly 1 gate_attestations row and 1 gate_checks event.
	if n := g.count(`SELECT count(*) FROM gate_attestations WHERE run_id = $1 AND sha = $2 AND kind = 'check'`, run, head); n != 1 {
		t.Fatalf("%d gate_attestations check rows, want 1", n)
	}
	if n := g.count(`SELECT count(*) FROM workflow_run_events WHERE run_id = $1 AND kind = 'gate_checks'`, run); n != 1 {
		t.Fatalf("%d gate_checks events, want 1", n)
	}

	// With a passing review, the run leaves the gate cleanly.
	g.daemon.SetAgents(runAgent(orch, ""), runAgent("builder-1", orch), runAgent("reviewer-1", orch))
	if code, msg := g.sockMove(run, "reviewer-1", `{"move":"review","verdict":"pass","summary":"good"}`); code != http.StatusOK {
		t.Fatalf("review: %d %s", code, msg)
	}
	if code, msg := g.sockMove(run, orch, `{"move":"next","summary":"passed"}`); code != http.StatusOK {
		t.Fatalf("leave gate: %d %s", code, msg)
	}
	if _, _, step := g.run(run); step != 2 {
		t.Fatalf("step %d, want 2", step)
	}
}

// Host-restart redelivery of run_container_land and run_container_verify reuses the same command ID
// and rejoins each running operation with a single execution.
func TestV2LandAndVerifyHostRestartRedeliveryRejoins(t *testing.T) {
	t.Parallel()
	var depVer atomic.Value
	depVer.Store(strings.Repeat("0", 40))
	dep := newFakeDeploy(t, func() string { return depVer.Load().(string) })
	gates := "deploy_version_url: " + dep.srv.URL + "/healthz\ndeploy_timeout: 5s\nchecks:\n  - {name: readme, run: test -f README.md}\n"
	g, runs := landRigWith(t, 1, gates)
	ctx := t.Context()
	r := runs[0]

	g.landOne(r, "add a", map[string]string{"a.txt": "a\n"})
	heldLand := g.deliverHolding(hostclient.RunContainerLandKind)
	if len(heldLand) != 1 {
		t.Fatalf("expected 1 land command, got %d", len(heldLand))
	}
	landCmd := heldLand[0]
	if err := g.reg.UpdateCommand(ctx, "host-a", hostclient.CommandUpdate{ID: landCmd.ID, Status: hostclient.CommandRunning}, time.Now()); err != nil {
		t.Fatal(err)
	}

	landStarted := make(chan struct{})
	landRelease := make(chan struct{})
	verifyStarted := make(chan struct{})
	verifyRelease := make(chan struct{})
	var landOnce, verifyOnce sync.Once
	g.eng.Mu.Lock()
	g.eng.OnAttemptStart = func(kind string) {
		switch kind {
		case "land":
			landOnce.Do(func() { close(landStarted) })
			<-landRelease
		case "verify":
			verifyOnce.Do(func() { close(verifyStarted) })
			<-verifyRelease
		}
	}
	g.eng.Mu.Unlock()

	// Cancel host 1 mid-land.
	ctx1, cancel1 := context.WithCancel(ctx)
	landErrCh := make(chan error, 1)
	go func() {
		_, err := g.w.Execute(ctx1, landCmd.Wire())
		landErrCh <- err
	}()
	select {
	case <-landStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for land attempt to start")
	}
	cancel1()
	if err := <-landErrCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled land: %v", err)
	}

	// Host 2 reconnects and claims the exact same land command ID.
	cmds, err := g.reg.Claim(ctx, "host-a", fleet.ClaimOptions{Replay: true}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	var replayedLand *fleet.Command
	for i := range cmds {
		if cmds[i].ID == landCmd.ID {
			replayedLand = &cmds[i]
		}
	}
	if replayedLand == nil || replayedLand.Attempts != 2 {
		t.Fatalf("land not redelivered with same ID: %+v", cmds)
	}
	w2 := g.restartedHost()
	type execOut struct {
		res hostclient.CommandResult
		err error
	}
	landDone := make(chan execOut, 1)
	go func() {
		res, err := w2.Execute(ctx, replayedLand.Wire())
		landDone <- execOut{res, err}
	}()
	time.Sleep(80 * time.Millisecond)
	close(landRelease)
	gotLand := <-landDone
	if gotLand.err != nil || gotLand.res.RunContainer == nil || gotLand.res.RunContainer.Land == nil || gotLand.res.RunContainer.Land.Outcome != runner.LandLanded {
		t.Fatalf("rejoined land: %+v %v", gotLand.res, gotLand.err)
	}
	g.report(*replayedLand, &gotLand.res, "")
	if g.eng.Lands.Load() != 1 {
		t.Fatalf("land executed %d times, want 1", g.eng.Lands.Load())
	}
	if st := g.landStatuses(); st["landed"] != 1 {
		t.Fatalf("land status = %v", st)
	}

	// Now deploy verification is queued; make the fake deploy report the landed commit.
	landed := g.remoteGit("rev-parse", "main")
	depVer.Store(landed)

	heldVerify := g.deliverHolding(hostclient.RunContainerVerifyKind)
	if len(heldVerify) != 1 {
		t.Fatalf("expected 1 verify command, got %d", len(heldVerify))
	}
	verifyCmd := heldVerify[0]
	if err := g.reg.UpdateCommand(ctx, "host-a", hostclient.CommandUpdate{ID: verifyCmd.ID, Status: hostclient.CommandRunning}, time.Now()); err != nil {
		t.Fatal(err)
	}

	// Cancel host 2 mid-verify.
	ctx2, cancel2 := context.WithCancel(ctx)
	verifyErrCh := make(chan error, 1)
	go func() {
		_, err := w2.Execute(ctx2, verifyCmd.Wire())
		verifyErrCh <- err
	}()
	select {
	case <-verifyStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for verify attempt to start")
	}
	cancel2()
	if err := <-verifyErrCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled verify: %v", err)
	}

	// Host 3 reconnects and claims the exact same verify command ID.
	cmds, err = g.reg.Claim(ctx, "host-a", fleet.ClaimOptions{Replay: true}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	var replayedVerify *fleet.Command
	for i := range cmds {
		if cmds[i].ID == verifyCmd.ID {
			replayedVerify = &cmds[i]
		}
	}
	if replayedVerify == nil || replayedVerify.Attempts != 2 {
		t.Fatalf("verify not redelivered with same ID: %+v", cmds)
	}
	w3 := g.restartedHost()
	verifyDone := make(chan execOut, 1)
	go func() {
		res, err := w3.Execute(ctx, replayedVerify.Wire())
		verifyDone <- execOut{res, err}
	}()
	time.Sleep(80 * time.Millisecond)
	close(verifyRelease)
	gotVerify := <-verifyDone
	if gotVerify.err != nil || gotVerify.res.RunContainer == nil || gotVerify.res.RunContainer.Verify == nil || gotVerify.res.RunContainer.Verify.Outcome != runner.VerifyVerified {
		t.Fatalf("rejoined verify: %+v %v", gotVerify.res, gotVerify.err)
	}
	g.report(*replayedVerify, &gotVerify.res, "")
	if g.eng.Verifies.Load() != 1 {
		t.Fatalf("verify executed %d times, want 1", g.eng.Verifies.Load())
	}
	if st := g.verificationStatuses(); st["verified"] != 1 {
		t.Fatalf("verification status = %v", st)
	}
}
