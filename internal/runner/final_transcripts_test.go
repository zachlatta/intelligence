package runner

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// What the agents' CLIs write while their container stops (its SIGTERM has the runner stop Paseo,
// and each CLI flush its session) is in the host's copies and in the removal's receipts.

const (
	finalClaude    = "3c1d2e3f-0000-4000-8000-0000000000a1"
	finalQuiet     = "3c1d2e3f-0000-4000-8000-0000000000a2"
	finalRollout   = "rollout-2026-12-20T10-15-30-" + arcLive + ".jsonl"
	finalQuietRoll = "rollout-2026-12-20T09-00-00-" + arcOther + ".jsonl"
	line1          = `{"n":1}` + "\n"
	line2          = `{"n":2}` + "\n"
	line3          = `{"n":3}` + "\n"
)

// finalRig is a started run whose agents have written sessions with all three providers.
type finalRig struct {
	*startRig
	home, dest string
}

func newFinalRig(t *testing.T) *finalRig {
	t.Helper()
	rig := newStartRig(t)
	rig.cfg.TranscriptDir = t.TempDir()
	rig.restart(t)
	rig.eng.up[0] = true
	if _, err := rig.m.Create(t.Context(), startSpec(0)); err != nil {
		t.Fatal(err)
	}
	f := &finalRig{startRig: rig, home: filepath.Join(rig.dir, "work", "home"), dest: rig.cfg.TranscriptDir}
	writeFile(t, f.claude(finalClaude), line1)
	writeFile(t, f.claude(finalQuiet), line1)
	writeFile(t, f.rollout(finalRollout), line1)
	writeFile(t, f.rollout(finalQuietRoll), line1)
	writeFile(t, agyFull(f.home, agySessA), line1)
	return f
}

func (f *finalRig) claude(id string) string {
	return filepath.Join(f.home, ".claude/projects/-work-app", id+".jsonl")
}

func (f *finalRig) rollout(name string) string {
	return filepath.Join(f.home, ".codex/sessions/2026/12/20", name)
}

// checkpoints has the run's container write a clean checkpoint (nothing past its base).
func (f *finalRig) checkpoints(t *testing.T) {
	f.eng.exec = func([]string) ExecResult {
		b, _ := json.Marshal(Meta{Head: strings.Repeat("a", 40)})
		writeFile(t, filepath.Join(f.dir, "io", CheckpointDir, MetaName), string(b))
		return ExecResult{}
	}
}

// flush is what the agents write as the container stops: each session grows, Codex's is archived,
// and a new Antigravity session appears.
func (f *finalRig) flush(t *testing.T) func(string) {
	return func(string) {
		writeFile(t, f.claude(finalClaude), line1+line2)
		writeFile(t, agyFull(f.home, agySessA), line1+line2)
		writeFile(t, agyFull(f.home, agySessB), line3)
		archived := filepath.Join(f.home, ".codex/archived_sessions", finalRollout)
		writeFile(t, f.rollout(finalRollout), line1+line2)
		if err := os.MkdirAll(filepath.Dir(archived), 0o700); err != nil {
			t.Error(err)
		}
		if err := os.Rename(f.rollout(finalRollout), archived); err != nil {
			t.Error(err)
		}
	}
}

func receipt(provider, session, path, body string) TranscriptFile {
	return TranscriptFile{Provider: provider, SessionID: session, Path: path, Bytes: int64(len(body)), SHA256: sum(body)}
}

// copies are the receipts of a removal whose sessions held these bodies (newAgy "" for no new
// Antigravity session); two sessions never change.
func copies(claude, codex, agy, newAgy string) map[string]TranscriptFile {
	project := ".claude/projects/" + TranscriptPrefix(startRun) + "-work-app/"
	day := codexRunDir(startRun) + "/2026/12/20/"
	out := map[string]TranscriptFile{}
	for body, f := range map[*string]TranscriptFile{
		&claude: receipt("claude", finalClaude, project+finalClaude+".jsonl", claude),
		&codex:  receipt("codex", strings.TrimSuffix(finalRollout, ".jsonl"), day+finalRollout, codex),
		&agy:    receipt("antigravity", agySessA, AntigravityTranscriptPath(startRun, agySessA), agy),
		&newAgy: receipt("antigravity", agySessB, AntigravityTranscriptPath(startRun, agySessB), newAgy),
	} {
		if *body != "" {
			out[*body+"|"+f.Path] = f
		}
	}
	for _, f := range []TranscriptFile{receipt("claude", finalQuiet, project+finalQuiet+".jsonl", line1),
		receipt("codex", strings.TrimSuffix(finalQuietRoll, ".jsonl"), day+finalQuietRoll, line1)} {
		out[line1+"|"+f.Path] = f
	}
	return out
}

