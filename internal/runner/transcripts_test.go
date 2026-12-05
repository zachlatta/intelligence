package runner

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

const transcriptRun = "0b4f0b1e-1111-4222-8333-944455556666"

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func sum(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// The agents' Claude Code and Codex session files in a run container's home are copied into the
// host's own session directories, under names that keep each run apart, where the host's agent
// session ingest reads them; nothing else in the home is, and no symlink is followed out of it.
func TestCopyTranscriptsCopiesAgentSessionsOutOfTheRunsHome(t *testing.T) {
	t.Parallel()
	home, dest := t.TempDir(), t.TempDir()
	secret := filepath.Join(t.TempDir(), "host-secret.jsonl")
	writeFile(t, secret, `{"secret":true}`)
	claude := `{"type":"user","message":"hello"}` + "\n"
	sub := `{"type":"assistant"}` + "\n"
	codex := `{"type":"session_meta"}` + "\n"
	writeFile(t, filepath.Join(home, ".claude/projects/-work-app/1f0e.jsonl"), claude)
	writeFile(t, filepath.Join(home, ".claude/projects/-work-app/1f0e/subagents/agent-a1.jsonl"), sub)
	writeFile(t, filepath.Join(home, ".claude/projects/-work-app/notes.txt"), "not a session")
	writeFile(t, filepath.Join(home, ".codex/sessions/2026/12/05/rollout-2026-12-05T12-00-00-abc.jsonl"), codex)
	writeFile(t, filepath.Join(home, ".config/other.jsonl"), "{}")
	if err := os.Symlink(secret, filepath.Join(home, ".claude/projects/-work-app/leak.jsonl")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Dir(secret), filepath.Join(home, ".codex/sessions/escape")); err != nil {
		t.Fatal(err)
	}

	got, err := CopyTranscripts(home, dest, transcriptRun)
	if err != nil {
		t.Fatal(err)
	}
	// In walk order: a directory's entries before a file of the same name with .jsonl.
	want := []TranscriptFile{
		{Provider: "claude", SessionID: "agent-a1", Path: ".claude/projects/intelligence-run-" + transcriptRun + "-work-app/1f0e/subagents/agent-a1.jsonl",
			Bytes: int64(len(sub)), SHA256: sum(sub)},
		{Provider: "claude", SessionID: "1f0e", Path: ".claude/projects/intelligence-run-" + transcriptRun + "-work-app/1f0e.jsonl",
			Bytes: int64(len(claude)), SHA256: sum(claude)},
		{Provider: "codex", SessionID: "rollout-2026-12-05T12-00-00-abc",
			Path:  ".codex/sessions/intelligence-run-" + transcriptRun + "/2026/12/05/rollout-2026-12-05T12-00-00-abc.jsonl",
			Bytes: int64(len(codex)), SHA256: sum(codex)},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("copied\n%+v\nwant\n%+v", got, want)
	}
	for _, f := range want {
		b, err := os.ReadFile(filepath.Join(dest, f.Path))
		if err != nil || sum(string(b)) != f.SHA256 {
			t.Fatalf("%s: %v", f.Path, err)
		}
	}
	var all []string
	_ = filepath.WalkDir(dest, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			rel, _ := filepath.Rel(dest, p)
			all = append(all, rel)
		}
		return nil
	})
	if len(all) != len(want) {
		t.Fatalf("dest holds %v", all)
	}

	// A second copy (the next checkpoint) brings the grown session up to date.
	claude += `{"type":"assistant","message":"done"}` + "\n"
	writeFile(t, filepath.Join(home, ".claude/projects/-work-app/1f0e.jsonl"), claude)
	got, err = CopyTranscripts(home, dest, transcriptRun)
	if err != nil || len(got) != 3 || got[1].SHA256 != sum(claude) {
		t.Fatalf("second copy: %+v %v", got, err)
	}
	if b, _ := os.ReadFile(filepath.Join(dest, want[1].Path)); string(b) != claude {
		t.Fatalf("the grown session was not copied again: %q", b)
	}
}

// A home without sessions (an exec-only container, a run that never started an agent) copies
// nothing; a bad run id copies nothing.
func TestCopyTranscriptsWithNothingToCopy(t *testing.T) {
	t.Parallel()
	got, err := CopyTranscripts(filepath.Join(t.TempDir(), "missing"), t.TempDir(), transcriptRun)
	if err != nil || len(got) != 0 {
		t.Fatalf("%+v %v", got, err)
	}
	if _, err := CopyTranscripts(t.TempDir(), t.TempDir(), "../etc"); err == nil {
		t.Fatal("a bad run id was accepted")
	}
}
