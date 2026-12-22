package runner

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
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
