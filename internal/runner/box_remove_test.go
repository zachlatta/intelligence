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
