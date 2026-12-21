package runner

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// Synthetic Codex session ids (invented UUIDs, never a real session's).
const (
	arcLive     = "0193f1a2-7b3c-7d4e-8f50-0000000000a1"
	arcArchived = "0193f1a2-7b3c-7d4e-8f50-0000000000b2"
	arcOther    = "0193f1a2-7b3c-7d4e-8f50-0000000000c3"
)

// A synthetic rollout: its session line, a turn and the usage Codex records when a turn completes.
func rolloutBody(id string, turns int) string {
	b := `{"timestamp":"2026-12-19T08:00:00.000Z","type":"session_meta","payload":{"id":"` + id + `","source":"cli"}}` + "\n"
	for range turns {
		b += `{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":100,"output_tokens":10}}}}` + "\n"
	}
	return b
}

func runCodexDir() string { return codexRunDir(transcriptRun) }

// destFiles lists every file under dest, relative to it, with its mode.
func destFiles(t *testing.T, dest string) []string {
	t.Helper()
	var all []string
	_ = filepath.WalkDir(dest, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			rel, _ := filepath.Rel(dest, p)
			st, _ := os.Lstat(p)
			all = append(all, filepath.ToSlash(rel)+" "+st.Mode().String())
		}
		return nil
	})
	slices.Sort(all)
	return all
}

