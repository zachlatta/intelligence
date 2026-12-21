package runner

import (
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// writableTempDir is t.TempDir, made writable again (directories only, no link followed) before
// the test's own cleanup removes it, whatever a test left read-only in it.
func writableTempDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Cleanup(func() {
		_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
			if err == nil && d.IsDir() {
				_ = os.Chmod(p, 0o700)
			}
			return nil
		})
	})
	return dir
}

// readOnlyModuleCache writes a synthetic Go module cache under dir, as the go command leaves it:
// directories 0555 and files 0444.
func readOnlyModuleCache(t *testing.T, dir string) string {
	t.Helper()
	cache := filepath.Join(dir, "work/app/.factory-scratch/go-mod")
	mod := filepath.Join(cache, "example.com/mod@v1.0.0")
	writeFile(t, filepath.Join(mod, "go.mod"), "module example.com/mod\n")
	writeFile(t, filepath.Join(mod, "mod.go"), "package mod\n")
	writeFile(t, filepath.Join(cache, "cache/download/example.com/mod/@v/v1.0.0.mod"), "module example.com/mod\n")
	readOnly(t, cache)
	return cache
}

// readOnly makes every file under dir 0444 and every directory 0555, deepest first.
func readOnly(t *testing.T, dir string) {
	t.Helper()
	var dirs []string
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		switch {
		case d.IsDir():
			dirs = append(dirs, p)
		case d.Type().IsRegular():
			_ = os.Chmod(p, 0o444)
		}
		return nil
	})
	for i := len(dirs) - 1; i >= 0; i-- {
		if err := os.Chmod(dirs[i], 0o555); err != nil {
			t.Fatal(err)
		}
	}
}

func skipAsRoot(t *testing.T) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root removes read-only directories anyway")
	}
}

func gone(t *testing.T, p string) {
	t.Helper()
	if _, err := os.Lstat(p); !os.IsNotExist(err) {
		t.Fatalf("%s is still there: %v", p, err)
	}
}

func mode(t *testing.T, p string) fs.FileMode {
	t.Helper()
	st, err := os.Lstat(p)
	if err != nil {
		t.Fatal(err)
	}
	return st.Mode().Perm()
}

// An ordinary run directory goes, as before.
func TestRemoveRunDirRemovesAnOrdinaryDirectory(t *testing.T) {
	t.Parallel()
	run := filepath.Join(writableTempDir(t), "run")
	writeFile(t, filepath.Join(run, "work/app/main.go"), "package main\n")
	writeFile(t, filepath.Join(run, "io/run.json"), "{}")
	if err := removeRunDir(run); err != nil {
		t.Fatal(err)
	}
	gone(t, run)
	if err := removeRunDir(run); err != nil {
		t.Fatalf("removing a directory already gone: %v", err)
	}
}

// A Go module cache a run's agents left (directories 0555) goes with the run's directory, for a
// host that is not root: the removal opens each of the tree's own directories (no link followed)
// and gives it its owner's write permission before emptying it.
func TestRemoveRunDirRemovesAReadOnlyModuleCache(t *testing.T) {
	t.Parallel()
	skipAsRoot(t)
	run := filepath.Join(writableTempDir(t), "run")
	writeFile(t, filepath.Join(run, "work", "home", ".codex", "config.toml"), "")
	readOnlyModuleCache(t, run)
	if err := removeRunDir(run); err != nil {
		t.Fatal(err)
	}
	gone(t, run)
}

// Nothing outside the run's directory is changed: a symlink to a read-only directory elsewhere is
// removed, never followed (the directory keeps its mode and files), and a hard link to a file
// elsewhere is unlinked, the file keeping its mode and content.
func TestRemoveRunDirChangesNothingOutsideIt(t *testing.T) {
	t.Parallel()
	skipAsRoot(t)
	tmp := writableTempDir(t)
	run, outside := filepath.Join(tmp, "run"), filepath.Join(tmp, "outside")
	writeFile(t, filepath.Join(outside, "keep/go.mod"), "module keep\n")
	writeFile(t, filepath.Join(outside, "linked.txt"), "linked\n")
	cache := filepath.Join(run, "work/app/.factory-scratch/go-mod")
	writeFile(t, filepath.Join(cache, "example.com/mod@v1.0.0/go.mod"), "module example.com/mod\n")
	if err := os.Symlink(filepath.Join(outside, "keep"), filepath.Join(cache, "elsewhere")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(outside, "linked.txt"), filepath.Join(cache, "example.com/mod@v1.0.0/linked.txt")); err != nil {
		t.Fatal(err)
	}
	readOnly(t, outside)
	readOnly(t, cache)

	if err := removeRunDir(run); err != nil {
		t.Fatal(err)
	}
	gone(t, run)
	if m := mode(t, filepath.Join(outside, "keep")); m != 0o555 {
		t.Errorf("the linked directory outside is %v", m)
	}
	if b, err := os.ReadFile(filepath.Join(outside, "keep/go.mod")); err != nil || string(b) != "module keep\n" {
		t.Errorf("the linked directory's file: %q %v", b, err)
	}
	if m := mode(t, filepath.Join(outside, "linked.txt")); m != 0o444 {
		t.Errorf("the hard-linked file outside is %v", m)
	}
	if b, err := os.ReadFile(filepath.Join(outside, "linked.txt")); err != nil || string(b) != "linked\n" {
		t.Errorf("the hard-linked file: %q %v", b, err)
	}
}

