package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestAbandonedScopedCleanupRaceWithConcurrentReplacement(t *testing.T) {
	t.Parallel()
	f := newFinalRig(t)
	f.eng.up[1] = true
	gen0 := 0
	c0, err := ContainerName(startRun, 0)
	if err != nil {
		t.Fatal(err)
	}
	c1, err := ContainerName(startRun, 1)
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	var createErr, removeErr error
	var removeRes RemoveResult

	wg.Add(2)
	go func() {
		defer wg.Done()
		_, createErr = f.m.Create(t.Context(), startSpec(1))
	}()
	go func() {
		defer wg.Done()
		removeRes, removeErr = f.m.RemoveCommand(t.Context(), RemoveRequest{
			RunID:       startRun,
			ContainerID: c0,
			Generation:  &gen0,
			Abandoned:   true,
			CommandID:   removeCmd1,
		})
	}()
	wg.Wait()

	if createErr != nil {
		t.Fatalf("concurrent Create(1) failed: %v", createErr)
	}
	if removeErr != nil {
		t.Fatalf("concurrent scoped RemoveCommand(0) failed: %v", removeErr)
	}
	// Generation 1 MUST still be running and tracked by the manager.
	if running, _ := f.eng.Running(t.Context(), c1); !running {
		t.Fatalf("replacement container %s is not running after concurrent gen-0 cleanup (removeRes=%+v)", c1, removeRes)
	}
	if running, _ := f.eng.Running(t.Context(), c0); running {
		t.Fatalf("abandoned container %s is still running", c0)
	}
	if cur := f.m.record(startRun); cur == nil || cur.st.Generation != 1 || cur.st.Container != c1 {
		t.Fatalf("manager record = %+v, want generation 1 (%s)", cur, c1)
	}
}

func TestAbandonedScopedCleanupDelayedAfterReplacementLeavesReplacementUntouched(t *testing.T) {
	t.Parallel()
	f := newFinalRig(t)
	f.eng.up[1] = true
	if _, err := f.m.Create(t.Context(), startSpec(1)); err != nil {
		t.Fatalf("Create(1): %v", err)
	}
	gen0 := 0
	c0, _ := ContainerName(startRun, 0)
	c1, _ := ContainerName(startRun, 1)
	_, nwRemovedBefore := f.nw.counts()

	res, err := f.m.RemoveCommand(t.Context(), RemoveRequest{
		RunID:       startRun,
		ContainerID: c0,
		Generation:  &gen0,
		Abandoned:   true,
		CommandID:   removeCmd1,
	})
	if err != nil {
		t.Fatalf("delayed scoped RemoveCommand(0): %v", err)
	}
	if !res.AlreadyReplaced {
		t.Fatalf("AlreadyReplaced = false, want true (res=%+v)", res)
	}
	if running, _ := f.eng.Running(t.Context(), c1); !running {
		t.Fatalf("replacement %s was stopped by delayed gen-0 cleanup", c1)
	}
	if _, nwRemovedAfter := f.nw.counts(); nwRemovedAfter != nwRemovedBefore {
		t.Fatalf("delayed gen-0 cleanup removed network (%d -> %d)", nwRemovedBefore, nwRemovedAfter)
	}
}

