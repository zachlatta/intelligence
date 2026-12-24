package hostclient

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/zachlatta/intelligence/internal/paseo"
)

// Paseo lists any folder an agent worked in as a git project, and git answers for it with the
// origin of the checkout around it. The host says which folders are a clone's own top: not a
// folder inside one, a linked worktree wherever it is, or anything inside a worktree.
func TestProjectsSayWhatTheirFolderIs(t *testing.T) {
	t.Parallel()
	const origin = "https://github.com/example/app.git"
	main, worktree := hookRepo(t, false)
	git := func(dir string, args ...string) {
		t.Helper()
		if out, err := gitIn(dir, args...); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	mkdir := func(dir string) string {
		t.Helper()
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	clone := func(dir string) string {
		t.Helper()
		git(main, "clone", "-q", main, dir)
		git(dir, "remote", "set-url", "origin", origin)
		return dir
	}
	git(main, "remote", "add", "origin", origin)
	inWorktree := clone(filepath.Join(worktree, "scratch", "clone"))
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(main, link); err != nil {
		t.Fatal(err)
	}
	noOrigin := mkdir(filepath.Join(t.TempDir(), "new"))
	git(noOrigin, "init", "-q")

	want := map[string]string{
		main:                               CheckoutOwn,
		link:                               CheckoutOwn,
		mkdir(filepath.Join(main, "docs")): CheckoutInside,
		clone(filepath.Join(main, "vendor", "app")): CheckoutOwn, // a clone of its own, in no worktree
		worktree: CheckoutWorktree,
		mkdir(filepath.Join(worktree, "scratch", "work")): CheckoutWorktree,
		inWorktree:                              CheckoutWorktree, // it has its own .git, and is still a run's scratch
		mkdir(filepath.Join(inWorktree, "sub")): CheckoutWorktree,
		noOrigin:                                "",
		filepath.Join(main, "gone"):             "",
	}
	var raw []paseo.Project
	for dir := range want {
		raw = append(raw, paseo.Project{ID: dir, Name: "x", Kind: "git", Directory: dir})
	}
	for _, p := range (&Watcher{}).enrichProjects(context.Background(), raw) {
		if p.Checkout != want[p.Directory] {
			t.Errorf("%s: checkout %q, want %q", p.Directory, p.Checkout, want[p.Directory])
		}
		if hasOrigin := p.OriginURL == origin; hasOrigin != (want[p.Directory] != "") {
			t.Errorf("%s: origin %q", p.Directory, p.OriginURL) // still reported: it says what the folder is not
		}
	}
}

// A git that does not answer in time says nothing, never that a folder is a clone or is not.
func TestAnUnansweredCheckoutIsUnknown(t *testing.T) {
	t.Parallel()
	main, _ := hookRepo(t, false)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if got := checkoutOf(ctx, t.TempDir(), main); got != "" {
		t.Errorf("checkout = %q, want unknown", got)
	}
}
