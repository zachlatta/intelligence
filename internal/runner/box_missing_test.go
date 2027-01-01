package runner

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/zachlatta/intelligence/internal/boxwire"
)

func TestBoxStopMissingStorage(t *testing.T) {
	t.Parallel()
	g := newShellRig(t)
	h := g.m.PersonalBoxes()
	defer h.Close()
	a := boxwire.Assignment{ID: testShell, Generation: 2, Phase: "stopping"}
	h.reconcile(t.Context(), a)
	if g.called("/api/boxes/report") != 1 {
		t.Fatal("lost disk stranded stopped compute")
	}
	if _, err := os.Stat(filepath.Join(h.root(a.ID), "work")); !os.IsNotExist(err) {
		t.Error("missing disk was replaced")
	}
}
