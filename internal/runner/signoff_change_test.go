package runner

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/gittest"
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
	r.git("config", "--local", startBaseKey, r.base) // as Prepare records it
	return r
}

func (r *cpRepo) git(args ...string) string {
	r.t.Helper()
	if testing.Short() {
		r.t.Skip("skipping git integration test in -short mode")
	}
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
	for name, body := range changes { // deletions first, so a folder can become a file
		if body == deleted {
			run("update-index", "--force-remove", "--", name)
		}
	}
	for name, body := range changes {
		if body == deleted {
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

func (r *cpRepo) configureTextFilter() {
	r.git("config", "filter.upper.clean", "tr 'a-z_' 'A-Z '")
	r.git("config", "filter.upper.smudge", "tr A-Z a-z")
	r.git("config", "filter.upper.required", "true")
}

// Give the edit a timestamp strictly before the checkpoint's index.
func (r *cpRepo) filteredEdit(body string) (Meta, string) {
	r.t.Helper()
	r.write("local.txt", body)
	at := time.Now().Add(-2 * time.Minute)
	if err := os.Chtimes(filepath.Join(r.dir, "local.txt"), at, at); err != nil {
		r.t.Fatal(err)
	}
	out := filepath.Join(r.t.TempDir(), "cp")
	m, err := WriteCheckpoint(r.t.Context(), r.env, r.dir, "main", out)
	if err != nil {
		r.t.Fatal(err)
	}
	return m, out
}

func TestCheckpointRespectsCheckoutRules(t *testing.T) {
	t.Parallel()
	for _, rule := range []string{"repository excludes", "configured excludes", "global excludes", "required filter"} {
		t.Run(rule, func(t *testing.T) {
			r := newCPRepo(t)
			switch rule {
			case "repository excludes":
				r.write(".git/info/exclude", "local.txt\n")
			case "configured excludes":
				file := filepath.Join(t.TempDir(), "ignore")
				if err := os.WriteFile(file, []byte("local.txt\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				r.git("config", "core.excludesFile", file)
			case "global excludes":
				xdg := t.TempDir()
				r.env = withEnv(r.env, "XDG_CONFIG_HOME="+xdg)
				if err := os.Mkdir(filepath.Join(xdg, "git"), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(xdg, "git", "ignore"), []byte("local.txt\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			case "required filter":
				r.configureTextFilter()
				r.write(".gitattributes", "local.txt filter=upper\n")
				r.write("local.txt", "sample\n")
				r.setMain(r.commitAll("text format"))
			}
			r.write("guide.md", "guide\n")
			r.commitAll("guide")
			r.write("local.txt", "sample\n")
			if status := r.git("status", "--porcelain"); status != "" {
				t.Fatalf("expected a clean checkout, got %s", status)
			}
			m := r.checkpoint()
			if m.Diff != nil {
				t.Errorf("clean checkout has a %d byte working diff", m.Diff.Bytes)
			}
			wantFiles(t, m.Change, map[string]string{"guide.md": "A"})
			wantAuto(t, m.Change)
			if rule == "required filter" {
				edit, out := r.filteredEdit("updated\n")
				diff, err := os.ReadFile(filepath.Join(out, DiffName))
				if err != nil || !strings.Contains(string(diff), "+UPDATED\n") || !strings.Contains(edit.Change.Added, "+UPDATED\n") || r.git("diff", "--cached", "--name-only") != "" {
					t.Errorf("want the normalized edit in the checkpoint and review: %s, %v, %+v", diff, err, edit.Change)
				}
				schema, _ := r.filteredEdit("alter_table example\n")
				wantHuman(t, schema.Change, "schema change")
			}
		})
	}
}

func TestCheckpointRestoresFilteredBinary(t *testing.T) {
	t.Parallel()
	r := newCPRepo(t)
	r.configureTextFilter()
	r.write(".gitattributes", "local.txt filter=upper\n")
	r.write("local.txt", "sample\x00\n")
	r.setMain(r.commitAll("sample"))
	const updated = "updated\x00\n"
	m, out := r.filteredEdit(updated)
	wantHuman(t, m.Change, "binary")
	dst := &cpRepo{t: t, dir: t.TempDir(), env: r.env}
	r.git("clone", "-q", "--no-local", "--no-checkout", r.dir, dst.dir)
	dst.configureTextFilter()
	blob := r.git("hash-object", "--path=local.txt", "local.txt")
	if _, code := gitCode(t.Context(), dst.env, dst.dir, "cat-file", "-e", blob); code != 1 {
		t.Fatalf("expected a fresh clone without the edited blob, got exit %d", code)
	}
	if err := restore(t.Context(), dst.env, dst.dir, out, m); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(dst.dir, "local.txt")); err != nil || string(got) != updated {
		t.Fatalf("restored %q, %v", got, err)
	}
}

func TestSignoffBloblessOverlap(t *testing.T) {
	t.Parallel()
	src := newCPRepo(t)
	src.git("config", "uploadpack.allowFilter", "true")
	src.git("config", "uploadpack.allowAnySHA1InWant", "true")
	body := strings.Repeat("A paragraph of the guide.\n", 60)
	src.write("docs/old.md", body)
	src.git("branch", "-f", "main", src.commitAll("page"))
	r := &cpRepo{t: t, dir: t.TempDir(), env: src.env}
	r.git("clone", "-q", "--filter=blob:none", "-b", "main", (&url.URL{Scheme: "file", Path: src.dir}).String(), ".")
	r.git("config", startBaseKey, r.git("rev-parse", "HEAD"))
	r.write("guide.md", "guide\n")
	r.commitAll("guide")
	src.git("mv", "docs/old.md", "docs/new.md")
	src.write("docs/new.md", body+"one more line\n")
	src.git("branch", "-f", "main", src.commitAll("move page"))
	r.git("fetch", "-q", "origin")
	missing := "?" + src.git("rev-parse", "HEAD:docs/new.md")
	checkMissing := func() {
		t.Helper()
		if !strings.Contains(r.git("rev-list", "--objects", "--missing=print", "origin/main", "--not", "HEAD"), missing) {
			t.Fatal("expected the new page to remain on the remote")
		}
	}
	checkMissing()
	d := r.checkpoint().Change
	wantFiles(t, d, map[string]string{"guide.md": "A"})
	wantAuto(t, d)
	for _, name := range []string{"docs/old.md", "docs/new.md"} {
		r.write(name, "another edit\n")
		wantHuman(t, r.checkpoint().Change, "overlap:", name)
	}
	checkMissing()
}

// A blobless checkout lacks what it never checked out: the merge base's version of a file the run
// deleted or moved, once a restore starts from a newer main, or main's own after a soft reset.
func TestReviewFetchesMissingContent(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"delete", "rename", "soft reset"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			src := newCPRepo(t)
			src.git("config", "uploadpack.allowFilter", "true")
			src.git("config", "uploadpack.allowAnySHA1InWant", "true")
			body := strings.Repeat("A paragraph of the guide.\n", 60)
			src.write("docs/page.md", body)
			base := src.commitAll("page")
			src.git("branch", "-f", "main", base)
			clone := func() *cpRepo {
				r := &cpRepo{t: t, dir: t.TempDir(), env: src.env}
				r.git("clone", "-q", "--filter=blob:none", "-b", "main", (&url.URL{Scheme: "file", Path: src.dir}).String(), ".")
				r.git("config", startBaseKey, base)
				return r
			}
			moveMain := func() string {
				c := src.commitOn([]string{base}, map[string]string{"docs/page.md": body + "Another line.\n"})
				src.git("branch", "-f", "main", c)
				return c
			}
			r := clone()
			missing := func(id string) {
				t.Helper()
				if !strings.Contains(r.git("rev-list", "--objects", "--missing=print", "HEAD", "origin/main"), "?"+id) {
					t.Fatal("expected the checkout to lack the page")
				}
			}
			if kind == "soft reset" {
				tip := moveMain()
				r.git("fetch", "-q", "origin")
				r.git("reset", "-q", "--soft", "origin/main")
				r.git("rm", "-q", "--cached", "docs/page.md")
				if err := os.Remove(filepath.Join(r.dir, "docs/page.md")); err != nil {
					t.Fatal(err)
				}
				missing(src.git("rev-parse", tip+":docs/page.md"))
				wantFiles(t, r.checkpoint().Change, map[string]string{"docs/page.md": "D"})
				return
			}
			if kind == "delete" {
				r.git("rm", "-q", "docs/page.md")
			} else {
				r.git("mv", "docs/page.md", "docs/guide.md")
				r.write("docs/guide.md", body+"One more line.\n")
			}
			r.commitAll("edit")
			out := filepath.Join(t.TempDir(), "cp")
			m, err := WriteCheckpoint(t.Context(), r.env, r.dir, "main", out)
			if err != nil {
				t.Fatal(err)
			}
			moveMain()
			for _, read := range []string{"checkpoint", "patch"} {
				r = clone()
				if err := restore(t.Context(), r.env, r.dir, out, m); err != nil {
					t.Fatal(err)
				}
				missing(src.git("rev-parse", base+":docs/page.md"))
				if read == "checkpoint" {
					wantHuman(t, r.checkpoint().Change, "overlap:", "docs/page.md")
				} else if ids, err := PatchIDs(t.Context(), r.env, r.dir, base, m.Head); err != nil || len(ids) == 0 {
					t.Fatalf("patch ids %v, %v", ids, err)
				}
			}
		})
	}
}

func TestSignoffReviewsBothVersions(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, file, commit, work, reason string }{
		{"committed path", "internal/auth/token.go", "package auth // edited\n", "package auth\n", "auth:"},
		{"committed line", "internal/app.go", "package app\n// ALTER TABLE example\n", "package app\n// notes\n", "schema change"},
		{"working line", "internal/app.go", "package app\n// notes\n", "package app\n// ALTER TABLE example\n", "schema change"},
		{"two small edits", "docs/a.md", "revised\n", "final\n", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newCPRepo(t)
			r.write(tc.file, tc.commit)
			r.commitAll("update")
			r.write(tc.file, tc.work)
			d := r.checkpoint().Change
			if tc.reason != "" {
				wantHuman(t, d, tc.reason)
			} else {
				wantAuto(t, d)
			}
			if len(d.Files) != 2 || d.Files[0].Path != tc.file || d.Files[1].Path != tc.file || d.Files[0].Uncommitted || !d.Files[1].Uncommitted {
				t.Fatalf("want both versions of %s, got %+v", tc.file, d.Files)
			}
		})
	}
}

func TestSignoffBinaryContentNeedsReview(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, body, attr string }{
		{"git", "a\x00b", ""},
		{"attributes", "sample\n", "*.png binary\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newCPRepo(t)
			if tc.attr != "" {
				r.write(".gitattributes", tc.attr)
				r.setMain(r.commitAll("file types"))
			}
			r.write("sample.png", tc.body)
			wantHuman(t, r.checkpoint().Change, "binary")
			r.commitAll("sample")
			wantHuman(t, r.checkpoint().Change, "binary")
		})
	}
	t.Run("rename", func(t *testing.T) {
		r := newCPRepo(t)
		r.write(".gitattributes", "*.dat binary\n")
		r.write("sample.dat", "sample\n")
		r.setMain(r.commitAll("sample"))
		r.git("mv", "sample.dat", "another.txt")
		wantHuman(t, r.checkpoint().Change, "binary")
	})
}