// check compares the host's files (exactly those of want, 0600) and, unless got is nil, the
// receipts with want.
func (f *finalRig) check(t *testing.T, when string, got []TranscriptFile, want map[string]TranscriptFile) {
	t.Helper()
	var held []string
	var receipts []TranscriptFile
	for k, w := range want {
		body, p, _ := strings.Cut(k, "|")
		held = append(held, p+" -rw-------")
		receipts = append(receipts, w)
		if b, err := os.ReadFile(filepath.Join(f.dest, filepath.FromSlash(p))); err != nil || string(b) != body {
			t.Errorf("%s: the host's %s is %q (%v), want %q", when, p, b, err, body)
		}
	}
	slices.Sort(held)
	if files := destFiles(t, f.dest); !slices.Equal(files, held) {
		t.Errorf("%s: the host holds\n%v\nwant\n%v", when, files, held)
	}
	if got == nil {
		return
	}
	byPath := func(a, b TranscriptFile) int { return strings.Compare(a.Path, b.Path) }
	got = slices.SortedFunc(slices.Values(got), byPath)
	slices.SortFunc(receipts, byPath)
	if !slices.Equal(got, receipts) {
		t.Errorf("%s: receipts\n%+v\nwant\n%+v", when, got, receipts)
	}
}

func (f *finalRig) failNetwork(err error) {
	f.nw.mu.Lock()
	defer f.nw.mu.Unlock()
	f.nw.removeErr = err
}

// The last writes of all three providers, made while the container stops, are kept by every way a
// removal goes; a run whose agents write nothing then keeps what it had.
func TestRemovalKeepsWhatTheAgentsWriteAsTheContainerStops(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name                          string
		quiet, collect, restart, kept bool
	}{
		{name: "collect", collect: true},
		{name: "no collect"},
		{name: "after a restart", collect: true, restart: true},
		{name: "a kept checkout", collect: true, kept: true},
		{name: "a quiet stop", collect: true, quiet: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newFinalRig(t)
			if c.kept { // its last checkpoint fails (no exec): the checkout stays
				writeFile(t, filepath.Join(f.dir, "work/app/.git/HEAD"), "ref: refs/heads/main\n")
			} else {
				f.checkpoints(t)
			}
			want := copies(line1, line1, line1, "")
			if !c.quiet {
				f.eng.stopping = f.flush(t)
				want = copies(line1+line2, line1+line2, line1+line2, line3)
			}
			if c.restart {
				f.restart(t)
			}
			res, err := f.m.Remove(t.Context(), startRun, c.collect)
			if err != nil {
				t.Fatal(err)
			}
			f.check(t, "the removal", res.Transcripts, want)
			if (res.Checkpoint != nil) != (c.collect && !c.kept) || (res.CheckpointError != "") != c.kept {
				t.Errorf("checkpoint %+v, error %q", res.Checkpoint, res.CheckpointError)
			}
			if got := f.srv.revokedTokens(); !slices.Equal(got, []string{"irt_" + containerOf(0)}) {
				t.Errorf("revoked %v", got)
			}
			if row := f.srv.current(); row.Phase != PhaseRemoved {
				t.Errorf("row %+v", row)
			}
			if !c.kept {
				gone(t, f.dir)
				return
			}
			gone(t, filepath.Join(f.dir, "run.json"))
			gone(t, filepath.Join(f.dir, "io"))
			// Run again, its answer lost: the same checkout and the same receipts.
			res, err = f.m.Remove(t.Context(), startRun, true)
			if err != nil || !isCheckout(filepath.Join(f.dir, "work/app")) {
				t.Fatalf("the removal again: %v", err)
			}
			f.check(t, "the removal again", res.Transcripts, want)
		})
	}
}

