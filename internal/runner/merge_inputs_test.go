package runner

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestApplyMergeInputsUnbundlesVerifiedBranches(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	work := t.TempDir()
	env := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + work, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com", "GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com"}

	// Create a base repo and a branch commit, then export it as a git bundle.
	src := filepath.Join(work, "src")
	if err := os.MkdirAll(src, 0o700); err != nil {
		t.Fatal(err)
	}
	mustGit := func(dir string, args ...string) string {
		t.Helper()
		out, err := git(ctx, env, dir, args...)
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return out
	}
	mustGit(src, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(src, "a.txt"), []byte("base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	mustGit(src, "add", "a.txt")
	mustGit(src, "commit", "-qm", "base")
	baseSHA := mustGit(src, "rev-parse", "HEAD")

	// Clone destination repo at baseSHA.
	dst := filepath.Join(work, "dst")
	mustGit(work, "clone", "-q", src, dst)

	// Make a feature commit on src and bundle it.
	mustGit(src, "checkout", "-qb", "feat")
	if err := os.WriteFile(filepath.Join(src, "b.txt"), []byte("feat\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	mustGit(src, "add", "b.txt")
	mustGit(src, "commit", "-qm", "feat change")
	featSHA := mustGit(src, "rev-parse", "HEAD")

	inDir := filepath.Join(work, MergeInputsName)
	if err := os.MkdirAll(inDir, 0o700); err != nil {
		t.Fatal(err)
	}
	bundlePath := filepath.Join(inDir, mergeInputBundleFile(42))
	mustGit(src, "bundle", "create", "-q", bundlePath, "feat", "^"+baseSHA)
	raw, err := os.ReadFile(bundlePath)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	manifest, _ := json.Marshal([]MergeInputSpec{{
		BranchID: 42,
		RunID:    "00000000-0000-4000-8000-000000000042",
		SHA:      featSHA,
		SHA256:   hex.EncodeToString(sum[:]),
		Bytes:    int64(len(raw)),
		Target:   "main",
	}})
	if err := os.WriteFile(filepath.Join(inDir, MetaName), manifest, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := applyMergeInputs(ctx, env, dst, inDir); err != nil {
		t.Fatalf("applyMergeInputs: %v", err)
	}
	got := mustGit(dst, "rev-parse", "refs/heads/merge-input/42")
	if got != featSHA {
		t.Fatalf("merge-input/42 = %s, want %s", got, featSHA)
	}

	// Tampered checksum must be refused (fail-closed).
	tampered, _ := json.Marshal([]MergeInputSpec{{
		BranchID: 42,
		RunID:    "00000000-0000-4000-8000-000000000042",
		SHA:      featSHA,
		SHA256:   "0000000000000000000000000000000000000000000000000000000000000000",
		Bytes:    int64(len(raw)),
		Target:   "main",
	}})
	if err := os.WriteFile(filepath.Join(inDir, MetaName), tampered, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := applyMergeInputs(ctx, env, dst, inDir); err == nil {
		t.Fatal("applyMergeInputs accepted tampered bundle checksum")
	}
}