// Both landing paths must agree with the checkpoint about the complete committed tree.
func TestReviewUsesPublishedObjects(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, path, body, reason string }{
		{"committed content", "app.go", "// ALTER TABLE example\n", "schema change"},
		{"published parents", "guide.md", "guide\n", ""},
		{"published history", "guide.md", "guide\n", ""},
		{"binary data", "sample.dat", "a\x00b", "binary"},
		{"committed attributes", "sample.dat", "data\n", "binary"},
		{"gitlink", "migrations/lib", "", "migration:"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rules := defaultContainerTrainRules()
			q := newTrainTestRepo(t, rules, "mode land\n", "", map[string]string{".gitattributes": "*.dat binary\n"})
			g := &landRig{t: t, clone: q.work, remote: q.remote}
			gitT(t, q.work, "config", startBaseKey, q.base)
			files := map[string]string{"note.md": "note\n"}
			if tc.body != "" {
				files[tc.path] = tc.body
			}
			head := g.commit(q.work, "notes", files)
			env := g.env()
			info := filepath.Join(q.work, ".git", "info")
			if err := os.MkdirAll(info, 0o700); err != nil {
				t.Fatal(err)
			}
			switch tc.name {
			case "committed content":
				gitT(t, q.work, "replace", head+":"+tc.path, head+":note.md")
			case "published parents", "published history":
				file := filepath.Join(info, "grafts")
				if tc.name == "published history" {
					file = filepath.Join(t.TempDir(), "parents")
					env = withEnv(env, "GIT_GRAFT_FILE="+file)
				}
				if err := os.WriteFile(file, []byte(head+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			case "binary data", "committed attributes":
				if err := os.WriteFile(filepath.Join(info, "attributes"), []byte("*.dat diff\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			case "gitlink":
				gitT(t, q.work, "update-index", "--add", "--cacheinfo", "160000,"+q.base+","+tc.path)
				gitT(t, q.work, "commit", "-qm", "library")
				head = gitT(t, q.work, "rev-parse", "HEAD")
				gitT(t, q.work, "config", "diff.ignoreSubmodules", "all")
			}
			dir := t.TempDir()
			m, err := WriteCheckpoint(t.Context(), env, q.work, "main", dir)
			if err != nil || m.Bundle == nil || m.Change == nil || m.Head != head || m.Change.Base != q.base {
				t.Fatalf("checkpoint %+v, %v", m, err)
			}
			d := m.Change
			if tc.reason == "" {
				wantAuto(t, d)
			} else if got := decide(d); !got.Human || !strings.Contains(strings.Join(got.Reasons, " "), tc.reason) {
				t.Errorf("need a person for %s, got %+v", tc.reason, got)
			}
			paths, err := changedPaths(t.Context(), env, q.work, q.base, head)
			if err != nil || !slices.Contains(paths, tc.path) || !slices.ContainsFunc(d.Files, func(f signoff.File) bool {
				return !f.Uncommitted && f.Path == tc.path
			}) {
				t.Errorf("committed paths %v, %v, review %+v", paths, err, d.Files)
			}
			if patch, err := PatchIDs(t.Context(), env, q.work, q.base, head); err != nil || len(patch) != len(paths) {
				t.Errorf("want one patch for each committed path, got %v, %v", patch, err)
			}
			// Only a complete automatic approval may proceed.
			approved := []string{"note.md"}
			wantLand, wantTrain := LandPatchChanged, TrainOutcomeNotRun
			if tc.reason == "" {
				approved = append(approved, tc.path)
				slices.Sort(approved)
				wantLand, wantTrain = LandLanded, TrainOutcomeReady
			}
			digest := TrainDigest(approved)
			it := ContainerTrainItem{RequestID: 101, RunID: testTrainRunID(1), HeadSHA: head, BaseSHA: d.Base,
				ReviewDigest: digest, BundleID: "bundle-1", BundleBytes: m.Bundle.Bytes, BundleSHA: m.Bundle.SHA256}
			if err := os.Rename(filepath.Join(dir, BundleName), filepath.Join(dir, trainBundleFile(it.BundleID))); err != nil {
				t.Fatal(err)
			}
			out, err := TrainPrepare(t.Context(), TrainPrepareInput{
				TrainID: testTrainID, Repo: q.remoteURL(), Branch: "main", Rules: rules, RulesDigest: TrainDigest(rules),
				Items: []ContainerTrainItem{it}, BundlesDir: dir, WorkDir: filepath.Join(t.TempDir(), "train"),
			})
			if err != nil || out.Outcome != wantTrain || len(out.Items) != 1 || wantTrain == TrainOutcomeNotRun && out.Items[0].Status != PlanEdited {
				t.Errorf("train %+v, %v", out, err)
			}
			got := g.landEnv(head, head, env, func(o *LandOptions) {
				o.Approval = &LandApproval{Sha: head, Base: d.Base, ReviewDigest: digest}
			})
			if got.Outcome != wantLand || wantLand == LandPatchChanged && g.remoteMain() != q.base {
				t.Errorf("land %s, %s", got.Outcome, got.Detail)
			}
		})
	}
}

func TestReviewBinaryEvidence(t *testing.T) {
	t.Parallel()
	r := newCPRepo(t)
	r.write(".gitattributes", "*.bin diff\n*.dat binary\n")
	r.setMain(r.commitAll("formats"))
	local := filepath.Join(t.TempDir(), "attributes")
	if err := os.WriteFile(local, []byte("*.raw diff\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.git("config", "core.attributesFile", local)
	for _, name := range []string{"one.raw", "two.bin", "three.dat"} {
		r.write(name, "a\x00b")
	}
	r.write("three.dat", "text")
	for _, work := range []bool{true, false} {
		if !work {
			r.commitAll("samples")
		}
		d := r.checkpoint().Change
		if len(d.Files) != 3 || slices.ContainsFunc(d.Files, func(f signoff.File) bool { return !f.Binary || f.Uncommitted != work }) {
			t.Errorf("working=%v, want three binary files, got %+v", work, d.Files)
		}
		wantHuman(t, d, "binary")
	}
}

func TestReviewCoversRemoteBaseAndCommittedPaths(t *testing.T) {
	t.Parallel()
	files := map[string]string{"guide.md": "guide\n", "index.md": "index\n"}
	for _, tc := range []struct {
		name      string
		paths     []string
		localBase bool
	}{
		{"remote ancestry", []string{}, true},
		{"complete review", []string{"guide.md"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newLandRig(t, landGates)
			base := g.remoteMain()
			head := g.commit(g.clone, "docs", files)
			a := &LandApproval{Sha: head, Base: base, ReviewDigest: TrainDigest(tc.paths)}
			if tc.localBase {
				a.Base = head
			}
			got := g.land(head, head, func(o *LandOptions) { o.Approval = a })
			if got.Outcome != LandPatchChanged || g.remoteMain() != base {
				t.Errorf("ordinary land = %s, want fresh sign-off", got.Outcome)
			}

			rules := defaultContainerTrainRules()
			q := newTrainTestRepo(t, rules, "mode land\n", "", nil)
			bundles := t.TempDir()
			it, _ := q.makeItem(1, 101, "docs", files, bundles)
			if tc.localBase {
				it.BaseSHA = it.HeadSHA
			}
			it.ReviewDigest = TrainDigest(tc.paths)
			out, err := TrainPrepare(t.Context(), TrainPrepareInput{
				TrainID: testTrainID, Repo: q.remoteURL(), Branch: "main", Rules: rules, RulesDigest: TrainDigest(rules),
				Items: []ContainerTrainItem{it}, BundlesDir: bundles, WorkDir: filepath.Join(t.TempDir(), "train"),
			})
			if err != nil || out.Outcome != TrainOutcomeNotRun || len(out.Items) != 1 || out.Items[0].Status != PlanEdited {
				t.Errorf("queue outcome %+v, %v, want fresh sign-off", out, err)
			}
		})
	}
	t.Run("disjoint progress", func(t *testing.T) {
		digest := TrainDigest([]string{"guide.md", "index.md"})
		g := newLandRig(t, landGates)
		base := g.remoteMain()
		head := g.commit(g.clone, "docs", files)
		g.moveMain("more docs", map[string]string{"extra.md": "more\n"})
		got := g.land(head, head, func(o *LandOptions) {
			o.Approval = &LandApproval{Sha: head, Base: base, ReviewDigest: digest}
		})
		if got.Outcome != LandLanded {
			t.Fatalf("ordinary land: %s %s", got.Outcome, got.Detail)
		}
		q := newPlanRig(t, nil)
		it := q.signed("docs", files)
		it.Patch, it.ReviewDigest = nil, digest
		q.moveMain("more docs", map[string]string{"extra.md": "more\n"})
		wantCars(t, q.plan(nil), 0, 1)
	})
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
	wantFiles(t, m.Change, map[string]string{"docs/b.md": "M", "docs/a.md": "D"})
	if len(m.Change.Files) != 4 || m.Change.Files[1].Status != "A" || m.Change.Files[1].Uncommitted {
		t.Fatalf("expected both committed and working versions: %+v", m.Change.Files)
	}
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
		// A file on one side where the other has a folder: no path is equal, but they collide.
		{"run adds under a path main adds as a file", map[string]string{"docs/guide": "main's file\n"}, func(r *cpRepo) {
			r.write("docs/guide/page.md", "run's page\n")
			r.commitAll("page")
		}, "docs/guide"},
		{"run's untracked file under a path main adds as a file", map[string]string{"docs/guide": "main's file\n"}, func(r *cpRepo) {
			r.write("docs/guide/page.md", "run's page\n")
		}, "docs/guide"},
		{"run adds a file where main adds a folder", map[string]string{"docs/guide/page.md": "main's page\n"}, func(r *cpRepo) {
			r.write("docs/guide", "run's file\n")
			r.commitAll("file")
		}, "docs/guide"},
		{"main renames a file to a folder the run adds under", map[string]string{"docs/a.md": deleted, "docs/guide": "# A\n\nfirst\n"}, func(r *cpRepo) {
			r.write("docs/guide/page.md", "run's page\n")
		}, "docs/guide"},
		{"run renames a file to a path main adds under", map[string]string{"docs/guide/page.md": "main's page\n"}, func(r *cpRepo) {
			r.git("mv", "docs/a.md", "docs/guide")
		}, "docs/guide"},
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

// Paths that only share a name prefix, not a folder, do not collide; nor does a folder turned into
// a file that already landed as it is.
func TestSignoffChangeNoPrefixCollision(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		main map[string]string
		run  func(r *cpRepo)
	}{
		{"main's file beside the run's folder", map[string]string{"docs/guide": "main's file\n"}, func(r *cpRepo) {
			r.write("docs/guide-2/page.md", "run's page\n")
		}},
		{"main's folder beside the run's file", map[string]string{"docs/guide-2/page.md": "main's page\n"}, func(r *cpRepo) {
			r.write("docs/guide", "run's file\n")
		}},
		{"main's dotted sibling", map[string]string{"docs/guide.md": "main's file\n"}, func(r *cpRepo) {
			r.write("docs/guide/page.md", "run's page\n")
		}},
		{"a folder turned into a file, landed as it is", map[string]string{"docs/a.md": deleted, "docs": "now a file\n"}, func(r *cpRepo) {
			r.git("rm", "-q", "docs/a.md")
			r.write("docs", "now a file\n")
			r.commitAll("folder to file")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newCPRepo(t)
			r.mainCommit(tc.main)
			tc.run(r)
			wantAuto(t, r.checkpoint().Change)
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

// upstream is a bare origin whose main has commits A then B; it returns the bare repository's
// directory, its file URL and the two commits.
func upstream(t *testing.T) (bare, u, a, b string) {
	t.Helper()
	root := t.TempDir()
	src := filepath.Join(root, "src")
	bare = filepath.Join(root, "app.git")
	gitT(t, root, "init", "-q", "--template="+gittest.Template(t), "-b", "main", src)
	if err := os.WriteFile(filepath.Join(src, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitT(t, src, "add", ".")
	gitT(t, src, "commit", "-q", "-m", "A")
	a = gitT(t, src, "rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(src, "schema.sql"), []byte("CREATE TABLE t (id int);\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitT(t, src, "add", ".")
	gitT(t, src, "commit", "-q", "-m", "B")
	b = gitT(t, src, "rev-parse", "HEAD")
	gitT(t, root, "clone", "-q", "--template="+gittest.Template(t), "--bare", src, bare)
	return bare, (&url.URL{Scheme: "file", Path: bare}).String(), a, b
}

// preparedRun is a run's checkout as Prepare makes it (a fresh partial clone of u, on its own
// branch from origin/main) with an untracked docs file, and the config to checkpoint it with.
func preparedRun(t *testing.T, u string) (*Config, Status) {
	t.Helper()
	c := testConfig(t, u)
	c.Environ = append(c.Environ, "HOME="+t.TempDir(), "GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@example.com", "GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@example.com")
	if err := os.MkdirAll(c.IO, 0o700); err != nil {
		t.Fatal(err)
	}
	st, err := Prepare(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(st.Repo, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(st.Repo, "docs", "guide.md"), []byte("# Guide\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return c, st
}

func checkpointOf(t *testing.T, c *Config, st Status) Meta {
	t.Helper()
	m, err := WriteCheckpoint(t.Context(), c.gitEnv(), st.Repo, st.Base, filepath.Join(t.TempDir(), "cp"), restoredBase(c.IO)...)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// Upstream main goes A → B, the run is cloned at B, then main is reset to A and the run fetches:
// a fresh clone's origin/main has no reflog entry for B, so only the start base Prepare recorded
// shows the reset. Without it, B's migration would be the run's change and might be approved.
func TestSignoffChangeFreshCloneMainReset(t *testing.T) {
	t.Parallel()
	bare, u, a, b := upstream(t)
	c, st := preparedRun(t, u)
	if st.Head != b {
		t.Fatalf("cut from %s, want %s", st.Head, b)
	}
	gitT(t, bare, "update-ref", "refs/heads/main", a)
	if _, err := git(t.Context(), c.gitEnv(), st.Repo, "fetch", "-q", "origin"); err != nil {
		t.Fatal(err)
	}
	// The premise: the reflog does not remember B.
	if log, _ := git(t.Context(), c.gitEnv(), st.Repo, "reflog", "show", "--format=%H", "refs/remotes/origin/main", "--"); strings.Contains(log, b) {
		t.Fatalf("origin/main's reflog remembers B: %s", log)
	}
	m := checkpointOf(t, c, st)
	if m.StartBase != b || m.BaseCommit != a {
		t.Fatalf("checkpoint start base %s, base commit %s", m.StartBase, m.BaseCommit)
	}
	wantHuman(t, m.Change, "ancestry:", short(b), "reset")
}

// Main moved forward after the clone: the start base is on it, so nothing is held.
func TestSignoffChangeFreshCloneMainFastForward(t *testing.T) {
	t.Parallel()
	bare, u, _, b := upstream(t)
	c, st := preparedRun(t, u)
	other := filepath.Join(t.TempDir(), "other")
	gitT(t, filepath.Dir(other), "clone", "-q", u, other)
	if err := os.WriteFile(filepath.Join(other, "NOTES.md"), []byte("later\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitT(t, other, "add", ".")
	gitT(t, other, "commit", "-q", "-m", "C")
	gitT(t, other, "push", "-q", "origin", "HEAD:main")
	if _, err := git(t.Context(), c.gitEnv(), st.Repo, "fetch", "-q", "origin"); err != nil {
		t.Fatal(err)
	}
	m := checkpointOf(t, c, st)
	if m.StartBase != b || m.BaseCommit != gitT(t, bare, "rev-parse", "main") {
		t.Fatalf("checkpoint %+v", m)
	}
	wantFiles(t, m.Change, map[string]string{"docs/guide.md": "A"})
	wantAuto(t, m.Change)
}

// The start base record missing, blank, not a commit id, naming a commit the checkout lacks, or
// unreadable: the run's base is not verified, so the change is held.
func TestSignoffChangeStartBaseEvidence(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		set  func(t *testing.T, repo string)
		why  string
	}{
		{"missing", func(t *testing.T, repo string) { gitT(t, repo, "config", "--local", "--unset", startBaseKey) }, "no record"},
		{"blank", func(t *testing.T, repo string) { gitT(t, repo, "config", "--local", startBaseKey, "") }, "no record"},
		{"not a commit id", func(t *testing.T, repo string) { gitT(t, repo, "config", "--local", startBaseKey, "main") }, "not a commit id"},
		{"a commit the checkout lacks", func(t *testing.T, repo string) {
			gitT(t, repo, "config", "--local", startBaseKey, strings.Repeat("ab", 20))
		}, "abababababab"},
		{"two records", func(t *testing.T, repo string) {
			gitT(t, repo, "config", "--local", "--add", startBaseKey, strings.Repeat("ab", 20))
		}, "could not be read"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, u, _, _ := upstream(t)
			c, st := preparedRun(t, u)
			tc.set(t, st.Repo)
			wantHuman(t, checkpointOf(t, c, st).Change, "ancestry:", tc.why)
		})
	}
	// A checkout the runner prepared before it recorded a start base (a volume that outlived its
	// container) is held the same way.
	r := newCPRepo(t)
	r.git("config", "--local", "--unset", startBaseKey)
	wantHuman(t, r.checkpoint().Change, "ancestry:", "no record")
}

// The start base goes with the run's checkpoint and is restored with it, so a reset before the
// container was lost still shows after; a checkpoint without one (from an older runner) restores
// none, and is held.
func TestSignoffChangeStartBaseSurvivesRestore(t *testing.T) {
	t.Parallel()
	bare, u, a, b := upstream(t)
	c, st := preparedRun(t, u)
	out := filepath.Join(t.TempDir(), "cp")
	m, err := WriteCheckpoint(t.Context(), c.gitEnv(), st.Repo, st.Base, out)
	if err != nil || m.StartBase != b || m.Diff == nil {
		t.Fatalf("checkpoint %+v, %v", m, err)
	}
	got, err := ReadMeta(out)
	if err != nil || got.StartBase != b {
		t.Fatalf("meta.json start base %q, %v", got.StartBase, err)
	}
	gitT(t, bare, "update-ref", "refs/heads/main", a)
	restoreInto := func(meta Meta) (*Config, Status) {
		fresh := testConfig(t, u)
		fresh.Environ = c.Environ
		dir := filepath.Join(fresh.IO, RestoreName)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		mb, _ := json.Marshal(meta)
		if err := os.WriteFile(filepath.Join(dir, MetaName), mb, 0o600); err != nil {
			t.Fatal(err)
		}
		d, _ := os.ReadFile(filepath.Join(out, DiffName))
		if err := os.WriteFile(filepath.Join(dir, DiffName), d, 0o600); err != nil {
			t.Fatal(err)
		}
		st2, err := Prepare(t.Context(), fresh)
		if err != nil {
			t.Fatal(err)
		}
		return fresh, st2
	}
	// Restored after main was reset to A: the fresh clone was cut from A, but the run started at B.
	meta := m
	meta.Head = a // the run had no commits of its own; restore puts back its uncommitted work on A
	fresh, st2 := restoreInto(meta)
	if sb := gitT(t, st2.Repo, "config", "--local", "--get", startBaseKey); sb != b {
		t.Fatalf("restored start base %q, want %s", sb, b)
	}
	wantHuman(t, checkpointOf(t, fresh, st2).Change, "ancestry:", short(b))
	// An older checkpoint with no start base restores none.
	meta.StartBase = ""
	fresh, st2 = restoreInto(meta)
	wantHuman(t, checkpointOf(t, fresh, st2).Change, "ancestry:", "no record")
}

// A reflog that cannot be read, or whose existence cannot be, holds the change rather than being
// skipped (here, a directory git cannot read as a repository at all).
func TestResetHoldsUnreadableReflog(t *testing.T) {
	t.Parallel()
	hold := resetHolds(t.Context(), os.Environ(), t.TempDir(), "origin/main", strings.Repeat("ab", 20), nil)
	if len(hold) != 1 || !strings.Contains(hold[0], "reflog") {
		t.Fatalf("holds %v", hold)
	}
}
