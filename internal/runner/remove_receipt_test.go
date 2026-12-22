package runner

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	removeCmd1 = "11111111-0000-4000-8000-000000000001"
	removeCmd2 = "11111111-0000-4000-8000-000000000002"
)

func TestRemoveCommandPreservesCompletedEvidenceAcrossRestart(t *testing.T) {
	t.Parallel()
	f := newFinalRig(t)
	f.checkpoints(t)
	f.eng.stopping = f.flush(t)
	want := copies(line1+line2, line1+line2, line1+line2, line3)

	t0 := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	f.cfg.Now = func() time.Time { return t0 }
	f.restart(t)

	req := RemoveRequest{
		RunID:     startRun,
		Collect:   true,
		CommandID: removeCmd1,
		CreatedAt: t0.Add(-time.Minute),
		ExpiresAt: t0.Add(time.Hour),
	}
	res1, err := f.m.RemoveCommand(t.Context(), req)
	if err != nil {
		t.Fatalf("first RemoveCommand: %v", err)
	}
	f.check(t, "first removal", res1.Transcripts, want)
	if res1.Replayed || res1.Uncertain || res1.Container != containerOf(0) || res1.Generation == nil || *res1.Generation != 0 {
		t.Fatalf("first result = %+v", res1)
	}
	if res1.Checkpoint == nil || res1.Checkpoint.Head != strings.Repeat("a", 40) {
		t.Fatalf("first checkpoint = %+v", res1.Checkpoint)
	}
	gone(t, f.dir)
	_, nwRemovedBefore := f.nw.counts()

	// Inspect the receipt file: private permissions, outside guest mounts, no sensitive data.
	receiptPath := filepath.Join(f.cfg.StateDir, removeReceiptsDirName, removeCmd1+".json")
	st, err := os.Stat(receiptPath)
	if err != nil {
		t.Fatalf("stat receipt: %v", err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("receipt mode = %o, want 0600", st.Mode().Perm())
	}
	dirSt, err := os.Stat(filepath.Join(f.cfg.StateDir, removeReceiptsDirName))
	if err != nil || dirSt.Mode().Perm() != 0o700 {
		t.Fatalf("receipt dir mode = %v (%v), want 0700", dirSt.Mode().Perm(), err)
	}
	raw, err := os.ReadFile(receiptPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{line1, line2, line3, "hk_test", "irt_", "igt_", `"change"`} {
		if strings.Contains(string(raw), forbidden) {
			t.Fatalf("receipt contains forbidden material %q:\n%s", forbidden, raw)
		}
	}

	// Restart host client (new Manager on same StateDir) and redeliver the command.
	f.restart(t)
	req.Redelivery = true
	res2, err := f.m.RemoveCommand(t.Context(), req)
	if err != nil {
		t.Fatalf("redelivered RemoveCommand: %v", err)
	}
	f.check(t, "replayed removal", res2.Transcripts, want)
	if !res2.Replayed || res2.Uncertain || res2.Container != containerOf(0) || res2.Generation == nil || *res2.Generation != 0 {
		t.Fatalf("replayed result = %+v", res2)
	}
	if res2.Checkpoint == nil || res2.Checkpoint.Head != strings.Repeat("a", 40) {
		t.Fatalf("replayed checkpoint = %+v", res2.Checkpoint)
	}
	if _, nwRemovedAfter := f.nw.counts(); nwRemovedAfter != nwRemovedBefore {
		t.Fatalf("duplicate cleanup ran on replay: network removes %d -> %d", nwRemovedBefore, nwRemovedAfter)
	}
}

func TestRemoveCommandPreservesKeptCheckoutAndNoRawErrorsInReceipt(t *testing.T) {
	t.Parallel()
	f := newFinalRig(t)
	// Checkpoint fails with a sensitive raw error; checkout stays on host.
	writeFile(t, filepath.Join(f.dir, "work/app/.git/HEAD"), "ref: refs/heads/main\n")
	f.eng.exec = func([]string) ExecResult {
		return ExecResult{ExitCode: 1, Output: "RAW_SECRET_ERROR_DO_NOT_STORE"}
	}
	f.eng.stopping = f.flush(t)
	want := copies(line1+line2, line1+line2, line1+line2, line3)

	req := RemoveRequest{RunID: startRun, Collect: true, CommandID: removeCmd1}
	res1, err := f.m.RemoveCommand(t.Context(), req)
	if err != nil {
		t.Fatalf("first removal: %v", err)
	}
	if res1.Checkpoint != nil || !strings.Contains(res1.CheckpointError, checkoutKept) {
		t.Fatalf("first result = %+v", res1)
	}
	raw, err := os.ReadFile(filepath.Join(f.cfg.StateDir, removeReceiptsDirName, removeCmd1+".json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "RAW_SECRET_ERROR_DO_NOT_STORE") {
		t.Fatalf("receipt stored raw error:\n%s", raw)
	}

	// Restart and redeliver: preserves checkout outcome and final transcripts with no duplicate cleanup.
	_, nwBefore := f.nw.counts()
	f.restart(t)
	req.Redelivery = true
	res2, err := f.m.RemoveCommand(t.Context(), req)
	if err != nil {
		t.Fatalf("replayed removal: %v", err)
	}
	if !res2.Replayed || res2.Checkpoint != nil || !strings.Contains(res2.CheckpointError, checkoutKept) {
		t.Fatalf("replayed result = %+v", res2)
	}
	f.check(t, "replayed kept checkout", res2.Transcripts, want)
	if !isCheckout(filepath.Join(f.dir, "work/app")) {
		t.Fatal("kept checkout was removed on replay")
	}
	if _, nwAfter := f.nw.counts(); nwAfter != nwBefore {
		t.Fatalf("duplicate cleanup ran on replay: %d -> %d", nwBefore, nwAfter)
	}
}

func TestRemoveCommandDistinguishesCleanupFailureRetryFromCompletedWork(t *testing.T) {
	t.Parallel()
	f := newFinalRig(t)
	f.checkpoints(t)
	writeFile(t, filepath.Join(f.dir, "work/app/.git/HEAD"), "ref: refs/heads/main\n")
	f.eng.stopping = f.flush(t)
	f.failNetwork(errors.New("the network fence is busy"))
	want := copies(line1+line2, line1+line2, line1+line2, line3)

	req := RemoveRequest{RunID: startRun, Collect: true, CommandID: removeCmd1}
	res1, err := f.m.RemoveCommand(t.Context(), req)
	if err == nil {
		t.Fatal("expected cleanup failure")
	}
	if res1.Checkpoint == nil || res1.Checkpoint.Head != strings.Repeat("a", 40) {
		t.Fatalf("first attempt checkpoint = %+v", res1.Checkpoint)
	}

	// Restart host client after network recovers; redelivery must retry cleanup and preserve the
	// saved checkpoint, container identity, generation, and transcript outcome.
	f.eng.stopping = nil
	f.failNetwork(nil)
	f.restart(t)
	req.Redelivery = true
	res, err := f.m.RemoveCommand(t.Context(), req)
	if err != nil {
		t.Fatalf("retry after cleanup failure: %v", err)
	}
	if res.Replayed || res.Uncertain {
		t.Fatalf("retry after failure should execute cleanup, got %+v", res)
	}
	if res.Container != containerOf(0) || res.Generation == nil || *res.Generation != 0 {
		t.Fatalf("retry container/generation = %q / %v, want %q / 0", res.Container, res.Generation, containerOf(0))
	}
	if res.Checkpoint == nil || res.Checkpoint.Head != strings.Repeat("a", 40) || res.CheckpointError != "" {
		t.Fatalf("retry lost saved checkpoint outcome: cp=%+v err=%q", res.Checkpoint, res.CheckpointError)
	}
	f.check(t, "retried removal", res.Transcripts, want)
	gone(t, f.dir)

	// A subsequent redelivery after completion replays the exact outcome without duplicate cleanup.
	_, nwBefore := f.nw.counts()
	f.restart(t)
	res2, err := f.m.RemoveCommand(t.Context(), req)
	if err != nil || !res2.Replayed {
		t.Fatalf("replay after retry: %+v (%v)", res2, err)
	}
	if res2.Container != containerOf(0) || res2.Generation == nil || *res2.Generation != 0 ||
		res2.Checkpoint == nil || res2.Checkpoint.Head != strings.Repeat("a", 40) || res2.CheckpointError != "" {
		t.Fatalf("replay after retry = %+v", res2)
	}
	f.check(t, "replay after retry", res2.Transcripts, want)
	if _, nwAfter := f.nw.counts(); nwAfter != nwBefore {
		t.Fatalf("duplicate cleanup ran: %d -> %d", nwBefore, nwAfter)
	}
}

func TestRemoveCommandReportsUncertaintyWhenRecoveryImpossible(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		mutate func(t *testing.T, f *finalRig, req *RemoveRequest, clock *time.Time)
	}{
		{
			name: "missing receipt",
			mutate: func(t *testing.T, f *finalRig, _ *RemoveRequest, _ *time.Time) {
				if err := os.Remove(filepath.Join(f.cfg.StateDir, removeReceiptsDirName, removeCmd1+".json")); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "damaged receipt",
			mutate: func(t *testing.T, f *finalRig, _ *RemoveRequest, _ *time.Time) {
				p := filepath.Join(f.cfg.StateDir, removeReceiptsDirName, removeCmd1+".json")
				b, err := os.ReadFile(p)
				if err != nil {
					t.Fatal(err)
				}
				b[len(b)-2] ^= 0xff
				if err := os.WriteFile(p, b, 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "expired receipt",
			mutate: func(_ *testing.T, _ *finalRig, _ *RemoveRequest, clock *time.Time) {
				*clock = clock.Add(48 * time.Hour)
			},
		},
		{
			name: "different server",
			mutate: func(_ *testing.T, f *finalRig, _ *RemoveRequest, _ *time.Time) {
				f.cfg.Server = "https://other-server.example.test"
			},
		},
		{
			name: "different collect scope",
			mutate: func(_ *testing.T, _ *finalRig, req *RemoveRequest, _ *time.Time) {
				req.Collect = false
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFinalRig(t)
			f.checkpoints(t)
			now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
			f.cfg.Now = func() time.Time { return now }
			f.restart(t)

			req := RemoveRequest{RunID: startRun, Collect: true, CommandID: removeCmd1, CreatedAt: now.Add(-time.Minute)}
			if _, err := f.m.RemoveCommand(t.Context(), req); err != nil {
				t.Fatalf("first removal: %v", err)
			}
			_, nwBefore := f.nw.counts()

			tc.mutate(t, f, &req, &now)
			f.restart(t)
			req.Redelivery = true
			res, err := f.m.RemoveCommand(t.Context(), req)
			if err == nil || !res.Uncertain || res.UncertainReason == "" {
				t.Fatalf("expected uncertainty, got res=%+v err=%v", res, err)
			}
			if tc.name != "missing receipt" {
				if _, nwAfter := f.nw.counts(); nwAfter != nwBefore {
					t.Fatalf("cleanup ran during uncertain redelivery: %d -> %d", nwBefore, nwAfter)
				}
			}
		})
	}
}

func TestRemoveCommandDoesNotAffectReplacementContainer(t *testing.T) {
	t.Parallel()
	for _, loseReceipt := range []bool{false, true} {
		name := "intact receipt"
		if loseReceipt {
			name = "missing receipt"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFinalRig(t)
			f.checkpoints(t)
			now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
			f.cfg.Now = func() time.Time { return now }
			f.restart(t)

			// Remove generation 0.
			req := RemoveRequest{RunID: startRun, Collect: true, CommandID: removeCmd1, CreatedAt: now}
			res1, err := f.m.RemoveCommand(t.Context(), req)
			if err != nil {
				t.Fatalf("remove g0: %v", err)
			}
			if loseReceipt {
				if err := os.Remove(filepath.Join(f.cfg.StateDir, removeReceiptsDirName, removeCmd1+".json")); err != nil {
					t.Fatal(err)
				}
			}

			// Create replacement generation 1 on the same host later.
			now = now.Add(time.Minute)
			f.eng.up[1] = true
			if _, err := f.m.Create(t.Context(), startSpec(1)); err != nil {
				t.Fatalf("create g1: %v", err)
			}
			if f.eng.live() != 1 {
				t.Fatalf("expected g1 live, got %d", f.eng.live())
			}

			// Redeliver g0's removal command after restart: g1 must remain live and untouched!
			f.restart(t)
			if err := f.m.Resume(t.Context()); err != nil {
				t.Fatal(err)
			}
			req.Redelivery = true
			res2, err := f.m.RemoveCommand(t.Context(), req)
			if loseReceipt {
				if err == nil || !res2.Uncertain {
					t.Fatalf("expected uncertainty with missing receipt and replacement, got %+v (%v)", res2, err)
				}
			} else {
				if err != nil || !res2.Replayed || res2.Container != res1.Container {
					t.Fatalf("expected replay of g0, got %+v (%v)", res2, err)
				}
			}
			if f.eng.live() != 1 {
				t.Fatalf("replacement container g1 was affected: live=%d", f.eng.live())
			}
			if r := f.m.record(startRun); r == nil || r.st.Generation != 1 {
				t.Fatalf("replacement record was affected: %+v", r)
			}
		})
	}
}

func TestRemoveCommandReceiptStoreIsBoundedAndHandlesConcurrentOverlap(t *testing.T) {
	t.Parallel()
	f := newFinalRig(t)
	f.checkpoints(t)
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	f.cfg.Now = func() time.Time { return now }
	f.restart(t)

	// Overlapping concurrent deliveries of the same command must serialize cleanly.
	var wg sync.WaitGroup
	results := make([]RemoveResult, 2)
	errs := make([]error, 2)
	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = f.m.RemoveCommand(t.Context(), RemoveRequest{
				RunID: startRun, Collect: true, CommandID: removeCmd1, CreatedAt: now,
			})
		}(i)
	}
	wg.Wait()
	for i := range 2 {
		if errs[i] != nil {
			t.Fatalf("delivery %d failed: %v", i, errs[i])
		}
		if results[i].Container != containerOf(0) || len(results[i].Transcripts) == 0 {
			t.Fatalf("delivery %d = %+v", i, results[i])
		}
	}
	if _, nwRemoved := f.nw.counts(); nwRemoved != 1 {
		t.Fatalf("expected exactly 1 network removal across overlapping deliveries, got %d", nwRemoved)
	}

	// Verify receipt directory stays bounded when many receipts accumulate.
	dir := filepath.Join(f.cfg.StateDir, removeReceiptsDirName)
	for i := range maxRemoveReceipts + 10 {
		id := strings.Replace(removeCmd2, "000000000002", jsonPad12(i+10), 1)
		rec := removeRecord{
			Version:   removeReceiptVersion,
			Server:    canonicalServer(f.cfg.Server),
			CommandID: id,
			RunID:     startRun,
			Collect:   true,
			State:     removeStateCompleted,
			CreatedAt: now.Add(time.Duration(i) * time.Second),
			ExpiresAt: now.Add(24 * time.Hour),
		}
		if err := writeRemoveRecord(filepath.Join(dir, id+".json"), rec); err != nil {
			t.Fatal(err)
		}
	}
	pruneRemoveReceipts(dir, now, defaultRemoveReceiptTTL, maxRemoveReceipts, "")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var jsonCount int
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".json") {
			jsonCount++
		}
	}
	if jsonCount > maxRemoveReceipts {
		t.Fatalf("receipt count = %d, want <= %d", jsonCount, maxRemoveReceipts)
	}
}