func TestAbandonedScopedCleanupFailureAndRestartPreservesEvidence(t *testing.T) {
	t.Parallel()
	f := newFinalRig(t)
	gen0 := 0
	c0, _ := ContainerName(startRun, 0)
	writeFile(t, f.claude(finalClaude), line1+line2)

	// Fail network removal on the first attempt so cleanup partially fails after stopping container.
	f.nw.mu.Lock()
	f.nw.removeErr = errors.New("netfw busy")
	f.nw.mu.Unlock()
	res1, err := f.m.RemoveCommand(t.Context(), RemoveRequest{
		RunID:       startRun,
		ContainerID: c0,
		Generation:  &gen0,
		Abandoned:   true,
		CommandID:   removeCmd1,
	})
	if err == nil {
		t.Fatal("first attempt with failing network removal succeeded, want error")
	}
	if len(res1.Transcripts) == 0 {
		t.Fatalf("partial failure lost transcript evidence: %+v", res1.Transcripts)
	}

	// Simulate host process restart and clear the transient network error.
	f.nw.mu.Lock()
	f.nw.removeErr = nil
	f.nw.mu.Unlock()
	f.restart(t)
	if err := f.m.Resume(t.Context()); err != nil {
		t.Fatal(err)
	}

	// Retry the same command after restart -> completes cleanly and preserves transcript evidence.
	res2, err := f.m.RemoveCommand(t.Context(), RemoveRequest{
		RunID:       startRun,
		ContainerID: c0,
		Generation:  &gen0,
		Abandoned:   true,
		CommandID:   removeCmd1,
		Redelivery:  true,
	})
	if err != nil {
		t.Fatalf("retry after restart failed: %v", err)
	}
	if len(res2.Transcripts) != len(res1.Transcripts) {
		t.Fatalf("retry transcripts = %d, want %d", len(res2.Transcripts), len(res1.Transcripts))
	}

	// Duplicate redelivery after completion replays from local receipt.
	res3, err := f.m.RemoveCommand(t.Context(), RemoveRequest{
		RunID:       startRun,
		ContainerID: c0,
		Generation:  &gen0,
		Abandoned:   true,
		CommandID:   removeCmd1,
		Redelivery:  true,
	})
	if err != nil {
		t.Fatalf("duplicate redelivery failed: %v", err)
	}
	if !res3.Replayed || len(res3.Transcripts) != len(res2.Transcripts) {
		t.Fatalf("duplicate redelivery = %+v, want Replayed=true with %d transcripts", res3, len(res2.Transcripts))
	}
}

