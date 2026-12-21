package runner

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

// Synthetic Antigravity session ids and a second run (invented UUIDs, never a real session's).
const (
	agySessA     = "7a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d" // the one real-looking session
	agySessB     = "7a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c5e" // a session directory with no full transcript
	agySessLink  = "7a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c6f" // a symlink to session A's directory
	agySessSys   = "7a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c70" // .system_generated is a symlink
	agySessLogs  = "7a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c81" // logs is a symlink
	agySessFile  = "7a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c92" // transcript_full.jsonl is a symlink to a host file
	agySessDir   = "7a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3ca3" // transcript_full.jsonl is a directory
	agySessFIFO  = "7a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3cb4" // transcript_full.jsonl is a FIFO
	agySessHard  = "7a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3cc5" // transcript_full.jsonl is a hard link to the credential file
	agySessUpper = "7A1B2C3D-4E5F-4A6B-8C7D-9E0F1A2B3CD6" // upper case: not a session name
	agyOtherRun  = "0b4f0b1e-1111-4222-8333-944455557777"
)

const agyBrain = ".gemini/antigravity-cli/brain"

// agyFull is where agy keeps session id's full transcript under a home.
func agyFull(home, id string) string {
	return filepath.Join(home, agyBrain, id, ".system_generated", "logs", "transcript_full.jsonl")
}

// files lists every non-directory under dir, relative to it, in order.
func files(t *testing.T, dir string) []string {
	t.Helper()
	var all []string
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			rel, _ := filepath.Rel(dir, p)
			all = append(all, filepath.ToSlash(rel))
		}
		return nil
	})
	slices.Sort(all)
	return all
}