func TestRemoveCommandUnrecordedReceiptDoesNotDestroyReplacement(t *testing.T) {
	t.Parallel()
	for _, state := range []string{removeStateFailed, removeStateStarted} {
		t.Run(state, func(t *testing.T) {
			t.Parallel()
			f := newFinalRig(t)
			now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
			f.cfg.Now = func() time.Time { return now }
			if _, err := f.m.Remove(t.Context(), startRun, false); err != nil {
				t.Fatal(err)
			}
			f.restart(t)

			req := RemoveRequest{RunID: startRun, CommandID: removeCmd1, CreatedAt: now}
			if state == removeStateFailed {
				// First attempt sees no container record and fails cleanup -> receipt has HasGeneration=false.
				f.failNetwork(errors.New("busy"))
				if _, err := f.m.RemoveCommand(t.Context(), req); err == nil {
					t.Fatal("expected cleanup failure")
				}
				f.failNetwork(nil)
			} else {
				// Simulate a crash mid-removal when no container record existed (HasGeneration=false).
				recPath := filepath.Join(f.cfg.StateDir, removeReceiptsDirName, removeCmd1+".json")
				if err := writeRemoveRecord(recPath, removeRecord{
					Version:   removeReceiptVersion,
					Server:    canonicalServer(f.cfg.Server),
					CommandID: removeCmd1,
					RunID:     startRun,
					Collect:   false,
					State:     removeStateStarted,
					CreatedAt: now,
					ExpiresAt: now.Add(24 * time.Hour),
				}); err != nil {
					t.Fatal(err)
				}
			}

			// A replacement generation 1 starts on this host.
			now = now.Add(time.Minute)
			f.eng.up[1] = true
			if _, err := f.m.Create(t.Context(), startSpec(1)); err != nil {
				t.Fatalf("create replacement g1: %v", err)
			}
			f.restart(t)

			// Redelivery of the old command must report uncertainty and leave gen 1 live and untouched.
			req.Redelivery = true
			res, err := f.m.RemoveCommand(t.Context(), req)
			if err == nil || !res.Uncertain {
				t.Fatalf("expected uncertainty, got res=%+v err=%v", res, err)
			}
			if f.eng.live() != 1 {
				t.Fatalf("replacement container g1 was removed: live=%d", f.eng.live())
			}
			if cur := f.m.record(startRun); cur == nil || cur.st.Generation != 1 {
				t.Fatalf("replacement record was affected: %+v", cur)
			}
		})
	}
}

