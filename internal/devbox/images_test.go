package devbox_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/devbox"
)

// fakeS3 is path-style object storage that accepts any presigned request (the signature is
// checked against the S3 documentation's vector in objectstore_test.go) and keeps objects in
// memory.
type fakeS3 struct {
	mu      sync.Mutex
	objects map[string][]byte // "/<bucket>/<key>"
	log     []string          // "METHOD /<bucket>/<key>"
}

func newFakeS3(t *testing.T) (*fakeS3, *httptest.Server) {
	t.Helper()
	f := &fakeS3{objects: map[string][]byte{}}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("X-Amz-Signature") == "" {
			http.Error(w, "unsigned", http.StatusForbidden)
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		f.log = append(f.log, r.Method+" "+r.URL.Path)
		switch r.Method {
		case http.MethodPut:
			b, _ := io.ReadAll(r.Body)
			f.objects[r.URL.Path] = b
		case http.MethodHead, http.MethodGet:
			b, ok := f.objects[r.URL.Path]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(b)))
			if r.Method == http.MethodGet {
				_, _ = w.Write(b)
			}
		case http.MethodDelete:
			delete(f.objects, r.URL.Path)
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	t.Cleanup(srv.Close)
	return f, srv
}

func (f *fakeS3) put(path string, b []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.objects[path] = b
}

func (f *fakeS3) has(path string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.objects[path]
	return ok
}

func testManifest(version string, size int, paseo string) []byte {
	sha := fmt.Sprintf("%064x", len(version)*7919+size)
	b, _ := json.Marshal(map[string]any{
		"name": "devbox-" + version, "version": version, "artifact": "devbox-" + version + ".tar.zst",
		"sha256": sha, "compressed_bytes": size, "tools": map[string]string{"paseo": paseo},
	})
	return b
}

