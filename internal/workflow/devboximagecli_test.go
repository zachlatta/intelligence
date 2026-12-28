package workflow

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// fakeImageServer is the two image routes plus presigned PUT targets on one test server.
type fakeImageServer struct {
	mu        sync.Mutex
	puts      map[string][]byte
	calls     []string
	activated string
	auth      string
	catalog   []string // /api/sql's answers in turn, the last one for good
	queries   []string
}

func newFakeImageServer(t *testing.T) (*fakeImageServer, *httptest.Server) {
	t.Helper()
	f := &fakeImageServer{puts: map[string][]byte{}}
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.calls = append(f.calls, r.Method+" "+r.URL.Path)
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/devbox-images":
			f.auth = r.Header.Get("Authorization")
			var man struct{ Version, Artifact string }
			_ = json.NewDecoder(r.Body).Decode(&man)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"version": man.Version, "key": "devbox/" + man.Artifact,
				"uploads": []map[string]string{
					{"name": "artifact", "key": "devbox/" + man.Artifact, "url": srv.URL + "/s3/artifact?X-Amz-Signature=x"},
					{"name": "manifest", "key": "devbox/m.json", "url": srv.URL + "/s3/manifest?X-Amz-Signature=x"},
					{"name": "sha256", "key": "devbox/" + man.Artifact + ".sha256", "url": srv.URL + "/s3/sha256?X-Amz-Signature=x"},
				},
			})
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/s3/"):
			if r.ContentLength < 0 {
				http.Error(w, "S3 wants a Content-Length", http.StatusLengthRequired)
				return
			}
			b, _ := io.ReadAll(r.Body)
			f.puts[strings.TrimPrefix(r.URL.Path, "/s3/")] = b
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/activate"):
			f.activated = strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/devbox-images/"), "/activate")
			_ = json.NewEncoder(w).Encode(map[string]any{"version": f.activated, "sha256": "x", "pruning": []string{"old-1", "old-2"}})
		case r.Method == http.MethodPost && r.URL.Path == "/api/sql":
			var q struct{ Query string }
			_ = json.NewDecoder(r.Body).Decode(&q)
			f.queries = append(f.queries, q.Query)
			if len(f.catalog) == 0 {
				http.Error(w, "example outage", http.StatusServiceUnavailable)
				return
			}
			_, _ = io.WriteString(w, `{"rows":[`+f.catalog[0]+`]}`)
			if len(f.catalog) > 1 {
				f.catalog = f.catalog[1:]
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return f, srv
}

