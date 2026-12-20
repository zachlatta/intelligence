package workflow

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/zachlatta/intelligence/internal/runner"
)

// v2Rig is a V2 run container as its agents see it, on disposable directories: an agent socket
// that answers fetches of "Stripe API key" for run r1 (counting them), the work volume with HOME
// and a git checkout in it, the io directory, and a private secret directory that does not exist
// yet. RAMBacked is true only for directories under the rig's stand-in tmpfs.
type v2Rig struct {
	env      map[string]string
	work     string
	checkout string
	io       string
	home     string
	tmpfs    string
	dir      string // the secret directory
	mu       sync.Mutex
	fetches  int
	opts     SecretCLIOptions
}

func newV2Rig(t *testing.T) *v2Rig {
	t.Helper()
	root := t.TempDir()
	r := &v2Rig{work: filepath.Join(root, "work"), io: filepath.Join(root, "io"), tmpfs: filepath.Join(root, "tmp")}
	r.home, r.checkout, r.dir = filepath.Join(r.work, "home"), filepath.Join(r.work, "app"), filepath.Join(r.tmpfs, "intelligence-secrets")
	for _, d := range []string{r.home, filepath.Join(r.checkout, ".git"), r.io, r.tmpfs} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// a unix socket path must be short: not under t.TempDir's long name
	sockDir, err := os.MkdirTemp("", "sock")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "agent.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/api/workflow-runs/r1/secrets/fetch" {
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]string{"message": "not this run's route"})
			return
		}
		var body struct {
			Name string `json:"name"`
		}
		_ = json.NewDecoder(req.Body).Decode(&body)
		r.mu.Lock()
		r.fetches++
		r.mu.Unlock()
		if body.Name != "Stripe API key" {
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]string{"message": "Zach has not given it yet"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"name": body.Name, "value": cliSecretValue})
	})}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })
	r.env = map[string]string{
		runner.EnvAgentSock: sock, runner.EnvRunID: "r1", runner.EnvSecretDir: r.dir,
		runner.EnvWork: r.work, runner.EnvIO: r.io, "HOME": r.home,
	}
	r.opts = SecretCLIOptions{RAMBacked: func(dir string) (bool, error) {
		return dir == r.tmpfs || strings.HasPrefix(dir, r.tmpfs+string(filepath.Separator)), nil
	}}
	return r
}

func (r *v2Rig) getenv(k string) string { return r.env[k] }

func (r *v2Rig) count() int { r.mu.Lock(); defer r.mu.Unlock(); return r.fetches }

func (r *v2Rig) run(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var out, errb bytes.Buffer
	code := SecretCLIWith(context.Background(), r.opts, args, r.getenv, strings.NewReader(""), &out, &errb, http.DefaultClient,
		func(io.Writer) bool { return true })
	if strings.Contains(out.String()+errb.String(), cliSecretValue) {
		t.Fatalf("secret %v printed the value: %q %q", args, out.String(), errb.String())
	}
	return code, out.String(), errb.String()
}

func mode(t *testing.T, p string) os.FileMode {
	t.Helper()
	fi, err := os.Lstat(p)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Mode()
}

// In a run container `get --to-file <file name>` writes the file in the run's private secret
// directory, which it makes 0700, and says where; the full path there works too.
func TestV2SecretGetToFileWritesInThePrivateDirectory(t *testing.T) {
	t.Parallel()
	r := newV2Rig(t)
	code, _, errs := r.run(t, "get", "--run", "r1", "--to-file", "stripe.key", "Stripe API key")
	if code != 0 {
		t.Fatalf("get --to-file stripe.key = %d %q", code, errs)
	}
	p := filepath.Join(r.dir, "stripe.key")
	if b, err := os.ReadFile(p); err != nil || string(b) != cliSecretValue {
		t.Fatalf("%s = %q %v", p, b, err)
	}
	if m := mode(t, p); !m.IsRegular() || m.Perm() != 0o600 {
		t.Fatalf("file mode %v, want 0600", m)
	}
	if m := mode(t, r.dir); !m.IsDir() || m.Perm() != 0o700 {
		t.Fatalf("directory mode %v, want 0700", m)
	}
	if !strings.Contains(errs, p) {
		t.Fatalf("does not say where it wrote: %q", errs)
	}
	if code, _, errs := r.run(t, "get", "--run", "r1", "--to-file", filepath.Join(r.dir, "again.key"), "Stripe API key"); code != 0 {
		t.Fatalf("the full path in the directory = %d %q", code, errs)
	}
	if r.count() != 2 {
		t.Fatalf("%d fetches, want 2", r.count())
	}
	// `intelligence secret dir` names it, for "$(intelligence secret dir)/<file>"
	code, out, errs := r.run(t, "dir")
	if code != 0 || strings.TrimSpace(out) != r.dir {
		t.Fatalf("secret dir = %d %q %q", code, out, errs)
	}
}

