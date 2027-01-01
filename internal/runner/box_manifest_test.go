package runner

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDiscardManifest(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for _, name := range []string{"ignored", ".git/refs/heads/topic", "untracked", "dirty"} {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		before, err := boxManifest(dir)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("work"), 0600); err != nil {
			t.Fatal(err)
		}
		after, err := boxManifest(dir)
		if err != nil || after == before {
			t.Fatalf("missed %s %v", name, err)
		}
	}
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	before, err := boxManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "data"), []byte("private"), 0600); err != nil {
		t.Fatal(err)
	}
	after, err := boxManifest(dir)
	if err != nil || after != before {
		t.Fatal("followed symlink")
	}
}
