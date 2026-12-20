package runner

import (
	"context"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/signoff"
)

// The change a V2 sign-off reviews (WriteCheckpoint's Meta.Change) is the run's own: its commits
// and uncommitted work since the merge base of HEAD and origin/<base>, never what the base branch
// gained meanwhile. Where that is not clear, the change is held for a human (signoff.Diff.Hold).
// Each test builds its checkout in a throwaway directory, moving origin/main with plumbing as a
// fetch would.

// cpRepo is a run's checkout on branch wf-task, cut from origin/main.
type cpRepo struct {
	t    *testing.T
	dir  string
	env  []string
	base string // origin/main when the run was cut
}

// deleted, as a mainCommit body, removes the path.
const deleted = "\x00deleted"

func newCPRepo(t *testing.T) *cpRepo {
	t.Helper()
	r := &cpRepo{t: t, dir: filepath.Join(t.TempDir(), "app")}
	r.env = append(os.Environ(), "HOME="+t.TempDir(), "GIT_CONFIG_NOSYSTEM=1", "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
	if err := os.MkdirAll(r.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	r.git("init", "-q", "-b", "main")
	for name, body := range map[string]string{
		"README.md":              "hello\n",
		"docs/a.md":              "# A\n\nfirst\n",
		"internal/app.go":        "package app\n",
		"internal/auth/token.go": "package auth\n",
		"internal/db/migrations/20260101T0000_x.sql": "CREATE TABLE x (id int);\n",
		".github/workflows/ci.yml":                   "on: push\n",
	} {
		r.write(name, body)
	}
	r.commitAll("first")
	r.base = r.git("rev-parse", "HEAD")
	r.git("update-ref", "-m", "clone: from origin", "refs/remotes/origin/main", r.base)
	r.git("checkout", "-q", "-b", "wf-task")
	return r
}

func (r *cpRepo) git(args ...string) string {
	r.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir, cmd.Env = r.dir, r.env
	out, err := cmd.CombinedOutput()
	if err != nil {
		r.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (r *cpRepo) write(name, body string) {
	r.t.Helper()
	p := filepath.Join(r.dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		r.t.Fatal(err)
	}
}

func (r *cpRepo) commitAll(msg string) string {
	r.t.Helper()
	r.git("add", "-A")
	r.git("commit", "-q", "-m", msg)
	return r.git("rev-parse", "HEAD")
}

// commitOn makes a commit on parents (the first's tree, with changes: a body, or deleted) without
// touching the checkout, as another clone's push would, and returns it.
func (r *cpRepo) commitOn(parents []string, changes map[string]string) string {
	r.t.Helper()
	idx := filepath.Join(r.t.TempDir(), "index")
	env := append(slices.Clone(r.env), "GIT_INDEX_FILE="+idx)
	run := func(args ...string) string {
		cmd := exec.Command("git", args...)
		cmd.Dir, cmd.Env = r.dir, env
		out, err := cmd.CombinedOutput()
		if err != nil {
			r.t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	if len(parents) > 0 {
		run("read-tree", parents[0])
	}
	for name, body := range changes {
		if body == deleted {
			run("update-index", "--force-remove", "--", name)
			continue
		}
		f := filepath.Join(r.t.TempDir(), "blob")
		if err := os.WriteFile(f, []byte(body), 0o644); err != nil {
			r.t.Fatal(err)
		}
		blob := run("hash-object", "-w", "--", f)
		run("update-index", "--add", "--cacheinfo", "100644,"+blob+","+name)
	}
	args := []string{"commit-tree", run("write-tree"), "-m", "other work"}
	for _, p := range parents {
		args = append(args, "-p", p)
	}
	return run(args...)
}

// mainCommit makes a commit on origin/main and moves origin/main to it, as a fetch would.
func (r *cpRepo) mainCommit(changes map[string]string) string {
	r.t.Helper()
	c := r.commitOn([]string{r.git("rev-parse", "refs/remotes/origin/main")}, changes)
	r.setMain(c)
	return c
}

func (r *cpRepo) setMain(sha string) {
	r.t.Helper()
	r.git("update-ref", "-m", "fetch: forced-update", "refs/remotes/origin/main", sha)
}

func (r *cpRepo) checkpoint(known ...string) Meta {
	r.t.Helper()
	m, err := WriteCheckpoint(r.t.Context(), r.env, r.dir, "main", filepath.Join(r.t.TempDir(), "cp"), known...)
	if err != nil {
		r.t.Fatal(err)
	}
	return m
}

// statuses is the change's files as path → status (with a rename's old path as "R<-old").
func statuses(d *signoff.Diff) map[string]string {
	out := map[string]string{}
	for _, f := range d.Files {
		s := f.Status
		if f.OldPath != "" {
			s += "<-" + f.OldPath
		}
		out[f.Path] = s
	}
	return out
}

func decide(d *signoff.Diff) signoff.Decision {
	return signoff.Decide(context.Background(), signoff.PolicyRisk, false, d, signoff.ContentClassifier{})
}

func wantFiles(t *testing.T, d *signoff.Diff, want map[string]string) {
	t.Helper()
	if d == nil {
		t.Fatal("no change read")
	}
	got := statuses(d)
	if len(got) != len(want) {
		t.Fatalf("changed files %v, want %v", got, want)
	}
	for p, s := range want {
		if got[p] != s {
			t.Fatalf("changed files %v, want %v", got, want)
		}
	}
}

func wantAuto(t *testing.T, d *signoff.Diff) {
	t.Helper()
	if len(d.Hold) > 0 {
		t.Fatalf("held: %v", d.Hold)
	}
	if got := decide(d); got.Human {
		t.Fatalf("needs a human: %v", got.Reasons)
	}
}

func wantHuman(t *testing.T, d *signoff.Diff, why ...string) {
	t.Helper()
	got := decide(d)
	all := strings.Join(got.Reasons, "; ")
	if !got.Human {
		t.Fatalf("approved automatically: %v", got.Reasons)
	}
	for _, w := range why {
		if !strings.Contains(all, w) {
			t.Fatalf("reasons %q lack %q", all, w)
		}
	}
}

// Main has not moved: the change is the run's commits, its staged edits and its untracked files.
func TestSignoffChangeFastForward(t *testing.T) {
	t.Parallel()
	r := newCPRepo(t)
	r.write("docs/b.md", "# B\n")
	head := r.commitAll("docs b")
	r.write("docs/a.md", "# A\n\nedited\n")
	r.git("add", "docs/a.md")
	r.write("notes/c.md", "untracked\n")
	m := r.checkpoint()
	if m.Head != head || m.BaseCommit != r.base || m.Bundle == nil || m.Diff == nil {
		t.Fatalf("checkpoint %+v", m)
	}
	wantFiles(t, m.Change, map[string]string{"docs/b.md": "A", "docs/a.md": "M", "notes/c.md": "A"})
	if m.Change.Base != r.base || !strings.Contains(m.Change.Added, "+edited") || !strings.Contains(m.Change.Added, "+untracked") {
		t.Fatalf("change %+v", m.Change)
	}
	wantAuto(t, m.Change)
	// The agent's own index is as it was: only docs/a.md staged.
	if staged := r.git("diff", "--cached", "--name-only"); staged != "docs/a.md" {
		t.Fatalf("staged after the checkpoint: %q", staged)
	}
}

// The run's commits are already on main (merged, with more after them): nothing of them is left to
// review, only the uncommitted work, and nothing main added since is counted.
func TestSignoffChangeAlreadyLanded(t *testing.T) {
	t.Parallel()
	r := newCPRepo(t)
	r.write("docs/b.md", "# B\n")
	head := r.commitAll("docs b")
	r.setMain(r.commitOn([]string{head}, map[string]string{"internal/db/migrations/20260102T0000_y.sql": "ALTER TABLE x DROP COLUMN id;\n"}))
	m := r.checkpoint()
	if m.Bundle != nil || m.Diff != nil || m.Change == nil || m.Change.Base != head {
		t.Fatalf("checkpoint %+v (change %+v)", m, m.Change)
	}
	wantFiles(t, m.Change, map[string]string{})
	if got := decide(m.Change); got.Human || !strings.Contains(strings.Join(got.Reasons, ";"), "no changes to land") {
		t.Fatalf("decision %+v", got)
	}
	r.write("docs/c.md", "after\n")
	m = r.checkpoint()
	wantFiles(t, m.Change, map[string]string{"docs/c.md": "A"})
	wantAuto(t, m.Change)
}

// The run's work landed on main as a squash, beside other work: the file both changed is identical
// on both sides, so it is no overlap, and main's other work is not the run's.
func TestSignoffChangeSquashLanded(t *testing.T) {
	t.Parallel()
	r := newCPRepo(t)
	r.write("docs/b.md", "# B\n")
	r.write("docs/a.md", "# A\n\nrun's edit\n")
	r.commitAll("docs")
	r.mainCommit(map[string]string{"docs/b.md": "# B\n", "docs/a.md": "# A\n\nrun's edit\n", "internal/auth/token.go": "package auth // v2\n"})
	m := r.checkpoint()
	wantFiles(t, m.Change, map[string]string{"docs/b.md": "A", "docs/a.md": "M"})
	wantAuto(t, m.Change)
	// Edited again after it landed, uncommitted: main's version is the run's own HEAD's, so the
	// edit on top is the run's alone, no overlap.
	r.write("docs/b.md", "# B\n\nA later section.\n")
	r.git("rm", "-q", "docs/a.md")
	m = r.checkpoint()
	wantFiles(t, m.Change, map[string]string{"docs/b.md": "A", "docs/a.md": "D"})
	if !strings.Contains(m.Change.Added, "+A later section.") {
		t.Fatalf("added %q", m.Change.Added)
	}
	wantAuto(t, m.Change)
	// A file main changed after the land, which the run edits too, is an overlap again.
	r.mainCommit(map[string]string{"docs/b.md": "# B\n\nMain's section.\n"})
	wantHuman(t, r.checkpoint().Change, "overlap:", "docs/b.md")
}

// Main gained other work (migrations, auth code, CI, deletions and renames) that touches nothing
// the run changed: the review reads only the run's change from the merge base, while the
// checkpoint keeps the true base for its bundle and restore.
func TestSignoffChangeDisjointDivergence(t *testing.T) {
	t.Parallel()
	r := newCPRepo(t)
	tip := r.mainCommit(map[string]string{
		"internal/db/migrations/20260102T0000_y.sql": "ALTER TABLE x ADD COLUMN y int;\n",
		"internal/auth/token.go":                     "package auth // rotated\n",
		"internal/auth/new.go":                       "package auth\n",
		".github/workflows/ci.yml":                   deleted,
		"README.md":                                  deleted,
		"docs/moved/readme.md":                       "hello\n",
	})
	r.write("docs/a.md", "# A\n\nrun's edit\n")
	r.git("mv", "internal/app.go", "internal/main.go")
	head := r.commitAll("docs and a rename")
	r.write("docs/d.md", "staged\n")
	r.git("add", "docs/d.md")
	r.write("docs/e.md", "untracked\n")
	out := filepath.Join(t.TempDir(), "cp")
	m, err := WriteCheckpoint(t.Context(), r.env, r.dir, "main", out)
	if err != nil {
		t.Fatal(err)
	}
	if m.BaseCommit != tip || m.Change.Base != r.base || m.Bundle == nil || m.Diff == nil || m.Head != head {
		t.Fatalf("checkpoint %+v (change base %s)", m, m.Change.Base)
	}
	wantFiles(t, m.Change, map[string]string{"docs/a.md": "M", "internal/main.go": "R<-internal/app.go", "docs/d.md": "A", "docs/e.md": "A"})
	wantAuto(t, m.Change)
	// The bundle is unchanged: HEAD past the tip, its prerequisite the boundary commit.
	b, err := os.ReadFile(filepath.Join(out, BundleName))
	if err != nil {
		t.Fatal(err)
	}
	header, _, _ := strings.Cut(string(b), "\n\n")
	if !strings.Contains(header, "\n-"+r.base) {
		t.Fatalf("the bundle's header: %q", header)
	}
	r.git("bundle", "verify", "--quiet", filepath.Join(out, BundleName))
}

// Main changed a file the run also changes (committed, staged, untracked, deleted or renamed by
// main): which side's version lands is unclear, so a human decides.
func TestSignoffChangeOverlappingDivergence(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		main map[string]string
		run  func(r *cpRepo)
		path string
	}{
		{"both edit", map[string]string{"docs/a.md": "# A\n\nmain's edit\n"}, func(r *cpRepo) {
			r.write("docs/a.md", "# A\n\nrun's edit\n")
			r.commitAll("edit")
		}, "docs/a.md"},
		{"staged edit", map[string]string{"docs/a.md": "# A\n\nmain's edit\n"}, func(r *cpRepo) {
			r.write("docs/a.md", "# A\n\nrun's edit\n")
			r.git("add", "docs/a.md")
		}, "docs/a.md"},
		{"both add", map[string]string{"docs/new.md": "main\n"}, func(r *cpRepo) {
			r.write("docs/new.md", "run\n")
		}, "docs/new.md"},
		{"main deletes what the run edits", map[string]string{"docs/a.md": deleted}, func(r *cpRepo) {
			r.write("docs/a.md", "# A\n\nrun's edit\n")
			r.commitAll("edit")
		}, "docs/a.md"},
		{"main renames what the run edits", map[string]string{"docs/a.md": deleted, "docs/guide.md": "# A\n\nfirst\n"}, func(r *cpRepo) {
			r.write("docs/a.md", "# A\n\nrun's edit\n")
			r.commitAll("edit")
		}, "docs/a.md"},
		{"both touch auth", map[string]string{"internal/auth/token.go": "package auth // main\n"}, func(r *cpRepo) {
			r.write("internal/auth/token.go", "package auth // run\n")
			r.commitAll("auth")
		}, "internal/auth/token.go"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newCPRepo(t)
			r.mainCommit(tc.main)
			tc.run(r)
			m := r.checkpoint()
			if m.Change == nil || m.Change.Base != r.base {
				t.Fatalf("change %+v", m.Change)
			}
			wantHuman(t, m.Change, "overlap:", tc.path)
		})
	}
}

// Sensitive files the run adds or deletes need a human; ones main adds or deletes meanwhile are
// not the run's and do not.
func TestSignoffChangeSensitiveFilesOnEachSide(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		main  map[string]string
		run   func(r *cpRepo)
		human string // "" for an automatic approval
		files map[string]string
	}{
		{"run adds a migration", nil, func(r *cpRepo) {
			r.write("internal/db/migrations/20260102T0000_y.sql", "SELECT 1;\n")
			r.commitAll("migration")
		}, "migration:", map[string]string{"internal/db/migrations/20260102T0000_y.sql": "A"}},
		{"run deletes auth code", nil, func(r *cpRepo) {
			r.git("rm", "-q", "internal/auth/token.go")
		}, "auth:", map[string]string{"internal/auth/token.go": "D"}},
		{"run adds untracked CI", nil, func(r *cpRepo) {
			r.write(".github/workflows/deploy.yml", "on: push\n")
		}, "ci:", map[string]string{".github/workflows/deploy.yml": "A"}},
		{"main adds a migration and auth code", map[string]string{
			"internal/db/migrations/20260102T0000_y.sql": "DROP TABLE x;\n", "internal/auth/new.go": "package auth\n",
		}, func(r *cpRepo) {
			r.write("docs/b.md", "# B\n")
			r.commitAll("docs")
		}, "", map[string]string{"docs/b.md": "A"}},
		{"main deletes a migration and auth code", map[string]string{
			"internal/db/migrations/20260101T0000_x.sql": deleted, "internal/auth/token.go": deleted,
		}, func(r *cpRepo) {
			r.write("docs/b.md", "# B\n")
		}, "", map[string]string{"docs/b.md": "A"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newCPRepo(t)
			if tc.main != nil {
				r.mainCommit(tc.main)
			}
			tc.run(r)
			m := r.checkpoint()
			wantFiles(t, m.Change, tc.files)
			if tc.human == "" {
				wantAuto(t, m.Change)
			} else {
				wantHuman(t, m.Change, tc.human)
			}
		})
	}
}

// No merge base, several, a base branch reset under the run, a base the run restored from that
// main no longer contains, or a shallow checkout: the run's own change cannot be told apart, so it
// is held for a human, with the change read from the base branch's tip as before.
func TestSignoffChangeUnclearAncestry(t *testing.T) {
	t.Parallel()
	t.Run("no merge base", func(t *testing.T) {
		t.Parallel()
		r := newCPRepo(t)
		r.write("docs/b.md", "# B\n")
		r.commitAll("docs")
		orphan := r.commitOn(nil, map[string]string{"docs/b.md": "# B\n"})
		r.setMain(orphan)
		m := r.checkpoint()
		if m.Change == nil || m.Change.Base != orphan {
			t.Fatalf("change %+v", m.Change)
		}
		wantHuman(t, m.Change, "ancestry:", "no history")
	})
	t.Run("several merge bases", func(t *testing.T) {
		t.Parallel()
		r := newCPRepo(t)
		x := r.commitOn([]string{r.base}, map[string]string{"docs/x.md": "x\n"})
		r.write("docs/y.md", "y\n")
		y := r.commitAll("y")
		r.git("merge", "-q", "--no-edit", x)
		r.setMain(r.commitOn([]string{x, y}, map[string]string{"docs/y.md": "y\n", "docs/z.md": "z\n"}))
		m := r.checkpoint()
		wantHuman(t, m.Change, "ancestry:", "2 merge bases")
	})
	t.Run("main reset", func(t *testing.T) {
		t.Parallel()
		r := newCPRepo(t)
		r.mainCommit(map[string]string{"docs/x.md": "x\n"})
		r.setMain(r.commitOn([]string{r.base}, map[string]string{"docs/z.md": "z\n"}))
		r.write("docs/b.md", "# B\n")
		r.commitAll("docs")
		m := r.checkpoint()
		wantFiles(t, m.Change, map[string]string{"docs/b.md": "A"})
		wantHuman(t, m.Change, "ancestry:", "reset")
	})
	t.Run("main fast-forwarded is no reset", func(t *testing.T) {
		t.Parallel()
		r := newCPRepo(t)
		r.mainCommit(map[string]string{"docs/x.md": "x\n"})
		r.mainCommit(map[string]string{"docs/z.md": "z\n"})
		r.write("docs/b.md", "# B\n")
		m := r.checkpoint(r.base)
		wantFiles(t, m.Change, map[string]string{"docs/b.md": "A"})
		wantAuto(t, m.Change)
	})
	t.Run("restored base not on main", func(t *testing.T) {
		t.Parallel()
		r := newCPRepo(t)
		gone := r.commitOn([]string{r.base}, map[string]string{"docs/x.md": "x\n"})
		r.write("docs/b.md", "# B\n")
		m := r.checkpoint(gone)
		wantHuman(t, m.Change, "ancestry:", short(gone))
	})
	t.Run("restored base missing", func(t *testing.T) {
		t.Parallel()
		r := newCPRepo(t)
		r.write("docs/b.md", "# B\n")
		m := r.checkpoint(strings.Repeat("ab", 20))
		wantHuman(t, m.Change, "ancestry:", "abababababab")
	})
	t.Run("shallow checkout", func(t *testing.T) {
		t.Parallel()
		src := newCPRepo(t)
		src.git("checkout", "-q", "main")
		src.git("commit", "-q", "--allow-empty", "-m", "second")
		r := &cpRepo{t: t, dir: filepath.Join(t.TempDir(), "app"), env: src.env}
		cmd := exec.Command("git", "clone", "-q", "--depth", "1", "-b", "main", (&url.URL{Scheme: "file", Path: src.dir}).String(), r.dir)
		cmd.Env = src.env
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("clone: %v\n%s", err, out)
		}
		r.write("docs/b.md", "# B\n")
		m := r.checkpoint()
		wantFiles(t, m.Change, map[string]string{"docs/b.md": "A"})
		wantHuman(t, m.Change, "ancestry:", "shallow")
	})
}

// A checkout that cannot be read fails the checkpoint (a sign-off with no change needs a human);
// one with no base branch to compare has no change; one too large to read whole is truncated.
func TestSignoffChangeUnreadable(t *testing.T) {
	t.Parallel()
	t.Run("not a checkout", func(t *testing.T) {
		t.Parallel()
		if _, err := WriteCheckpoint(t.Context(), os.Environ(), t.TempDir(), "main", filepath.Join(t.TempDir(), "cp")); err == nil {
			t.Fatal("a checkpoint of a directory that is no checkout")
		}
	})
	t.Run("unborn HEAD", func(t *testing.T) {
		t.Parallel()
		r := newCPRepo(t)
		r.git("symbolic-ref", "HEAD", "refs/heads/nothing")
		if _, err := WriteCheckpoint(t.Context(), r.env, r.dir, "main", filepath.Join(t.TempDir(), "cp")); err == nil {
			t.Fatal("a checkpoint of an unborn HEAD")
		}
	})
	t.Run("cancelled", func(t *testing.T) {
		t.Parallel()
		r := newCPRepo(t)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := WriteCheckpoint(ctx, r.env, r.dir, "main", filepath.Join(t.TempDir(), "cp")); err == nil {
			t.Fatal("a checkpoint with its context cancelled")
		}
	})
	t.Run("no base branch", func(t *testing.T) {
		t.Parallel()
		r := newCPRepo(t)
		r.git("update-ref", "-d", "refs/remotes/origin/main")
		r.write("docs/b.md", "# B\n")
		m := r.checkpoint()
		if m.Change != nil || m.BaseCommit != "" {
			t.Fatalf("checkpoint %+v", m)
		}
		wantHuman(t, m.Change, "could not be read")
	})
	t.Run("truncated", func(t *testing.T) {
		t.Parallel()
		r := newCPRepo(t)
		r.mainCommit(map[string]string{"docs/x.md": "x\n"})
		r.write("docs/big.md", strings.Repeat("a line of the run's docs\n", signoff.MaxAddedBytes/20))
		m := r.checkpoint()
		if !m.Change.Truncated || len(m.Change.Hold) > 0 {
			t.Fatalf("change truncated %v, held %v", m.Change.Truncated, m.Change.Hold)
		}
		wantHuman(t, m.Change, "too large to read")
	})
}

// A run restored from a checkpoint passes that checkpoint's base commit to its later checkpoints
// (`intelligence runner checkpoint` and the last one when it stops); with none, nothing.
func TestRestoredBase(t *testing.T) {
	t.Parallel()
	io := t.TempDir()
	if got := restoredBase(io); got != nil {
		t.Fatalf("with no restore: %v", got)
	}
	if err := os.MkdirAll(filepath.Join(io, RestoreName), 0o700); err != nil {
		t.Fatal(err)
	}
	base := strings.Repeat("cd", 20)
	b := `{"head":"` + strings.Repeat("ef", 20) + `","branch":"wf-task","base":"main","base_commit":"` + base + `"}`
	if err := os.WriteFile(filepath.Join(io, RestoreName, MetaName), []byte(b), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := restoredBase(io); len(got) != 1 || got[0] != base {
		t.Fatalf("restored base %v", got)
	}
}