// Anywhere else (the checkout, the io directory shared with the host, the persistent HOME and work
// volume, a subdirectory, a relative path) is refused before the secret is fetched.
func TestV2SecretGetRefusesOtherPlacesBeforeFetching(t *testing.T) {
	t.Parallel()
	r := newV2Rig(t)
	outside := t.TempDir()
	for _, target := range []string{
		filepath.Join(r.checkout, ".env"),
		filepath.Join(r.checkout, "stripe.key"),
		filepath.Join(r.io, "stripe.key"),
		filepath.Join(r.home, "stripe.key"),
		filepath.Join(r.work, "stripe.key"),
		filepath.Join(r.dir, "sub", "stripe.key"),
		filepath.Join(r.dir, "..", "stripe.key"),
		filepath.Join(outside, "stripe.key"),
		"app/stripe.key",
		"./stripe.key",
		"../stripe.key",
		".",
		"..",
	} {
		code, _, errs := r.run(t, "get", "--run", "r1", "--to-file", target, "Stripe API key")
		if code == 0 {
			t.Errorf("--to-file %s succeeded", target)
		}
		if !strings.Contains(errs, r.dir) {
			t.Errorf("--to-file %s: the refusal does not name the private directory: %q", target, errs)
		}
	}
	if r.count() != 0 {
		t.Fatalf("%d fetches for refused targets", r.count())
	}
	for _, p := range []string{filepath.Join(r.checkout, ".env"), filepath.Join(r.io, "stripe.key"), filepath.Join(r.home, "stripe.key")} {
		if _, err := os.Lstat(p); err == nil {
			t.Fatalf("%s was written", p)
		}
	}
}

