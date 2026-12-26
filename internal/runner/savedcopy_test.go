package runner

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

const copyLogin = "ghs_the_runs_own_login_0123456789"

// fakeGitHub serves one repository, acme/app, to whoever has its login, and counts what it sent.
type fakeGitHub struct {
	bare, src string
	url       string

	mu     sync.Mutex
	login  string
	sent   int
	during func() // runs as a fetch is asked for
}

func newFakeGitHub(t *testing.T) *fakeGitHub {
	t.Helper()
	root := t.TempDir()
	g := &fakeGitHub{bare: filepath.Join(root, "app.git"), src: filepath.Join(root, "src"), login: copyLogin}
	gitT(t, root, "init", "-q", "-b", "main", g.src)
	gitT(t, root, "init", "-q", "--bare", "-b", "main", g.bare)
	gitT(t, g.bare, "config", "uploadpack.allowfilter", "true")
	gitT(t, g.bare, "config", "uploadpack.allowanysha1inwant", "true")
	// Files that do not compress, so what was sent says whether they were.
	for i := range 3 {
		g.write(t, fmt.Sprintf("big-%d", i), noise(i, 100<<10))
	}
	g.write(t, "README.md", "hello\n")
	g.push(t, "first")
	gitT(t, g.src, "checkout", "-q", "-b", "side")
	g.write(t, "side.txt", "side\n")
	gitT(t, g.src, "add", ".")
	gitT(t, g.src, "commit", "-q", "-m", "side")
	gitT(t, g.src, "tag", "v1")
	gitT(t, g.src, "push", "-q", g.bare, "side", "v1")
	gitT(t, g.src, "checkout", "-q", "main")
	srv := httptest.NewServer(g)
	t.Cleanup(srv.Close)
	g.url = srv.URL
	return g
}

func noise(seed, n int) string {
	b, x := make([]byte, n), uint32(seed*7919+1)
	for i := range b {
		x ^= x << 13
		x ^= x >> 17
		x ^= x << 5
		b[i] = byte(x)
	}
	return string(b)
}

func (g *fakeGitHub) write(t *testing.T, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(g.src, name), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// push commits what is in src and makes it the default branch's tip, whatever that was.
func (g *fakeGitHub) push(t *testing.T, msg string) string {
	t.Helper()
	gitT(t, g.src, "add", ".")
	gitT(t, g.src, "commit", "-q", "-m", msg)
	gitT(t, g.src, "push", "-q", "--force", g.bare, "HEAD:main")
	return gitT(t, g.src, "rev-parse", "HEAD")
}

func (g *fakeGitHub) head(t *testing.T) string { return gitT(t, g.bare, "rev-parse", "main") }

func (g *fakeGitHub) set(login string, during func()) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.login, g.during = login, during
}

// took is how many bytes it has sent since it was last asked.
func (g *fakeGitHub) took() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	n := g.sent
	g.sent = 0
	return n
}

