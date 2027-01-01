package runner

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/attachment"
)

// The host writes a run's attachments in the directory its container has at /work.
func TestRunWorkDirIsTheContainersWork(t *testing.T) {
	t.Parallel()
	f := newFinalRig(t)
	if dir, err := f.m.RunWorkDir(startRun); err != nil || dir != filepath.Join(f.dir, "work") {
		t.Fatalf("%s %v, want the run's work directory", dir, err)
	}
	if _, err := f.m.RunWorkDir(botTurnRun); !errors.Is(err, ErrNoRun) {
		t.Fatalf("a run with no container here: %v", err)
	}
}

// Work that stays on the host after its container is gone stays without the attachments the run was given.
func TestKeptWorkHasNoAttachments(t *testing.T) {
	t.Parallel()
	file := filepath.Join(attachment.Dir, "00000000-0000-4000-8000-000000000001.png")
	given := func(t *testing.T, work string) {
		t.Helper()
		for _, dir := range []string{"app", "home", "second"} {
			writeFile(t, filepath.Join(work, dir, file), "image")
			writeFile(t, filepath.Join(work, dir, ".factory-scratch", "notes.md"), "notes\n")
		}
	}
	check := func(t *testing.T, work string) {
		t.Helper()
		for _, dir := range []string{"app", "second"} {
			if !exists(filepath.Join(work, dir, ".factory-scratch", "notes.md")) {
				t.Errorf("%s: its notes are gone", dir)
			}
		}
		if err := filepath.WalkDir(work, func(p string, _ os.DirEntry, err error) error {
			if strings.HasSuffix(p, ".png") {
				t.Errorf("left %s", p)
			}
			return err
		}); err != nil {
			t.Error(err)
		}
	}
	for _, name := range []string{"app", ""} {
		dir := t.TempDir()
		given(t, filepath.Join(dir, "work"))
		if err := keepOnlyCheckout(dir, name); err != nil {
			t.Fatal(err)
		}
		check(t, filepath.Join(dir, "work"))
	}
	f := newFinalRig(t)
	given(t, filepath.Join(f.dir, "work"))
	gen := 0
	res, err := f.m.RemoveCommand(t.Context(), RemoveRequest{RunID: startRun, ContainerID: containerOf(0), Generation: &gen, Abandoned: true, CommandID: removeCmd1})
	if err != nil || !res.RecoveryKept {
		t.Fatalf("removal = (%+v, %v)", res, err)
	}
	check(t, filepath.Join(f.cfg.StateDir, filepath.FromSlash(res.RecoveryDir), recoveredWorkSubdir))
}

// A scratch directory that a run's agents made a link is theirs: nothing is removed through it, and what is kept is kept.
func TestKeptWorkLeavesWhatALinkPointsTo(t *testing.T) {
	t.Parallel()
	dir, outside := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(outside, "attachments", "mine.png"), "mine")
	writeFile(t, filepath.Join(dir, "work", "app", "mine.txt"), "mine\n")
	writeFile(t, filepath.Join(dir, "work", "file"), "a file\n")
	if err := os.Symlink(outside, filepath.Join(dir, "work", "app", ".factory-scratch")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "work", "linked")); err != nil {
		t.Fatal(err)
	}
	if err := keepOnlyCheckout(dir, "app"); err != nil {
		t.Fatal(err)
	}
	if !exists(filepath.Join(outside, "attachments", "mine.png")) || !exists(filepath.Join(dir, "work", "app", "mine.txt")) {
		t.Fatal("a file outside the run or of its checkout is gone")
	}
}