// A removal whose cleanup fails has the last writes on the host already, its credential revoked,
// and its retry, in the same manager or a restarted one, gives their receipts.
func TestARetriedRemovalGivesTheLastWritesReceipts(t *testing.T) {
	t.Parallel()
	for _, restart := range []bool{false, true} {
		f := newFinalRig(t)
		f.checkpoints(t)
		f.eng.stopping = f.flush(t)
		f.failNetwork(errors.New("the network fence is busy"))
		want := copies(line1+line2, line1+line2, line1+line2, line3)
		if _, err := f.m.Remove(t.Context(), startRun, true); err == nil {
			t.Fatal("a removal that left the network succeeded")
		}
		f.check(t, "the failed removal", nil, want)
		if got := f.srv.revokedTokens(); len(got) != 1 {
			t.Errorf("revoked %v", got)
		}
		if row := f.srv.current(); row.Phase != PhaseFailed {
			t.Errorf("row %+v", row)
		}
		f.eng.stopping = nil
		f.failNetwork(nil)
		if restart {
			f.restart(t)
		}
		res, err := f.m.Remove(t.Context(), startRun, true)
		if err != nil {
			t.Fatal(err)
		}
		f.check(t, "the retry", res.Transcripts, want)
		gone(t, f.dir)
	}
}

// A removal that fails part way through the run's directory, the agents' home already gone, keeps
// the run's record and its receipts for the removal run again.
func TestARemovalThatLeftPartOfTheDirectoryKeepsItsReceipts(t *testing.T) {
	t.Parallel()
	skipAsRoot(t)
	f := newFinalRig(t)
	f.eng.stopping = f.flush(t)
	locked := filepath.Join(f.dir, "work", "locked")
	if err := os.MkdirAll(locked, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) }) //nolint:gosec // a directory needs search
	if _, err := f.m.Remove(t.Context(), startRun, false); err == nil {
		t.Fatal("a removal that left a directory succeeded")
	}
	gone(t, f.home)
	if m := mode(t, filepath.Join(f.dir, "run.json")); m != 0o600 {
		t.Errorf("the record's mode is %v", m)
	}
	if err := os.Chmod(locked, 0o700); err != nil { //nolint:gosec // a directory needs search
		t.Fatal(err)
	}
	f.eng.stopping = nil
	f.restart(t)
	res, err := f.m.Remove(t.Context(), startRun, false)
	if err != nil {
		t.Fatal(err)
	}
	f.check(t, "the retry", res.Transcripts, copies(line1+line2, line1+line2, line1+line2, line3))
	gone(t, f.dir)
}

// A container that could not be stopped or removed may still be writing: the removal fails, and
// the one that stops it takes the last writes.
func TestARemovalThatCannotStopTheContainerTakesTheLastWritesLater(t *testing.T) {
	t.Parallel()
	f := newFinalRig(t)
	f.eng.stopErr, f.eng.removeErr = errors.New("the engine is busy"), errors.New("the engine is busy")
	if _, err := f.m.Remove(t.Context(), startRun, false); err == nil {
		t.Fatal("a removal that stopped nothing succeeded")
	}
	f.check(t, "the failed removal", nil, copies(line1, line1, line1, ""))
	f.eng.stopErr, f.eng.removeErr = nil, nil
	f.eng.stopping = f.flush(t)
	res, err := f.m.Remove(t.Context(), startRun, false)
	if err != nil {
		t.Fatal(err)
	}
	f.check(t, "the retry", res.Transcripts, copies(line1+line2, line1+line2, line1+line2, line3))
}

