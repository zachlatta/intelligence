package runner

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// Concurrent RunGates calls given the same scratch base path must each use a unique scratch
// directory, must never delete a pre-existing sibling directory at that path, and must both pass.
func TestScratchIsolationRunGatesConcurrentAndPreservesSibling(t *testing.T) {
	t.Parallel()
	gateHold := filepath.Join(t.TempDir(), "release")
	started1 := filepath.Join(t.TempDir(), "started1")
	started2 := filepath.Join(t.TempDir(), "started2")
	// Check records its working directory, signals readiness, waits for release, and verifies
	// its own checkout still exists.
	checkScript := `pwd >> "$PWD_LOG"; touch "$STARTED_FILE"; i=0; while [ ! -f "$GATE_HOLD" ] && [ "$i" -lt 200 ]; do sleep 0.05 2>/dev/null || sleep 1; i=$((i+1)); done; test -f marker.txt`
	dir, head := gateRepo(t, map[string]string{
		"marker.txt":               "present\n",
		".intelligence/gates.yaml": "checks:\n  - {name: check, run: '" + checkScript + "'}\n",
	})
	scratchBase := filepath.Join(t.TempDir(), "gates", head[:12])
	if err := os.MkdirAll(scratchBase, 0o700); err != nil {
		t.Fatal(err)
	}
	siblingFile := filepath.Join(scratchBase, "sibling.keep")
	if err := os.WriteFile(siblingFile, []byte("keep\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pwdLog := filepath.Join(t.TempDir(), "pwds.txt")

	var wg sync.WaitGroup
	errs := make([]error, 2)
	results := make([]GateResult, 2)
	startedFiles := []string{started1, started2}
	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			env := append(gateEnv(t), "GATE_HOLD="+gateHold, "STARTED_FILE="+startedFiles[idx], "PWD_LOG="+pwdLog)
			results[idx], errs[idx] = RunGates(t.Context(), env, dir, head, scratchBase)
		}(i)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		_, err1 := os.Stat(started1)
		_, err2 := os.Stat(started2)
		if err1 == nil && err2 == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := os.WriteFile(gateHold, []byte("go\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	wg.Wait()

	for i := range 2 {
		if errs[i] != nil || !results[i].Passed() {
			t.Fatalf("invocation %d: res=%+v err=%v", i, results[i], errs[i])
		}
	}
	if _, err := os.Stat(siblingFile); err != nil {
		t.Fatalf("pre-existing sibling checkout file was deleted: %v", err)
	}
	raw, err := os.ReadFile(pwdLog)
	if err != nil {
		t.Fatal(err)
	}
	pwds := strings.Fields(string(raw))
	if len(pwds) != 2 || pwds[0] == pwds[1] {
		t.Fatalf("expected two distinct scratch working dirs, got %v", pwds)
	}
}

// RunLand must use a unique scratch worktree directory and must never remove a pre-existing
// sibling directory at o.Scratch.
func TestScratchIsolationRunLandPreservesSibling(t *testing.T) {
	t.Parallel()
	g := newLandRig(t, landGates)
	sha := g.commit(g.clone, "add a", map[string]string{"a.txt": "a\n"})
	scratchBase := filepath.Join(t.TempDir(), "land", sha[:12])
	if err := os.MkdirAll(scratchBase, 0o700); err != nil {
		t.Fatal(err)
	}
	siblingFile := filepath.Join(scratchBase, "sibling.keep")
	if err := os.WriteFile(siblingFile, []byte("keep\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	res := g.land(sha, sha, func(o *LandOptions) { o.Scratch = scratchBase })
	if res.Outcome != LandLanded {
		t.Fatalf("land: %+v", res)
	}
	if _, err := os.Stat(siblingFile); err != nil {
		t.Fatalf("pre-existing sibling file at o.Scratch was deleted: %v", err)
	}
	if wt := gitT(t, g.clone, "worktree", "list", "--porcelain"); strings.Count(wt, "worktree ") != 1 {
		t.Fatalf("worktrees left:\n%s", wt)
	}
}

// RunVerify must use a unique scratch worktree directory for smoke checks and must never remove
// a pre-existing sibling directory at o.Scratch.
func TestScratchIsolationRunVerifyPreservesSibling(t *testing.T) {
	t.Parallel()
	dep := newDeployEndpoint(t, "")
	g := newLandRig(t, verifyGates(dep.srv.URL, DeployReport, `test -f README.md`))
	sha := g.commit(g.clone, "add a", map[string]string{"a.txt": "a\n"})
	l := g.land(sha, "", nil)
	dep.version.Store(l.Landed)

	scratchBase := filepath.Join(t.TempDir(), "verify", l.Landed[:12])
	if err := os.MkdirAll(scratchBase, 0o700); err != nil {
		t.Fatal(err)
	}
	siblingFile := filepath.Join(scratchBase, "sibling.keep")
	if err := os.WriteFile(siblingFile, []byte("keep\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := append(g.env(), "GIT_AUTHOR_NAME=Run", "GIT_AUTHOR_EMAIL=run@example.com")
	res, err := RunVerify(context.Background(), env, g.clone, VerifyOptions{
		Sha: l.Landed, Base: l.Base, Branch: "main", Scratch: scratchBase,
		Interval: 10 * time.Millisecond, Timeout: 5 * time.Second,
	})
	if err != nil || res.Outcome != VerifyVerified {
		t.Fatalf("verify: %+v %v", res, err)
	}
	if _, err := os.Stat(siblingFile); err != nil {
		t.Fatalf("pre-existing sibling file at o.Scratch was deleted: %v", err)
	}
	if wt := gitT(t, g.clone, "worktree", "list", "--porcelain"); strings.Count(wt, "worktree ") != 1 {
		t.Fatalf("worktrees left:\n%s", wt)
	}
}

// Concurrent `intelligence runner gate` CLI invocations on the same commit must each allocate a
// unique scratch directory under <work>/.gates/ and never collide or delete each other's checkout.
func TestScratchIsolationMainGateConcurrent(t *testing.T) {
	t.Parallel()
	c := testConfig(t, "https://github.com/acme/app")
	dir := filepath.Join(c.Work, "app")
	if err := os.MkdirAll(c.Work, 0o755); err != nil {
		t.Fatal(err)
	}
	hold := filepath.Join(t.TempDir(), "release")
	startedDir := t.TempDir()
	checkScript := `touch "` + startedDir + `/$$"; i=0; while [ ! -f "` + hold + `" ] && [ "$i" -lt 200 ]; do sleep 0.05 2>/dev/null || sleep 1; i=$((i+1)); done; test -f marker.txt`
	gitT(t, c.Work, "init", "-q", "-b", "main", dir)
	_ = os.MkdirAll(filepath.Join(dir, ".intelligence"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, "marker.txt"), []byte("ok\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, ".intelligence", "gates.yaml"), []byte("checks:\n  - {name: ok, run: '"+checkScript+"'}\n"), 0o644)
	gitT(t, dir, "add", ".")
	gitT(t, dir, "commit", "-q", "-m", "first")
	head := gitT(t, dir, "rev-parse", "HEAD")

	out1 := filepath.Join(c.IO, "gate-cmd-1")
	out2 := filepath.Join(c.IO, "gate-cmd-2")
	outs := []string{out1, out2}
	codes := make([]int, 2)
	errStrs := make([]string, 2)
	var wg sync.WaitGroup
	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			env := map[string]string{
				EnvRunID: c.RunID, EnvRepo: c.Repo, EnvBranch: c.Branch, EnvIO: c.IO, EnvWork: c.Work,
			}
			var out, errb strings.Builder
			codes[idx] = Main(t.Context(), []string{"gate", "--sha", head, "--out", outs[idx]}, func(k string) string { return env[k] }, &out, &errb)
			errStrs[idx] = errb.String()
		}(i)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		entries, _ := os.ReadDir(startedDir)
		if len(entries) >= 2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := os.WriteFile(hold, []byte("go\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	for i := range 2 {
		if codes[i] != 0 {
			t.Fatalf("mainGate %d exited %d: %s", i, codes[i], errStrs[i])
		}
		res, err := ReadGateResult(outs[i])
		if err != nil || !res.Passed() {
			t.Fatalf("mainGate %d result: %+v %v", i, res, err)
		}
	}
}

// Two gates of one commit at once each run the environment's setup in a checkout of its own: neither
// removes the other's, nor a directory that was there before.
func TestScratchIsolationSetupConcurrent(t *testing.T) {
	t.Parallel()
	dir, head := gateRepo(t, map[string]string{"marker.txt": "present\n"})
	scratch := filepath.Join(t.TempDir(), "gates", head[:12])
	sibling := filepath.Join(scratch+"-setup", "sibling.keep")
	writeFiles(t, filepath.Dir(sibling), map[string]string{filepath.Base(sibling): "keep\n"})
	started := t.TempDir()
	// Each waits until both have started, then needs its own checkout still.
	setup := `touch "` + started + `/$$"; i=0; while [ "$(ls "` + started + `" | wc -l)" -lt 2 ] && [ "$i" -lt 200 ]; do sleep 0.05 2>/dev/null || sleep 1; i=$((i+1)); done; test -f marker.txt`
	b, err := json.Marshal(checkEnvironment{Setup: &EnvSetup{Run: []string{setup}, TimeoutSeconds: 60}})
	if err != nil {
		t.Fatal(err)
	}
	env := append(gateEnv(t), EnvCheckEnvironment+"="+string(b))
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			if o := setUpChecks(t.Context(), env, dir, head, scratch+"-setup"); o != nil {
				t.Errorf("the setup: %+v", *o)
			}
		})
	}
	wg.Wait()
	if n, err := os.ReadDir(started); err != nil || len(n) != 2 {
		t.Errorf("%d setups ran (%v)", len(n), err)
	}
	if !exists(sibling) {
		t.Error("a directory that was there before is gone")
	}
	if wt := gitT(t, dir, "worktree", "list", "--porcelain"); strings.Count(wt, "worktree ") != 1 {
		t.Errorf("worktrees left:\n%s", wt)
	}
}