// A secret directory the environment points somewhere unsafe, or that is not private, is refused
// before fetching too: an agent cannot move it into the checkout, HOME or io by setting
// INTELLIGENCE_SECRET_DIR.
func TestV2SecretDirectoryMustBePrivateAndEphemeral(t *testing.T) {
	t.Parallel()
	type tc struct {
		name  string
		setup func(t *testing.T, r *v2Rig) string // the secret directory to use
		want  string
	}
	for _, c := range []tc{
		{"in the checkout", func(t *testing.T, r *v2Rig) string { return filepath.Join(r.checkout, "secrets") }, "checkout"},
		{"in HOME", func(t *testing.T, r *v2Rig) string { return filepath.Join(r.home, "secrets") }, "HOME"},
		{"in the work volume", func(t *testing.T, r *v2Rig) string { return filepath.Join(r.work, "secrets") }, "work"},
		{"the io directory", func(t *testing.T, r *v2Rig) string { return r.io }, "io"},
		{"in the io directory", func(t *testing.T, r *v2Rig) string { return filepath.Join(r.io, "secrets") }, "io"},
		{"above the work volume", func(t *testing.T, r *v2Rig) string { return filepath.Dir(r.work) }, "work"},
		{"relative", func(t *testing.T, r *v2Rig) string { return "secrets" }, "absolute"},
		{"in a git checkout elsewhere", func(t *testing.T, r *v2Rig) string {
			repo := filepath.Join(r.tmpfs, "repo")
			if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o700); err != nil {
				t.Fatal(err)
			}
			return filepath.Join(repo, "secrets")
		}, "checkout"},
		{"a symlink", func(t *testing.T, r *v2Rig) string {
			real := filepath.Join(r.tmpfs, "real")
			if err := os.Mkdir(real, 0o700); err != nil {
				t.Fatal(err)
			}
			link := filepath.Join(r.tmpfs, "link")
			if err := os.Symlink(real, link); err != nil {
				t.Fatal(err)
			}
			return link
		}, "symlink"},
		{"through a symlink to the checkout", func(t *testing.T, r *v2Rig) string {
			link := filepath.Join(r.tmpfs, "app")
			if err := os.Symlink(r.checkout, link); err != nil {
				t.Fatal(err)
			}
			return filepath.Join(link, "secrets")
		}, "checkout"},
		{"group-readable", func(t *testing.T, r *v2Rig) string {
			d := filepath.Join(r.tmpfs, "shared")
			if err := os.Mkdir(d, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(d, 0o750); err != nil {
				t.Fatal(err)
			}
			return d
		}, "0700"},
		{"a file", func(t *testing.T, r *v2Rig) string {
			f := filepath.Join(r.tmpfs, "file")
			if err := os.WriteFile(f, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			return f
		}, "directory"},
		{"on a persistent filesystem", func(t *testing.T, r *v2Rig) string { return filepath.Join(t.TempDir(), "secrets") }, "memory"},
		{"with no parent", func(t *testing.T, r *v2Rig) string { return filepath.Join(r.tmpfs, "missing", "secrets") }, "missing"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := newV2Rig(t)
			r.env[runner.EnvSecretDir] = c.setup(t, r)
			code, _, errs := r.run(t, "get", "--run", "r1", "--to-file", "stripe.key", "Stripe API key")
			if code == 0 || !strings.Contains(errs, c.want) {
				t.Fatalf("get = %d %q, want refused mentioning %q", code, errs, c.want)
			}
			if code, _, _ := r.run(t, "dir"); code == 0 {
				t.Fatal("secret dir named an unsafe directory")
			}
			if r.count() != 0 {
				t.Fatalf("%d fetches", r.count())
			}
		})
	}
}