func TestRemoveCommandUndeliveredNoRecordSweepsAndReportsUncertainty(t *testing.T) {
	t.Parallel()
	f := newFinalRig(t)
	writeFile(t, filepath.Join(f.dir, "work/app/.git/HEAD"), "ref: refs/heads/main\n")
	if err := os.Remove(filepath.Join(f.dir, "run.json")); err != nil {
		t.Fatal(err)
	}
	f.restart(t)

	// Redelivery with no receipt and no container record must still sweep the unrecorded live
	// container, preserve kept-checkout info, and report uncertainty.
	res, err := f.m.RemoveCommand(t.Context(), RemoveRequest{
		RunID:      startRun,
		Collect:    true,
		CommandID:  removeCmd1,
		Redelivery: true,
		CreatedAt:  time.Now().UTC(),
	})
	if err == nil || !res.Uncertain || res.UncertainReason == "" {
		t.Fatalf("expected uncertainty, got res=%+v err=%v", res, err)
	}
	if f.eng.live() != 0 {
		t.Fatalf("unrecorded live container was left running: live=%d", f.eng.live())
	}
	if !strings.Contains(res.CheckpointError, checkoutKept) || !isCheckout(filepath.Join(f.dir, "work/app")) {
		t.Fatalf("kept checkout not preserved: cpErr=%q", res.CheckpointError)
	}
}

