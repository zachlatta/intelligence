package devbox_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/devbox"
)

// fakeS3 is path-style object storage that accepts any presigned request (the signature is
// checked against the S3 documentation's vector in objectstore_test.go) and keeps objects in
// memory.
type fakeS3 struct {
	mu      sync.Mutex
	objects map[string][]byte           // "/<bucket>/<key>"
	log     []string                    // "METHOD /<bucket>/<key>"
	before  func(r *http.Request) error // runs first, unlocked; an error is a 503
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
		before := f.before
		f.mu.Unlock()
		if before != nil {
			if err := before(r); err != nil {
				http.Error(w, err.Error(), http.StatusServiceUnavailable)
				return
			}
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

func (f *fakeS3) runsFirst(before func(r *http.Request) error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.before = before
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
		up, err := imgs.Register(ctx, man, f.accountID, "builder-host")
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
	if _, err := imgs.Activate(ctx, v1, f.accountID, "builder-host"); err == nil || !strings.Contains(err.Error(), "10 bytes") {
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
	if _, err := imgs.Activate(ctx, v1, f.accountID, "builder-host"); err != nil {
		t.Fatalf("Activate %s: %v", v1, err)
	}
	key, sha, ok, err := imgs.Active(ctx)
	if err != nil || !ok || key != "devbox/devbox-"+v1+".tar.zst" || len(sha) != 64 {
		t.Fatalf("Active = %q %q %v %v", key, sha, ok, err)
	}
	// An active version cannot be registered (overwritten) again.
	if _, err := imgs.Register(ctx, testManifest(v1, 64, "0.18.2"), f.accountID, "builder-host"); !errors.Is(err, devbox.ErrImageExists) {
		t.Fatalf("Register an active version = %v, want ErrImageExists", err)
	}

	// Two more builds, a day apart: each retires the one before.
	v2 := "ubuntu-26.04-20261205-bbbbbbbbbbbb"
	now = now.Add(24 * time.Hour)
	publish(v2, 80)
	if _, err := imgs.Activate(ctx, v2, f.accountID, "builder-host"); err != nil {
		t.Fatal(err)
	}
	v3 := "ubuntu-26.04-20261207-cccccccccccc"
	now = now.Add(24 * time.Hour)
	publish(v3, 96)
	res, err := imgs.Activate(ctx, v3, f.accountID, "builder-host")
	if err != nil {
		t.Fatal(err)
	}
	// Keep 1 retired image (v2) for rollback; v1, retired a day ago, is to be pruned with its objects.
	if len(res.Pruning) != 1 || res.Pruning[0] != v1 || !s3.has("/devboxes/devbox/devbox-"+v1+".tar.zst") {
		t.Fatalf("pruning = %v, want [%s], and nothing deleted yet", res.Pruning, v1)
	}
	if pruned, err := imgs.Prune(ctx); err != nil || len(pruned) != 1 || pruned[0] != v1 {
		t.Fatalf("pruned = %v, %v; want [%s]", pruned, err, v1)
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
	if _, err := imgs.Activate(ctx, v2, f.accountID, "builder-host"); err != nil {
		t.Fatalf("roll back to %s: %v", v2, err)
	}
	if key, _, _, _ := imgs.Active(ctx); key != "devbox/devbox-"+v2+".tar.zst" {
		t.Fatalf("after rollback active = %q", key)
	}
	if _, err := imgs.Activate(ctx, v1, f.accountID, "builder-host"); !errors.Is(err, devbox.ErrImagePruned) {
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

// Hosts that activate one build at the same moment activate it once: one retires the image before it
// and is recorded, and the others find it active.
func TestImagesActivatedAtOnceAreRecordedOnce(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx := context.Background()
	_, srv := newFakeS3(t)
	imgs := &devbox.Images{DB: f.d.Owner, Store: devbox.ObjectStore{Endpoint: srv.URL, Region: "fsn1", Bucket: "devboxes", AccessKeyID: "test-id",
		SecretAccessKey: "test-secret", HTTP: srv.Client()}}
	versions := []string{"ubuntu-26.04-20261203-aaaaaaaaaaaa", "ubuntu-26.04-20261205-bbbbbbbbbbbb"}
	for _, v := range versions {
		man := testManifest(v, 64, "0.18.2")
		up, err := imgs.Register(ctx, man, f.accountID, "builder-host")
		if err != nil {
			t.Fatal(err)
		}
		upload(t, srv.Client(), up, make([]byte, 64), man, up.SHA256)
	}
	if _, err := imgs.Activate(ctx, versions[0], f.accountID, "builder-host"); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	retired := make([]string, 4)
	for i := range retired {
		wg.Go(func() {
			res, err := imgs.Activate(ctx, versions[1], f.accountID, "builder-host")
			if err != nil {
				t.Errorf("activation %d: %v", i, err)
			}
			retired[i] = res.Retired
		})
	}
	wg.Wait()
	if got := strings.Join(retired, ""); got != versions[0] {
		t.Errorf("the activations retired %q, want %s once", retired, versions[0])
	}
	var n int
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM audit_events WHERE action = 'devbox_image.activate' AND object_id = $1`, versions[1]).Scan(&n); err != nil || n != 1 {
		t.Errorf("%d activations recorded (%v), want 1", n, err)
	}
}

// Hosts that activate several builds at the same moment, a retired one among them, do it one after the
// other: none fails, one image is active at the end, and each activation that changed something is
// recorded once, with the image that was active right before it.
func TestImagesOfSeveralVersionsActivatedAtOnce(t *testing.T) {
	t.Parallel()
	rig := newImageRig(t)
	ctx := t.Context()
	versions := []string{rig.retired, "ubuntu-26.04-20240104-cccccccccccc", "ubuntu-26.04-20240105-dddddddddddd", "ubuntu-26.04-20240106-eeeeeeeeeeee"}
	rig.publish(versions[2])
	rig.publish(versions[3])
	active := versions[1]
	var last int64
	if err := rig.imgs.DB.QueryRow(ctx, `SELECT max(id) FROM audit_events`).Scan(&last); err != nil {
		t.Fatal(err)
	}
	for round := range 5 {
		var mu sync.Mutex
		var changed []string // what the callers were told
		var wg sync.WaitGroup
		for i := range 2 * len(versions) {
			wg.Go(func() {
				v := versions[i%len(versions)]
				res, err := rig.imgs.Activate(ctx, v, rig.account, "builder-host")
				if err != nil {
					t.Errorf("round %d: activate %s: %v", round, v, err)
				}
				if res.Retired != "" {
					mu.Lock()
					defer mu.Unlock()
					changed = append(changed, res.Retired+" -> "+v)
				}
			})
		}
		wg.Wait()
		rows, err := rig.imgs.DB.Query(ctx, `SELECT id, object_id, coalesce(summary->>'retired', '') FROM audit_events
			WHERE action = 'devbox_image.activate' AND id > $1 ORDER BY id`, last)
		if err != nil {
			t.Fatal(err)
		}
		var recorded []string
		var version, retired string
		if _, err := pgx.ForEachRow(rows, []any{&last, &version, &retired}, func() error {
			if retired != active {
				t.Errorf("round %d: activating %s recorded that it retired %q, want %s", round, version, retired, active)
			}
			active = version
			recorded = append(recorded, retired+" -> "+version)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		slices.Sort(changed)
		slices.Sort(recorded)
		if !slices.Equal(changed, recorded) {
			t.Errorf("round %d: recorded %q, the callers were told %q", round, recorded, changed)
		}
		var now []string
		if err := rig.imgs.DB.QueryRow(ctx, `SELECT array_agg(version) FROM devbox_images WHERE state = 'active'`).Scan(&now); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(now, []string{active}) {
			t.Fatalf("round %d: active = %q, want the last one recorded, %s", round, now, active)
		}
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
		if _, err := imgs.Register(context.Background(), []byte(m), f.accountID, "h"); err == nil {
			t.Errorf("%s: Register accepted %s", name, m)
		}
	}
}

// imageRig is a catalog with an active image, a retired one kept for rollback, and an older retired
// one that is due to be pruned (old).
type imageRig struct {
	imgs         *devbox.Images
	account      int64
	s3           *fakeS3
	publish      func(version string)
	old, retired string
}

func newImageRig(t *testing.T) imageRig {
	t.Helper()
	f := setup(t)
	s3, srv := newFakeS3(t)
	now := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
	rig := imageRig{account: f.accountID, s3: s3, old: "ubuntu-26.04-20240102-aaaaaaaaaaaa", retired: "ubuntu-26.04-20240103-bbbbbbbbbbbb"}
	rig.imgs = &devbox.Images{DB: f.d.Owner, Keep: 1, Now: func() time.Time { return now }, PruneRetries: []time.Duration{time.Millisecond, time.Millisecond},
		Store: devbox.ObjectStore{Endpoint: srv.URL, Region: "fsn1", Bucket: "devboxes", AccessKeyID: "test-id", SecretAccessKey: "test-secret", HTTP: srv.Client()}}
	rig.publish = func(version string) {
		t.Helper()
		man := testManifest(version, 64, "0.18.2")
		up, err := rig.imgs.Register(t.Context(), man, rig.account, "builder-host")
		if err != nil {
			t.Fatal(err)
		}
		upload(t, srv.Client(), up, make([]byte, 64), man, up.SHA256)
	}
	for _, v := range []string{rig.old, rig.retired, "ubuntu-26.04-20240104-cccccccccccc"} {
		rig.publish(v)
		if _, err := rig.imgs.Activate(t.Context(), v, rig.account, "builder-host"); err != nil {
			t.Fatal(err)
		}
		now = now.Add(24 * time.Hour)
	}
	return rig
}

func (r imageRig) row(t *testing.T, version string) (state, lastError string) {
	t.Helper()
	if err := r.imgs.DB.QueryRow(t.Context(), `SELECT state, last_error FROM devbox_images WHERE version = $1`, version).Scan(&state, &lastError); err != nil {
		t.Fatal(err)
	}
	return state, lastError
}

// The two checks of an upload go out together: each is held here until the other has come.
func TestActivateChecksTheUploadAtTheSameTime(t *testing.T) {
	t.Parallel()
	rig := newImageRig(t)
	rig.publish("ubuntu-26.04-20240105-dddddddddddd")
	size, sha := make(chan struct{}), make(chan struct{})
	rig.s3.runsFirst(func(r *http.Request) error {
		mine, other := size, sha
		switch {
		case r.Method == http.MethodGet:
			mine, other = sha, size
		case r.Method != http.MethodHead:
			return fmt.Errorf("%s before the image is active", r.Method)
		}
		close(mine)
		select {
		case <-other:
			return nil
		case <-time.After(5 * time.Second):
			return errors.New("the other check waits for this one")
		}
	})
	if _, err := rig.imgs.Activate(t.Context(), "ubuntu-26.04-20240105-dddddddddddd", rig.account, "builder-host"); err != nil {
		t.Fatal(err)
	}
}

// A deletion that fails is logged, says why on the image's row, and is tried again; one that goes on
// failing leaves the image retired with the reason, for the next activation to delete.
func TestPruneInBackgroundTriesAgainAndSaysWhy(t *testing.T) {
	t.Parallel()
	rig := newImageRig(t)
	var logged []string
	rig.imgs.Logf = func(format string, args ...any) { logged = append(logged, fmt.Sprintf(format, args...)) }
	failing, asked := 100, 0
	rig.s3.runsFirst(func(r *http.Request) error {
		if r.Method == http.MethodDelete {
			if asked++; asked <= failing {
				return errors.New("example outage")
			}
		}
		return nil
	})
	rig.imgs.PruneInBackground(t.Context())
	state, lastError := rig.row(t, rig.old)
	if state != "retired" || !strings.Contains(lastError, "503") || asked != 3 {
		t.Errorf("after %d failed deletions: state %q, last_error %q; want 3, retired and why", asked, state, lastError)
	}
	if all := strings.Join(logged, "\n"); strings.Count(all, "devbox: prune "+rig.old) != 3 || !strings.Contains(all, "503") {
		t.Errorf("logged %q, want each failure", all)
	}
	failing, asked = 1, 0
	rig.imgs.PruneInBackground(t.Context())
	if state, lastError := rig.row(t, rig.old); state != "pruned" || lastError != "" {
		t.Errorf("after the retry: state %q, last_error %q; want pruned", state, lastError)
	}
	if state, _ := rig.row(t, rig.retired); state != "retired" {
		t.Errorf("the image kept for rollback is %s", state)
	}
}

// A failure is on the row even when the work's own time ran out while it was deleting.
func TestPruneSaysWhyWhenItsTimeRunsOut(t *testing.T) {
	t.Parallel()
	rig := newImageRig(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	rig.s3.runsFirst(func(r *http.Request) error {
		if r.Method == http.MethodDelete {
			cancel()
			<-r.Context().Done()
		}
		return nil
	})
	rig.imgs.PruneInBackground(ctx)
	if state, lastError := rig.row(t, rig.old); state != "retired" || lastError == "" {
		t.Errorf("state %q, last_error %q; want retired and why", state, lastError)
	}
}

// An image is never both active and deleted: a rollback to one that is being deleted waits, and is
// refused; one that won is left alone by the deletion.
func TestARollbackAndAPruneDoNotMeet(t *testing.T) {
	t.Parallel()
	rig := newImageRig(t)
	deleting, goOn := make(chan struct{}), make(chan struct{})
	var once sync.Once
	rig.s3.runsFirst(func(r *http.Request) error {
		if r.Method == http.MethodDelete {
			once.Do(func() { close(deleting); <-goOn })
		}
		return nil
	})
	letGo := sync.OnceFunc(func() { close(goOn) })
	t.Cleanup(letGo)
	pruned := make(chan error, 1)
	go func() { _, err := rig.imgs.Prune(t.Context()); pruned <- err }()
	select {
	case <-deleting:
	case <-time.After(20 * time.Second):
		t.Fatal("nothing is being deleted")
	}
	rollback := make(chan error, 1)
	go func() {
		_, err := rig.imgs.Activate(t.Context(), rig.old, rig.account, "builder-host")
		rollback <- err
	}()
	select {
	case err := <-rollback:
		t.Errorf("rolled back to an image being deleted: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	letGo()
	if err := <-pruned; err != nil {
		t.Error(err)
	}
	if err := <-rollback; !errors.Is(err, devbox.ErrImagePruned) {
		t.Errorf("the rollback = %v, want ErrImagePruned", err)
	}
	if state, _ := rig.row(t, rig.old); state != "pruned" {
		t.Errorf("the deleted image is %s", state)
	}
}
