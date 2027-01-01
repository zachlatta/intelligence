package preflight

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/gittest"
)

// Private samples are built by concatenation so this file does not trip the hygiene check, or
// preflight on the commit that adds it.
var (
	homeLeak  = "/home" + "/zach/dev/intelligence"
	privateIP = "10.1" + ".2.3"
)

// repo is a throwaway repository with an origin/main ref, the base preflight compares against.
type repo struct {
	t    *testing.T
	root string
}

func newRepo(t *testing.T) *repo {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	r := &repo{t: t, root: t.TempDir()}
	r.git("init", "-q", "-b", "main")
	r.write("README.md", "# fixture\n")
	r.write("internal/whatsnew/entries.json", `[{"id":"first"}]`+"\n")
	r.write("internal/db/migrations/0001_init.sql", "SELECT 1;\n")
	r.write("internal/db/migrations/20261120T1000_widgets.sql", "SELECT 1;\n")
	r.write("internal/web/index.html", "<p>home</p>\n")
	r.write("internal/web/ts/nav.ts", "export {};\n")
	r.write("internal/web/server.go", "package web\n")
	r.commit("base")
	r.git("update-ref", "refs/remotes/origin/main", "HEAD")
	r.git("checkout", "-q", "-b", "feature")
	return r
}

func (r *repo) git(args ...string) string {
	r.t.Helper()
	cmd := exec.Command("git", append([]string{"-C", r.root, "-c", "user.name=someone",
		"-c", "user.email=someone@example.com", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "HOME="+r.root, "GIT_TEMPLATE_DIR="+gittest.Template(r.t))
	out, err := cmd.CombinedOutput()
	if err != nil {
		r.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (r *repo) write(p, content string) {
	r.t.Helper()
	full := filepath.Join(r.root, p)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		r.t.Fatal(err)
	}
}

func (r *repo) commit(msg string) string {
	r.t.Helper()
	r.git("add", "-A", "-f", ".")
	r.git("commit", "-q", "--allow-empty", "-m", msg)
	return r.git("rev-parse", "--short", "HEAD")
}

func (r *repo) opts() Options {
	return Options{Root: r.root, Base: "origin/main", Bun: "-",
		Now: func() time.Time { return time.Date(2026, 11, 29, 12, 34, 0, 0, time.UTC) }}
}

func run(t *testing.T, o Options) []Result {
	t.Helper()
	res, err := Run(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func check(t *testing.T, res []Result, name string) Result {
	t.Helper()
	for _, r := range res {
		if r.Check == name {
			return r
		}
	}
	t.Fatalf("no %s check in %v", name, res)
	return Result{}
}

func wantOK(t *testing.T, res []Result, name string) {
	t.Helper()
	if r := check(t, res, name); r.Status == Fail {
		t.Errorf("%s failed, want ok: %v", name, r.Problems)
	}
}

// wantProblem asserts the check failed with a problem whose where and reason contain the given
// substrings, and that the problem says how to fix it.
func wantProblem(t *testing.T, res []Result, name, where, reason string) Problem {
	t.Helper()
	r := check(t, res, name)
	if r.Status != Fail {
		t.Fatalf("%s: status %s, want fail", name, r.Status)
	}
	for _, p := range r.Problems {
		if strings.Contains(p.Where, where) && strings.Contains(p.Reason, reason) {
			if p.Fix == "" {
				t.Errorf("%s problem %+v has no fix", name, p)
			}
			return p
		}
	}
	t.Fatalf("%s: no problem at %q with %q in %+v", name, where, reason, r.Problems)
	return Problem{}
}

func TestCleanBranchPasses(t *testing.T) {
	r := newRepo(t)
	r.write("internal/x/x.go", "package x\n\n// Listen on 127.0.0.1 as someone@example.com in /home/someone/x\n")
	r.commit("add x\n\nCo-Authored-By: Claude Opus 5.5 <noreply" + "@anthropic.com>")
	res := run(t, r.opts())
	for _, c := range res {
		if c.Status == Fail {
			t.Errorf("%s failed: %+v", c.Check, c.Problems)
		}
	}
	var out bytes.Buffer
	if failed := Write(&out, res); failed {
		t.Errorf("Write reported failure:\n%s", out.String())
	}
}

func TestPrivateFlagsCommittedLineEvenIfDeletedLater(t *testing.T) {
	r := newRepo(t)
	r.write("internal/x/x.go", "package x\n\nconst dir = \""+homeLeak+"\"\n")
	sha := r.commit("add x")
	r.write("internal/x/x.go", "package x\n")
	r.commit("drop the path")
	p := wantProblem(t, run(t, r.opts()), CheckPrivate, "internal/x/x.go:3", "home-path")
	if p.Commit != sha {
		t.Errorf("commit = %q, want %q", p.Commit, sha)
	}
	if !strings.Contains(p.Fix, "rewrite") {
		t.Errorf("fix %q should say to rewrite the commit", p.Fix)
	}
}

func TestPrivateFlagsWorkingTreeAndUntrackedFiles(t *testing.T) {
	r := newRepo(t)
	r.write("README.md", "# fixture\nserver at "+privateIP+"\n")
	r.write("notes/new.md", "ssh "+homeLeak+"\n")
	res := run(t, r.opts())
	wantProblem(t, res, CheckPrivate, "README.md:2", "private-ip")
	wantProblem(t, res, CheckPrivate, "notes/new.md:1", "home-path")
}

func TestPrivateFlagsCommitMessage(t *testing.T) {
	r := newRepo(t)
	r.write("internal/x/x.go", "package x\n")
	r.commit("tested from " + homeLeak)
	p := wantProblem(t, run(t, r.opts()), CheckPrivate, "commit message", "home-path")
	if !strings.Contains(p.Fix, "reword") {
		t.Errorf("fix %q should say to reword the message", p.Fix)
	}
}

func TestPrivateFlagsListedStringsAndHostnames(t *testing.T) {
	r := newRepo(t)
	r.write("internal/x/x.go", "package x\n\n// deployed on host-b.local, see host-a\n")
	r.commit("add x")
	o := r.opts()
	o.Private = []string{"host-b"}
	res := run(t, o)
	p := wantProblem(t, res, CheckPrivate, "internal/x/x.go:3", "private-string")
	if strings.Contains(p.Reason, "host-a") {
		t.Errorf("host-a is not private: %+v", p)
	}
	o.Private = []string{"host-c"}
	wantOK(t, run(t, o), CheckPrivate)
}

func TestPrivateRedactsCredentials(t *testing.T) {
	r := newRepo(t)
	token := "ghp" + "_0123456789abcdefghijABCDEFGHIJ012345"
	r.write("internal/x/x.go", "package x\n\nconst t = \""+token+"\"\n")
	r.commit("add x")
	p := wantProblem(t, run(t, r.opts()), CheckPrivate, "internal/x/x.go:3", "token")
	if strings.Contains(p.Reason, token) {
		t.Errorf("reason %q prints the credential", p.Reason)
	}
}

// Intelligence V2 run credentials (irt_) and gateway tokens (igt_), in a file or a commit message.
func TestPrivateFlagsRunAndGatewayTokens(t *testing.T) {
	r := newRepo(t)
	root := "irt" + "_0123456789abcdefghijABCDEFGHIJ0123456789-_x"
	gw := "igt" + "_abcdefghij0123456789ABCDEFGHIJ0123456789_-y"
	r.write("internal/x/x.go", "package x\n\nconst t = \""+root+"\"\n")
	r.commit("add x\n\nANTHROPIC_AUTH_TOKEN=" + gw)
	res := run(t, r.opts())
	for where, tok := range map[string]string{"internal/x/x.go:3": root, "commit message:3": gw} {
		p := wantProblem(t, res, CheckPrivate, where, "token")
		if strings.Contains(p.Reason, tok) || strings.Contains(p.Reason, tok[4:]) {
			t.Errorf("reason %q prints the credential", p.Reason)
		}
	}
}

func TestPrivateFlagsCommittedDataFiles(t *testing.T) {
	r := newRepo(t)
	r.write("internal/x/counts.csv", "a,b\n")
	r.commit("add counts")
	r.git("rm", "-q", "internal/x/counts.csv")
	r.commit("remove counts")
	wantProblem(t, run(t, r.opts()), CheckPrivate, "internal/x/counts.csv", "agent output or data")
}

// Merging main brings in main's lines: they are published already, so only the lines the merge
// itself adds (resolving a conflict) are the branch's.
func TestPrivateIgnoresLinesMergedFromMain(t *testing.T) {
	r := newRepo(t)
	r.write("internal/x/x.go", "package x\n")
	r.commit("branch work")
	r.git("checkout", "-q", "main")
	r.write("internal/y/y.go", "package y\n\n// host-b\n")
	r.commit("main work")
	r.git("update-ref", "refs/remotes/origin/main", "HEAD")
	r.git("checkout", "-q", "feature")
	r.git("merge", "-q", "--no-ff", "-m", "merge main", "main")
	o := r.opts()
	o.Private = []string{"host-b"}
	wantOK(t, run(t, o), CheckPrivate)
}

func TestPrivateFlagsLineAddedInMergeResolution(t *testing.T) {
	r := newRepo(t)
	r.git("checkout", "-q", "-b", "side")
	r.write("side.go", "package side\n")
	r.commit("side")
	r.git("checkout", "-q", "feature")
	r.write("feature.go", "package feature\n")
	r.commit("feature")
	r.git("merge", "-q", "--no-ff", "--no-commit", "side")
	r.write("feature.go", "package feature\n\n// "+homeLeak+"\n")
	r.git("add", "feature.go")
	r.git("commit", "-q", "-m", "merge side")
	wantProblem(t, run(t, r.opts()), CheckPrivate, "feature.go:3", "home-path")
}

func TestWhatsNewFlagsVisibleChangeWithoutEntry(t *testing.T) {
	r := newRepo(t)
	r.write("internal/web/index.html", "<p>home</p>\n<button>New</button>\n")
	r.commit("add a button")
	p := wantProblem(t, run(t, r.opts()), CheckWhatsNew, "internal/web/index.html", "no new What's New entry")
	if !strings.Contains(p.Fix, "internal/whatsnew/entries/<id>.json") || !strings.Contains(p.Fix, "What's-New: none") {
		t.Errorf("fix %q should ask for a file of its own and name the opt-out trailer", p.Fix)
	}
}

func TestWhatsNewPassesWithEntryTrailerOrInvisibleChange(t *testing.T) {
	t.Run("entry", func(t *testing.T) {
		r := newRepo(t)
		r.write("internal/web/index.html", "<p>home</p>\n<button>New</button>\n")
		r.write("internal/whatsnew/entries/new-button.json", noteJSON("new-button"))
		r.write("internal/whatsnew/media/new-button.png", "\x89PNG\r\n\x1a\n")
		r.commit("add a button")
		wantOK(t, run(t, r.opts()), CheckWhatsNew)
	})
	t.Run("trailer without apostrophe", func(t *testing.T) {
		r := newRepo(t)
		r.write("internal/web/index.html", "<p>Home</p>\n")
		r.commit("web: fix the heading's case\n\nWhats-New: none (a fix)")
		wantOK(t, run(t, r.opts()), CheckWhatsNew)
	})
	t.Run("trailer", func(t *testing.T) {
		r := newRepo(t)
		r.write("internal/web/index.html", "<p>Home</p>\n")
		r.commit("web: fix the heading's case\n\nWhat's-New: none (a fix)")
		wantOK(t, run(t, r.opts()), CheckWhatsNew)
	})
	t.Run("not visible", func(t *testing.T) {
		r := newRepo(t)
		r.write("internal/web/server.go", "package web\n\nvar x = 1\n")
		r.write("internal/web/index_test.go", "package web\n")
		r.write("internal/web/ts/nav.test.ts", "export {};\n")
		r.write("internal/web/ts/app.test.tsx", "export {};\n")
		r.commit("refactor")
		wantOK(t, run(t, r.opts()), CheckWhatsNew)
	})
}

// A React component is part of what people see.
func TestWhatsNewFlagsChangedComponent(t *testing.T) {
	r := newRepo(t)
	r.write("internal/web/ts/app.tsx", "export {};\n")
	r.commit("a new component")
	wantProblem(t, run(t, r.opts()), CheckWhatsNew, "internal/web/ts/app.tsx", "no new What's New entry")
}

// A page's images and icons are part of what people see, like its templates and scripts.
func TestWhatsNewFlagsChangedWebImage(t *testing.T) {
	r := newRepo(t)
	r.write("internal/web/icon.svg", "<svg></svg>\n")
	r.commit("a new icon")
	wantProblem(t, run(t, r.opts()), CheckWhatsNew, "internal/web/icon.svg", "no new What's New entry")
}

// Legacy entries.json is frozen: adding, editing or removing entries there is rejected.
func TestWhatsNewRejectsFrozenEntriesJSON(t *testing.T) {
	t.Run("add entry to entries.json", func(t *testing.T) {
		r := newRepo(t)
		r.write("internal/web/index.html", "<p>home</p>\n<button>New</button>\n")
		r.write("internal/whatsnew/entries.json", `[{"id":"new-button","media":"new-button.png"},{"id":"first"}]`+"\n")
		r.write("internal/whatsnew/media/new-button.png", "\x89PNG\r\n\x1a\n")
		r.commit("add a button")
		p := wantProblem(t, run(t, r.opts()), CheckWhatsNew, "internal/whatsnew/entries.json", "frozen")
		if !strings.Contains(p.Fix, "internal/whatsnew/entries/<id>.json") {
			t.Errorf("fix %q should direct new entries to internal/whatsnew/entries/<id>.json", p.Fix)
		}
	})
	t.Run("modify entry in entries.json", func(t *testing.T) {
		r := newRepo(t)
		r.write("internal/whatsnew/entries.json", `[{"id":"first","title":"Edited"}]`+"\n")
		r.commit("edit legacy entry")
		wantProblem(t, run(t, r.opts()), CheckWhatsNew, "internal/whatsnew/entries.json", "frozen")
	})
	t.Run("remove entry from entries.json", func(t *testing.T) {
		r := newRepo(t)
		r.write("internal/whatsnew/entries.json", "[]\n")
		r.commit("clear legacy entries")
		wantProblem(t, run(t, r.opts()), CheckWhatsNew, "internal/whatsnew/entries.json", "frozen")
	})
}

// A new entry needs its demo in the same change: a missing or oversized one is sent back at review.
func TestWhatsNewFlagsNewEntryWithoutItsDemo(t *testing.T) {
	const file = "internal/whatsnew/entries/new-button.json"
	good := noteJSON("new-button")
	t.Run("no media named", func(t *testing.T) {
		r := newRepo(t)
		r.write("internal/web/index.html", "<p>home</p>\n<button>New</button>\n")
		r.write(file, strings.Replace(good, `"new-button.png"`, `""`, 1))
		r.commit("add a button")
		p := wantProblem(t, run(t, r.opts()), CheckWhatsNew, file, "no demo")
		if !strings.Contains(p.Fix, "make whatsnew-shot") {
			t.Errorf("fix %q should name make whatsnew-shot", p.Fix)
		}
	})
	t.Run("media missing", func(t *testing.T) {
		r := newRepo(t)
		r.write(file, good)
		r.commit("add a button")
		wantProblem(t, run(t, r.opts()), CheckWhatsNew, file, "not in internal/whatsnew/media")
	})
	t.Run("media too large", func(t *testing.T) {
		r := newRepo(t)
		r.write(file, good)
		r.write("internal/whatsnew/media/new-button.png", strings.Repeat("x", 1536<<10+1))
		r.commit("add a button")
		wantProblem(t, run(t, r.opts()), CheckWhatsNew, file, "over 1.5 MiB")
	})
}

// noteJSON is a valid release note for id, whose demo is <id>.png.
func noteJSON(id string) string {
	return `{"id":"` + id + `","title":"Title","summary":"Summary.","media":"` + id + `.png","mediaAlt":"Alt"}` + "\n"
}

// A release note in a file of its own satisfies CheckWhatsNew.
func TestWhatsNewTakesANoteInItsOwnFile(t *testing.T) {
	button := func(r *repo) { r.write("internal/web/index.html", "<p>home</p>\n<button>New</button>\n") }
	t.Run("new note", func(t *testing.T) {
		r := newRepo(t)
		button(r)
		r.write("internal/whatsnew/entries/README.md", "# Notes\n")
		r.write("internal/whatsnew/entries/new-button.json", noteJSON("new-button"))
		r.write("internal/whatsnew/media/new-button.png", "x")
		r.commit("add a button")
		res := run(t, r.opts())
		wantOK(t, res, CheckWhatsNew)
		if c := check(t, res, CheckWhatsNew); c.Note != "adds entry new-button" {
			t.Errorf("note %q", c.Note)
		}
	})
	t.Run("a released note edited in place is not a new one", func(t *testing.T) {
		r := newRepo(t)
		r.git("checkout", "-q", "main")
		r.write("internal/whatsnew/entries/landed.json", noteJSON("landed"))
		r.write("internal/whatsnew/media/landed.png", "x")
		r.commit("a landed note")
		r.git("update-ref", "refs/remotes/origin/main", "HEAD")
		r.git("checkout", "-q", "-B", "feature")
		button(r)
		r.write("internal/whatsnew/entries/landed.json", strings.Replace(noteJSON("landed"), "Title", "Better title", 1))
		r.commit("edit one note")
		wantProblem(t, run(t, r.opts()), CheckWhatsNew, "internal/web/index.html", "no new What's New entry")
	})
}

// A bad note in a file of its own is named, with what is wrong, before the suite finds it.
func TestWhatsNewFlagsABadNoteFile(t *testing.T) {
	const file = "internal/whatsnew/entries/new-button.json"
	good := noteJSON("new-button")
	for _, tc := range []struct{ name, file, body, reason string }{
		{"broken JSON", file, `{"id":`, "not a release note"},
		{"unknown field", file, strings.Replace(good, `"title"`, `"extra":1,"title"`, 1), `"extra"`},
		{"bad date", file, strings.Replace(good, `"title"`, `"released":"2026-02-30","title"`, 1), "YYYY-MM-DD"},
		{"name is not the id", "internal/whatsnew/entries/other.json", good, "want new-button.json"},
		{"id also in entries.json", "internal/whatsnew/entries/first.json", noteJSON("first"), "also in entries.json"},
		{"stray file", "internal/whatsnew/entries/new-button.txt", good, "belong in"},
		{"no media named", file, strings.Replace(good, `"new-button.png"`, `""`, 1), "no demo"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRepo(t)
			r.write("internal/web/index.html", "<p>home</p>\n<button>New</button>\n")
			r.write(tc.file, tc.body)
			r.write("internal/whatsnew/media/new-button.png", "x")
			r.write("internal/whatsnew/media/first.png", "x")
			r.commit("add a button")
			res := run(t, r.opts())
			wantProblem(t, res, CheckWhatsNew, tc.file, tc.reason)
			if n := len(check(t, res, CheckWhatsNew).Problems); n != 1 {
				t.Errorf("%d problems for one bad file: %+v", n, check(t, res, CheckWhatsNew).Problems)
			}
		})
	}
	t.Run("id in two files", func(t *testing.T) {
		r := newRepo(t)
		r.write(file, good)
		r.write("internal/whatsnew/entries/other.json", good)
		r.write("internal/whatsnew/media/new-button.png", "x")
		r.commit("add a button")
		wantProblem(t, run(t, r.opts()), CheckWhatsNew, "internal/whatsnew/entries/other.json", "also in entries/new-button.json")
	})
	t.Run("demo missing", func(t *testing.T) {
		r := newRepo(t)
		r.write(file, good)
		r.commit("add a button")
		p := wantProblem(t, run(t, r.opts()), CheckWhatsNew, file, "not in internal/whatsnew/media")
		if !strings.Contains(p.Fix, "make whatsnew-shot") {
			t.Errorf("fix %q should name make whatsnew-shot", p.Fix)
		}
	})
	t.Run("demo too large", func(t *testing.T) {
		r := newRepo(t)
		r.write(file, good)
		r.write("internal/whatsnew/media/new-button.png", strings.Repeat("x", 1536<<10+1))
		r.commit("add a button")
		wantProblem(t, run(t, r.opts()), CheckWhatsNew, file, "over 1.5 MiB")
	})
	t.Run("a landed note's edit names a missing demo", func(t *testing.T) {
		r := newRepo(t)
		r.git("checkout", "-q", "main")
		r.write(file, good)
		r.write("internal/whatsnew/media/new-button.png", "x")
		r.commit("a landed note")
		r.git("update-ref", "refs/remotes/origin/main", "HEAD")
		r.git("checkout", "-q", "-B", "feature")
		r.write(file, strings.Replace(good, "new-button.png", "better.png", 1))
		r.commit("a better demo")
		wantProblem(t, run(t, r.opts()), CheckWhatsNew, file, "better.png is not in")
	})
}

// A note that is gone takes who had seen it along at the next deploy: that is allowed (a feature is
// taken out), but said.
func TestWhatsNewWarnsOfARemovedNote(t *testing.T) {
	r := newRepo(t)
	r.git("checkout", "-q", "main")
	r.write("internal/whatsnew/entries/landed.json", noteJSON("landed"))
	r.write("internal/whatsnew/media/landed.png", "x")
	r.commit("a landed note")
	r.git("update-ref", "refs/remotes/origin/main", "HEAD")
	r.git("checkout", "-q", "-B", "feature")
	r.git("rm", "-q", "internal/whatsnew/entries/landed.json")
	r.commit("take a feature out")
	c := check(t, run(t, r.opts()), CheckWhatsNew)
	if c.Status != Warn || !strings.Contains(c.Note, "landed") || !strings.Contains(c.Note, "who had seen") {
		t.Errorf("got %s %q, want a warning that names the removed note", c.Status, c.Note)
	}
}

// grows goes before the SQL of a test of another rule. Preflight does not check its numbers.
const grows = "-- schema-growth: tables +1 (gadgets are like nothing else)\n"

func TestMigrationsFlagsOneOrderedBeforeMain(t *testing.T) {
	r := newRepo(t)
	r.write("internal/db/migrations/20261119T0900_gadgets.sql", "SELECT 1;\n")
	r.commit("add gadgets")
	p := wantProblem(t, run(t, r.opts()), CheckMigrations, "internal/db/migrations/20261119T0900_gadgets.sql", "20261120T1000_widgets.sql")
	if !strings.Contains(p.Fix, "git mv internal/db/migrations/20261119T0900_gadgets.sql internal/db/migrations/20261129T1234_gadgets.sql") {
		t.Errorf("fix %q should rename it to the current UTC time", p.Fix)
	}
}

// At a gate the land is still to come, which renames such a migration itself. What it cannot put right is refused there too.
func TestMigrationsAtAGateOnlyWarnOfOneOrderedBeforeMain(t *testing.T) {
	r := newRepo(t)
	const late = "internal/db/migrations/20261119T0900_gadgets.sql"
	r.write(late, grows+"CREATE TABLE gadgets (id bigint PRIMARY KEY);\n")
	r.commit("add gadgets")
	o := r.opts()
	o.AtGate = true
	c := check(t, run(t, o), CheckMigrations)
	if c.Status != Warn || len(c.Problems) != 0 || !strings.Contains(c.Note, "20261119T0900_gadgets.sql orders before 20261120T1000_widgets.sql") {
		t.Fatalf("at a gate: %+v", c)
	}
	r.write(late, "ALTER TABLE widgets DROP COLUMN name;\n")
	r.commit("drop a column")
	wantProblem(t, run(t, o), CheckMigrations, late, "the version before it still serves")
	r.write(late, grows+"CREATE TABLE gadgets (id bigint PRIMARY KEY);\n")
	r.write("internal/db/migrations/0051_more.sql", "SELECT 1;\n")
	wantProblem(t, run(t, o), CheckMigrations, "0051_more.sql", "bad name")
	r.git("mv", "internal/db/migrations/20261120T1000_widgets.sql", "internal/db/migrations/20261130T1000_widgets.sql")
	wantProblem(t, run(t, o), CheckMigrations, "20261120T1000_widgets.sql", "on origin/main")
}

func TestMigrationsFlagsBadNamesAndLandedRenames(t *testing.T) {
	r := newRepo(t)
	r.write("internal/db/migrations/0051_more.sql", "SELECT 1;\n")
	r.write("internal/db/migrations/notes.txt", "x\n")
	r.git("mv", "internal/db/migrations/20261120T1000_widgets.sql", "internal/db/migrations/20261130T1000_widgets.sql")
	res := run(t, r.opts())
	wantProblem(t, res, CheckMigrations, "0051_more.sql", "bad name")
	wantProblem(t, res, CheckMigrations, "notes.txt", "bad name")
	wantProblem(t, res, CheckMigrations, "20261120T1000_widgets.sql", "on origin/main")
}

// A branch cut before main gained a migration has not deleted it: only what the branch itself
// renames or deletes counts. Its own migration must still order after main's new one.
func TestMigrationsComparesWithMainThatMovedOn(t *testing.T) {
	r := newRepo(t)
	r.write("internal/db/migrations/20261125T0800_gadgets.sql", "SELECT 1;\n")
	r.commit("add gadgets")
	r.git("checkout", "-q", "main")
	r.write("internal/db/migrations/20261126T0900_sprockets.sql", "SELECT 1;\n")
	r.commit("main adds sprockets")
	r.git("update-ref", "refs/remotes/origin/main", "HEAD")
	r.git("checkout", "-q", "feature")
	res := run(t, r.opts())
	c := check(t, res, CheckMigrations)
	for _, p := range c.Problems {
		if strings.Contains(p.Where, "sprockets") {
			t.Errorf("main's new migration flagged: %+v", p)
		}
	}
	wantProblem(t, res, CheckMigrations, "20261125T0800_gadgets.sql", "20261126T0900_sprockets.sql")
}

func TestMigrationsPassesNewerOne(t *testing.T) {
	r := newRepo(t)
	r.write("internal/db/migrations/20261129T1200_gadgets.sql", grows+"CREATE TABLE gadgets (id bigint PRIMARY KEY);\n")
	r.write("internal/db/migrations/.notes", "ignored by embed\n")
	r.commit("add gadgets")
	wantOK(t, run(t, r.opts()), CheckMigrations)
}

// The server before a deploy still answers while the new one migrates, so a migration it cannot live
// with, or that would keep its requests waiting, is refused until the file says how to deploy it.
func TestMigrationsRefusesOneTheOldServerCannotLiveWith(t *testing.T) {
	const file = "internal/db/migrations/20261129T1200_gadgets.sql"
	for _, tt := range []struct{ name, sql, want string }{
		{"adds only", "ALTER TABLE widgets ADD COLUMN colour text;\nCREATE INDEX widgets_colour ON widgets (colour);\n", ""},
		{"takes a column away", "ALTER TABLE widgets DROP COLUMN name;\n", "DROP COLUMN on widgets"},
		{"takes a constraint away", "ALTER TABLE widgets DROP CONSTRAINT widgets_name_key;\n", "DROP CONSTRAINT on widgets"},
		{"makes a default unique", "ALTER TABLE widgets ADD COLUMN slot int NOT NULL DEFAULT 0;\nCREATE UNIQUE INDEX widgets_slot ON widgets (name, slot);\n", "a UNIQUE index on widgets"},
		{"makes a new column unique", "ALTER TABLE widgets ADD COLUMN slot int;\nCREATE UNIQUE INDEX widgets_slot ON widgets (name, slot);\n", ""},
		{"locks a large table", "CREATE INDEX entries_kind ON transcript_entries (kind);\n", "locks transcript_entries"},
		{"says to restart", "-- deploy: restart (the old version reads name)\nALTER TABLE widgets DROP COLUMN name;\n", ""},
		{"says it may overlap", "-- deploy: overlap (nothing has read name since the last release)\nALTER TABLE widgets DROP COLUMN name;\n", ""},
		{"gives no reason", "-- deploy: restart\nALTER TABLE widgets DROP COLUMN name;\n", "DROP COLUMN on widgets"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := newRepo(t)
			r.write(file, grows+tt.sql)
			r.commit("add gadgets")
			if tt.want == "" {
				wantOK(t, run(t, r.opts()), CheckMigrations)
				return
			}
			if p := wantProblem(t, run(t, r.opts()), CheckMigrations, file, tt.want); !strings.Contains(p.Fix, "-- deploy: restart (") {
				t.Errorf("fix %q should name the mark", p.Fix)
			}
		})
	}
}

// What an earlier migration of the same branch made is nobody else's yet.
func TestMigrationsReadsABranchsOwnTogether(t *testing.T) {
	r := newRepo(t)
	r.write("internal/db/migrations/20261129T1200_gadgets.sql", grows+"CREATE TABLE gadgets (id bigint PRIMARY KEY, name text);\n")
	r.write("internal/db/migrations/20261129T1201_gadgets_names.sql", grows+"ALTER TABLE gadgets DROP COLUMN name;\n")
	r.commit("add gadgets")
	wantOK(t, run(t, r.opts()), CheckMigrations)
}

// An earlier migration's mark is for itself: the next one with the same problem needs its own.
func TestMigrationsMarkIsForOneFile(t *testing.T) {
	const second = "internal/db/migrations/20261129T1201_more.sql"
	r := newRepo(t)
	r.write("internal/db/migrations/20261129T1200_gadgets.sql", "-- deploy: overlap (nothing reads name)\nALTER TABLE widgets DROP COLUMN name;\n")
	r.write(second, "ALTER TABLE widgets DROP COLUMN colour;\n")
	r.commit("drop two columns")
	wantProblem(t, run(t, r.opts()), CheckMigrations, second, "DROP COLUMN on widgets")
}

// Only the migrations a branch adds are judged. One the base has already, with no mark, holds nobody up.
func TestMigrationsJudgesOnlyTheOnesTheBranchAdds(t *testing.T) {
	const landed = "internal/db/migrations/20261128T1200_no_name.sql"
	const sql = "ALTER TABLE widgets DROP COLUMN name;\n"
	r := newRepo(t)
	r.git("checkout", "-q", "main")
	r.write(landed, sql)
	r.commit("land one with no mark")
	r.git("update-ref", "refs/remotes/origin/main", "HEAD")
	r.git("checkout", "-q", "-B", "feature")
	r.write("internal/db/migrations/20261129T1200_gadgets.sql", grows+"CREATE TABLE gadgets (id bigint PRIMARY KEY);\n")
	r.commit("add gadgets")
	wantOK(t, run(t, r.opts()), CheckMigrations)

	const added = "internal/db/migrations/20261129T1201_again.sql" // the same, from the branch
	r.write(added, sql)
	r.commit("add one with no mark")
	res := run(t, r.opts())
	wantProblem(t, res, CheckMigrations, added, "DROP COLUMN on widgets")
	for _, c := range res {
		for _, p := range c.Problems {
			if p.Where == landed {
				t.Errorf("the base's own migration is judged: %+v", p)
			}
		}
	}
}

// A migration that makes or drops a table, a view, a column, a function or a trigger says so in the file.
func TestMigrationsRefusesOneThatDoesNotSayHowTheSchemaGrows(t *testing.T) {
	const file = "internal/db/migrations/20261129T1200_gadgets.sql"
	const table = "CREATE TABLE gadgets (id bigint PRIMARY KEY);\n"
	const replaced = "CREATE OR REPLACE VIEW widget_names WITH (security_invoker = true) AS SELECT 1;\n"
	for _, tt := range []struct{ name, landed, sql, want string }{
		{"a table", "", table, "(CREATE TABLE gadgets)"},
		{"a table it says", "", "-- schema-growth: tables +1, columns +1 (gadgets are like nothing else)\n" + table, ""},
		{"a table with no reason", "", "-- schema-growth: tables +1, columns +1\n" + table, "cannot be read: it needs a reason"},
		{"a line that is wrong where none is needed", "", "-- schema-growth: table 1 (x)\nSELECT 1;\n", "cannot be read"},
		{"a column", "", "ALTER TABLE widgets ADD COLUMN colour text;\n", "(ADD COLUMN on widgets)"},
		{"a view that main has, replaced", "CREATE VIEW widget_names AS SELECT 1;\n", replaced, ""},
		{"a view that main lacks, replaced", "", replaced, "(CREATE VIEW widget_names)"},
		{"nothing that is counted", "", "CREATE INDEX widgets_name ON widgets (name); -- CREATE TABLE gadgets (id bigint);\n", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := newRepo(t)
			if tt.landed != "" {
				r.write("internal/db/migrations/20261121T1000_landed.sql", tt.landed)
				r.commit("land one")
				r.git("update-ref", "refs/remotes/origin/main", "HEAD")
			}
			r.write(file, tt.sql)
			r.commit("add gadgets")
			if tt.want == "" {
				wantOK(t, run(t, r.opts()), CheckMigrations)
				return
			}
			if p := wantProblem(t, run(t, r.opts()), CheckMigrations, file, tt.want); !strings.Contains(p.Fix, "`-- schema-growth: tables +1, ") {
				t.Errorf("fix %q should show the line", p.Fix)
			}
		})
	}
}

// fakeBun writes a stand-in for bun that records it ran and exits with code.
func fakeBun(t *testing.T, code int, output string) (path, marker string) {
	t.Helper()
	dir := t.TempDir()
	marker = filepath.Join(dir, "ran")
	path = filepath.Join(dir, "bun")
	script := "#!/bin/sh\ntouch '" + marker + "'\necho \"$@\" >> '" + marker + "'\nprintf '%s\\n' '" + output + "'\nexit " + string(rune('0'+code)) + "\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path, marker
}

func TestBundleFlagsBuildFailureAndTrackedDist(t *testing.T) {
	t.Run("build error", func(t *testing.T) {
		r := newRepo(t)
		r.write("internal/web/ts/nav.ts", "export const x = 1;\n")
		r.commit("change nav\n\nWhat's-New: none")
		o := r.opts()
		var marker string
		o.Bun, marker = fakeBun(t, 1, "failed to build internal/web/ts/nav.ts")
		p := wantProblem(t, run(t, o), CheckBundle, "internal/web/dist", "failed to build internal/web/ts/nav.ts")
		if !strings.Contains(p.Fix, "make build-web") {
			t.Errorf("fix %q should say make build-web", p.Fix)
		}
		if b, _ := os.ReadFile(marker); !strings.Contains(string(b), "scripts/build-web.mjs --dry-run") {
			t.Errorf("bun ran with %q, want scripts/build-web.mjs --dry-run", b)
		}
	})
	t.Run("tracked generated bundle is rejected", func(t *testing.T) {
		r := newRepo(t)
		r.write("internal/web/dist/nav.js", "(() => {})();\n")
		r.commit("commit generated dist")
		o := r.opts()
		o.Bun, _ = fakeBun(t, 0, "ok")
		p := wantProblem(t, run(t, o), CheckBundle, "internal/web/dist/nav.js", "built on demand")
		if !strings.Contains(p.Fix, "git rm --cached") {
			t.Errorf("fix %q should tell author to untrack generated bundle", p.Fix)
		}
	})
	t.Run("dist .gitignore alone is allowed", func(t *testing.T) {
		r := newRepo(t)
		r.write("internal/web/dist/.gitignore", "*\n!.gitignore\n")
		r.commit("keep dist dir")
		o := r.opts()
		var marker string
		o.Bun, marker = fakeBun(t, 1, "should not run")
		if c := check(t, run(t, o), CheckBundle); c.Status != Skip {
			t.Errorf("bundle status %s, want skip when only dist/.gitignore changed: %+v", c.Status, c)
		}
		if _, err := os.Stat(marker); err == nil {
			t.Error("bun ran although only dist/.gitignore changed")
		}
	})
}

// A gate or land gets a clean worktree, separate from the environment setup.
func TestBundleInstallsDependenciesInFreshCheckout(t *testing.T) {
	if _, err := exec.LookPath("make"); err != nil {
		t.Skip("no make in the Alpine test stage")
	}
	r := newRepo(t)
	makefile, err := os.ReadFile("../../Makefile")
	if err != nil {
		t.Fatal(err)
	}
	r.write("Makefile", string(makefile))
	r.write("package.json", "{}")
	r.write("bun.lock", "")
	r.write("scripts/bun", `#!/bin/sh
case "$*" in
  "install --frozen-lockfile --ignore-scripts") mkdir -p node_modules ;;
  "scripts/build-web.mjs --dry-run") test -f node_modules/.installed ;;
  *) exit 1 ;;
esac
`)
	if err := os.Chmod(filepath.Join(r.root, "scripts", "bun"), 0o755); err != nil {
		t.Fatal(err)
	}
	r.commit("change dependencies")
	o := r.opts()
	o.Bun = ""
	wantOK(t, run(t, o), CheckBundle)
}

func TestBundlePassesFreshBuildAndSkipsUntouched(t *testing.T) {
	r := newRepo(t)
	r.write("internal/web/ts/nav.ts", "export const x = 1;\n")
	r.commit("change nav\n\nWhat's-New: none")
	o := r.opts()
	o.Bun, _ = fakeBun(t, 0, "web dist is up to date")
	wantOK(t, run(t, o), CheckBundle)

	r2 := newRepo(t)
	r2.write("internal/x/x.go", "package x\n")
	r2.commit("go only")
	o2 := r2.opts()
	var marker string
	o2.Bun, marker = fakeBun(t, 1, "stale")
	if c := check(t, run(t, o2), CheckBundle); c.Status != Skip {
		t.Errorf("bundle status %s, want skip with no browser sources changed", c.Status)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("bun ran although no browser sources changed")
	}
}

func TestHookPreCommitFlagsStagedPrivateLines(t *testing.T) {
	r := newRepo(t)
	r.write("internal/x/x.go", "package x\n\n// "+homeLeak+"\n")
	r.git("add", "internal/x/x.go")
	res, err := Hook(context.Background(), r.opts(), HookPreCommit, "")
	if err != nil {
		t.Fatal(err)
	}
	p := wantProblem(t, res, CheckPrivate, "internal/x/x.go:3", "home-path")
	if !strings.Contains(p.Fix, "before committing") {
		t.Errorf("fix %q", p.Fix)
	}

	r.write("internal/x/x.go", "package x\n")
	r.git("add", "internal/x/x.go")
	r.write("unstaged.md", homeLeak+"\n") // not part of this commit
	res, err = Hook(context.Background(), r.opts(), HookPreCommit, "")
	if err != nil {
		t.Fatal(err)
	}
	wantOK(t, res, CheckPrivate)
}

func TestHookPreCommitFlagsStagedDataFile(t *testing.T) {
	r := newRepo(t)
	r.write("work/report.md", "x\n")
	r.git("add", "-f", "work/report.md")
	res, err := Hook(context.Background(), r.opts(), HookPreCommit, "")
	if err != nil {
		t.Fatal(err)
	}
	wantProblem(t, res, CheckPrivate, "work/report.md", "agent output or data")
}

func TestHookCommitMsg(t *testing.T) {
	r := newRepo(t)
	msg := filepath.Join(r.root, "MSG")
	os.WriteFile(msg, []byte("fix it\n\n# Please enter the commit message; "+homeLeak+" is a comment\n"), 0o644)
	res, err := Hook(context.Background(), r.opts(), HookCommitMsg, msg)
	if err != nil {
		t.Fatal(err)
	}
	wantOK(t, res, CheckPrivate)

	os.WriteFile(msg, []byte("fix it\n\nCo-Authored-By: Claude Opus 5.5 <noreply"+"@anthropic.com>\n"), 0o644)
	res, err = Hook(context.Background(), r.opts(), HookCommitMsg, msg)
	if err != nil {
		t.Fatal(err)
	}
	wantOK(t, res, CheckPrivate) // a no-reply address belongs to no one

	os.WriteFile(msg, []byte("fix it on "+privateIP+"\n"), 0o644)
	res, err = Hook(context.Background(), r.opts(), HookCommitMsg, msg)
	if err != nil {
		t.Fatal(err)
	}
	wantProblem(t, res, CheckPrivate, "commit message:1", "private-ip")
}

func TestRunNeedsBase(t *testing.T) {
	r := newRepo(t)
	o := r.opts()
	o.Base = "origin/nope"
	if _, err := Run(context.Background(), o); err == nil || !strings.Contains(err.Error(), "git fetch") {
		t.Errorf("err = %v, want one that says to fetch", err)
	}
}

func TestWriteReportsFileReasonAndFix(t *testing.T) {
	var out bytes.Buffer
	failed := Write(&out, []Result{
		{Check: CheckPrivate, Status: Fail, Problems: []Problem{{Check: CheckPrivate, Where: "a.go:3", Commit: "abc1234",
			Reason: `home-path "~/x"`, Fix: "use /home/someone"}}},
		{Check: CheckBundle, Status: Skip, Note: "no browser script sources changed"},
		{Check: CheckMigrations, Status: OK},
	})
	if !failed {
		t.Error("Write did not report the failure")
	}
	for _, want := range []string{"FAIL private", "a.go:3", "abc1234", `home-path "~/x"`, "fix: use /home/someone",
		"skip bundle: no browser script sources changed", "ok   migrations"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
}

// remoteRepo is a clone of a bare origin, and a second clone that pushes to origin's main as
// other branches landing would.
func remoteRepo(t *testing.T) (local, other *repo) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	seed := newRepo(t)
	seed.git("checkout", "-q", "main") // origin's HEAD, so clones start on main
	origin := filepath.Join(t.TempDir(), "origin.git")
	seed.git("clone", "-q", "--bare", seed.root, origin)
	clone := func() *repo {
		r := &repo{t: t, root: filepath.Join(t.TempDir(), "clone")}
		(&repo{t: t, root: filepath.Dir(r.root)}).git("clone", "-q", origin, r.root)
		return r
	}
	local, other = clone(), clone()
	local.git("checkout", "-q", "-b", "feature")
	return local, other
}

// A migration written while main had nothing newer goes out of order when main gains a newer one
// after the branch last fetched: only a fresh origin/main shows it, so preflight fetches.
func TestMigrationsCatchesOneLandedOnMainSinceTheLastFetch(t *testing.T) {
	local, other := remoteRepo(t)
	local.write("internal/db/migrations/20261125T0800_gadgets.sql", grows+"CREATE TABLE made (id bigint PRIMARY KEY);\n")
	local.commit("add gadgets")
	other.write("internal/db/migrations/20261126T0900_sprockets.sql", "CREATE TABLE made (id bigint PRIMARY KEY);\n")
	other.commit("land sprockets")
	other.git("push", "-q", "origin", "main")

	stale := local.opts()
	stale.NoFetch = true
	wantOK(t, run(t, stale), CheckMigrations) // what a stale ref misses

	res := run(t, local.opts())
	wantProblem(t, res, CheckMigrations, "20261125T0800_gadgets.sql", "20261126T0900_sprockets.sql")
	if c := check(t, res, CheckBase); c.Status != OK || !strings.Contains(c.Note, "fetched") {
		t.Errorf("base = %+v, want fetched", c)
	}
}

// Offline, preflight still runs, on the local origin/main, and says how old that is.
func TestBaseReportsAFailedFetchAndTheRefsAge(t *testing.T) {
	local, _ := remoteRepo(t)
	local.git("remote", "set-url", "origin", filepath.Join(t.TempDir(), "missing.git"))
	var out bytes.Buffer
	res := run(t, local.opts())
	c := check(t, res, CheckBase)
	if c.Status != Warn || !strings.Contains(c.Note, "could not fetch") || !strings.Contains(c.Note, "ago") {
		t.Errorf("base = %+v, want a warning with the ref's age", c)
	}
	if Write(&out, res) {
		t.Errorf("a failed fetch alone fails preflight:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "WARN base") {
		t.Errorf("output lacks the warning:\n%s", out.String())
	}
}

// scripts/bun runs the pinned Bun or none: when it can fetch none, nothing says whether the bundles
// are stale, and the check fails rather than pass them unread.
func TestBundleFailsWithoutThePinnedBun(t *testing.T) {
	r := newRepo(t)
	r.write("internal/web/ts/nav.ts", "export const x = 1;\n")
	r.write("scripts/bun", "#!/bin/sh\necho 'scripts/bun: could not fetch Bun 1.2.3' >&2\nexit 4\n")
	if err := os.Chmod(filepath.Join(r.root, "scripts", "bun"), 0o755); err != nil {
		t.Fatal(err)
	}
	r.commit("change nav\n\nWhat's-New: none")
	o := r.opts()
	o.Bun = filepath.Join(r.root, "scripts", "bun")
	wantProblem(t, run(t, o), CheckBundle, "internal/web/dist", "could not fetch Bun 1.2.3")
}

// TestBuildWebRefusesAnotherBunVersion runs scripts/build-web.mjs with the Bun on PATH when it is
// not the pinned one: both a build and --check refuse with exit 3, writing nothing.
func TestBuildWebRefusesAnotherBunVersion(t *testing.T) {
	bun, err := exec.LookPath("bun")
	if err != nil {
		t.Skip("no bun on PATH")
	}
	pin := bunPin(t)
	v, err := exec.Command(bun, "--version").Output()
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(v)) == pin {
		t.Skip("bun on PATH is the pinned version")
	}
	for _, args := range [][]string{{"--check"}, {}} {
		cmd := exec.Command(bun, append([]string{"scripts/build-web.mjs"}, args...)...)
		cmd.Dir = filepath.Join("..", "..")
		out, err := cmd.CombinedOutput()
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 3 || !strings.Contains(string(out), "wrong bun") || !strings.Contains(string(out), "Bun "+pin) {
			// a build that does not refuse would rewrite internal/web/dist: stop at --check
			t.Fatalf("build-web %v on another Bun = %v %q, want exit 3 saying wrong bun", args, err, out)
		}
	}
}