func TestRemoveCommandPrunesStaleTempAndOrphanLockFiles(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	ttl := 24 * time.Hour
	oldTime := now.Add(-25 * time.Hour)
	freshTime := now.Add(-time.Hour)

	touch := func(name string, mt time.Time) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, mt, mt); err != nil {
			t.Fatal(err)
		}
		return p
	}

	staleTmp := touch("stale.json.tmp", oldTime)
	freshTmp := touch("fresh.json.tmp", freshTime)
	staleOrphanLock := touch("orphan-old.lock", oldTime)
	freshOrphanLock := touch("orphan-fresh.lock", freshTime)
	heldOrphanLock := touch("orphan-held.lock", oldTime)

	// Live receipt and its lock (even if lock mtime is old) must stay.
	liveID := removeCmd1
	if err := writeRemoveRecord(filepath.Join(dir, liveID+".json"), removeRecord{
		Version:   removeReceiptVersion,
		Server:    "https://intel.example.test",
		CommandID: liveID,
		RunID:     startRun,
		Collect:   true,
		State:     removeStateCompleted,
		CreatedAt: freshTime,
		ExpiresAt: now.Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	liveLock := touch(liveID+".lock", oldTime)

	// Hold an exclusive flock on heldOrphanLock so pruning must not remove it.
	unlock, err := lockFile(t.Context(), heldOrphanLock)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()

	pruneRemoveReceipts(dir, now, ttl, maxRemoveReceipts, "")

	for _, gonePath := range []string{staleTmp, staleOrphanLock} {
		if _, err := os.Stat(gonePath); !os.IsNotExist(err) {
			t.Fatalf("expected %s to be pruned, stat err=%v", filepath.Base(gonePath), err)
		}
	}
	for _, keptPath := range []string{freshTmp, freshOrphanLock, heldOrphanLock, liveLock} {
		if _, err := os.Stat(keptPath); err != nil {
			t.Fatalf("expected %s to be kept, stat err=%v", filepath.Base(keptPath), err)
		}
	}
}

func TestRemoveCommandLiveContainerAfterFailedRemovalPreservesNewerWork(t *testing.T) {
	t.Parallel()
	for _, retryCollectFails := range []bool{false, true} {
		name := "retry collection succeeds with newer head"
		if retryCollectFails {
			name = "retry collection fails and keeps checkout"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFinalRig(t)
			writeFile(t, filepath.Join(f.dir, "work/app/.git/HEAD"), "ref: refs/heads/main\n")
			head := "a"
			failCollect := false
			f.eng.exec = func([]string) ExecResult {
				if failCollect {
					return ExecResult{ExitCode: 1, Output: "checkpoint failed on retry"}
				}
				b, _ := json.Marshal(Meta{Head: strings.Repeat(head, 40)})
				writeFile(t, filepath.Join(f.dir, "io", CheckpointDir, MetaName), string(b))
				return ExecResult{}
			}
			// Both Stop and RemoveRun fail on attempt 1 so the container survives after saving head A.
			down := errors.New("context canceled")
			f.eng.mu.Lock()
			f.eng.stopErr, f.eng.removeErr = down, down
			f.eng.mu.Unlock()

			req := RemoveRequest{RunID: startRun, Collect: true, CommandID: removeCmd1}
			res1, err := f.m.RemoveCommand(t.Context(), req)
			if err == nil {
				t.Fatal("expected attempt 1 cleanup failure")
			}
			if res1.Checkpoint == nil || res1.Checkpoint.Head != strings.Repeat("a", 40) {
				t.Fatalf("attempt 1 checkpoint = %+v, want head A", res1.Checkpoint)
			}
			if f.eng.live() != 1 {
				t.Fatalf("expected container still live after failed stop/remove, got %d", f.eng.live())
			}

			// Agents do more work while the container is still live; then host restarts and resumes.
			head = "b"
			laterWork := filepath.Join(f.dir, "work/app/later.txt")
			writeFile(t, laterWork, "work after checkpoint A")
			failCollect = retryCollectFails
			f.eng.mu.Lock()
			f.eng.stopErr, f.eng.removeErr = nil, nil
			f.eng.mu.Unlock()
			f.restart(t)
			if err := f.m.Resume(t.Context()); err != nil {
				t.Fatal(err)
			}

			req.Redelivery = true
			res2, err := f.m.RemoveCommand(t.Context(), req)
			if err != nil {
				t.Fatalf("retry RemoveCommand: %v", err)
			}
			if f.eng.live() != 0 {
				t.Fatalf("container still live after retry: %d", f.eng.live())
			}

			if !retryCollectFails {
				if res2.Checkpoint == nil || res2.Checkpoint.Head != strings.Repeat("b", 40) || res2.CheckpointError != "" {
					t.Fatalf("retry did not save newer head B: cp=%+v err=%q", res2.Checkpoint, res2.CheckpointError)
				}
				gone(t, f.dir)
				// Replay after restart returns newer head B.
				f.restart(t)
				res3, err := f.m.RemoveCommand(t.Context(), req)
				if err != nil || !res3.Replayed || res3.Checkpoint == nil || res3.Checkpoint.Head != strings.Repeat("b", 40) || res3.CheckpointError != "" {
					t.Fatalf("replay = %+v (%v)", res3, err)
				}
				return
			}

			// Retry collection failed: checkout and newer work must be kept, and CheckpointError
			// must be reported alongside the earlier checkpoint A.
			if _, err := os.Stat(laterWork); err != nil {
				t.Fatalf("newer work was deleted on failed retry collection: %v", err)
			}
			if !isCheckout(filepath.Join(f.dir, "work/app")) {
				t.Fatal("checkout was not kept on failed retry collection")
			}
			if !strings.Contains(res2.CheckpointError, checkoutKept) {
				t.Fatalf("expected CheckpointError mentioning %q, got %q", checkoutKept, res2.CheckpointError)
			}
			if res2.Checkpoint == nil || res2.Checkpoint.Head != strings.Repeat("a", 40) {
				t.Fatalf("expected earlier checkpoint A alongside CheckpointError, got %+v", res2.Checkpoint)
			}
			// Replay after restart also preserves CheckpointError and earlier checkpoint A.
			f.restart(t)
			res3, err := f.m.RemoveCommand(t.Context(), req)
			if err != nil || !res3.Replayed || !strings.Contains(res3.CheckpointError, checkoutKept) ||
				res3.Checkpoint == nil || res3.Checkpoint.Head != strings.Repeat("a", 40) {
				t.Fatalf("replay after failed retry collection = %+v (%v)", res3, err)
			}
		})
	}
}