func writeBuild(t *testing.T, dir, version string, tarball []byte, shaOverride string) string {
	t.Helper()
	sum := sha256.Sum256(tarball)
	sha := hex.EncodeToString(sum[:])
	artifact := "devbox-" + version + ".tar.zst"
	if err := os.WriteFile(filepath.Join(dir, artifact), tarball, 0o644); err != nil {
		t.Fatal(err)
	}
	line := sha
	if shaOverride != "" {
		line = shaOverride
	}
	if err := os.WriteFile(filepath.Join(dir, artifact+".sha256"), []byte(line+"  "+artifact+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	man, _ := json.Marshal(map[string]any{"version": version, "artifact": artifact, "sha256": sha, "compressed_bytes": len(tarball)})
	p := filepath.Join(dir, "devbox-"+version+".manifest.json")
	if err := os.WriteFile(p, man, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestDevboxImagePublishUploadsAndActivates(t *testing.T) {
	t.Parallel()
	f, srv := newFakeImageServer(t)
	f.catalog = []string{`["old-1","retired",""],["old-2","pruned",""]`, `["old-1","pruned",""],["old-2","pruned",""]`}
	dir := t.TempDir()
	env := map[string]string{"HOST_SERVER": srv.URL, "HOST_KEY_FILE": keyFile(t), "HOME": t.TempDir()}
	getenv := func(k string) string { return env[k] }
	man := writeBuild(t, dir, "ubuntu-26.04-20261204-0123456789ab", []byte("rootfs bytes"), "")

	var out, errb bytes.Buffer
	if code := DevboxImageCLI(context.Background(), []string{"publish", man}, getenv, &out, &errb, srv.Client()); code != 0 {
		t.Fatalf("publish exit %d: %s", code, errb.String())
	}
	if f.auth != "Bearer ibk_test" {
		t.Errorf("auth = %q", f.auth)
	}
	if string(f.puts["artifact"]) != "rootfs bytes" || !strings.Contains(string(f.puts["sha256"]), "devbox-ubuntu-26.04") ||
		!strings.Contains(string(f.puts["manifest"]), `"compressed_bytes"`) {
		t.Errorf("uploads = %q", f.puts)
	}
	// the .sha256 goes last: its object means the upload finished
	var order []string
	for _, c := range f.calls {
		if strings.HasPrefix(c, "PUT ") {
			order = append(order, strings.TrimPrefix(c, "PUT /s3/"))
		}
	}
	if strings.Join(order, ",") != "artifact,manifest,sha256" {
		t.Errorf("upload order = %v", order)
	}
	if f.activated != "ubuntu-26.04-20261204-0123456789ab" {
		t.Errorf("activated = %q", f.activated)
	}
	if !strings.Contains(out.String(), "active") || !strings.Contains(out.String(), "pruned old-1, old-2\n") {
		t.Errorf("stdout = %q", out.String())
	}
	if len(f.queries) != 2 || !strings.Contains(f.queries[0], "FROM devbox_images WHERE version IN ('old-1','old-2')") {
		t.Errorf("read the deletions with %q", f.queries)
	}

	// --no-activate uploads only; activate <version> is the rollback.
	f2, srv2 := newFakeImageServer(t)
	f2.catalog = []string{`["old-1","pruned",""],["old-2","pruned",""]`}
	env["HOST_SERVER"] = srv2.URL
	out.Reset()
	if code := DevboxImageCLI(context.Background(), []string{"publish", "--no-activate", man}, getenv, &out, &errb, srv2.Client()); code != 0 {
		t.Fatalf("publish --no-activate exit %d: %s", code, errb.String())
	}
	if f2.activated != "" {
		t.Errorf("--no-activate activated %q", f2.activated)
	}
	if code := DevboxImageCLI(context.Background(), []string{"activate", "ubuntu-26.04-20261202-aaaaaaaaaaaa"}, getenv, &out, &errb, srv2.Client()); code != 0 {
		t.Fatalf("activate exit %d: %s", code, errb.String())
	}
	if f2.activated != "ubuntu-26.04-20261202-aaaaaaaaaaaa" {
		t.Errorf("rollback activated %q", f2.activated)
	}
}

func TestDevboxImagePublishRefusesAMismatchedBuild(t *testing.T) {
	t.Parallel()
	f, srv := newFakeImageServer(t)
	dir := t.TempDir()
	env := map[string]string{"HOST_SERVER": srv.URL, "HOST_KEY_FILE": keyFile(t), "HOME": t.TempDir()}
	man := writeBuild(t, dir, "ubuntu-26.04-20261204-0123456789ab", []byte("rootfs bytes"), strings.Repeat("0", 64))
	var out, errb bytes.Buffer
	if code := DevboxImageCLI(context.Background(), []string{"publish", man}, func(k string) string { return env[k] }, &out, &errb, srv.Client()); code == 0 {
		t.Fatal("published a build whose .sha256 does not match")
	}
	if len(f.calls) != 0 {
		t.Errorf("server calls for a bad build: %v", f.calls)
	}
	if !strings.Contains(errb.String(), "sha256") {
		t.Errorf("stderr = %q", errb.String())
	}
}

func keyFile(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "host.key")
	if err := os.WriteFile(p, []byte("ibk_test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// inProcess answers each request with its handler, with no network between them.
type inProcess struct{ http.Handler }

func (h inProcess) RoundTrip(r *http.Request) (*http.Response, error) {
	if err := r.Context().Err(); err != nil {
		return nil, err
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec.Result(), nil
}

// The server deletes old images after it has answered, so the command reads what became of each, and
// says so of one that failed, is not done yet or cannot be read. None of that fails the activation.
// The clock is synctest's, which passes only while the command waits to look again: however slow the
// machine, each look is in time, and the whole wait of an image that is never finished takes none.
func TestDevboxImageActivateReportsUnfinishedDeletions(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		catalog []string
		want    []string
	}{
		"failed and unfinished": {[]string{`["old-1","retired","DELETE: 503"],["old-2","retired",""]`},
			[]string{"old-1 is not deleted yet (the server tries again): DELETE: 503\n", "old-2 is still being deleted\n", "last_error FROM devbox_images"}},
		"one done":  {[]string{`["old-1","pruned",""],["old-2","retired",""]`}, []string{"pruned old-1\n", "old-2 is still being deleted\n"}},
		"no answer": {nil, []string{"old-1 is still being deleted\n", "old-2 is still being deleted\n", "last_error FROM devbox_images"}},
	} {
		f, srv := newFakeImageServer(t)
		f.catalog = c.catalog
		// Not over the network: a wait for that would hold the clock still for good.
		client := &http.Client{Transport: inProcess{srv.Config.Handler}}
		synctest.Test(t, func(t *testing.T) {
			api := imageAPI{server: srv.URL, key: "ibk_test", client: client, pruneWait: 15 * time.Second, pruneEvery: 500 * time.Millisecond}
			var out bytes.Buffer
			if err := api.activateAndReport(t.Context(), "new-1", &out); err != nil {
				t.Errorf("%s: %v", name, err)
			}
			for _, want := range append(c.want, "new-1 is the active devbox image") {
				if !strings.Contains(out.String(), want) {
					t.Errorf("%s: printed %q, want %q", name, out.String(), want)
				}
			}
		})
	}
}
