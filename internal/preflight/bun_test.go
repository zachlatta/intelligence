package preflight

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func repoFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", filepath.FromSlash(p)))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// bunPin is the one Bun the repository builds, type-checks and tests its browser scripts with.
func bunPin(t *testing.T) string {
	t.Helper()
	pin := strings.TrimSpace(repoFile(t, ".bun-version"))
	if !regexp.MustCompile(`^\d+\.\d+\.\d+$`).MatchString(pin) {
		t.Fatalf(".bun-version is %q, want one exact version", pin)
	}
	return pin
}

// bunBuilds are the release files scripts/bun picks from.
var bunBuilds = []string{"darwin-aarch64", "darwin-x64-baseline", "linux-aarch64", "linux-aarch64-musl",
	"linux-x64", "linux-x64-baseline", "linux-x64-musl", "linux-x64-musl-baseline"}

// .bun-version is the only place that chooses the version. The image build's base image has to name
// it again, and the checksums are of one version: this fails when either is of another.
func TestBunPinIsTheSameEverywhere(t *testing.T) {
	pin := bunPin(t)
	if !strings.Contains(repoFile(t, "Dockerfile"), "FROM oven/bun:"+pin+"-alpine@sha256:") {
		t.Errorf("the Dockerfile's Bun image is not oven/bun:%s-alpine, by digest", pin)
	}
	// .github is not in every copy of the repository
	if ci, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "ci.yml")); err == nil {
		if !strings.Contains(string(ci), "bun-version-file: .bun-version\n") || strings.Contains(string(ci), "bun-version:") {
			t.Error("CI's setup-bun does not read .bun-version")
		}
	}
	var got []string
	for _, line := range strings.Split(strings.TrimSpace(repoFile(t, "scripts/bun.sha256")), "\n") {
		m := regexp.MustCompile(`^[0-9a-f]{64}  bun-v([0-9.]+)/bun-([a-z0-9-]+)\.zip$`).FindStringSubmatch(line)
		if m == nil {
			t.Errorf("scripts/bun.sha256: %q is not a checksum", line)
			continue
		}
		if m[1] != pin {
			t.Errorf("scripts/bun.sha256 has Bun %s, and .bun-version is %s", m[1], pin)
		}
		got = append(got, m[2])
	}
	if slices.Sort(got); !slices.Equal(got, bunBuilds) {
		t.Errorf("scripts/bun.sha256 has %q, want %q", got, bunBuilds)
	}
	for _, p := range []string{"Makefile", "scripts/bun", "scripts/build-web.mjs", "package.json"} {
		if strings.Contains(repoFile(t, p), pin) {
			t.Errorf("%s names Bun %s itself: .bun-version does", p, pin)
		}
	}
}

// Nothing in the Makefile or package.json runs the machine's own Bun.
func TestBunRunsThroughThePin(t *testing.T) {
	own := regexp.MustCompile(`(^|[\s"@;(])bun (install|test|run|scripts/)|command -v bun`)
	for _, p := range []string{"Makefile", "package.json"} {
		for _, line := range strings.Split(repoFile(t, p), "\n") {
			if !strings.HasPrefix(line, "#") && own.MatchString(line) {
				t.Errorf("%s runs the machine's own Bun: %s", p, strings.TrimSpace(line))
			}
		}
	}
}

// bunRig is a copy of scripts/bun with a release server of its own, a cache and a machine.
type bunRig struct {
	t                *testing.T
	root, cache, bin string
	server           *httptest.Server
	fetches          atomic.Int32
	env              []string
}

// fakeRelease is a program that says it is version and prints who with its arguments.
func fakeRelease(version, who string) string {
	return "#!/bin/sh\nif [ \"$1\" = --version ]; then echo " + version + "; exit; fi\necho " + who + " \"$@\"\n"
}