type failingRunningEngine struct{ *startEngine }

func (failingRunningEngine) Running(context.Context, string) (bool, error) {
	return false, errors.New("docker inspect: timeout")
}

func TestRemoveCommandSurvivingContainerUncollectableAtRetryKeepsCheckout(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"container died without collect", "running inspect fails"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			f := newFinalRig(t)
			writeFile(t, filepath.Join(f.dir, "work/app/.git/HEAD"), "ref: refs/heads/main\n")
			f.eng.exec = func([]string) ExecResult {
				b, _ := json.Marshal(Meta{Head: strings.Repeat("a", 40)})
				writeFile(t, filepath.Join(f.dir, "io", CheckpointDir, MetaName), string(b))
				return ExecResult{}
			}
			// Both Stop and RemoveRun fail on attempt 1 so the container survives after saving head A.
			down := errors.New("cannot connect to the Docker daemon")
			f.eng.mu.Lock()
			f.eng.stopErr, f.eng.removeErr = down, down
			f.eng.mu.Unlock()

			req := RemoveRequest{RunID: startRun, Collect: true, CommandID: removeCmd1}
			res1, err := f.m.RemoveCommand(t.Context(), req)
			if err == nil || res1.Checkpoint == nil || res1.Checkpoint.Head != strings.Repeat("a", 40) || f.eng.live() != 1 {
				t.Fatalf("attempt 1 = %+v err=%v live=%d", res1, err, f.eng.live())
			}

			// Agents write newer work while the container is still live; before retry it either
			// dies without io/collect or Engine.Running returns an error.
			laterWork := filepath.Join(f.dir, "work/app/later.txt")
			writeFile(t, laterWork, "work after checkpoint A")
			f.eng.mu.Lock()
			f.eng.stopErr, f.eng.removeErr = nil, nil
			if mode == "container died without collect" {
				clear(f.eng.running)
			}
			f.eng.mu.Unlock()
			if mode == "running inspect fails" {
				f.cfg.Engine = failingRunningEngine{f.eng}
			}
			f.restart(t)
			if err := f.m.Resume(t.Context()); err != nil {
				t.Fatal(err)
			}

			req.Redelivery = true
			res2, err := f.m.RemoveCommand(t.Context(), req)
			if err != nil {
				t.Fatalf("retry RemoveCommand: %v", err)
			}
			if _, err := os.Stat(laterWork); err != nil {
				t.Fatalf("newer work was deleted on retry: %v", err)
			}
			if !isCheckout(filepath.Join(f.dir, "work/app")) {
				t.Fatal("checkout was not kept on disk")
			}
			if !strings.Contains(res2.CheckpointError, checkoutKept) {
				t.Fatalf("expected CheckpointError mentioning %q, got %q", checkoutKept, res2.CheckpointError)
			}
			if res2.Checkpoint == nil || res2.Checkpoint.Head != strings.Repeat("a", 40) {
				t.Fatalf("expected earlier checkpoint A preserved alongside CheckpointError, got %+v", res2.Checkpoint)
			}

			// Replay after restart preserves both CheckpointError and checkpoint A.
			f.restart(t)
			res3, err := f.m.RemoveCommand(t.Context(), req)
			if err != nil || !res3.Replayed || !strings.Contains(res3.CheckpointError, checkoutKept) ||
				res3.Checkpoint == nil || res3.Checkpoint.Head != strings.Repeat("a", 40) {
				t.Fatalf("replay = %+v (%v)", res3, err)
			}
		})
	}
}

func jsonPad12(n int) string {
	b, _ := json.Marshal(n)
	s := string(b)
	for len(s) < 12 {
		s = "0" + s
	}
	return s
}