// Replacing a file swaps it whole: an existing file (any mode, even a hard link to a file in the
// checkout) is replaced by a new 0600 one, never written through; a symlink or a directory there
// is refused before fetching; a failed fetch leaves the old file and no partial one.
func TestV2SecretGetReplacesFilesWhole(t *testing.T) {
	t.Parallel()
	r := newV2Rig(t)
	if code, _, errs := r.run(t, "dir"); code != 0 {
		t.Fatalf("secret dir = %d %q", code, errs)
	}
	p := filepath.Join(r.dir, "stripe.key")
	if err := os.WriteFile(p, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, _, errs := r.run(t, "get", "--run", "r1", "--to-file", "stripe.key", "Stripe API key"); code != 0 {
		t.Fatalf("replace = %d %q", code, errs)
	}
	if b, _ := os.ReadFile(p); string(b) != cliSecretValue || mode(t, p).Perm() != 0o600 {
		t.Fatalf("replaced file = %q %v", b, mode(t, p))
	}

	// A hard link to a checkout file: the checkout's copy keeps its content.
	tracked := filepath.Join(r.tmpfs, "tracked.txt") // the same filesystem as the directory, as a link needs
	if err := os.WriteFile(tracked, []byte("unrelated work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	linked := filepath.Join(r.dir, "linked.key")
	if err := os.Link(tracked, linked); err != nil {
		t.Fatal(err)
	}
	if code, _, errs := r.run(t, "get", "--run", "r1", "--to-file", "linked.key", "Stripe API key"); code != 0 {
		t.Fatalf("over a hard link = %d %q", code, errs)
	}
	if b, _ := os.ReadFile(tracked); string(b) != "unrelated work\n" {
		t.Fatalf("wrote through a hard link: %q", b)
	}

	fetches := r.count()
	if err := os.Symlink(filepath.Join(r.checkout, "x"), filepath.Join(r.dir, "sym.key")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(r.dir, "d.key"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"sym.key", "d.key"} {
		if code, _, errs := r.run(t, "get", "--run", "r1", "--to-file", name, "Stripe API key"); code == 0 || !strings.Contains(errs, "regular file") {
			t.Fatalf("--to-file %s = %d %q", name, code, errs)
		}
	}
	if _, err := os.Lstat(filepath.Join(r.checkout, "x")); err == nil {
		t.Fatal("wrote through a symlink into the checkout")
	}
	if r.count() != fetches {
		t.Fatal("fetched for a refused target")
	}

	// A refused fetch: the old file stays, nothing partial is left.
	if code, _, _ := r.run(t, "get", "--run", "r1", "--to-file", "stripe.key", "Other"); code == 0 {
		t.Fatal("a refused fetch succeeded")
	}
	if b, _ := os.ReadFile(p); string(b) != cliSecretValue {
		t.Fatalf("a failed fetch changed the file: %q", b)
	}
	ents, _ := os.ReadDir(r.dir)
	var names []string
	for _, e := range ents {
		names = append(names, e.Name())
	}
	if strings.Join(names, ",") != "d.key,linked.key,stripe.key,sym.key" {
		t.Fatalf("the directory holds %v: a temporary file was left", names)
	}
}

// A container's agents fetch only its own run's secrets: another run's is refused before it is
// asked for. env still runs a command with the value, and get still pipes it.
func TestV2SecretCLIStaysOnItsRun(t *testing.T) {
	t.Parallel()
	r := newV2Rig(t)
	for _, args := range [][]string{
		{"get", "--run", "r2", "--to-file", "stripe.key", "Stripe API key"},
		{"env", "--run", "r2", "K=Stripe API key", "--", "true"},
	} {
		if code, _, errs := r.run(t, args...); code == 0 || !strings.Contains(errs, "r1") {
			t.Fatalf("%v = %d %q, want refused naming this container's run", args, code, errs)
		}
	}
	if r.count() != 0 {
		t.Fatalf("%d fetches for another run", r.count())
	}
	out := filepath.Join(t.TempDir(), "ok")
	code, _, errs := r.run(t, "env", "--run", "r1", "K=Stripe API key", "--", "sh", "-c", `test "$K" = "`+cliSecretValue+`" && echo ok > "$0"`, out)
	if b, _ := os.ReadFile(out); code != 0 || strings.TrimSpace(string(b)) != "ok" {
		t.Fatalf("env in a container = %d %q %q", code, errs, b)
	}
}

// On a V1 host (no agent socket) --to-file takes any path as before, but replaces a file whole
// too; `secret dir` says there is no private directory there.
func TestV1SecretGetToFileKeepsPathsAndReplacesWhole(t *testing.T) {
	t.Parallel()
	srv, _ := secretServer(t)
	env := secretEnv(t, srv.URL)
	dir := t.TempDir()
	tracked := filepath.Join(dir, "tracked.txt")
	if err := os.WriteFile(tracked, []byte("unrelated work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	linked := filepath.Join(dir, "linked.key")
	if err := os.Link(tracked, linked); err != nil {
		t.Fatal(err)
	}
	if code, _, errs := runSecretCLI(t, env, false, "get", "--run", "r1", "--to-file", linked, "Stripe API key"); code != 0 {
		t.Fatalf("V1 get --to-file = %d %q", code, errs)
	}
	if b, _ := os.ReadFile(tracked); string(b) != "unrelated work\n" {
		t.Fatalf("V1 wrote through a hard link: %q", b)
	}
	if b, _ := os.ReadFile(linked); string(b) != cliSecretValue || mode(t, linked).Perm() != 0o600 {
		t.Fatalf("V1 file = %q %v", b, mode(t, linked))
	}
	if code, out, errs := runSecretCLI(t, env, false, "dir"); code == 0 || out != "" || !strings.Contains(errs, "run container") {
		t.Fatalf("V1 secret dir = %d %q %q", code, out, errs)
	}
}
