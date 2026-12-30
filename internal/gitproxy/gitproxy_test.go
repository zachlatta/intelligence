package gitproxy

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

type fakeRules struct {
	check  func(Push) error
	accept error
	got    []Push
	last   Commits
}

func (f *fakeRules) Target(context.Context, int64, string, string) (string, error) {
	return "main", nil
}
func (f *fakeRules) Check(_ context.Context, p Push) error {
	if f.check != nil {
		return f.check(p)
	}
	return nil
}
func (f *fakeRules) Accept(_ context.Context, p Push, c Commits) error {
	if f.accept != nil {
		return f.accept
	}
	f.got, f.last = append(f.got, p), c
	return nil
}

type rig struct {
	t                *testing.T
	github, checkout string
	url              string
	rules            *fakeRules
}

func (r *rig) git(dir string, args ...string) (string, error) {
	r.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0", "LC_ALL=C",
		"GIT_AUTHOR_NAME=T", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=T", "GIT_COMMITTER_EMAIL=t@example.com")
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func (r *rig) must(dir string, args ...string) string {
	r.t.Helper()
	out, err := r.git(dir, args...)
	if err != nil {
		r.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return out
}

func (r *rig) commit(file, text string) string {
	r.t.Helper()
	if err := os.WriteFile(filepath.Join(r.checkout, file), []byte(text), 0o600); err != nil {
		r.t.Fatal(err)
	}
	r.must(r.checkout, "add", "-A")
	r.must(r.checkout, "commit", "-q", "-m", "change "+file)
	return r.must(r.checkout, "rev-parse", "HEAD")
}

func newRig(t *testing.T) *rig {
	t.Helper()
	dir := t.TempDir()
	r := &rig{t: t, github: filepath.Join(dir, "github.git"), checkout: filepath.Join(dir, "checkout"), rules: &fakeRules{}}
	r.must(dir, "init", "-q", "--bare", "--initial-branch=main", r.github)
	r.must(dir, "clone", "-q", r.github, r.checkout)
	r.must(r.checkout, "checkout", "-q", "-B", "main")
	r.commit("a.txt", "a\n")
	r.must(r.checkout, "push", "-q", "origin", "main")
	cache := filepath.Join(dir, "cache")
	if err := os.Mkdir(cache, 0o700); err != nil {
		t.Fatal(err)
	}
	s := &Server{Dir: cache, Rules: r.rules, Logf: t.Logf}
	from := Remote{URL: "file://" + r.github}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /info/refs", func(w http.ResponseWriter, q *http.Request) { s.Refs(w, q, 1, "run-1", "github.com/acme/app", from) })
	mux.HandleFunc("POST /git-receive-pack", func(w http.ResponseWriter, q *http.Request) { s.Receive(w, q, 1, "run-1", "github.com/acme/app", from) })
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	r.url = srv.URL
	return r
}

func TestAPushIsKeptAndNeverReachesGitHub(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	before := r.must(r.github, "for-each-ref")
	head := r.commit("b.txt", "b\n")
	out := r.must(r.checkout, "push", r.url, "HEAD:merge/main/run-1")
	if !strings.Contains(out, "[new branch]") || len(r.rules.got) != 1 || r.rules.got[0].SHA != head || r.rules.got[0].Ref != "refs/heads/merge/main/run-1" {
		t.Fatalf("%s\n%+v", out, r.rules.got)
	}
	if !slices.Equal(r.rules.last.Files, []string{"b.txt"}) {
		t.Fatalf("files %q", r.rules.last.Files)
	}
	if after := r.must(r.github, "for-each-ref"); after != before {
		t.Fatalf("GitHub has\n%s", after)
	}
	// The bundle is the commits: with the target's history they are whole.
	file := filepath.Join(t.TempDir(), "b.bundle")
	if err := os.WriteFile(file, r.rules.last.Bundle, 0o600); err != nil {
		t.Fatal(err)
	}
	r.must(r.github, "bundle", "unbundle", file)
	r.must(r.github, "cat-file", "-e", head+"^{commit}")
	// The same push again, whose answer was lost, is taken again.
	r.must(r.checkout, "push", r.url, "HEAD:merge/main/run-1")
}

// A refusal is the server's sentence also when main has moved, where Git would say "fetch first" by itself.
func TestARefusalIsOurSentenceAlsoWhenMainMoved(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.rules.check = func(p Push) error {
		if p.Ref == "refs/heads/main" || p.Deletes {
			return Refused("Not pushed. Run this instead: git push origin HEAD:merge/main/run-1\nNothing was taken.")
		}
		return nil
	}
	r.commit("b.txt", "b\n")
	other := filepath.Join(t.TempDir(), "other")
	r.must(t.TempDir(), "clone", "-q", r.github, other)
	r.must(other, "commit", "-q", "--allow-empty", "-m", "moved")
	r.must(other, "push", "-q", "origin", "HEAD:main")
	for _, args := range [][]string{{"push", r.url, "HEAD:main"}, {"push", "--force", r.url, "HEAD:main"}, {"push", r.url, ":refs/mirror/main"}} {
		out, err := r.git(r.checkout, args...)
		if err == nil || !strings.Contains(out, "[remote rejected]") || !strings.Contains(out, "git push origin HEAD:merge/main/run-1") {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
		if strings.Contains(out, "fetch first") || strings.Contains(out, "non-fast-forward") {
			t.Fatalf("%v starts a rebase:\n%s", args, out)
		}
	}
	if len(r.rules.got) != 0 {
		t.Fatal("something was taken")
	}
}

func TestNothingIsAnsweredAsTakenUnlessItWasKept(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.commit("b.txt", "b\n")
	r.rules.accept = errors.New("the database is away")
	out, err := r.git(r.checkout, "push", r.url, "HEAD:merge/main/run-1")
	if err == nil || !strings.Contains(out, "Push again in a minute") || strings.Contains(out, "database") {
		t.Fatalf("%v\n%s", err, out)
	}
	r.rules.accept = nil
	r.must(r.checkout, "reset", "-q", "--hard", "HEAD^")
	if out, err := r.git(r.checkout, "push", r.url, "HEAD:merge/main/run-1"); err == nil || !strings.Contains(out, "nothing to merge") {
		t.Fatalf("a commit that main has: %v\n%s", err, out)
	}
}