// Only the authoritative full transcript of each session directory named by a lower-case UUID is
// copied, into a session directory of its own named for the run and the session, under a root
// apart from the host's own Antigravity state, readable only by the host's user. Nothing else in
// agy's state is: not the truncated transcript, chunks, annotations, the summaries database,
// settings or the credential file, not a session reached through a symlink or a hard link, not a
// FIFO, a directory, an upper-case or suffixed name, or a transcript at another depth.
func TestCopyTranscriptsCopiesOnlyAntigravityFullTranscripts(t *testing.T) {
	t.Parallel()
	home, dest, outside := t.TempDir(), t.TempDir(), t.TempDir()
	const full = `{"type":"user","content":"synthetic prompt"}` + "\n"
	writeFile(t, agyFull(home, agySessA), full)
	writeFile(t, filepath.Join(home, agyBrain, agySessA, ".system_generated/logs/transcript.jsonl"), `{"truncated":true}`)
	writeFile(t, filepath.Join(home, agyBrain, agySessA, ".system_generated/logs/other.jsonl"), `{}`)
	writeFile(t, filepath.Join(home, agyBrain, agySessA, ".system_generated/chunks/0001.jsonl"), `{"chunk":1}`)
	writeFile(t, filepath.Join(home, agyBrain, agySessA, "transcript_full.jsonl"), `{"wrong":"depth"}`)
	writeFile(t, filepath.Join(home, agyBrain, agySessA, "task.md"), "a note")
	writeFile(t, filepath.Join(home, agyBrain, agySessB, ".system_generated/logs/transcript.jsonl"), `{}`)
	writeFile(t, agyFull(home, agySessUpper), `{"upper":true}`)
	writeFile(t, agyFull(home, agySessA+"-copy"), `{"suffix":true}`)
	writeFile(t, agyFull(home, "notes"), `{"notes":true}`)
	writeFile(t, filepath.Join(home, agyBrain, "transcript_full.jsonl"), `{"loose":true}`)
	const cred = "synthetic-credential-value"
	writeFile(t, filepath.Join(home, ".gemini/antigravity-cli/antigravity-oauth-token"), cred)
	writeFile(t, filepath.Join(home, ".gemini/antigravity-cli/conversation_summaries.db"), "SQLite format 3")
	writeFile(t, filepath.Join(home, ".gemini/antigravity-cli/annotations", agySessA+".pbtxt"), `title: "synthetic"`)
	writeFile(t, filepath.Join(home, ".gemini/antigravity-cli/settings.json"), "{}")
	writeFile(t, filepath.Join(home, ".gemini/settings.json"), "{}")
	writeFile(t, filepath.Join(home, ".gemini/oauth_creds.json"), cred)
	writeFile(t, filepath.Join(home, ".gemini/tmp", agySessA, ".system_generated/logs/transcript_full.jsonl"), `{"tmp":true}`)
	writeFile(t, filepath.Join(outside, "logs/transcript_full.jsonl"), `{"host":"secret"}`)
	writeFile(t, filepath.Join(outside, "secret.jsonl"), `{"host":"secret"}`)
	if err := os.Symlink(filepath.Join(home, agyBrain, agySessA), filepath.Join(home, agyBrain, agySessLink)); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, agyBrain, agySessSys), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(home, agyBrain, agySessSys, ".system_generated")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, agyBrain, agySessLogs, ".system_generated"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "logs"), filepath.Join(home, agyBrain, agySessLogs, ".system_generated/logs")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(agyFull(home, agySessFile)), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "secret.jsonl"), agyFull(home, agySessFile)); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(agyFull(home, agySessDir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(agyFull(home, agySessFIFO)), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(agyFull(home, agySessFIFO), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(agyFull(home, agySessHard)), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(home, ".gemini/antigravity-cli/antigravity-oauth-token"), agyFull(home, agySessHard)); err != nil {
		t.Fatal(err)
	}

	got, err := CopyTranscripts(home, dest, transcriptRun)
	if err != nil {
		t.Fatal(err)
	}
	wantPath := ".intelligence/antigravity-sessions/intelligence-run-" + transcriptRun + "-" + agySessA + "/.system_generated/logs/transcript_full.jsonl"
	want := []TranscriptFile{{Provider: "antigravity", SessionID: agySessA, Path: wantPath, Bytes: int64(len(full)), SHA256: sum(full)}}
	if !slices.Equal(got, want) {
		t.Fatalf("copied\n%+v\nwant\n%+v", got, want)
	}
	if got := AntigravityTranscriptPath(transcriptRun, agySessA); got != wantPath {
		t.Fatalf("AntigravityTranscriptPath = %q", got)
	}
	if all := files(t, dest); !slices.Equal(all, []string{wantPath}) {
		t.Fatalf("dest holds %v", all)
	}
	if b, err := os.ReadFile(filepath.Join(dest, wantPath)); err != nil || string(b) != full {
		t.Fatalf("the copy: %q %v", b, err)
	}
	// The copy and every directory of the run's session are the host user's alone.
	st, err := os.Stat(filepath.Join(dest, wantPath))
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("the copy's mode: %v %v", st.Mode(), err)
	}
	for d := filepath.Dir(filepath.Join(dest, wantPath)); d != filepath.Join(dest, ".intelligence"); d = filepath.Dir(d) {
		if st, err := os.Stat(d); err != nil || st.Mode().Perm() != 0o700 {
			t.Fatalf("%s: mode %v %v", d, st.Mode(), err)
		}
	}
	if _, err := os.Stat(filepath.Join(dest, ".gemini")); !os.IsNotExist(err) {
		t.Fatalf("the copy touched the host's own Antigravity state: %v", err)
	}
}

// A symlink anywhere on the way to the brain directory (the home itself, .gemini, antigravity-cli
// or brain) copies nothing, so a guest cannot point the copy at the host's own sessions.
func TestCopyTranscriptsFollowsNoSymlinkToTheAntigravityBrain(t *testing.T) {
	t.Parallel()
	for _, link := range []string{"", ".gemini", ".gemini/antigravity-cli", agyBrain} {
		t.Run("link "+link, func(t *testing.T) {
			t.Parallel()
			real, run, dest := t.TempDir(), t.TempDir(), t.TempDir()
			writeFile(t, agyFull(real, agySessA), `{"host":"own session"}`)
			home := filepath.Join(run, "home")
			if link == "" {
				if err := os.Symlink(real, home); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := os.MkdirAll(filepath.Dir(filepath.Join(home, link)), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Join(real, link), filepath.Join(home, link)); err != nil {
					t.Fatal(err)
				}
			}
			got, err := copyAntigravityTranscripts(home, dest, transcriptRun, defaultTranscriptLimits)
			if err != nil || len(got) != 0 {
				t.Fatalf("copied %+v %v", got, err)
			}
			if all := files(t, dest); len(all) != 0 {
				t.Fatalf("dest holds %v", all)
			}
		})
	}
}