// Codex archives a rollout by moving it, under the same name, from sessions/YYYY/MM/DD to a flat
// archived_sessions. A regular archived rollout with a strict name is copied to the run's own
// sessions folder, in the day its name gives, with the same provider and session labels as a live
// one; nothing else there is: no symlink, hard link, FIFO, nested file or other name.
func TestCopyTranscriptsCopiesArchivedCodexRollouts(t *testing.T) {
	t.Parallel()
	home, dest := t.TempDir(), t.TempDir()
	secret := filepath.Join(t.TempDir(), "secret.jsonl")
	writeFile(t, secret, `{"secret":true}`+"\n")
	live, archived := rolloutBody(arcLive, 1), rolloutBody(arcArchived, 2)
	liveName := "rollout-2026-12-20T10-15-30-" + arcLive + ".jsonl"
	arcName := "rollout-2026-12-19T08-00-00-" + arcArchived + ".jsonl"
	livePath := filepath.Join(home, ".codex/sessions/2026/12/20", liveName)
	writeFile(t, livePath, live)
	arc := filepath.Join(home, ".codex/archived_sessions")
	writeFile(t, filepath.Join(arc, arcName), archived)
	for _, bad := range []string{
		"rollout-2026-12-19T08-00-00-" + strings.ToUpper(arcOther) + ".jsonl",
		"rollout-2026-13-40T08-00-00-" + arcOther + ".jsonl",
		"rollout-2026-12-19T25-00-00-" + arcOther + ".jsonl",
		"rollout-2026-12-19-" + arcOther + ".jsonl",
		"rollout-2026-12-19T08-00-00-" + arcOther + "-copy.jsonl",
		"rollout-2026-12-19T08-00-00-" + arcOther + ".json",
		"notes-2026-12-19T08-00-00-" + arcOther + ".jsonl",
		arcOther + ".jsonl",
		"2026/12/19/rollout-2026-12-19T08-00-00-" + arcOther + ".jsonl", // nested: not how Codex archives
	} {
		writeFile(t, filepath.Join(arc, bad), rolloutBody(arcOther, 1))
	}
	if err := os.Symlink(secret, filepath.Join(arc, "rollout-2026-12-19T09-00-00-"+arcOther+".jsonl")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(livePath, filepath.Join(arc, "rollout-2026-12-19T10-00-00-"+arcOther+".jsonl")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(arc, "rollout-2026-12-19T11-00-00-"+arcOther+".jsonl"), 0o600); err != nil {
		t.Fatal(err)
	}

	got, err := CopyTranscripts(home, dest, transcriptRun)
	if err != nil {
		t.Fatal(err)
	}
	want := []TranscriptFile{
		{Provider: "codex", SessionID: strings.TrimSuffix(liveName, ".jsonl"), Path: runCodexDir() + "/2026/12/20/" + liveName,
			Bytes: int64(len(live)), SHA256: sum(live)},
		{Provider: "codex", SessionID: strings.TrimSuffix(arcName, ".jsonl"), Path: runCodexDir() + "/2026/12/19/" + arcName,
			Bytes: int64(len(archived)), SHA256: sum(archived)},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("copied\n%+v\nwant\n%+v", got, want)
	}
	files := destFiles(t, dest)
	if wantFiles := []string{want[1].Path + " -rw-------", want[0].Path + " -rw-------"}; !slices.Equal(files, wantFiles) {
		t.Fatalf("dest holds\n%v\nwant\n%v", files, wantFiles)
	}
	if b, _ := os.ReadFile(filepath.Join(dest, want[1].Path)); string(b) != archived {
		t.Fatalf("the archived rollout's copy (its usage included) = %q", b)
	}
}

// A symlinked archived_sessions (or .codex) is never followed, even to a directory of rollouts.
func TestCopyTranscriptsFollowsNoSymlinkToArchivedRollouts(t *testing.T) {
	t.Parallel()
	outside := t.TempDir()
	writeFile(t, filepath.Join(outside, "rollout-2026-12-19T08-00-00-"+arcArchived+".jsonl"), rolloutBody(arcArchived, 1))
	for _, link := range []string{".codex/archived_sessions", ".codex"} {
		home, dest := t.TempDir(), t.TempDir()
		target := outside
		if link == ".codex" {
			target = filepath.Dir(outside)
			if err := os.MkdirAll(filepath.Join(outside, "archived_sessions"), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.MkdirAll(filepath.Dir(filepath.Join(home, link)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(home, link)); err != nil {
			t.Fatal(err)
		}
		// A symlinked .codex is already an error for the live sessions' walk (os.Root refuses it).
		got, err := CopyTranscripts(home, dest, transcriptRun)
		if (err != nil && link != ".codex") || len(got) != 0 || len(destFiles(t, dest)) != 0 {
			t.Fatalf("%s: copied %+v (%v)", link, got, err)
		}
	}
}

// A rollout copied live at a checkpoint and archived before the container's removal keeps its one
// copy, at the path the live one had (where the run's other copies are, and PDW reads them), now
// with what it gained since: the same session, never two copies of it.
func TestCopyTranscriptsFollowsARolloutFromLiveToArchived(t *testing.T) {
	t.Parallel()
	for _, liveDay := range []string{"2026/12/20", "2026/12/21"} { // the name's day, and another
		home, dest := t.TempDir(), t.TempDir()
		name := "rollout-2026-12-20T23-59-59-" + arcLive + ".jsonl"
		live := filepath.Join(home, ".codex/sessions", liveDay, name)
		writeFile(t, live, rolloutBody(arcLive, 1))
		first, err := CopyTranscripts(home, dest, transcriptRun)
		if err != nil || len(first) != 1 || first[0].Path != runCodexDir()+"/"+liveDay+"/"+name {
			t.Fatalf("%s: checkpoint copied %+v (%v)", liveDay, first, err)
		}
		// The turn completes and Codex archives the rollout.
		grown := rolloutBody(arcLive, 3)
		writeFile(t, live, grown)
		if err := os.MkdirAll(filepath.Join(home, ".codex/archived_sessions"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(live, filepath.Join(home, ".codex/archived_sessions", name)); err != nil {
			t.Fatal(err)
		}
		got, err := CopyTranscripts(home, dest, transcriptRun)
		if err != nil {
			t.Fatal(err)
		}
		want := []TranscriptFile{{Provider: "codex", SessionID: strings.TrimSuffix(name, ".jsonl"), Path: first[0].Path,
			Bytes: int64(len(grown)), SHA256: sum(grown)}}
		if !slices.Equal(got, want) {
			t.Fatalf("%s: removal copied\n%+v\nwant\n%+v", liveDay, got, want)
		}
		if files := destFiles(t, dest); !slices.Equal(files, []string{first[0].Path + " -rw-------"}) {
			t.Fatalf("%s: dest holds %v", liveDay, files)
		}
		if b, _ := os.ReadFile(filepath.Join(dest, first[0].Path)); string(b) != grown {
			t.Fatalf("%s: the copy was not brought up to date: %q", liveDay, b)
		}
	}
}

// An archived rollout that conflicts is left out, and said so, never copied over another: one
// whose name a live rollout also has (the live one is copied), or one with copies in two days.
func TestCopyTranscriptsLeavesOutConflictingArchivedRollouts(t *testing.T) {
	t.Parallel()
	home, dest := t.TempDir(), t.TempDir()
	name := "rollout-2026-12-20T10-15-30-" + arcLive + ".jsonl"
	live := rolloutBody(arcLive, 1)
	writeFile(t, filepath.Join(home, ".codex/sessions/2026/12/20", name), live)
	writeFile(t, filepath.Join(home, ".codex/archived_sessions", name), rolloutBody(arcOther, 5))
	twice := "rollout-2026-12-19T08-00-00-" + arcArchived + ".jsonl"
	writeFile(t, filepath.Join(home, ".codex/archived_sessions", twice), rolloutBody(arcArchived, 2))
	earlier := []string{runCodexDir() + "/2026/12/19/" + twice, runCodexDir() + "/2026/12/22/" + twice}
	for _, p := range earlier {
		writeFile(t, filepath.Join(dest, p), "earlier\n")
	}

	got, err := CopyTranscripts(home, dest, transcriptRun)
	if err == nil || !strings.Contains(err.Error(), "archived Codex rollout") {
		t.Fatalf("conflicts left out silently: %v", err)
	}
	want := []TranscriptFile{{Provider: "codex", SessionID: strings.TrimSuffix(name, ".jsonl"), Path: runCodexDir() + "/2026/12/20/" + name,
		Bytes: int64(len(live)), SHA256: sum(live)}}
	if !slices.Equal(got, want) {
		t.Fatalf("copied\n%+v\nwant\n%+v", got, want)
	}
	if b, _ := os.ReadFile(filepath.Join(dest, want[0].Path)); string(b) != live {
		t.Fatalf("the live rollout's copy was overwritten: %q", b)
	}
	for _, p := range earlier {
		if b, _ := os.ReadFile(filepath.Join(dest, p)); string(b) != "earlier\n" {
			t.Fatalf("%s was overwritten: %q", p, b)
		}
	}
	if strings.Contains(err.Error(), arcLive) || strings.Contains(err.Error(), arcArchived) {
		t.Errorf("the error names a session: %v", err)
	}
}

// Archived rollouts share the copy's limits with every other transcript: one over the file limit,
// or past what the copy has left, is left out whole (never cut short), and said so.
func TestCopyTranscriptsArchivedRolloutsShareTheLimits(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	liveName := "rollout-2026-12-20T10-15-30-" + arcLive + ".jsonl"
	live := rolloutBody(arcLive, 1)
	writeFile(t, filepath.Join(home, ".codex/sessions/2026/12/20", liveName), live)
	big := "rollout-2026-12-19T08-00-00-" + arcArchived + ".jsonl"
	writeFile(t, filepath.Join(home, ".codex/archived_sessions", big), rolloutBody(arcArchived, 4))
	small := "rollout-2026-12-19T09-00-00-" + arcOther + ".jsonl"
	writeFile(t, filepath.Join(home, ".codex/archived_sessions", small), rolloutBody(arcOther, 1))

	for _, c := range []struct {
		what string
		lim  transcriptLimits
		want []string
	}{
		{"over the file limit", transcriptLimits{file: int64(len(rolloutBody(arcOther, 1))), copy: 1 << 20, sessions: 1},
			[]string{liveName, small}},
		{"past the copy's room", transcriptLimits{file: 1 << 20, copy: int64(len(live) + len(rolloutBody(arcOther, 1))), sessions: 1},
			[]string{liveName, small}},
		{"no room after the live one", transcriptLimits{file: 1 << 20, copy: int64(len(live)), sessions: 1},
			[]string{liveName}},
	} {
		dest := t.TempDir()
		got, err := copyTranscriptsWith(home, dest, transcriptRun, c.lim)
		if err == nil || !strings.Contains(err.Error(), "left out") {
			t.Errorf("%s: a rollout was left out silently: %v", c.what, err)
		}
		var names []string
		for _, f := range got {
			names = append(names, filepath.Base(f.Path))
		}
		if !slices.Equal(names, c.want) {
			t.Errorf("%s: copied %v, want %v", c.what, names, c.want)
		}
		if n := len(destFiles(t, dest)); n != len(c.want) {
			t.Errorf("%s: dest holds %d files", c.what, n)
		}
	}
}

// An archived rollout replaces the run's earlier copy of it only when it is that copy, or that
// copy grown: the same bytes, then more. One that is empty, shorter, or differs anywhere in what
// the copy already holds (at the same length or longer) is left out, and said so, the earlier copy
// kept as it was.
func TestCopyTranscriptsKeepsAnEarlierCopyAnArchivedRolloutDoesNotExtend(t *testing.T) {
	t.Parallel()
	name := "rollout-2026-12-20T10-15-30-" + arcLive + ".jsonl"
	line := func(n int) string {
		return `{"type":"event_msg","payload":{"type":"token_count","turn":` + strconv.Itoa(n) + `}}` + "\n"
	}
	checkpointed := line(1) + line(2)
	for _, c := range []struct {
		what, archived string
		replaces       bool
	}{
		{"an empty archive", "", false},
		{"a shortened archive", line(1), false},
		{"an archive of the same size that differs", line(1) + line(3), false},
		{"a longer archive that differs in what was copied", line(3) + line(2) + line(4), false},
		{"an identical archive", checkpointed, true},
		{"an archive that extends the copy", checkpointed + line(3), true},
	} {
		home, dest := t.TempDir(), t.TempDir()
		live := filepath.Join(home, ".codex/sessions/2026/12/20", name)
		writeFile(t, live, checkpointed)
		first, err := CopyTranscripts(home, dest, transcriptRun)
		if err != nil || len(first) != 1 {
			t.Fatalf("%s: the checkpoint copied %+v (%v)", c.what, first, err)
		}
		if err := os.Remove(live); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(home, ".codex/archived_sessions", name), c.archived)

		got, err := CopyTranscripts(home, dest, transcriptRun)
		want, kept := []TranscriptFile(nil), checkpointed
		if c.replaces {
			want = []TranscriptFile{{Provider: "codex", SessionID: strings.TrimSuffix(name, ".jsonl"), Path: first[0].Path,
				Bytes: int64(len(c.archived)), SHA256: sum(c.archived)}}
			kept = c.archived
			if err != nil {
				t.Errorf("%s: %v", c.what, err)
			}
		} else if err == nil || !strings.Contains(err.Error(), "left out") {
			t.Errorf("%s: refused silently: %v", c.what, err)
		} else if strings.Contains(err.Error(), arcLive) || strings.Contains(err.Error(), "token_count") {
			t.Errorf("%s: the error names the session or quotes the rollout: %v", c.what, err)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: copied %+v, want %+v", c.what, got, want)
		}
		if b, _ := os.ReadFile(filepath.Join(dest, first[0].Path)); string(b) != kept {
			t.Errorf("%s: the host's copy is %q, want %q", c.what, b, kept)
		}
		if files := destFiles(t, dest); !slices.Equal(files, []string{first[0].Path + " -rw-------"}) {
			t.Errorf("%s: dest holds %v", c.what, files)
		}
	}
}

// An empty archived rollout is no session: it is left out, and said so (without its name), even
// with no earlier copy of it, while a non-empty one beside it is copied.
func TestCopyTranscriptsLeavesOutAnEmptyArchivedRollout(t *testing.T) {
	t.Parallel()
	home, dest := t.TempDir(), t.TempDir()
	empty := "rollout-2026-12-19T08-00-00-" + arcArchived + ".jsonl"
	kept := "rollout-2026-12-19T09-00-00-" + arcOther + ".jsonl"
	body := rolloutBody(arcOther, 1)
	writeFile(t, filepath.Join(home, ".codex/archived_sessions", empty), "")
	writeFile(t, filepath.Join(home, ".codex/archived_sessions", kept), body)
	got, err := CopyTranscripts(home, dest, transcriptRun)
	if err == nil || !strings.Contains(err.Error(), "empty") || strings.Contains(err.Error(), arcArchived) {
		t.Errorf("the empty rollout was left out silently, or named: %v", err)
	}
	want := []TranscriptFile{{Provider: "codex", SessionID: strings.TrimSuffix(kept, ".jsonl"), Path: runCodexDir() + "/2026/12/19/" + kept,
		Bytes: int64(len(body)), SHA256: sum(body)}}
	if !slices.Equal(got, want) {
		t.Errorf("copied %+v, want %+v", got, want)
	}
	if files := destFiles(t, dest); !slices.Equal(files, []string{want[0].Path + " -rw-------"}) {
		t.Errorf("dest holds %v", files)
	}
}

// writeInRoot publishes a copy only when it read every byte the file had when it was opened: a
// shorter read fails, the earlier file at that name stays, and no temporary file is left.
func TestWriteInRootRefusesAShortRead(t *testing.T) {
	t.Parallel()
	dest := t.TempDir()
	writeFile(t, filepath.Join(dest, "top/a/copy.jsonl"), "the earlier copy\n")
	root, err := os.OpenRoot(dest)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	if _, _, err := writeInRoot(root, "top", "top/a/copy.jsonl", strings.NewReader("short"), 30); err == nil {
		t.Fatal("a copy of 5 of 30 bytes was published")
	}
	if b, _ := os.ReadFile(filepath.Join(dest, "top/a/copy.jsonl")); string(b) != "the earlier copy\n" {
		t.Fatalf("the earlier file is now %q", b)
	}
	if files := destFiles(t, dest); len(files) != 1 {
		t.Fatalf("dest holds %v", files)
	}
	n, sha, err := writeInRoot(root, "top", "top/a/copy.jsonl", strings.NewReader("exactly\n"), 8)
	if err != nil || n != 8 || sha != sum("exactly\n") {
		t.Fatalf("a whole copy: %d %s %v", n, sha, err)
	}
}