// upload PUTs each presigned URL the way deploy/devbox/publish does: the tarball, the manifest,
// then the .sha256 line.
func upload(t *testing.T, client *http.Client, up devbox.ImageUpload, tarball []byte, manifest []byte, sha string) {
	t.Helper()
	bodies := map[string][]byte{
		"artifact": tarball,
		"manifest": manifest,
		"sha256":   []byte(sha + "  devbox-" + up.Version + ".tar.zst\n"),
	}
	for _, u := range up.Uploads {
		req, err := http.NewRequest(http.MethodPut, u.URL, strings.NewReader(string(bodies[u.Name])))
		if err != nil {
			t.Fatal(err)
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if res.StatusCode/100 != 2 {
			t.Fatalf("PUT %s: %s", u.Name, res.Status)
		}
	}
}

func TestImagesRegisterActivateRollbackAndPrune(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx := context.Background()
	s3, srv := newFakeS3(t)
	now := time.Date(2026, 12, 4, 2, 0, 0, 0, time.UTC)
	imgs := &devbox.Images{
		DB: f.d.Owner,
		Store: devbox.ObjectStore{Endpoint: srv.URL, Region: "fsn1", Bucket: "devboxes", AccessKeyID: "test-id",
			SecretAccessKey: "test-secret", HTTP: srv.Client()},
		Keep:       1,
		PruneAfter: 3 * time.Hour,
		Now:        func() time.Time { return now },
	}

	if _, _, ok, err := imgs.Active(ctx); err != nil || ok {
		t.Fatalf("Active before any image = ok %v, err %v; want none", ok, err)
	}

	publish := func(version string, size int) devbox.ImageUpload {
		t.Helper()
		man := testManifest(version, size, "0.18.2")
		up, err := imgs.Register(ctx, man, "builder-host")
		if err != nil {
			t.Fatalf("Register %s: %v", version, err)
		}
		if up.Key != "devbox/devbox-"+version+".tar.zst" || len(up.Uploads) != 3 {
			t.Fatalf("upload plan = %+v", up)
		}
		var m struct{ SHA256 string }
		_ = json.Unmarshal(man, &m)
		upload(t, srv.Client(), up, make([]byte, size), man, m.SHA256)
		return up
	}

	// A build whose tarball is short (an interrupted upload) is refused and stays uploading.
	v1 := "ubuntu-26.04-20261203-aaaaaaaaaaaa"
	publish(v1, 64)
	s3.put("/devboxes/devbox/devbox-"+v1+".tar.zst", make([]byte, 10))
	if _, err := imgs.Activate(ctx, v1, "builder-host"); err == nil || !strings.Contains(err.Error(), "10 bytes") {
		t.Fatalf("Activate a short upload = %v, want a size error", err)
	}
	var state, lastErr string
	if err := f.d.Owner.QueryRow(ctx, `SELECT state, last_error FROM devbox_images WHERE version = $1`, v1).Scan(&state, &lastErr); err != nil {
		t.Fatal(err)
	}
	if state != "uploading" || lastErr == "" {
		t.Fatalf("after a refused activation: state %q last_error %q", state, lastErr)
	}
	// Registering the same version again hands out fresh URLs; the full upload then activates.
	publish(v1, 64)
	if _, err := imgs.Activate(ctx, v1, "builder-host"); err != nil {
		t.Fatalf("Activate %s: %v", v1, err)
	}
	key, sha, ok, err := imgs.Active(ctx)
	if err != nil || !ok || key != "devbox/devbox-"+v1+".tar.zst" || len(sha) != 64 {
		t.Fatalf("Active = %q %q %v %v", key, sha, ok, err)
	}
	// An active version cannot be registered (overwritten) again.
	if _, err := imgs.Register(ctx, testManifest(v1, 64, "0.18.2"), "builder-host"); !errors.Is(err, devbox.ErrImageExists) {
		t.Fatalf("Register an active version = %v, want ErrImageExists", err)
	}

	// Two more builds, a day apart: each retires the one before.
	v2 := "ubuntu-26.04-20261205-bbbbbbbbbbbb"
	now = now.Add(24 * time.Hour)
	publish(v2, 80)
	if _, err := imgs.Activate(ctx, v2, "builder-host"); err != nil {
		t.Fatal(err)
	}
	v3 := "ubuntu-26.04-20261207-cccccccccccc"
	now = now.Add(24 * time.Hour)
	publish(v3, 96)
	res, err := imgs.Activate(ctx, v3, "builder-host")
	if err != nil {
		t.Fatal(err)
	}
	// Keep 1 retired image (v2) for rollback; v1, retired a day ago, is pruned with its objects.
	if len(res.Pruned) != 1 || res.Pruned[0] != v1 {
		t.Fatalf("pruned = %v, want [%s]", res.Pruned, v1)
	}
	for _, suffix := range []string{".tar.zst", ".tar.zst.sha256", ".manifest.json"} {
		if s3.has("/devboxes/devbox/devbox-" + v1 + suffix) {
			t.Errorf("%s%s still in the bucket after prune", v1, suffix)
		}
		if !s3.has("/devboxes/devbox/devbox-" + v2 + suffix) {
			t.Errorf("%s%s (kept for rollback) missing", v2, suffix)
		}
	}

	// Roll back to v2: it becomes active again, v3 retired; a pruned image cannot come back.
	if _, err := imgs.Activate(ctx, v2, "builder-host"); err != nil {
		t.Fatalf("roll back to %s: %v", v2, err)
	}
	if key, _, _, _ := imgs.Active(ctx); key != "devbox/devbox-"+v2+".tar.zst" {
		t.Fatalf("after rollback active = %q", key)
	}
	if _, err := imgs.Activate(ctx, v1, "builder-host"); !errors.Is(err, devbox.ErrImagePruned) {
		t.Fatalf("Activate a pruned image = %v, want ErrImagePruned", err)
	}
	var states []string
	rows, err := f.d.Owner.Query(ctx, `SELECT version || '=' || state FROM devbox_images ORDER BY version`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var s string
		_ = rows.Scan(&s)
		states = append(states, s)
	}
	rows.Close()
	want := []string{v1 + "=pruned", v2 + "=active", v3 + "=retired"}
	if strings.Join(states, ",") != strings.Join(want, ",") {
		t.Fatalf("states = %v, want %v", states, want)
	}
}

func TestImagesRegisterValidatesManifest(t *testing.T) {
	t.Parallel()
	f := setup(t)
	imgs := &devbox.Images{DB: f.d.Owner, Store: devbox.ObjectStore{Endpoint: "https://fsn1.example.test",
		Bucket: "devboxes", AccessKeyID: "k", SecretAccessKey: "s"}}
	bad := map[string]string{
		"bad version":     `{"version":"../x","artifact":"devbox-../x.tar.zst","sha256":"` + strings.Repeat("a", 64) + `","compressed_bytes":1}`,
		"artifact name":   `{"version":"ubuntu-1","artifact":"other.tar.zst","sha256":"` + strings.Repeat("a", 64) + `","compressed_bytes":1}`,
		"bad sha":         `{"version":"ubuntu-1","artifact":"devbox-ubuntu-1.tar.zst","sha256":"xyz","compressed_bytes":1}`,
		"no size":         `{"version":"ubuntu-1","artifact":"devbox-ubuntu-1.tar.zst","sha256":"` + strings.Repeat("a", 64) + `","compressed_bytes":0}`,
		"over single PUT": `{"version":"ubuntu-1","artifact":"devbox-ubuntu-1.tar.zst","sha256":"` + strings.Repeat("a", 64) + `","compressed_bytes":6000000000}`,
		"not json":        `nope`,
	}
	for name, m := range bad {
		if _, err := imgs.Register(context.Background(), []byte(m), "h"); err == nil {
			t.Errorf("%s: Register accepted %s", name, m)
		}
	}
}
