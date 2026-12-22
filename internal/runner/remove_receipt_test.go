package runner

import (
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
	f.eng.stopping = f.flush(t)
	f.failNetwork(errors.New("the network fence is busy"))
	want := copies(line1+line2, line1+line2, line1+line2, line3)

	req := RemoveRequest{RunID: startRun, Collect: true, CommandID: removeCmd1}
	if _, err := f.m.RemoveCommand(t.Context(), req); err == nil {
		t.Fatal("expected cleanup failure")
	}

	// Restart host client after network recovers; redelivery must actually retry cleanup and succeed.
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
	f.check(t, "retried removal", res.Transcripts, want)
	gone(t, f.dir)

	// A subsequent redelivery after completion replays without duplicate cleanup.
	_, nwBefore := f.nw.counts()
	f.restart(t)
	res2, err := f.m.RemoveCommand(t.Context(), req)
	if err != nil || !res2.Replayed {
		t.Fatalf("replay after retry: %+v (%v)", res2, err)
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
			if _, nwAfter := f.nw.counts(); nwAfter != nwBefore {
				t.Fatalf("cleanup ran during uncertain redelivery: %d -> %d", nwBefore, nwAfter)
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
	pruneRemoveReceipts(dir, now, maxRemoveReceipts, "")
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

func jsonPad12(n int) string {
	b, _ := json.Marshal(n)
	s := string(b)
	for len(s) < 12 {
		s = "0" + s
	}
	return s
}