// newBunRig serves a release of the pinned version that holds program. own is the version of the
// machine's own Bun, "" for none.
func newBunRig(t *testing.T, program, own string) *bunRig {
	t.Helper()
	pin := bunPin(t)
	dir := t.TempDir()
	r := &bunRig{t: t, root: filepath.Join(dir, "repo"), cache: filepath.Join(dir, "cache"), bin: filepath.Join(dir, "bin")}
	zips := map[string][]byte{}
	sums := ""
	for _, b := range bunBuilds {
		var buf bytes.Buffer
		z := zip.NewWriter(&buf)
		h := &zip.FileHeader{Name: "bun-" + b + "/bun", Method: zip.Deflate}
		h.SetMode(0o755)
		w, err := z.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(program)); err != nil {
			t.Fatal(err)
		}
		if err := z.Close(); err != nil {
			t.Fatal(err)
		}
		name := "bun-v" + pin + "/bun-" + b + ".zip"
		sum := sha256.Sum256(buf.Bytes())
		zips["/"+name], sums = buf.Bytes(), sums+hex.EncodeToString(sum[:])+"  "+name+"\n"
	}
	r.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		r.fetches.Add(1)
		b, ok := zips[q.URL.Path]
		if !ok {
			http.NotFound(w, q)
			return
		}
		_, _ = w.Write(b)
	}))
	t.Cleanup(r.server.Close)
	r.write("repo/scripts/bun", repoFile(t, "scripts/bun"), 0o755)
	r.write("repo/.bun-version", pin+"\n", 0o644)
	r.write("repo/scripts/bun.sha256", sums, 0o644)
	r.write("bin/README", "the machine's own programs\n", 0o644)
	if own != "" {
		r.write("bin/bun", fakeRelease(own, "own"), 0o755)
	}
	r.env = []string{"HOME=" + dir, "XDG_CACHE_HOME=" + r.cache, "PATH=" + r.bin + ":" + toolsWithoutBun(t), "INTELLIGENCE_BUN_DOWNLOADS=" + r.server.URL}
	return r
}

// toolsWithoutBun is a folder with the tools scripts/bun uses, and no Bun.
func toolsWithoutBun(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, tool := range []string{"sh", "uname", "dirname", "cat", "sed", "grep", "cut", "mkdir", "mktemp", "mv", "rm", "chmod", "unzip", "sha256sum", "shasum", "curl", "wget", "perl"} {
		if p, err := exec.LookPath(tool); err == nil {
			if err := os.Symlink(p, filepath.Join(dir, tool)); err != nil {
				t.Fatal(err)
			}
		}
	}
	return dir
}

func (r *bunRig) write(p, body string, mode os.FileMode) {
	r.t.Helper()
	p = filepath.Join(filepath.Dir(r.root), filepath.FromSlash(p))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), mode); err != nil {
		r.t.Fatal(err)
	}
}

// run runs scripts/bun and gives its output, standard error apart.
func (r *bunRig) run(args ...string) (stdout, stderr string, err error) {
	ctx, cancel := context.WithTimeout(r.t.Context(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(r.root, "scripts", "bun"), args...)
	cmd.WaitDelay = time.Second
	cmd.Dir, cmd.Env = r.t.TempDir(), r.env
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err = cmd.Run()
	return out.String(), errb.String(), err
}

func (r *bunRig) want(stdout string, fetches int32, args ...string) {
	r.t.Helper()
	out, errb, err := r.run(args...)
	if err != nil || out != stdout {
		r.t.Fatalf("scripts/bun %q = %q %v, want %q\n%s", args, out, err, stdout, errb)
	}
	if n := r.fetches.Load(); n != fetches {
		r.t.Fatalf("%d fetches, want %d", n, fetches)
	}
}

// refuses says scripts/bun ran nothing, neither the release nor the machine's own Bun, kept nothing
// in its cache and says why.
func (r *bunRig) refuses(says ...string) {
	r.t.Helper()
	out, errb, err := r.run("test", "x")
	if err == nil || out != "" {
		r.t.Fatalf("scripts/bun ran something: %q %v", out, err)
	}
	for _, s := range append(says, "Bun "+bunPin(r.t)) {
		if !strings.Contains(errb, s) {
			r.t.Errorf("scripts/bun does not say %q: %s", s, errb)
		}
	}
	_ = filepath.WalkDir(r.cache, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			r.t.Errorf("the cache has %s", p)
		}
		return nil
	})
}

func TestBunUsesTheMachinesOwnWhenItIsThePin(t *testing.T) {
	r := newBunRig(t, fakeRelease(bunPin(t), "fetched"), bunPin(t))
	r.want("own test a b\n", 0, "test", "a b")
}

// Another version, or none: the pinned one is fetched once, kept, and used from then on, and the
// machine's own stays as it was.
func TestBunFetchesThePinOnce(t *testing.T) {
	for name, own := range map[string]string{"another version": "9.9.9", "none": ""} {
		t.Run(name, func(t *testing.T) {
			r := newBunRig(t, fakeRelease(bunPin(t), "fetched"), own)
			r.want("fetched test a b\n", 1, "test", "a b")
			r.server.Close() // the second run needs no network
			r.want("fetched install\n", 1, "install")
			got, err := os.ReadFile(filepath.Join(r.bin, "bun"))
			if own == "" {
				if !os.IsNotExist(err) {
					t.Errorf("a Bun was put on the machine's PATH (%v)", err)
				}
			} else if string(got) != fakeRelease(own, "own") {
				t.Errorf("the machine's own Bun changed: %q %v", got, err)
			}
		})
	}
}