// A session cut short or deleted as the container stops leaves the earlier, longer copy and its
// receipt, on the removal and on its retry.
func TestAStopThatCutsASessionShortKeepsTheEarlierCopy(t *testing.T) {
	t.Parallel()
	f := newFinalRig(t)
	for _, p := range []string{f.claude(finalClaude), f.rollout(finalRollout), agyFull(f.home, agySessA)} {
		writeFile(t, p, line1+line2)
	}
	f.eng.stopping = func(string) {
		writeFile(t, f.claude(finalClaude), "")
		writeFile(t, f.rollout(finalRollout), line1)
		if err := os.Remove(agyFull(f.home, agySessA)); err != nil {
			t.Error(err)
		}
	}
	f.failNetwork(errors.New("the network fence is busy"))
	if _, err := f.m.Remove(t.Context(), startRun, false); err == nil {
		t.Fatal("a removal that left the network succeeded")
	}
	f.eng.stopping = nil
	f.failNetwork(nil)
	f.restart(t)
	res, err := f.m.Remove(t.Context(), startRun, false)
	if err != nil {
		t.Fatal(err)
	}
	f.check(t, "the retry", res.Transcripts, copies(line1+line2, line1+line2, line1+line2, ""))
}

// A last copy that fails does not stop the removal, and gives a receipt only for a copy the host
// still holds.
func TestAFailedLastCopyGivesNoReceiptForWhatTheHostLacks(t *testing.T) {
	t.Parallel()
	f := newFinalRig(t)
	flush := f.flush(t)
	f.eng.stopping = func(c string) {
		flush(c)
		root := filepath.Join(f.dest, filepath.FromSlash(AntigravityTranscriptRoot))
		if err := os.RemoveAll(root); err != nil {
			t.Error(err)
		}
		writeFile(t, root, "not a directory")
	}
	res, err := f.m.Remove(t.Context(), startRun, false)
	if err != nil {
		t.Fatal(err)
	}
	gone(t, f.dir)
	for _, r := range res.Transcripts {
		if r.Provider == "antigravity" {
			t.Errorf("a receipt for a copy the host lacks: %+v", r)
		}
	}
	if n := len(res.Transcripts); n != 4 {
		t.Errorf("%d receipts, want the other providers' 4", n)
	}
}

// A removal with no record of the run that could not remove its network keeps the agents' home,
// and no credential, for the one run again.
func TestARemovalWithNoRecordKeepsTheHomeUntilItSucceeds(t *testing.T) {
	t.Parallel()
	f := newFinalRig(t)
	if err := os.Remove(filepath.Join(f.dir, "run.json")); err != nil {
		t.Fatal(err)
	}
	f.restart(t)
	f.failNetwork(errors.New("the network fence is busy"))
	if _, err := f.m.Remove(t.Context(), startRun, false); err == nil {
		t.Fatal("a removal that left the network succeeded")
	}
	gone(t, filepath.Join(f.dir, "io"))
	f.failNetwork(nil)
	res, err := f.m.Remove(t.Context(), startRun, false)
	if err != nil {
		t.Fatal(err)
	}
	f.check(t, "the retry", res.Transcripts, copies(line1, line1, line1, ""))
	gone(t, f.dir)
}

// A failed start copies nothing: what its agents wrote stays in the run's home for the generation
// that replaces it, whose removal takes it with its own last writes.
func TestAFailedStartLeavesItsSessionsToTheRunsRemoval(t *testing.T) {
	t.Parallel()
	f := newFinalRig(t)
	f.eng.stopping = f.flush(t)
	r := f.m.get(startRun)
	if err := f.m.teardown(t.Context(), r, "container_exit", failedStart); err != nil {
		t.Fatal(err)
	}
	if files := destFiles(t, f.dest); len(files) != 0 {
		t.Fatalf("a failed start copied %v", files)
	}
	f.eng.up[1] = true
	if _, err := f.m.Create(t.Context(), startSpec(1)); err != nil {
		t.Fatal(err)
	}
	f.eng.stopping = nil
	// The older generation's teardown, late: it touches nothing of its replacement's.
	if err := f.m.teardown(t.Context(), r, "container_exit", removeAll); err != nil {
		t.Fatal(err)
	}
	assertReplacementLive(t, f.startRig, 1)
	if files := destFiles(t, f.dest); len(files) != 0 {
		t.Fatalf("a replaced generation copied %v", files)
	}
	f.eng.stopping = func(string) { writeFile(t, f.claude(finalClaude), line1+line2+line3) }
	res, err := f.m.Remove(t.Context(), startRun, false)
	if err != nil {
		t.Fatal(err)
	}
	f.check(t, "the replacement's removal", res.Transcripts, copies(line1+line2+line3, line1+line2, line1+line2, line3))
}