func (g *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	login, during := g.login, g.during
	g.mu.Unlock()
	if _, pass, _ := r.BasicAuth(); login == "" || pass != login {
		w.Header().Set("WWW-Authenticate", `Basic realm="GitHub"`)
		http.Error(w, "Repository not found.", http.StatusUnauthorized)
		return
	}
	path := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/acme/app"), ".git") // GitHub takes both
	args, kind, lead := []string{"upload-pack", "--stateless-rpc"}, "result", ""
	switch {
	case r.Method == http.MethodGet && path == "/info/refs":
		args, kind = append(args, "--advertise-refs"), "advertisement"
		if !strings.Contains(r.Header.Get("Git-Protocol"), "version=2") {
			lead = "001e# service=git-upload-pack\n0000"
		}
	case r.Method == http.MethodPost && path == "/git-upload-pack":
	default:
		http.NotFound(w, r)
		return
	}
	body := io.Reader(r.Body)
	if r.Header.Get("Content-Encoding") == "gzip" {
		z, err := gzip.NewReader(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		body = z
	}
	in, _ := io.ReadAll(body)
	if during != nil && bytes.Contains(in, []byte("command=fetch")) {
		during()
	}
	cmd := exec.CommandContext(r.Context(), "git", append(args, g.bare)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_PROTOCOL="+r.Header.Get("Git-Protocol"))
	cmd.Stdin = bytes.NewReader(in)
	out, err := cmd.Output()
	if err != nil {
		http.Error(w, "upload-pack failed", http.StatusInternalServerError)
		return
	}
	g.mu.Lock()
	g.sent += len(out)
	g.mu.Unlock()
	w.Header().Set("Content-Type", "application/x-git-upload-pack-"+kind)
	_, _ = io.WriteString(w, lead)
	_, _ = w.Write(out)
}

// copyRig is a host with saved copies whose run containers run the real runner against fakeGitHub.
type copyRig struct {
	*startRig
	eng *serviceEngine
	gh  *fakeGitHub
	n   int
}

func newCopyRig(t *testing.T) *copyRig {
	t.Helper()
	rig, eng := newServiceRig(t)
	gh := newFakeGitHub(t)
	c := &copyRig{startRig: rig, eng: eng, gh: gh}
	rig.srv.account, rig.srv.login = 7, copyLogin
	c.guestLogin(copyLogin)
	rig.cfg.SavedCopies = true
	rig.cfg.gitConfig = [][2]string{{"url." + gh.url + "/.insteadOf", "https://github.com/"}}
	rig.restart(t)
	t.Cleanup(func() {
		for i := range c.n {
			_ = eng.RemoveRun(context.Background(), copyRun(i))
		}
		rig.m.Close()
	})
	return c
}

// guestLogin is the login the run containers' git sends.
func (c *copyRig) guestLogin(login string) {
	at := strings.Replace(c.gh.url, "http://", "http://x-access-token:"+login+"@", 1)
	c.eng.mu.Lock()
	defer c.eng.mu.Unlock()
	c.eng.environ = []string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=url." + at + "/.insteadOf", "GIT_CONFIG_VALUE_0=https://github.com/"}
}

func copyRun(i int) string { return fmt.Sprintf("%08x-0000-4000-8000-00000000c0b1", 0xabc000+i) }

type started struct {
	run    string
	res    CreateResult
	detail string // the ready phase's
	clone  string // the cloning phase's
	work   string
}

func (s started) checkout() string { return filepath.Join(s.work, "app") }

func (c *copyRig) spec(run string, gen int) CreateSpec {
	s := envSpec("https://github.com/acme/app", gen)
	s.RunID = run
	return s
}

func (c *copyRig) begin(run string, gen int) (started, error) {
	res, err := c.m.Create(context.Background(), c.spec(run, gen))
	dir, _ := c.m.runDir(run)
	s := started{run: run, res: res, work: filepath.Join(dir, "work")}
	c.srv.mu.Lock()
	defer c.srv.mu.Unlock()
	name, _ := ContainerName(run, gen)
	for _, r := range c.srv.reports {
		if r.Container != name {
			continue
		}
		switch r.Phase {
		case PhaseReady:
			s.detail = r.Detail
		case PhaseCloning:
			s.clone = r.Detail
		}
	}
	return s, err
}

// start starts another run, which has to be ready at GitHub's commit, and waits for the copy's refresh.
func (c *copyRig) start(t *testing.T) started {
	t.Helper()
	run := copyRun(c.n)
	c.n++
	s, err := c.begin(run, 0)
	if err != nil {
		t.Fatal(err)
	}
	c.settle()
	if want := c.gh.head(t); s.res.Head != want {
		t.Fatalf("started at %s, GitHub is at %s", s.res.Head, want)
	}
	if out := gitT(t, s.checkout(), "status", "--porcelain"); out != "" {
		t.Fatalf("the checkout is not clean:\n%s", out)
	}
	if exists(filepath.Join(s.work, RepoCopyDir)) {
		t.Fatal("the copy's directory is left in the work directory")
	}
	return s
}

// settle waits for what the manager does in the background.
func (c *copyRig) settle() { c.m.bgDone.Wait() }

func (c *copyRig) id() copyID {
	id, _ := repoCopyID(7, "https://github.com/acme/app")
	return id
}

func (c *copyRig) record(t *testing.T) savedCopyRecord {
	t.Helper()
	r, err := c.m.saved.record(c.id())
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func (c *copyRig) files(t *testing.T) []string {
	t.Helper()
	var out []string
	for _, f := range c.record(t).Files {
		out = append(out, filepath.Join(c.m.saved.path(c.id()), savedCopyData, f.Name))
	}
	return out
}

func fromCopy(s started) bool {
	// The host can miss the cloning phase of so quick a start.
	return strings.HasPrefix(s.detail, "checkout from the saved copy in ") && (s.clone == "" || s.clone == "from the saved copy")
}

func downloaded(s started, why string) bool {
	return strings.HasPrefix(s.detail, "checkout downloaded in ") && strings.Contains(s.detail, why)
}

// tree is every file under dir with what it holds, its mode and its inode.
func tree(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		f, err := fileOf(p)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		out[rel] = fmt.Sprintf("%s %v %d", f.SHA256, fi.Mode(), fi.Sys().(*syscall.Stat_t).Ino)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// The first start downloads and the host then saves a copy; the next one starts from it, with only
// what is new from GitHub, and its checkout is a downloaded one in everything Git says of it.
func TestASecondStartIsFromTheSavedCopy(t *testing.T) {
	t.Parallel()
	c := newCopyRig(t)
	first := c.start(t)
	if !downloaded(first, ": no saved copy yet") || (first.clone != "" && first.clone != "downloading: no saved copy yet") {
		t.Fatalf("the first start: %q, %q", first.clone, first.detail)
	}
	c.gh.write(t, "new.txt", "new\n")
	c.gh.push(t, "second")
	c.gh.took()
	if s, err := c.begin(copyRun(c.n), 0); err != nil || !fromCopy(s) || s.res.Head != c.gh.head(t) {
		t.Fatalf("the second start: %+v %v", s, err)
	}
	c.n++
	c.settle()
	if n := c.gh.took(); n > 50<<10 {
		t.Errorf("a start from the copy, and the refresh after it, took %d bytes from GitHub", n)
	}
	if r := c.record(t); r.Commit != c.gh.head(t) || r.Branch != "main" {
		t.Errorf("the refreshed copy is at %s %s", r.Branch, r.Commit)
	}

	copied := c.start(t)
	c.eng.mu.Lock()
	spec := c.eng.ran[len(c.eng.ran)-1]
	c.eng.mu.Unlock()
	for _, m := range spec.Mounts {
		if strings.HasPrefix(m.Source, c.m.saved.dir) {
			t.Errorf("the container has %s of the store", m.Source)
		}
	}
	c.cfg.SavedCopies = false
	c.restart(t)
	plain := c.start(t)
	if !fromCopy(copied) || plain.detail != "" {
		t.Fatalf("%q, %q", copied.detail, plain.detail)
	}
	for _, args := range [][]string{{"for-each-ref"}, {"config", "--local", "--list"}, {"symbolic-ref", "HEAD"},
		{"symbolic-ref", "refs/remotes/origin/HEAD"}, {"ls-files", "--stage"}, {"log", "--format=%H", "--all"}} {
		norm := func(s string) string {
			lines := strings.Split(strings.ToLower(s), "\n")
			slices.Sort(lines)
			return strings.Join(lines, "\n")
		}
		if a, b := gitT(t, copied.checkout(), args...), gitT(t, plain.checkout(), args...); norm(a) != norm(b) {
			t.Errorf("git %v:\nfrom the copy\n%s\ndownloaded\n%s", args, a, b)
		}
	}
	// The files themselves, with their modes; Git's own are packed differently, and no inode is the same.
	files := func(s started) map[string]string {
		out := tree(t, s.checkout())
		maps.DeleteFunc(out, func(name, _ string) bool { return strings.HasPrefix(name, ".git/") })
		for name, v := range out {
			out[name] = v[:strings.LastIndexByte(v, ' ')]
		}
		return out
	}
	if a, b := files(copied), files(plain); a["big-0"] == "" || !maps.Equal(a, b) {
		t.Errorf("the files from the copy\n%v\ndownloaded\n%v", a, b)
	}
}

// A run whose login the server or GitHub refuses gets nothing of a copy that is there, and hears just what
// it would hear if there were none. Another account's run gets nothing of it either.
func TestARunWithNoAccessLearnsNothingOfTheCopy(t *testing.T) {
	t.Parallel()
	c := newCopyRig(t)
	refused := func(what string) []phaseRow {
		t.Helper()
		run := copyRun(c.n)
		c.n++
		c.eng.mu.Lock()
		c.eng.ran = nil
		c.eng.mu.Unlock()
		s, err := c.begin(run, 0)
		if err == nil {
			t.Fatalf("%s: the run started", what)
		}
		c.settle()
		if exists(filepath.Join(s.work, RepoCopyDir)) || exists(s.checkout()) {
			t.Errorf("%s: the run has something", what)
		}
		c.eng.mu.Lock()
		defer c.eng.mu.Unlock()
		if _, ok := c.eng.ran[0].Env[EnvSavedCopy]; ok {
			t.Errorf("%s: the run's environment names a copy", what)
		}
		c.srv.mu.Lock()
		defer c.srv.mu.Unlock()
		var rows []phaseRow
		for _, r := range c.srv.reports {
			if name, _ := ContainerName(run, 0); r.Container == name && r.Phase == PhaseCloning {
				if r.Detail != "downloading: "+notConfirmed { // a phase the host can miss
					t.Errorf("%s: it said %q", what, r.Detail)
				}
			} else if r.Container == name {
				rows = append(rows, phaseRow{Phase: r.Phase, Detail: strings.ReplaceAll(r.Detail, filepath.Dir(s.work), "<run>")})
			}
		}
		return rows
	}
	setLogin := func(server, guest string) {
		c.srv.mu.Lock()
		c.srv.login = server
		c.srv.mu.Unlock()
		c.guestLogin(guest)
	}
	cases := []struct{ what, server string }{{"the server refuses", ""}, {"GitHub refuses", "ghs_revoked_login"}}
	var without [][]phaseRow
	for _, x := range cases {
		setLogin(x.server, "ghs_revoked_login")
		without = append(without, refused(x.what+", no copy"))
	}
	if exists(c.m.saved.path(c.id())) {
		t.Fatal("a refused run's start filled a copy")
	}
	setLogin(copyLogin, copyLogin)
	c.start(t)
	c.record(t)
	for i, x := range cases {
		setLogin(x.server, "ghs_revoked_login")
		if with := refused(x.what); !slices.Equal(with, without[i]) {
			t.Errorf("%s: with a copy %+v, without one %+v", x.what, with, without[i])
		}
	}

	setLogin(copyLogin, copyLogin)
	c.srv.mu.Lock()
	c.srv.account = 8
	c.srv.mu.Unlock()
	if s := c.start(t); !downloaded(s, ": no saved copy yet") {
		t.Errorf("another account's run: %q", s.detail)
	}
	c.srv.mu.Lock()
	c.srv.account = 0 // a server that does not say whose run it is
	c.srv.mu.Unlock()
	if s := c.start(t); !downloaded(s, notConfirmed) {
		t.Errorf("a run of no named account: %q", s.detail)
	}
}

// Whatever a run does to the files it was given, the copy and other runs' checkouts stay as they are: no
// file of theirs is the same file.
func TestARunCannotChangeTheCopy(t *testing.T) {
	t.Parallel()
	c := newCopyRig(t)
	c.start(t)
	other, bad := c.start(t), c.start(t)
	if !fromCopy(other) || !fromCopy(bad) {
		t.Fatalf("%q %q", other.detail, bad.detail)
	}
	before, others := tree(t, c.m.saved.path(c.id())), tree(t, other.checkout())
	for _, p := range c.files(t) {
		if fi, err := os.Stat(p); err != nil || fi.Sys().(*syscall.Stat_t).Nlink != 1 {
			t.Errorf("%s is shared: %v", p, err)
		}
	}
	// All a run can write is its work and io directories.
	err := filepath.WalkDir(bad.work, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		if err := os.Chmod(p, 0o666); err != nil {
			return err
		}
		return os.WriteFile(p, []byte("changed by the run"), 0o600)
	})
	if err != nil {
		t.Fatal(err)
	}
	gitDir := filepath.Join(bad.checkout(), ".git")
	if err := os.WriteFile(filepath.Join(gitDir, "hooks", "post-checkout"), []byte("#!/bin/sh\ntouch "+c.m.saved.dir+"/hooked\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if got := tree(t, c.m.saved.path(c.id())); !maps.Equal(got, before) {
		t.Errorf("the copy changed:\n%v\n%v", before, got)
	}
	if got := tree(t, other.checkout()); !maps.Equal(got, others) {
		t.Error("another run's checkout changed")
	}

	// A container that left something where the next one's copy goes: a link into the store, say.
	victim := copyRun(c.n)
	c.n++
	dir, _ := c.m.runDir(victim)
	if err := os.MkdirAll(filepath.Join(dir, "work"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(c.m.saved.path(c.id()), savedCopyData), filepath.Join(dir, "work", RepoCopyDir)); err != nil {
		t.Fatal(err)
	}
	if s, err := c.begin(victim, 0); err != nil || !fromCopy(s) {
		t.Errorf("after a planted link: %+v %v", s, err)
	}
	c.settle()
	if got := tree(t, filepath.Join(c.m.saved.path(c.id()), savedCopyData)); len(got) != len(before)-1 {
		t.Errorf("the copy's files after a planted link: %v", got)
	}
	if s := c.start(t); !fromCopy(s) || exists(filepath.Join(c.m.saved.dir, "hooked")) {
		t.Errorf("the next start: %q", s.detail)
	}
}

// Nothing in the store holds a login, a remote or a setting: it is pack files and one record.
func TestTheCopyHoldsNoLogin(t *testing.T) {
	t.Parallel()
	c := newCopyRig(t)
	c.start(t)
	c.gh.write(t, "new.txt", "new\n")
	c.gh.push(t, "second")
	c.start(t)
	basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + copyLogin))
	names := map[string]int{}
	err := filepath.WalkDir(c.m.saved.dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		for _, secret := range []string{copyLogin, basic, "x-access-token", "irt_", "igt_", "hk_test", "extraHeader", "insteadOf", "://", "[remote"} {
			if bytes.Contains(b, []byte(secret)) {
				t.Errorf("%s holds %q", p, secret)
			}
		}
		names[strings.TrimPrefix(filepath.Ext(p), ".")]++
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for ext := range names {
		if !slices.Contains([]string{"json", "lock", "pack", "idx", "rev", "promisor"}, ext) {
			t.Errorf("the store has %v", names)
		}
	}
	if names["json"] != 1 || names["pack"] < 2 {
		t.Errorf("the store has %v", names)
	}
}

// A copy with anything wrong never fails a start: it downloads, says why, and the copy is whole again
// for the next one.
func TestAStartOutlivesABadCopy(t *testing.T) {
	t.Parallel()
	largest := func(t *testing.T, c *copyRig) string {
		all := c.files(t)
		slices.SortFunc(all, func(a, b string) int {
			x, _ := os.Stat(a)
			y, _ := os.Stat(b)
			return int(y.Size() - x.Size())
		})
		return all[0]
	}
	rewrite := func(t *testing.T, name string, change func([]byte) []byte) {
		b, err := os.ReadFile(name)
		if err == nil {
			err = os.Chmod(name, 0o600)
		}
		if err == nil {
			err = os.WriteFile(name, change(b), 0o600)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	for name, x := range map[string]struct {
		break_ func(t *testing.T, c *copyRig)
		why    string // "" for a start that is from the copy all the same
	}{
		"a changed byte": {func(t *testing.T, c *copyRig) {
			rewrite(t, largest(t, c), func(b []byte) []byte { b[len(b)/2] ^= 1; return b })
		}, "the saved copy was damaged"},
		"a file cut short": {func(t *testing.T, c *copyRig) {
			rewrite(t, largest(t, c), func(b []byte) []byte { return b[:len(b)/2] })
		}, "the saved copy was damaged"},
		"a file gone": {func(t *testing.T, c *copyRig) {
			if err := os.Remove(largest(t, c)); err != nil {
				t.Fatal(err)
			}
		}, "the saved copy was damaged"},
		"half a record": {func(t *testing.T, c *copyRig) {
			rewrite(t, filepath.Join(c.m.saved.path(c.id()), savedCopyRecordName), func(b []byte) []byte { return b[:len(b)/2] })
		}, "the saved copy was damaged"},
		"another copy's record": {func(t *testing.T, c *copyRig) {
			rewrite(t, filepath.Join(c.m.saved.path(c.id()), savedCopyRecordName), func(b []byte) []byte {
				return bytes.Replace(b, []byte(`"account":7`), []byte(`"account":8`), 1)
			})
		}, "the saved copy was damaged"},
		"no record": {func(t *testing.T, c *copyRig) {
			if err := os.Remove(filepath.Join(c.m.saved.path(c.id()), savedCopyRecordName)); err != nil {
				t.Fatal(err)
			}
		}, "the saved copy was damaged"},
		"files that were damaged before they were saved": {func(t *testing.T, c *copyRig) {
			r := c.record(t)
			for i, f := range r.Files {
				if strings.HasSuffix(f.Name, ".pack") {
					p := filepath.Join(c.m.saved.path(c.id()), savedCopyData, f.Name)
					rewrite(t, p, func(b []byte) []byte { return bytes.Repeat([]byte("x"), len(b)) })
					sum, err := fileOf(p)
					if err != nil {
						t.Fatal(err)
					}
					r.Files[i].File = *sum
				}
			}
			if err := c.m.saved.save(c.m.saved.path(c.id()), r); err != nil {
				t.Fatal(err)
			}
		}, "the saved copy did not serve"},
		"too old": {func(t *testing.T, c *copyRig) {
			r := c.record(t)
			r.RefreshedAt = time.Now().Add(-savedCopyAge)
			if err := c.m.saved.save(c.m.saved.path(c.id()), r); err != nil {
				t.Fatal(err)
			}
		}, "no saved copy yet"},
		"half a pack beside it": {func(t *testing.T, c *copyRig) {
			if err := os.WriteFile(filepath.Join(c.m.saved.path(c.id()), savedCopyData, "pack-"+strings.Repeat("a", 40)+".pack"), []byte("PACK"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newCopyRig(t)
			c.start(t)
			c.gh.write(t, "new.txt", "new\n")
			c.gh.push(t, "second")
			x.break_(t, c)
			if s := c.start(t); (x.why == "" && !fromCopy(s)) || (x.why != "" && !downloaded(s, x.why)) {
				t.Fatalf("%q", s.detail)
			}
			if s := c.start(t); !fromCopy(s) {
				t.Fatalf("the start after it: %q", s.detail)
			}
		})
	}
}

// Starts at once, the first ones and later ones, are each whole.
func TestStartsAtOnceShareTheCopy(t *testing.T) {
	t.Parallel()
	c := newCopyRig(t)
	for round := range 2 {
		var wg sync.WaitGroup
		got := make([]started, 3)
		errs := make([]error, 3)
		for i := range got {
			run := copyRun(c.n)
			c.n++
			wg.Go(func() { got[i], errs[i] = c.begin(run, 0) })
		}
		wg.Wait()
		c.settle()
		for i, s := range got {
			if errs[i] != nil || s.res.Head != c.gh.head(t) || (round == 1 && !fromCopy(s)) {
				t.Errorf("round %d: %+v %v", round, s, errs[i])
			}
		}
		if r := c.record(t); r.Commit != c.gh.head(t) {
			t.Errorf("round %d: the copy is at %s", round, r.Commit)
		}
		c.gh.write(t, "new.txt", fmt.Sprintln("new", round))
		c.gh.push(t, "next")
	}
}

// A host client that stops in the middle of a refresh, or of the first fill, leaves nothing a start is
// misled by: the copy is as it was before, and the next refresh cleans up.
func TestARestartInTheMiddleOfARefresh(t *testing.T) {
	t.Parallel()
	c := newCopyRig(t)
	stopInFetch := func() {
		t.Helper()
		run := copyRun(c.n)
		c.n++
		asked, once := make(chan struct{}), sync.Once{}
		if _, err := c.begin(run, 0); err != nil {
			t.Fatal(err)
		}
		c.settle()
		// The refresh again, with GitHub holding its answer.
		c.gh.write(t, "f"+run, noise(c.n+50, 1<<10))
		c.gh.push(t, "next "+run)
		c.gh.set(copyLogin, func() { once.Do(func() { close(asked) }); time.Sleep(300 * time.Millisecond) })
		m := c.m
		m.background(func(ctx context.Context) {
			if err := m.saved.refreshRepo(ctx, c.id(), copyLogin, originTip{"main", c.gh.head(t)}, "", c.cfg.gitConfig); err == nil {
				t.Error("the refresh was not stopped")
			}
		})
		<-asked
		c.restart(t)
		c.gh.set(copyLogin, nil)
	}
	stopInFetch()
	before := c.record(t)
	if before.Commit == c.gh.head(t) {
		t.Fatal("the stopped refresh moved the copy")
	}
	// What a client that was killed, not stopped, leaves too.
	for _, d := range []string{"new-1", "old-1"} {
		if err := os.MkdirAll(filepath.Join(c.m.saved.dir, d, savedCopyData), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if s := c.start(t); !fromCopy(s) {
		t.Fatalf("after the restart: %q", s.detail)
	}
	if r := c.record(t); r.Commit != c.gh.head(t) || !r.FilledAt.Equal(before.FilledAt) {
		t.Errorf("the copy after it: %+v", r)
	}
	entries, _ := os.ReadDir(c.m.saved.dir)
	if len(entries) != 3 { // the copy and the two locks
		t.Errorf("left in the store: %v", entries)
	}
}

// A default branch that was pushed over, or is another one now: starts follow it, and the copy is made
// anew without what the branch no longer has.
func TestTheCopyFollowsAForcePush(t *testing.T) {
	t.Parallel()
	c := newCopyRig(t)
	c.start(t)
	old := c.record(t)
	gitT(t, c.gh.src, "commit", "-q", "--amend", "-m", "rewritten")
	c.gh.write(t, "after.txt", "after\n")
	c.gh.push(t, "after")
	if s := c.start(t); !fromCopy(s) {
		t.Fatalf("%q", s.detail)
	}
	r := c.record(t)
	if r.Commit != c.gh.head(t) || !r.FilledAt.After(old.FilledAt) {
		t.Errorf("the copy was not made anew: %+v", r)
	}
	for _, f := range old.Files {
		if strings.HasSuffix(f.Name, ".pack") && slices.ContainsFunc(r.Files, func(g savedFile) bool { return g.Name == f.Name && g.Bytes < 100<<10 }) {
			t.Errorf("the copy still has %s, the commits from before", f.Name)
		}
	}
	if s := c.start(t); !fromCopy(s) {
		t.Fatalf("%q", s.detail)
	}
	gitT(t, c.gh.bare, "symbolic-ref", "HEAD", "refs/heads/side")
	run := copyRun(c.n)
	c.n++
	s, err := c.begin(run, 0)
	c.settle()
	if side := gitT(t, c.gh.bare, "rev-parse", "side"); err != nil || s.res.Head != side || s.res.Base != "side" || !fromCopy(s) {
		t.Fatalf("after the default branch changed: %+v %v", s, err)
	}
	if r := c.record(t); r.Branch != "side" {
		t.Errorf("the copy is of %s", r.Branch)
	}
}

// With the setting off a start is what it was before copies: no login asked for, nothing said, nothing
// kept, and what copies there were are gone. A bot's turn never has a part in them.
func TestSavedCopiesOff(t *testing.T) {
	t.Parallel()
	c := newCopyRig(t)
	c.start(t)
	c.record(t)
	dir := c.m.saved.dir
	c.cfg.SavedCopies = false
	c.restart(t)
	if err := c.m.Resume(t.Context()); err != nil {
		t.Fatal(err)
	}
	if exists(dir) {
		t.Error("the copies are still there")
	}
	off := func(what string, s started) {
		t.Helper()
		if s.detail != "" || s.clone != "" {
			t.Errorf("%s said %q, %q", what, s.clone, s.detail)
		}
		c.eng.mu.Lock()
		defer c.eng.mu.Unlock()
		if _, ok := c.eng.ran[len(c.eng.ran)-1].Env[EnvSavedCopy]; ok {
			t.Errorf("%s: the container was told of a copy", what)
		}
		c.srv.mu.Lock()
		defer c.srv.mu.Unlock()
		if c.srv.logins != 0 {
			t.Errorf("%s: the host asked for a login", what)
		}
	}
	reset := func() { c.srv.mu.Lock(); c.srv.logins = 0; c.srv.mu.Unlock() }
	reset()
	off("a start with the setting off", c.start(t))
	if exists(dir) {
		t.Error("a start with the setting off kept a copy")
	}

	c.cfg.SavedCopies = true
	c.restart(t)
	c.start(t)
	reset()
	spec := c.spec(copyRun(c.n), 0)
	spec.BotID = copyRun(99)
	c.n++
	if _, err := c.m.Create(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	c.settle()
	off("a bot's turn", started{})
}

// The store's limits, on one with three copies: each case says which are left.
func TestTheStoreKeepsItsLimits(t *testing.T) {
	t.Parallel()
	const gb = 1 << 30
	for name, x := range map[string]struct {
		total, free uint64
		freed       uint64 // by each copy that goes
		after       time.Duration
		keep        bool // the newest is being refreshed
		want        string
	}{
		"plenty":                                  {total: 1000 * gb, free: 500 * gb, want: "abc"},
		"a disk nearly full by share, not low":    {total: 1000 * gb, free: 21 * gb, want: "abc"},
		"half an hour under 72 hours on, for one": {total: 1000 * gb, free: 500 * gb, after: 70*time.Hour + 30*time.Minute, want: "bc"},
		"73 hours on":                             {total: 1000 * gb, free: 500 * gb, after: 73 * time.Hour, want: ""},
		"a low disk, until it is not":             {total: 1000 * gb, free: 19 * gb, freed: gb, want: "bc"},
		"a low disk":                              {total: 1000 * gb, free: gb, want: ""},
		"a low disk while one is refreshed":       {total: 1000 * gb, free: gb, keep: true, want: "c"},
		"a small disk":                            {total: 40 * gb, free: 5 * gb, want: "abc"},
		"a disk that cannot be read":              {want: "abc"},
		"too much together":                       {total: 25 << 10, free: 24 << 10, want: "bc"}, // a tenth is 2.5 KiB
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			now := time.Now()
			s := newSavedCopies(t.TempDir(), func() time.Time { return now }, t.Logf)
			names := []string{"a", "b", "c"}
			id := func(n string) copyID { return copyID{Kind: repoCopyKind, Account: 7, Name: n} }
			s.disk = func(string) (uint64, uint64) {
				free := x.free
				for _, n := range names {
					if !exists(s.path(id(n))) {
						free += x.freed
					}
				}
				return x.total, free
			}
			for i, n := range names {
				putCopy(t, s, id(n), now.Add(time.Duration(i-2)*time.Hour), 1<<10)
			}
			now = now.Add(x.after)
			keep := ""
			if x.keep {
				keep = id("c").key()
			}
			fill, err := s.lockFill(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = fill.Close() }()
			if err := s.prune(t.Context(), keep); (x.total > 0 && err != nil) || (x.total == 0 && !errors.Is(err, errDiskUnread)) {
				t.Fatal(err)
			}
			got := ""
			for _, n := range names {
				if exists(s.path(id(n))) {
					got += n
				}
			}
			if got != x.want {
				t.Errorf("left %q, want %q", got, x.want)
			}
		})
	}
}

func putCopy(t *testing.T, s *savedCopies, id copyID, at time.Time, size int) {
	t.Helper()
	dir := s.path(id)
	if err := os.MkdirAll(filepath.Join(dir, savedCopyData), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, savedCopyData, "pack-1.pack"), bytes.Repeat([]byte("x"), size), 0o600); err != nil {
		t.Fatal(err)
	}
	files, err := s.list(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.save(dir, savedCopyRecord{copyID: id, Branch: "main", Commit: strings.Repeat("a", 40), Files: files, FilledAt: at, RefreshedAt: at}); err != nil {
		t.Fatal(err)
	}
}

// No copy goes while a start reads it, and a start does not wait for a refresh.
func TestNoCopyGoesWhileAStartReadsIt(t *testing.T) {
	t.Parallel()
	s := newSavedCopies(t.TempDir(), time.Now, t.Logf)
	id := copyID{Kind: repoCopyKind, Account: 7, Name: "a"}
	putCopy(t, s, id, time.Now(), 1<<10)
	reading, err := s.lock(t.Context(), "read.lock", syscall.LOCK_SH)
	if err != nil {
		t.Fatal(err)
	}
	fill, err := s.lockFill(t.Context()) // a refresh is going on, too
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	if err := s.discard(ctx, id); !errors.Is(err, context.DeadlineExceeded) || !exists(s.path(id)) {
		t.Fatalf("thrown away under a reader: %v", err)
	}
	if _, err := s.give(t.Context(), id, filepath.Join(t.TempDir(), "copy")); err != nil {
		t.Fatalf("a second reader, beside a refresh: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- s.discard(t.Context(), id) }()
	_ = reading.Close()
	if err := <-done; err != nil || exists(s.path(id)) {
		t.Fatalf("not thrown away once nobody read it: %v", err)
	}
	_ = fill.Close()
}

// A repository over the size limit is downloaded each time and not fetched for nothing after every start;
// with a low disk nothing is kept.
func TestTooBigOrNoRoomForACopy(t *testing.T) {
	t.Parallel()
	c := newCopyRig(t)
	c.m.saved.disk = func(string) (uint64, uint64) { return 4 << 20, 4 << 20 } // one copy: about 100 KiB
	c.start(t)
	if r := c.record(t); !r.TooBig || len(r.Files) != 0 {
		t.Fatalf("%+v", r)
	}
	c.gh.took()
	if s := c.start(t); !downloaded(s, errSavedCopyTooBig.Error()) {
		t.Errorf("%q", s.detail)
	}
	if n := c.gh.took(); n > 400<<10 {
		t.Errorf("the start took %d bytes: the copy was fetched again", n)
	}
	low := newCopyRig(t)
	low.m.saved.disk = func(string) (uint64, uint64) { return 1000 << 30, 1 << 30 }
	low.start(t)
	if exists(low.m.saved.path(low.id())) {
		t.Error("a copy on a low disk")
	}
}

// A disk that cannot be read says nothing of a repository's size: nothing is saved, and it is not
// remembered as too big, whether that is so from the beginning or only once the fetch is done.
func TestADiskThatCannotBeRead(t *testing.T) {
	t.Parallel()
	c := newCopyRig(t)
	for _, readable := range []int{0, 1} { // before the fetch, and after it: an empty store's prune does not look
		asked := 0
		c.m.saved.disk = func(string) (uint64, uint64) {
			if asked++; asked <= readable {
				return 1000 << 30, 500 << 30
			}
			return 0, 0
		}
		err := c.m.saved.refreshRepo(t.Context(), c.id(), copyLogin, originTip{"main", c.gh.head(t)}, "", c.cfg.gitConfig)
		if !errors.Is(err, errDiskUnread) || exists(c.m.saved.path(c.id())) {
			t.Errorf("readable %d times: %v", readable, err)
		}
	}
}

// What a refresh fetched and had no room for is off the disk at once, and the copy is as it was.
func TestARefreshWithNoRoomLeavesNothing(t *testing.T) {
	t.Parallel()
	c := newCopyRig(t)
	c.start(t)
	before := c.record(t)
	c.gh.write(t, "more", noise(9, 400<<10))
	c.gh.push(t, "more")
	c.m.saved.disk = func(string) (uint64, uint64) { return 20 << 20, 20 << 20 } // one copy: 512 KiB
	err := c.m.saved.refreshRepo(t.Context(), c.id(), copyLogin, originTip{"main", c.gh.head(t)}, "", c.cfg.gitConfig)
	if !errors.Is(err, errSavedCopyTooBig) {
		t.Fatal(err)
	}
	if after := c.record(t); after.Commit != before.Commit {
		t.Errorf("the copy moved to %s", after.Commit)
	}
	entries, err := os.ReadDir(filepath.Join(c.m.saved.path(c.id()), savedCopyData))
	if err != nil || len(entries) != len(before.Files) {
		t.Errorf("%d files, the record has %d: %v", len(entries), len(before.Files), err)
	}
}

func TestRepoCopyIDs(t *testing.T) {
	t.Parallel()
	a, ok := repoCopyID(7, "https://github.com/Acme/App.git")
	b, _ := repoCopyID(7, "https://github.com/acme/app")
	other, _ := repoCopyID(8, "https://github.com/acme/app")
	if !ok || a != b || a.key() == other.key() || !copyKeyRE.MatchString(a.key()) {
		t.Errorf("%+v %+v %+v", a, b, other)
	}
	for _, bad := range []string{"https://example.com/acme/app", "file:///srv/app.git", "https://" + "u:p" + "@" + "github.com/acme/app",
		"https://github.com/acme/app/more", "https://github.com/acme/..", ""} {
		if id, ok := repoCopyID(7, bad); ok {
			t.Errorf("%s: %+v", bad, id)
		}
	}
	if _, ok := repoCopyID(0, "https://github.com/acme/app"); ok {
		t.Error("a copy for no account")
	}
	b2, _ := json.Marshal(savedCopyRecord{copyID: a})
	if !strings.Contains(string(b2), `"account":7`) {
		t.Errorf("%s", b2)
	}
}

// A run that moves to a host with a copy has its commits and uncommitted work back on top of it.
func TestACheckpointIsRestoredOntoACopy(t *testing.T) {
	t.Parallel()
	repo := origin(t)
	a := testConfig(t, repo)
	for _, d := range []string{a.IO, a.Work} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	st, err := Prepare(t.Context(), a)
	if err != nil {
		t.Fatal(err)
	}
	base := st.Head
	writeFiles(t, st.Repo, map[string]string{"done.txt": "done\n"})
	gitT(t, st.Repo, "add", ".")
	gitT(t, st.Repo, "commit", "-q", "-m", "work")
	writeFiles(t, st.Repo, map[string]string{"wip.txt": "half\n"})

	b := testConfig(t, repo)
	packs := filepath.Join(b.Work, RepoCopyDir)
	for _, d := range []string{b.IO, packs} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	m, err := WriteCheckpoint(t.Context(), a.gitEnv(), st.Repo, st.Base, filepath.Join(b.IO, RestoreName))
	if err != nil {
		t.Fatal(err)
	}
	gitT(t, b.Work, "--git-dir", strings.TrimPrefix(repo, "file://"), "pack-objects", "--quiet", "--all", filepath.Join(packs, "pack"))
	b.SavedCopy = base
	got, err := Prepare(t.Context(), b)
	if err != nil {
		t.Fatal(err)
	}
	if got.Checkout == nil || !got.Checkout.Copied || got.Head != m.Head || got.Restored != m.Head {
		t.Fatalf("%+v %+v", got, got.Checkout)
	}
	if s := gitT(t, got.Repo, "status", "--porcelain"); s != "?? wip.txt" || !exists(filepath.Join(got.Repo, "done.txt")) {
		t.Errorf("restored with %q", s)
	}
}

// A restore's fetch leaves no git maintenance running behind it: a repack in the background would
// still write in .git while the run goes on or its directory is removed. Git's own trace says what
// each fetch started, so nothing here depends on how long the maintenance takes.
func TestTheFetchesOfARestoreStartNoGitMaintenance(t *testing.T) {
	t.Parallel()
	for _, from := range []string{"bundle", "origin"} {
		t.Run(from, func(t *testing.T) {
			t.Parallel()
			url, root := origin(t), t.TempDir()
			work, repo, dir := filepath.Join(root, "work"), filepath.Join(root, "repo"), filepath.Join(root, "checkpoint")
			env := testConfig(t, url).gitEnv()
			gitT(t, root, "clone", "-q", url, work)
			gitT(t, root, "clone", "-q", url, repo)
			writeFiles(t, work, map[string]string{"done.txt": "done\n"})
			gitT(t, work, "add", ".")
			gitT(t, work, "commit", "-q", "-m", "work")
			m, err := WriteCheckpoint(t.Context(), env, work, "main", dir)
			if err != nil {
				t.Fatal(err)
			}
			fetch := []string{"fetch", "--no-tags", "--", filepath.Join(dir, BundleName), "HEAD"}
			if from == "origin" {
				gitT(t, work, "push", "-q", "origin", "HEAD:refs/heads/work")
				m.Bundle, fetch = nil, []string{"fetch", "--no-tags", "origin", m.Head}
			}
			// Git 2.54's default strategy repacks as soon as there are two packs: the clone's and the
			// fetch's. In the foreground, so that the trace is whole once the fetch has ended.
			for _, kv := range [][2]string{{"maintenance.strategy", "geometric"}, {"maintenance.autoDetach", "false"},
				{"gc.autoDetach", "false"}, {"fetch.unpackLimit", "1"}} {
				gitT(t, repo, "config", kv[0], kv[1])
			}
			// started counts how often git started its own command in a trace.
			started := func(trace, command string) int {
				t.Helper()
				files, err := filepath.Glob(filepath.Join(trace, "*"))
				if err != nil {
					t.Fatal(err)
				}
				n := 0
				for _, f := range files {
					b, err := os.ReadFile(f)
					if err != nil {
						t.Fatal(err)
					}
					for line := range strings.Lines(string(b)) {
						var e struct {
							Event string
							Argv  []string
						}
						if err := json.Unmarshal([]byte(line), &e); err != nil {
							t.Fatalf("git's trace: %v: %s", err, line)
						}
						if e.Event == "child_start" && len(e.Argv) > 1 && e.Argv[1] == command {
							n++
						}
					}
				}
				return n
			}
			maintenance := func(trace string) int { // git before 2.29 starts gc itself
				return started(trace, "maintenance") + started(trace, "gc")
			}
			traces := t.TempDir()
			traced := func(name string) (string, []string) {
				trace := filepath.Join(traces, name)
				if err := os.Mkdir(trace, 0o700); err != nil {
					t.Fatal(err)
				}
				return trace, withEnv(env, "GIT_TRACE2_EVENT="+trace)
			}

			trace, tenv := traced("restore")
			if err := restore(t.Context(), tenv, repo, dir, m); err != nil {
				t.Fatal(err)
			}
			if gitT(t, repo, "rev-parse", "HEAD") != m.Head {
				t.Fatal("the checkpoint's head is not restored")
			}
			if started(trace, "index-pack") != 1 {
				t.Fatal("git's trace does not show the restore's fetch bring its pack")
			}
			if n := maintenance(trace); n != 0 {
				t.Fatalf("the restore started maintenance %d times", n)
			}

			// The same fetch in the same repository, without the restore's settings, does start it.
			trace, tenv = traced("plain")
			if _, err := git(t.Context(), tenv, repo, fetch...); err != nil {
				t.Fatal(err)
			}
			if maintenance(trace) == 0 {
				t.Fatal("a plain fetch started no maintenance: this test shows nothing")
			}
			// An older git refuses the task's name.
			if _, err := git(t.Context(), env, work, "maintenance", "run", "--task=geometric-repack"); err == nil && started(trace, "repack") == 0 {
				t.Error("a plain fetch repacked nothing, though this git knows the geometric strategy")
			}
		})
	}
}

// A start whose container never ran leaves no copy behind it, and its removal reports no work.
func TestAFailedStartLeavesNoCopy(t *testing.T) {
	t.Parallel()
	c := newCopyRig(t)
	c.start(t)
	run := copyRun(c.n)
	c.n++
	dir, err := c.m.runDir(run)
	if err != nil {
		t.Fatal(err)
	}
	left := filepath.Join(dir, "work", RepoCopyDir)
	given := false
	c.eng.mu.Lock()
	c.eng.refuse = func(ContainerSpec) error {
		given = exists(left)
		return errors.New("docker run failed")
	}
	c.eng.mu.Unlock()
	if _, err := c.begin(run, 0); err == nil {
		t.Fatal("the start did not fail")
	}
	c.settle()
	if !given {
		t.Fatal("the start had no copy when its container was to run")
	}
	if exists(left) {
		t.Fatal("the failed start left its copy in the work directory")
	}
	gen := 0
	name, _ := ContainerName(run, gen)
	res, err := c.m.RemoveCommand(t.Context(), RemoveRequest{RunID: run, ContainerID: name, Generation: &gen, Abandoned: true, CommandID: removeCmd1})
	if err != nil || res.RecoveryKept {
		t.Fatalf("its removal = (%+v, %v), want no work recovered", res, err)
	}
	if exists(dir) {
		t.Fatal("its directory is still there")
	}
}

// A copy that a host's or container's death left in the work directory is not the run's work.
func TestAnAbandonedCopyIsNotWork(t *testing.T) {
	t.Parallel()
	for _, recorded := range []bool{true, false} {
		for _, work := range []bool{true, false} {
			t.Run(fmt.Sprintf("recorded=%v/work=%v", recorded, work), func(t *testing.T) {
				t.Parallel()
				f := newFinalRig(t)
				writeFile(t, filepath.Join(f.dir, "work", RepoCopyDir, "pack-1.pack"), "objects")
				if work {
					writeFile(t, filepath.Join(f.dir, "work", "notes.txt"), "mine\n")
				}
				if !recorded { // so the repository's name is unknown
					if err := os.Remove(filepath.Join(f.dir, "run.json")); err != nil {
						t.Fatal(err)
					}
					f.restart(t)
				}
				gen := 0
				name, _ := ContainerName(startRun, gen)
				res, err := f.m.RemoveCommand(t.Context(), RemoveRequest{RunID: startRun, ContainerID: name, Generation: &gen, Abandoned: true, CommandID: removeCmd1})
				if err != nil || res.RecoveryKept != work {
					t.Fatalf("removal = (%+v, %v), want RecoveryKept=%v", res, err, work)
				}
				if exists(f.dir) {
					t.Fatal("the run's directory is still there")
				}
				if !work {
					return
				}
				kept := filepath.Join(f.cfg.StateDir, filepath.FromSlash(res.RecoveryDir), recoveredWorkSubdir)
				if !exists(filepath.Join(kept, "notes.txt")) || exists(filepath.Join(kept, RepoCopyDir)) {
					t.Fatal("want the notes recovered and the copy not")
				}
			})
		}
	}
}

// A kept checkout is kept without the copy, whether or not its name is known.
func TestAKeptCheckoutKeepsNoCopy(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"app", ""} {
		dir := t.TempDir()
		writeFile(t, filepath.Join(dir, "work", "app", "mine.txt"), "mine\n")
		writeFile(t, filepath.Join(dir, "work", RepoCopyDir, "pack-1.pack"), "objects")
		if err := keepOnlyCheckout(dir, name); err != nil {
			t.Fatal(err)
		}
		if !exists(filepath.Join(dir, "work", "app", "mine.txt")) || exists(filepath.Join(dir, "work", RepoCopyDir)) {
			t.Fatalf("checkout %q: want its files kept and the copy gone", name)
		}
	}
}

// The host's git takes no configuration from a repository its directory is in.
func TestTheHostsGitIgnoresARepositoryAbove(t *testing.T) {
	t.Parallel()
	above := t.TempDir()
	gitT(t, above, "init", "-q")
	gitT(t, above, "config", "planted.key", "yes")
	dir := filepath.Join(above, "copy")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if out, err := (hostGit{dir: dir, home: dir}).run(t.Context(), "", "config", "--get", "planted.key"); err == nil {
		t.Fatalf("git read %q from the repository above", out)
	}
}