// Each run's copy of a session is its own: two runs with the same session id, and the host's own
// session of that id, never share or overwrite one another's; a later copy of one run brings only
// its own copy up to date.
func TestCopyTranscriptsKeepsAntigravityRunsApart(t *testing.T) {
	t.Parallel()
	home1, home2, dest := t.TempDir(), t.TempDir(), t.TempDir()
	const hostOwn = `{"host":"own session"}` + "\n"
	writeFile(t, agyFull(dest, agySessA), hostOwn)
	one, two := `{"run":1}`+"\n", `{"run":2}`+"\n"
	writeFile(t, agyFull(home1, agySessA), one)
	writeFile(t, agyFull(home2, agySessA), two)
	got1, err := CopyTranscripts(home1, dest, transcriptRun)
	if err != nil || len(got1) != 1 {
		t.Fatalf("%+v %v", got1, err)
	}
	got2, err := CopyTranscripts(home2, dest, agyOtherRun)
	if err != nil || len(got2) != 1 {
		t.Fatalf("%+v %v", got2, err)
	}
	if got1[0].Path == got2[0].Path || !strings.Contains(got1[0].Path, transcriptRun) || !strings.Contains(got2[0].Path, agyOtherRun) {
		t.Fatalf("paths %q %q", got1[0].Path, got2[0].Path)
	}
	one += `{"run":1,"more":true}` + "\n"
	writeFile(t, agyFull(home1, agySessA), one)
	if got1, err = CopyTranscripts(home1, dest, transcriptRun); err != nil || len(got1) != 1 || got1[0].SHA256 != sum(one) {
		t.Fatalf("second copy %+v %v", got1, err)
	}
	for p, want := range map[string]string{
		agyFull(dest, agySessA): hostOwn,
		filepath.Join(dest, AntigravityTranscriptPath(transcriptRun, agySessA)): one,
		filepath.Join(dest, AntigravityTranscriptPath(agyOtherRun, agySessA)):   two,
	} {
		if b, err := os.ReadFile(p); err != nil || string(b) != want {
			t.Fatalf("%s: %q %v", p, b, err)
		}
	}
}

// The limits are V2 transcripts' own: a transcript over the per-file limit, or over what is left
// of the copy's, is left out, and a copy takes at most so many sessions (the first by id).
func TestCopyTranscriptsKeepsAntigravityInItsLimits(t *testing.T) {
	t.Parallel()
	home, dest := t.TempDir(), t.TempDir()
	ids := []string{agySessA, agySessB, agySessFile, agySessDir} // in id order
	writeFile(t, agyFull(home, ids[0]), strings.Repeat("a", 10))
	writeFile(t, agyFull(home, ids[1]), strings.Repeat("b", 30)) // over the per-file limit
	writeFile(t, agyFull(home, ids[2]), strings.Repeat("c", 15)) // over what is left
	writeFile(t, agyFull(home, ids[3]), strings.Repeat("d", 5))  // past the session limit
	got, err := copyAntigravityTranscripts(home, dest, transcriptRun, transcriptLimits{file: 20, copy: 20, sessions: 3})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].SessionID != ids[0] {
		t.Fatalf("copied %+v", got)
	}
	// The copy's own limits are shared with the Claude Code and Codex sessions before them.
	writeFile(t, filepath.Join(home, ".claude/projects/-work-app/s1.jsonl"), "{}")
	all, err := CopyTranscripts(home, dest, transcriptRun)
	if err != nil || len(all) != 5 || all[0].Provider != "claude" || all[1].Provider != "antigravity" {
		t.Fatalf("copied %+v %v", all, err)
	}
}

// A copy that cannot write its destination (the host's root is a symlink out of it, or a file)
// fails without writing anywhere else; the host logs it and goes on.
func TestCopyTranscriptsAntigravityDestinationStaysInside(t *testing.T) {
	t.Parallel()
	home, dest, elsewhere := t.TempDir(), t.TempDir(), t.TempDir()
	writeFile(t, agyFull(home, agySessA), `{"a":1}`)
	if err := os.MkdirAll(filepath.Join(dest, ".intelligence"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, filepath.Join(dest, AntigravityTranscriptRoot)); err != nil {
		t.Fatal(err)
	}
	got, err := CopyTranscripts(home, dest, transcriptRun)
	if err == nil || len(got) != 0 {
		t.Fatalf("copied %+v %v", got, err)
	}
	if all := files(t, elsewhere); len(all) != 0 {
		t.Fatalf("written outside the destination: %v", all)
	}
	if strings.Contains(err.Error(), `"a":1`) {
		t.Fatalf("the error carries the transcript: %v", err)
	}
}