func TestBunRefusesAWrongDownload(t *testing.T) {
	pin := bunPin(t)
	t.Run("checksum", func(t *testing.T) {
		r := newBunRig(t, fakeRelease(pin, "fetched"), "9.9.9")
		sums, err := os.ReadFile(filepath.Join(r.root, "scripts", "bun.sha256"))
		if err != nil {
			t.Fatal(err)
		}
		r.write("repo/scripts/bun.sha256", regexp.MustCompile(`(?m)^[0-9a-f]{64}`).ReplaceAllString(string(sums), strings.Repeat("0", 64)), 0o644)
		r.refuses("checksum", strings.Repeat("0", 64))
	})
	t.Run("no checksum of this version", func(t *testing.T) {
		r := newBunRig(t, fakeRelease(pin, "fetched"), "9.9.9")
		r.write("repo/scripts/bun.sha256", strings.Repeat("0", 64)+"  bun-v0.0.1/bun-linux-x64.zip\n", 0o644)
		r.refuses("scripts/bun.sha256 has no checksum")
		if n := r.fetches.Load(); n != 0 {
			t.Errorf("it fetched %d times all the same", n)
		}
	})
	t.Run("another version inside", func(t *testing.T) {
		newBunRig(t, fakeRelease("0.0.1", "fetched"), "9.9.9").refuses("0.0.1")
	})
}

func TestBunRefusesWithNoNetwork(t *testing.T) {
	r := newBunRig(t, fakeRelease(bunPin(t), "fetched"), "9.9.9")
	r.server.Close()
	r.refuses("could not fetch", r.server.URL)
}

// With no curl, wget fetches it, GNU's or BusyBox's, and gives up on a server that never answers.
func TestBunFetchesWithWget(t *testing.T) {
	wget, err := exec.LookPath("wget")
	if err != nil {
		t.Skip("no wget here")
	}
	noCurl := func(r *bunRig) {
		t.Helper()
		_, tools, _ := strings.Cut(strings.TrimPrefix(r.env[slices.IndexFunc(r.env, func(kv string) bool { return strings.HasPrefix(kv, "PATH=") })], "PATH="), ":")
		if err := os.Remove(filepath.Join(tools, "curl")); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	t.Run("fetches", func(t *testing.T) {
		r := newBunRig(t, fakeRelease(bunPin(t), "fetched"), "")
		noCurl(r)
		r.want("fetched test\n", 1, "test")
	})
	t.Run("a silent server", func(t *testing.T) {
		r := newBunRig(t, fakeRelease(bunPin(t), "fetched"), "9.9.9")
		noCurl(r)
		over := make(chan struct{})
		silent := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-over }))
		t.Cleanup(silent.Close)
		t.Cleanup(func() { close(over) }) // first: Close waits for the requests
		r.env = append(r.env, "INTELLIGENCE_BUN_DOWNLOADS="+silent.URL)
		// The script's own wget command, its 30 seconds made 1.
		r.write("bin/wget", "#!/bin/sh\nfor a; do shift; if [ \"$a\" = 30 ]; then a=1; fi; set -- \"$@\" \"$a\"; done\nexec "+wget+" \"$@\"\n", 0o755)
		start := time.Now()
		r.refuses("could not fetch", silent.URL)
		if took := time.Since(start); took > 20*time.Second {
			t.Errorf("it gave up after %s", took)
		}
	})
}

// Several at once, as make -j and parallel tests run it, each get a whole program.
func TestBunFetchedByManyAtOnce(t *testing.T) {
	r := newBunRig(t, fakeRelease(bunPin(t), "fetched")+strings.Repeat("# padding\n", 100_000), "9.9.9")
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if out, errb, err := r.run("test"); err != nil || out != "fetched test\n" {
				t.Errorf("scripts/bun = %q %v\n%s", out, err, errb)
			}
		})
	}
	wg.Wait()
	n := r.fetches.Load()
	r.want("fetched test\n", n, "test")
	left, err := filepath.Glob(filepath.Join(r.cache, "intelligence", "bun", "*", "*"))
	hidden, herr := filepath.Glob(filepath.Join(r.cache, "intelligence", "bun", "*", ".*"))
	if err != nil || herr != nil || len(left) != 1 || len(hidden) != 0 {
		t.Errorf("the cache holds %q and %q, want the program alone (%v %v)", left, hidden, err, herr)
	}
}