func TestAbandonedScopedCleanupFailsClosedOnAmbiguousState(t *testing.T) {
	t.Parallel()

	t.Run("corrupt run.json fails closed", func(t *testing.T) {
		t.Parallel()
		f := newFinalRig(t)
		f.m.Close()
		if err := os.WriteFile(filepath.Join(f.dir, "run.json"), []byte("{corrupt"), 0o600); err != nil {
			t.Fatal(err)
		}
		m2, err := NewManager(f.cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(m2.Close)

		gen0 := 0
		c0, _ := ContainerName(startRun, 0)
		if _, err := m2.RemoveCommand(t.Context(), RemoveRequest{
			RunID:       startRun,
			ContainerID: c0,
			Generation:  &gen0,
			Abandoned:   true,
			CommandID:   removeCmd1,
		}); err == nil || !strings.Contains(err.Error(), "ambiguous") {
			t.Fatalf("corrupt run.json error = %v, want ambiguous failure", err)
		}
		if running, _ := f.eng.Running(t.Context(), c0); !running {
			t.Fatal("ambiguous state stopped container instead of failing closed")
		}
	})

	t.Run("target generation newer than local record fails closed", func(t *testing.T) {
		t.Parallel()
		f := newFinalRig(t)
		gen1 := 1
		c1, _ := ContainerName(startRun, 1)
		c0, _ := ContainerName(startRun, 0)
		if _, err := f.m.RemoveCommand(t.Context(), RemoveRequest{
			RunID:       startRun,
			ContainerID: c1,
			Generation:  &gen1,
			Abandoned:   true,
			CommandID:   removeCmd1,
		}); err == nil || !strings.Contains(err.Error(), "ambiguous") {
			t.Fatalf("mismatched generation error = %v, want ambiguous failure", err)
		}
		if running, _ := f.eng.Running(t.Context(), c0); !running {
			t.Fatal("mismatched generation stopped gen-0 container instead of failing closed")
		}
	})

	t.Run("engine without ContainerRemover fails closed", func(t *testing.T) {
		t.Parallel()
		f := newFinalRig(t)
		// Wrap startEngine in a struct that only implements Engine (hiding ContainerRemover).
		type unscopedOnly struct{ Engine }
		f.cfg.Engine = unscopedOnly{f.eng}
		m2, err := NewManager(f.cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(m2.Close)
		gen0 := 0
		c0, _ := ContainerName(startRun, 0)
		if _, err := m2.RemoveCommand(t.Context(), RemoveRequest{
			RunID:       startRun,
			ContainerID: c0,
			Generation:  &gen0,
			Abandoned:   true,
			CommandID:   removeCmd1,
		}); err == nil || !strings.Contains(err.Error(), "container-scoped removal") {
			t.Fatalf("unscoped-only engine error = %v, want container-scoped removal failure", err)
		}
	})
}

func TestPruneRecoveredDirsBoundsCountAndAge(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

	writeEntry := func(name string, at time.Time) {
		dir := filepath.Join(root, name)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(recoveryMeta{
			RunID:       startRun,
			ContainerID: "ir-000000000000-g0",
			Generation:  0,
			Checkout:    "app",
			RecoveredAt: at,
		})
		if err := os.WriteFile(filepath.Join(dir, recoveryMetaName), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	writeEntry("expired-old", now.Add(-20*24*time.Hour))
	for i := range 5 {
		writeEntry(fmt.Sprintf("live-%d", i), now.Add(-time.Duration(5-i)*time.Hour))
	}
	pruneRecoveredDirs(root, now, 14*24*time.Hour, 3, "live-4")

	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if len(names) != 3 {
		t.Fatalf("remaining recovered dirs = %v, want 3 (bounded by limit and TTL)", names)
	}
	for _, n := range names {
		if n == "expired-old" || n == "live-0" || n == "live-1" {
			t.Fatalf("expected %s to be pruned, remaining=%v", n, names)
		}
	}
}

func initGitCheckout(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", dir, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init %s: %v %s", dir, err, out)
	}
}

func TestAbandonedScopedCleanupRetryWithNewCommandAndCrashBetweenMoveAndMeta(t *testing.T) {
	t.Parallel()

	t.Run("retry under a new command ID still surfaces preserved recovery", func(t *testing.T) {
		t.Parallel()
		f := newFinalRig(t)
		_, name, _ := CloneURL(startSpec(0).Repo)
		co := filepath.Join(f.dir, "work", name)
		initGitCheckout(t, co)
		writeFile(t, filepath.Join(co, "draft.txt"), "uncheckpointed\n")

		g0 := 0
		c0, _ := ContainerName(startRun, 0)
		r1, err := f.m.RemoveCommand(t.Context(), RemoveRequest{
			RunID: startRun, ContainerID: c0, Generation: &g0, Abandoned: true, CommandID: removeCmd1,
		})
		if err != nil || !r1.RecoveryKept || r1.RecoveryDir == "" {
			t.Fatalf("first cleanup = (%+v, %v), want RecoveryKept=true", r1, err)
		}
		// Retry under a brand-new command ID after runDir is already gone.
		r2, err := f.m.RemoveCommand(t.Context(), RemoveRequest{
			RunID: startRun, ContainerID: c0, Generation: &g0, Abandoned: true, CommandID: removeCmd2,
		})
		if err != nil || !r2.RecoveryKept || r2.RecoveryDir != r1.RecoveryDir {
			t.Fatalf("retry under new command = (%+v, %v), want RecoveryKept=true dir=%q", r2, err, r1.RecoveryDir)
		}
	})

	t.Run("crash between moving work and writing recovery.json repairs metadata on retry", func(t *testing.T) {
		t.Parallel()
		f := newFinalRig(t)
		_, name, _ := CloneURL(startSpec(0).Repo)
		co := filepath.Join(f.dir, "work", name)
		initGitCheckout(t, co)
		writeFile(t, filepath.Join(co, "draft.txt"), "uncheckpointed\n")

		// Simulate crash right after moving checkout into recovered/<run12>-g0/work/ before recovery.json is written.
		dst := filepath.Join(f.cfg.StateDir, recoveredDirName, filepath.Base(f.dir)+"-g0")
		dstWork := filepath.Join(dst, recoveredWorkSubdir)
		if err := os.MkdirAll(dstWork, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(co, filepath.Join(dstWork, name)); err != nil {
			t.Fatal(err)
		}
		f.restart(t)

		g0 := 0
		c0, _ := ContainerName(startRun, 0)
		r, err := f.m.RemoveCommand(t.Context(), RemoveRequest{
			RunID: startRun, ContainerID: c0, Generation: &g0, Abandoned: true, CommandID: removeCmd2,
		})
		if err != nil || !r.RecoveryKept || r.RecoveryDir == "" {
			t.Fatalf("after crash between move and meta = (%+v, %v), want RecoveryKept=true", r, err)
		}
		if _, err := os.Stat(filepath.Join(dst, recoveryMetaName)); err != nil {
			t.Fatalf("recovery.json not reconstructed: %v", err)
		}
		if b, err := os.ReadFile(filepath.Join(dstWork, name, "draft.txt")); err != nil || string(b) != "uncheckpointed\n" {
			t.Fatalf("preserved draft.txt = %q (%v)", b, err)
		}
	})
}

func TestAbandonedScopedCleanupPreservesAllWorkOutsideCheckout(t *testing.T) {
	t.Parallel()

	t.Run("preserves primary checkout, second clone, linked worktree, and loose files", func(t *testing.T) {
		t.Parallel()
		f := newFinalRig(t)
		_, name, _ := CloneURL(startSpec(0).Repo)
		co := filepath.Join(f.dir, "work", name)
		initGitCheckout(t, co)
		writeFile(t, filepath.Join(co, "primary.txt"), "primary\n")
		writeFile(t, filepath.Join(f.dir, "work", "second-clone", "notes.md"), "work beside checkout\n")
		writeFile(t, filepath.Join(f.dir, "work", "linked-wt", "wt.txt"), "worktree file\n")
		writeFile(t, filepath.Join(f.dir, "work", "loose.txt"), "loose work\n")

		g0 := 0
		c0, _ := ContainerName(startRun, 0)
		r, err := f.m.RemoveCommand(t.Context(), RemoveRequest{
			RunID: startRun, ContainerID: c0, Generation: &g0, Abandoned: true, CommandID: removeCmd1,
		})
		if err != nil || !r.RecoveryKept || !r.RecoveryUncommitted {
			t.Fatalf("cleanup = (%+v, %v), want RecoveryKept=true RecoveryUncommitted=true", r, err)
		}
		recRoot := filepath.Join(f.cfg.StateDir, filepath.FromSlash(r.RecoveryDir))
		recWork := filepath.Join(recRoot, recoveredWorkSubdir)
		for _, check := range []struct {
			rel, want string
		}{
			{filepath.Join(name, "primary.txt"), "primary\n"},
			{filepath.Join("second-clone", "notes.md"), "work beside checkout\n"},
			{filepath.Join("linked-wt", "wt.txt"), "worktree file\n"},
			{"loose.txt", "loose work\n"},
		} {
			if b, err := os.ReadFile(filepath.Join(recWork, check.rel)); err != nil || string(b) != check.want {
				t.Fatalf("recovered %s = %q (%v), want %q", check.rel, b, err, check.want)
			}
		}
		// Credentials and runtime dirs must NOT be in recovered/work/.
		for _, forbidden := range []string{"run.json", "io", "home"} {
			if _, err := os.Stat(filepath.Join(recWork, forbidden)); !os.IsNotExist(err) {
				t.Fatalf("recovered work dir unexpectedly contains %s", forbidden)
			}
		}
	})

	t.Run("preserves loose work even when there is no valid git checkout", func(t *testing.T) {
		t.Parallel()
		f := newFinalRig(t)
		writeFile(t, filepath.Join(f.dir, "work", "scratch-notes.txt"), "no git repo here\n")

		g0 := 0
		c0, _ := ContainerName(startRun, 0)
		r, err := f.m.RemoveCommand(t.Context(), RemoveRequest{
			RunID: startRun, ContainerID: c0, Generation: &g0, Abandoned: true, CommandID: removeCmd1,
		})
		if err != nil || !r.RecoveryKept || r.RecoveryDir == "" {
			t.Fatalf("no-checkout cleanup = (%+v, %v), want RecoveryKept=true", r, err)
		}
		recFile := filepath.Join(f.cfg.StateDir, filepath.FromSlash(r.RecoveryDir), recoveredWorkSubdir, "scratch-notes.txt")
		if b, err := os.ReadFile(recFile); err != nil || string(b) != "no git repo here\n" {
			t.Fatalf("recovered loose file = %q (%v)", b, err)
		}
	})
}

type flakyAbandonedRunningEngine struct {
	*startEngine
	mu         sync.Mutex
	runningErr error
}

func (e *flakyAbandonedRunningEngine) Running(ctx context.Context, container string) (bool, error) {
	e.mu.Lock()
	err := e.runningErr
	e.mu.Unlock()
	if err != nil {
		return false, err
	}
	return e.startEngine.Running(ctx, container)
}

func TestAbandonedScopedCleanupTransientEngineErrorIsRetryable(t *testing.T) {
	t.Parallel()
	f := newFinalRig(t)
	fe := &flakyAbandonedRunningEngine{startEngine: f.eng, runningErr: errors.New("Cannot connect to the Docker daemon")}
	f.cfg.Engine = fe
	f.restart(t)
	// Remove run.json to exercise Case 3 Engine.Running check.
	if err := os.Remove(filepath.Join(f.dir, "run.json")); err != nil {
		t.Fatal(err)
	}

	g0 := 0
	c0, _ := ContainerName(startRun, 0)
	res1, err := f.m.RemoveCommand(t.Context(), RemoveRequest{
		RunID: startRun, ContainerID: c0, Generation: &g0, Abandoned: true, CommandID: removeCmd1,
	})
	if err == nil {
		t.Fatal("expected error when Docker daemon is unavailable")
	}
	if res1.FailureKind != RemoveFailureTransient {
		t.Fatalf("FailureKind = %q, want %q", res1.FailureKind, RemoveFailureTransient)
	}
	if strings.Contains(strings.ToLower(err.Error()), "ambiguous") {
		t.Fatalf("transient engine error must not be labeled ambiguous: %v", err)
	}

	// Docker comes back up -> retry succeeds!
	fe.mu.Lock()
	fe.runningErr = nil
	fe.mu.Unlock()
	res2, err := f.m.RemoveCommand(t.Context(), RemoveRequest{
		RunID: startRun, ContainerID: c0, Generation: &g0, Abandoned: true, CommandID: removeCmd1, Redelivery: true,
	})
	if err != nil {
		t.Fatalf("retry after Docker recovery failed: %v (res=%+v)", err, res2)
	}
}

func TestAbandonedScopedCleanupNeverExecutesGuestGitConfig(t *testing.T) {
	t.Parallel()
	f := newFinalRig(t)
	_, name, _ := CloneURL(startSpec(0).Repo)
	co := filepath.Join(f.dir, "work", name)
	initGitCheckout(t, co)
	writeFile(t, filepath.Join(co, "draft.txt"), "uncheckpointed\n")
	// Write a valid commit ref so we also verify pure-Go HEAD reading works without running git.
	wantSHA := strings.Repeat("a", 40)
	writeFile(t, filepath.Join(co, ".git", "HEAD"), "ref: refs/heads/main\n")
	writeFile(t, filepath.Join(co, ".git", "refs", "heads", "main"), wantSHA+"\n")

	outside := t.TempDir()
	marker := filepath.Join(outside, "ran-on-host")
	hook := filepath.Join(co, "mon.sh")
	writeFile(t, hook, "#!/bin/sh\ntouch '"+marker+"'\n")
	if err := os.Chmod(hook, 0o700); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", co, "config", "core.fsmonitor", "./mon.sh").CombinedOutput(); err != nil {
		t.Fatalf("git config core.fsmonitor: %v %s", err, out)
	}
	if out, err := exec.Command("git", "-C", co, "config", "filter.evil.clean", "./mon.sh").CombinedOutput(); err != nil {
		t.Fatalf("git config filter.evil.clean: %v %s", err, out)
	}

	g0 := 0
	c0, _ := ContainerName(startRun, 0)
	r, err := f.m.RemoveCommand(t.Context(), RemoveRequest{
		RunID: startRun, ContainerID: c0, Generation: &g0, Abandoned: true, CommandID: removeCmd1,
	})
	if err != nil || !r.RecoveryKept {
		t.Fatalf("cleanup = (%+v, %v), want RecoveryKept=true", r, err)
	}
	if r.RecoveryHead != wantSHA {
		t.Fatalf("RecoveryHead = %q, want %q", r.RecoveryHead, wantSHA)
	}
	if _, serr := os.Stat(marker); !os.IsNotExist(serr) {
		t.Fatalf("guest-configured git command executed on the host (marker %s exists)", marker)
	}
}

func TestAbandonedScopedCleanupEdgeFilenames(t *testing.T) {
	t.Parallel()

	t.Run("repo checkout named app.clone is preserved", func(t *testing.T) {
		t.Parallel()
		f := newFinalRig(t)
		writeFile(t, filepath.Join(f.dir, "work", "app.clone", ".git", "HEAD"), strings.Repeat("b", 40)+"\n")
		writeFile(t, filepath.Join(f.dir, "work", "app.clone", "draft.txt"), "APP CLONE WORK\n")
		g0 := 0
		c0, _ := ContainerName(startRun, 0)
		r, err := f.m.RemoveCommand(t.Context(), RemoveRequest{
			RunID: startRun, ContainerID: c0, Generation: &g0, Abandoned: true, CommandID: removeCmd1,
		})
		if err != nil || !r.RecoveryKept {
			t.Fatalf("app.clone cleanup = (%+v, %v), want RecoveryKept=true", r, err)
		}
		got := filepath.Join(f.cfg.StateDir, filepath.FromSlash(r.RecoveryDir), recoveredWorkSubdir, "app.clone", "draft.txt")
		if b, err := os.ReadFile(got); err != nil || string(b) != "APP CLONE WORK\n" {
			t.Fatalf("app.clone draft = %q (%v)", b, err)
		}
	})

	t.Run("guest recovery.json beside checkout is preserved without colliding with metadata", func(t *testing.T) {
		t.Parallel()
		f := newFinalRig(t)
		_, name, _ := CloneURL(startSpec(0).Repo)
		initGitCheckout(t, filepath.Join(f.dir, "work", name))
		writeFile(t, filepath.Join(f.dir, "work", "recovery.json"), "GUEST RECOVERY FILE\n")
		g0 := 0
		c0, _ := ContainerName(startRun, 0)
		r, err := f.m.RemoveCommand(t.Context(), RemoveRequest{
			RunID: startRun, ContainerID: c0, Generation: &g0, Abandoned: true, CommandID: removeCmd1,
		})
		if err != nil || !r.RecoveryKept {
			t.Fatalf("cleanup = (%+v, %v), want RecoveryKept=true", r, err)
		}
		guestFile := filepath.Join(f.cfg.StateDir, filepath.FromSlash(r.RecoveryDir), recoveredWorkSubdir, "recovery.json")
		if b, err := os.ReadFile(guestFile); err != nil || string(b) != "GUEST RECOVERY FILE\n" {
			t.Fatalf("guest recovery.json = %q (%v)", b, err)
		}
		metaFile := filepath.Join(f.cfg.StateDir, filepath.FromSlash(r.RecoveryDir), recoveryMetaName)
		if b, err := os.ReadFile(metaFile); err != nil || !strings.Contains(string(b), startRun) {
			t.Fatalf("metadata recovery.json = %q (%v)", b, err)
		}
	})

	for _, tc := range []struct{ name, rel string }{
		{"only tmp file", "notes.tmp"},
		{"only guest recovery.json", "recovery.json"},
		{"guest dot-clone directory", "mine.clone/notes.md"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFinalRig(t)
			writeFile(t, filepath.Join(f.dir, "work", filepath.FromSlash(tc.rel)), "EDGE WORK\n")
			g0 := 0
			c0, _ := ContainerName(startRun, 0)
			r, err := f.m.RemoveCommand(t.Context(), RemoveRequest{
				RunID: startRun, ContainerID: c0, Generation: &g0, Abandoned: true, CommandID: removeCmd1,
			})
			if err != nil || !r.RecoveryKept || r.RecoveryDir == "" {
				t.Fatalf("%s cleanup = (%+v, %v), want RecoveryKept=true", tc.name, r, err)
			}
			got := filepath.Join(f.cfg.StateDir, filepath.FromSlash(r.RecoveryDir), recoveredWorkSubdir, filepath.FromSlash(tc.rel))
			if b, err := os.ReadFile(got); err != nil || string(b) != "EDGE WORK\n" {
				t.Fatalf("%s recovered file = %q (%v)", tc.name, b, err)
			}
		})
	}
}

func TestAbandonedScopedCleanupDoesNotHangOnGuestFIFOs(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, co string)
	}{
		{
			name: "FIFO at .git/HEAD",
			setup: func(t *testing.T, co string) {
				if err := os.Remove(filepath.Join(co, ".git", "HEAD")); err != nil {
					t.Fatal(err)
				}
				if err := syscall.Mkfifo(filepath.Join(co, ".git", "HEAD"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "FIFO at loose ref",
			setup: func(t *testing.T, co string) {
				writeFile(t, filepath.Join(co, ".git", "HEAD"), "ref: refs/heads/main\n")
				refPath := filepath.Join(co, ".git", "refs", "heads", "main")
				if err := os.MkdirAll(filepath.Dir(refPath), 0o700); err != nil {
					t.Fatal(err)
				}
				_ = os.Remove(refPath)
				if err := syscall.Mkfifo(refPath, 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "FIFO at .git/packed-refs",
			setup: func(t *testing.T, co string) {
				writeFile(t, filepath.Join(co, ".git", "HEAD"), "ref: refs/heads/missing\n")
				packed := filepath.Join(co, ".git", "packed-refs")
				_ = os.Remove(packed)
				if err := syscall.Mkfifo(packed, 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFinalRig(t)
			_, name, _ := CloneURL(startSpec(0).Repo)
			co := filepath.Join(f.dir, "work", name)
			initGitCheckout(t, co)
			tc.setup(t, co)

			done := make(chan struct{})
			var r RemoveResult
			var err error
			go func() {
				defer close(done)
				g0 := 0
				c0, _ := ContainerName(startRun, 0)
				r, err = f.m.RemoveCommand(t.Context(), RemoveRequest{
					RunID: startRun, ContainerID: c0, Generation: &g0, Abandoned: true, CommandID: removeCmd1,
				})
			}()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatalf("%s: RemoveCommand hung on guest FIFO", tc.name)
			}
			if err != nil || !r.RecoveryKept {
				t.Fatalf("%s: RemoveCommand = (%+v, %v), want RecoveryKept=true without error", tc.name, r, err)
			}
			if r.RecoveryHead != "" {
				t.Fatalf("%s: RecoveryHead = %q, want empty", tc.name, r.RecoveryHead)
			}
		})
	}
}

func TestAbandonedScopedCleanupRefusesSymlinkAndTraversalReads(t *testing.T) {
	t.Parallel()
	externalSHA := strings.Repeat("c", 40)

	makeExternalRepo := func(t *testing.T) string {
		t.Helper()
		ext := filepath.Join(t.TempDir(), "host-repo")
		initGitCheckout(t, ext)
		writeFile(t, filepath.Join(ext, ".git", "HEAD"), externalSHA+"\n")
		return ext
	}

	t.Run("symlinked checkout directory", func(t *testing.T) {
		t.Parallel()
		f := newFinalRig(t)
		ext := makeExternalRepo(t)
		_, name, _ := CloneURL(startSpec(0).Repo)
		if err := os.Symlink(ext, filepath.Join(f.dir, "work", name)); err != nil {
			t.Fatal(err)
		}
		g0 := 0
		c0, _ := ContainerName(startRun, 0)
		r, err := f.m.RemoveCommand(t.Context(), RemoveRequest{
			RunID: startRun, ContainerID: c0, Generation: &g0, Abandoned: true, CommandID: removeCmd1,
		})
		if err != nil {
			t.Fatalf("RemoveCommand: %v", err)
		}
		if r.RecoveryHead != "" {
			t.Fatalf("symlinked checkout leaked external HEAD %q", r.RecoveryHead)
		}
	})

	t.Run("symlinked .git directory", func(t *testing.T) {
		t.Parallel()
		f := newFinalRig(t)
		ext := makeExternalRepo(t)
		_, name, _ := CloneURL(startSpec(0).Repo)
		co := filepath.Join(f.dir, "work", name)
		if err := os.MkdirAll(co, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(ext, ".git"), filepath.Join(co, ".git")); err != nil {
			t.Fatal(err)
		}
		g0 := 0
		c0, _ := ContainerName(startRun, 0)
		r, err := f.m.RemoveCommand(t.Context(), RemoveRequest{
			RunID: startRun, ContainerID: c0, Generation: &g0, Abandoned: true, CommandID: removeCmd1,
		})
		if err != nil {
			t.Fatalf("RemoveCommand: %v", err)
		}
		if r.RecoveryHead != "" {
			t.Fatalf("symlinked .git leaked external HEAD %q", r.RecoveryHead)
		}
	})

	t.Run("symlinked .git/HEAD", func(t *testing.T) {
		t.Parallel()
		f := newFinalRig(t)
		ext := makeExternalRepo(t)
		_, name, _ := CloneURL(startSpec(0).Repo)
		co := filepath.Join(f.dir, "work", name)
		initGitCheckout(t, co)
		if err := os.Remove(filepath.Join(co, ".git", "HEAD")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(ext, ".git", "HEAD"), filepath.Join(co, ".git", "HEAD")); err != nil {
			t.Fatal(err)
		}
		g0 := 0
		c0, _ := ContainerName(startRun, 0)
		r, err := f.m.RemoveCommand(t.Context(), RemoveRequest{
			RunID: startRun, ContainerID: c0, Generation: &g0, Abandoned: true, CommandID: removeCmd1,
		})
		if err != nil {
			t.Fatalf("RemoveCommand: %v", err)
		}
		if r.RecoveryHead != "" {
			t.Fatalf("symlinked .git/HEAD leaked external HEAD %q", r.RecoveryHead)
		}
	})

	t.Run("dot-dot ref traversal", func(t *testing.T) {
		t.Parallel()
		f := newFinalRig(t)
		_, name, _ := CloneURL(startSpec(0).Repo)
		co := filepath.Join(f.dir, "work", name)
		initGitCheckout(t, co)
		writeFile(t, filepath.Join(f.dir, "work", "outside-sha"), externalSHA+"\n")
		writeFile(t, filepath.Join(co, ".git", "HEAD"), "ref: refs/../../outside-sha\n")
		g0 := 0
		c0, _ := ContainerName(startRun, 0)
		r, err := f.m.RemoveCommand(t.Context(), RemoveRequest{
			RunID: startRun, ContainerID: c0, Generation: &g0, Abandoned: true, CommandID: removeCmd1,
		})
		if err != nil {
			t.Fatalf("RemoveCommand: %v", err)
		}
		if r.RecoveryHead != "" {
			t.Fatalf("dot-dot ref traversal leaked HEAD %q", r.RecoveryHead)
		}
	})
}