// simulateMounts has the removal take each directory in dirs for one on a mount of its own (no
// test makes a real mount). Tests that call it replace the mount test, so they do not run in
// parallel; they end before any parallel test resumes.
func simulateMounts(t *testing.T, dirs ...string) {
	t.Helper()
	mounted := map[uint64]bool{}
	for _, d := range dirs {
		st, err := os.Lstat(d)
		if err != nil {
			t.Fatal(err)
		}
		mounted[st.Sys().(*syscall.Stat_t).Ino] = true //nolint:unconvert
	}
	old := sameMount
	sameMount = func(a, b dirID) bool { return mounted[a.ino] == mounted[b.ino] && old(a, b) }
	t.Cleanup(func() { sameMount = old })
}

// A directory on another mount is never entered or changed: the removal fails, saying so, and the
// run's directory stays (a removal that did not finish is never reported as one that did).
func TestRemoveRunDirStopsAtAnotherMount(t *testing.T) {
	skipAsRoot(t)
	run := filepath.Join(writableTempDir(t), "run")
	cache := readOnlyModuleCache(t, run)
	mounted := filepath.Join(cache, "example.com")
	simulateMounts(t, mounted)

	if err := removeRunDir(run); err == nil {
		t.Fatal("a removal that crossed into another mount was reported as done")
	}
	if _, serr := os.Lstat(run); serr != nil {
		t.Fatalf("the run's directory: %v", serr)
	}
	if m := mode(t, mounted); m != 0o555 {
		t.Errorf("the other mount's directory is %v", m)
	}
}

// Nothing on another mount is removed, even an ordinary writable directory that a plain recursive
// removal would empty at once: the mount is checked before anything in it is touched.
func TestRemoveRunDirLeavesAWritableMountAlone(t *testing.T) {
	run := filepath.Join(writableTempDir(t), "run")
	mounted := filepath.Join(run, "work", "app", "mnt")
	sentinel := filepath.Join(mounted, "sentinel.txt")
	writeFile(t, sentinel, "keep me\n")
	writeFile(t, filepath.Join(run, "work", "app", "main.go"), "package main\n")
	if err := os.Chmod(mounted, 0o700); err != nil {
		t.Fatal(err)
	}
	simulateMounts(t, mounted)

	if err := removeRunDir(run); err == nil {
		t.Fatal("a removal that met another mount was reported as done")
	}
	if b, err := os.ReadFile(sentinel); err != nil || string(b) != "keep me\n" {
		t.Fatalf("the other mount's file: %q %v", b, err)
	}
	if m := mode(t, mounted); m != 0o700 {
		t.Errorf("the other mount's directory is %v", m)
	}
}

// A run directory that is itself a mount (not on its parent's) is left as it is: nothing in it is
// entered, changed or removed.
func TestRemoveRunDirLeavesAMountedRunDirectoryAlone(t *testing.T) {
	run := filepath.Join(writableTempDir(t), "run")
	sentinel := filepath.Join(run, "work", "sentinel.txt")
	writeFile(t, sentinel, "keep me\n")
	simulateMounts(t, run)

	if err := removeRunDir(run); err == nil {
		t.Fatal("removing a mounted run directory was reported as done")
	}
	if b, err := os.ReadFile(sentinel); err != nil || string(b) != "keep me\n" {
		t.Fatalf("the mounted directory's file: %q %v", b, err)
	}
}

// A directory in the tree the removal cannot open (no read permission) fails the removal, which
// says so, rather than being left behind silently.
func TestRemoveRunDirReportsWhatItCouldNotRemove(t *testing.T) {
	t.Parallel()
	skipAsRoot(t)
	run := filepath.Join(writableTempDir(t), "run")
	locked := filepath.Join(run, "work/app/locked")
	writeFile(t, filepath.Join(locked, "x"), "x")
	if err := os.Chmod(locked, 0o000); err != nil {
		t.Fatal(err)
	}
	if err := removeRunDir(run); err == nil {
		t.Fatal("a removal that left a directory was reported as done")
	}
	if _, err := os.Lstat(locked); err != nil {
		t.Fatalf("the locked directory: %v", err)
	}
}
