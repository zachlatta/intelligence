package runner

import (
	"github.com/zachlatta/intelligence/internal/boxwire"
	"os"
	"path/filepath"
	"testing"
)

func TestBoxRemoveRetries(t *testing.T) {
	t.Parallel()
	h := newShellRig(t).m.PersonalBoxes()
	defer h.Close()
	a := boxwire.Assignment{ID: testShell, Generation: 1}
	root := h.root(a.ID)
	work := filepath.Join(root, "work")
	if err := os.MkdirAll(work, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "generation"), []byte("2"), 0600); err != nil {
		t.Fatal(err)
	}
	before, err := boxManifest(work)
	if err != nil {
		t.Fatal(err)
	}
	a.Manifest = before
	if _, err = h.remove(a); err == nil {
		t.Fatal("stale generation removed current disk")
	}
	a.Generation = 2
	if err := os.WriteFile(filepath.Join(work, "untracked"), []byte("local"), 0600); err != nil {
		t.Fatal(err)
	}
	after, err := h.remove(a)
	if err != nil || after == before {
		t.Fatal("missing updated warning")
	}
	a.Manifest = after
	for range 2 {
		if hash, err := h.remove(a); err != nil || hash != after {
			t.Fatalf("remove retry %q %v", hash, err)
		}
	}
	if _, err := os.Stat(work); !os.IsNotExist(err) {
		t.Fatal("work not removed")
	}
}

func TestBoxDiscardModuleCache(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"work", "renamed"} {
		t.Run(mode, func(t *testing.T) {
			h := newShellRig(t).m.PersonalBoxes()
			defer h.Close()
			root := h.root(testShell)
			work := filepath.Join(root, "work")
			cache := filepath.Join(work, "go", "pkg", "mod", "example.org@v1")
			outside := t.TempDir()
			if err := os.MkdirAll(cache, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, filepath.Join(cache, "link")); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(cache, "go.mod"), []byte("module example.org"), 0444); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(cache, 0555); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = removeRunDir(root) }()
			if err := claimBoxDisk(root, 1); err != nil {
				t.Fatal(err)
			}
			a := boxwire.Assignment{ID: testShell, Generation: 1}
			if _, err := h.remove(a); err == nil {
				t.Fatal("discard without confirmation")
			}
			hash, err := boxManifest(work)
			if err != nil {
				t.Fatal(err)
			}
			a.Manifest = hash
			if mode == "renamed" {
				if err := os.Rename(work, filepath.Join(root, "discarding")); err != nil {
					t.Fatal(err)
				}
				if _, err := h.remove(a); err == nil {
					t.Fatal("resumed without receipt")
				}
				if err := os.WriteFile(filepath.Join(root, "discard"), []byte(hash), 0600); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				if got, err := h.remove(a); err != nil || got != hash {
					t.Fatalf("remove %v %v", got, err)
				}
			}
			for _, dir := range []string{"work", "discarding"} {
				if _, err := os.Stat(filepath.Join(root, dir)); !os.IsNotExist(err) {
					t.Errorf("left %s", dir)
				}
			}
			if _, err := os.Stat(outside); err != nil {
				t.Error(err)
			}
		})
	}
}
