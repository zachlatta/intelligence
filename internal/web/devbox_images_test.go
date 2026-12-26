package web

import (
	"context"
	"encoding/json"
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

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/devbox"
)

// imageBucket gives f's server a devbox image catalog on a bucket in memory, which publishers may
// publish to, and returns the bucket's server.
func imageBucket(t *testing.T, f *devboxMonitorFixture, publishers ...string) *httptest.Server {
	t.Helper()
	var mu sync.Mutex
	objects := map[string][]byte{}
	s3 := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.Method {
		case http.MethodPut:
			b, _ := io.ReadAll(r.Body)
			objects[r.URL.Path] = b
		case http.MethodHead, http.MethodGet:
			b, ok := objects[r.URL.Path]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(b)))
			if r.Method == http.MethodGet {
				_, _ = w.Write(b)
			}
		case http.MethodDelete:
			delete(objects, r.URL.Path)
		}
	}))
	t.Cleanup(s3.Close)
	f.rec.Images = &devbox.Images{
		DB: f.d.Owner,
		Store: devbox.ObjectStore{Endpoint: s3.URL, Region: "fsn1", Bucket: "devboxes", AccessKeyID: "id",
			SecretAccessKey: "secret", HTTP: s3.Client()},
		Publishers: publishers,
	}
	return s3
}

// auditedImages are the image changes recorded for account, oldest first: action, object, who, and
// the summary.
func auditedImages(t *testing.T, d dbtest.DB, account int64) []string {
	t.Helper()
	rows, err := d.Owner.Query(t.Context(), `SELECT concat_ws(' ', action, object_type, object_id, actor_kind, actor_id, summary::text) FROM audit_events
		WHERE account_id = $1 AND result = 'done' AND action IN ('devbox_image.register', 'devbox_image.activate', 'runtime_image.publish') ORDER BY id`, account)
	if err != nil {
		t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// TestDevboxImageRoutes: only a publisher host (DEVBOXES_IMAGE_PUBLISHERS) may register a build
// and activate it; a devbox (ephemeral) host or a signed-in browser cannot, even if named.
func TestDevboxImageRoutes(t *testing.T) {
	t.Parallel()
	f := newDevboxMonitorFixture(t)
	h := f.h

	s3 := imageBucket(t, f, "builder-host", f.inst.HostName)

	builderKey := keyOf(t, h, "builder-host")
	otherKey := keyOf(t, h, "other-host")
	boxKey := keyOf(t, h, f.inst.HostName)
	f.exec(t, `UPDATE hosts SET ephemeral = true WHERE name = $1`, f.inst.HostName)

	version := "ubuntu-26.04-20261204-0123456789ab"
	sha := strings.Repeat("ab", 32)
	manifest := fmt.Sprintf(`{"name":"devbox-%[1]s","version":"%[1]s","artifact":"devbox-%[1]s.tar.zst","sha256":"%[2]s","compressed_bytes":5,"tools":{"paseo":"0.18.2"}}`, version, sha)
	bearer := func(k string) map[string]string { return map[string]string{"Authorization": "Bearer " + k} }

	for name, hdr := range map[string]map[string]string{
		"not a publisher": bearer(otherKey),
		"ephemeral box":   bearer(boxKey),
		"browser session": sameOriginFetch,
	} {
		hh := anon(h)
		if name == "browser session" {
			hh = h
		}
		if rec := call(t, hh, http.MethodPost, "/api/devbox-images", manifest, hdr); rec.Code != http.StatusForbidden && rec.Code != http.StatusUnauthorized {
			t.Errorf("%s: register = %d %s, want 403/401", name, rec.Code, rec.Body)
		}
	}

	rec := call(t, anon(h), http.MethodPost, "/api/devbox-images", manifest, bearer(builderKey))
	if rec.Code != http.StatusCreated {
		t.Fatalf("register: %d %s", rec.Code, rec.Body)
	}
	var up devbox.ImageUpload
	if err := json.Unmarshal(rec.Body.Bytes(), &up); err != nil {
		t.Fatal(err)
	}
	if up.Version != version || len(up.Uploads) != 3 {
		t.Fatalf("upload plan = %+v", up)
	}
	if strings.Contains(rec.Body.String(), "secret") {
		t.Error("the secret key is in the response")
	}
	// Activating before the upload is a 409 that says what is missing.
	rec = call(t, anon(h), http.MethodPost, "/api/devbox-images/"+version+"/activate", `{}`, bearer(builderKey))
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "not in the bucket") {
		t.Fatalf("activate before upload: %d %s", rec.Code, rec.Body)
	}
	bodies := map[string]string{"artifact": "12345", "manifest": manifest, "sha256": sha + "  devbox-" + version + ".tar.zst\n"}
	for _, u := range up.Uploads {
		req, _ := http.NewRequest(http.MethodPut, u.URL, strings.NewReader(bodies[u.Name]))
		res, err := s3.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
	}
	rec = call(t, anon(h), http.MethodPost, "/api/devbox-images/"+version+"/activate", `{}`, bearer(otherKey))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("activate by a non-publisher: %d", rec.Code)
	}
	rec = call(t, anon(h), http.MethodPost, "/api/devbox-images/"+version+"/activate", `{}`, bearer(builderKey))
	if rec.Code != http.StatusOK {
		t.Fatalf("activate: %d %s", rec.Code, rec.Body)
	}
	var act devbox.ImageActivation
	if err := json.Unmarshal(rec.Body.Bytes(), &act); err != nil || act.Version != version || act.SHA256 != sha {
		t.Fatalf("activation = %+v (%v)", act, err)
	}
	var state, by string
	if err := f.d.Owner.QueryRow(t.Context(), `SELECT state, published_by FROM devbox_images WHERE version = $1`, version).Scan(&state, &by); err != nil {
		t.Fatal(err)
	}
	if state != "active" || by != "builder-host" {
		t.Fatalf("row: state %q published_by %q", state, by)
	}
	if rec := call(t, anon(h), http.MethodPost, "/api/devbox-images/no-such/activate", `{}`, bearer(builderKey)); rec.Code != http.StatusNotFound {
		t.Fatalf("activate unknown: %d", rec.Code)
	}
}

// Activation answers before the old images' files are deleted, and names them; the deletion goes on
// after the answer, whatever becomes of the request.
func TestDevboxImageActivationAnswersBeforeDeleting(t *testing.T) {
	t.Parallel()
	f := newDevboxMonitorFixture(t)
	deleting := make(chan string, 10)
	let := make(chan struct{})
	release := sync.OnceFunc(func() { close(let) })
	const active, old = "ubuntu-26.04-20240105-dddddddddddd", "ubuntu-26.04-20240102-aaaaaaaaaaaa"
	sha := strings.Repeat("ab", 32)
	s3 := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodHead:
			w.Header().Set("Content-Length", "5")
		case http.MethodGet:
			fmt.Fprintf(w, "%s  devbox-%s.tar.zst\n", sha, active)
		case http.MethodDelete:
			deleting <- r.URL.Path
			<-let
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	t.Cleanup(s3.Close)
	t.Cleanup(release) // before it closes, which waits for its requests
	f.rec.Images = &devbox.Images{DB: f.d.Owner, Keep: 1, Publishers: []string{"builder-host"},
		Store: devbox.ObjectStore{Endpoint: s3.URL, Region: "fsn1", Bucket: "devboxes", AccessKeyID: "id", SecretAccessKey: "secret", HTTP: s3.Client()}}
	for i, v := range []string{old, "ubuntu-26.04-20240103-bbbbbbbbbbbb", active} {
		f.exec(t, `INSERT INTO devbox_images (version, object_key, sha256, compressed_bytes, manifest, state, created_at, retired_at)
			VALUES ($1, 'devbox/devbox-' || $1 || '.tar.zst', $2, 5, '{}', CASE WHEN $1 = $4 THEN 'uploading' ELSE 'retired' END, now(), now() - interval '10 days' + $3 * interval '1 day')`, v, sha, i, active)
	}
	ctx, gone := context.WithCancel(t.Context())
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/devbox-images/"+active+"/activate", strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+keyOf(t, f.h, "builder-host"))
	rec := httptest.NewRecorder()
	answered := make(chan struct{})
	go func() { defer close(answered); anon(f.h).ServeHTTP(rec, req) }()
	select {
	case <-answered: // with every deletion still held
	case <-time.After(20 * time.Second):
		t.Fatal("the activation waits for the deletion")
	}
	gone()
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"pruning":["`+old+`"]`) {
		t.Fatalf("activate = %d %s, want the image being deleted named", rec.Code, rec.Body)
	}
	if path := <-deleting; !strings.HasSuffix(path, old+".tar.zst.sha256") {
		t.Errorf("first deleted %s, want the old image's .sha256", path)
	}
	release()
	eventually(t, "the old image to be pruned", func() bool {
		var state string
		if err := f.d.Owner.QueryRow(t.Context(), `SELECT state FROM devbox_images WHERE version = $1`, old).Scan(&state); err != nil {
			t.Fatal(err)
		}
		return state == "pruned"
	})
}

// TestDevboxImageChangesAreAudited: each registration and activation is recorded with the host that
// did it, an image keeps the host that registered it, and what changed nothing records nothing.
func TestDevboxImageChangesAreAudited(t *testing.T) {
	t.Parallel()
	f := newDevboxMonitorFixture(t)
	s3 := imageBucket(t, f, "builder-a", "builder-b")
	h, account := f.h, f.h.acct.ID
	keys := map[string]string{"builder-a": keyOf(t, h, "builder-a"), "builder-b": keyOf(t, h, "builder-b")}
	post := func(host, path, body string, want int) string {
		t.Helper()
		rec := call(t, anon(h), http.MethodPost, "/api/devbox-images"+path, body, map[string]string{"Authorization": "Bearer " + keys[host]})
		if rec.Code != want {
			t.Fatalf("%s: POST %s = %d %s, want %d", host, path, rec.Code, rec.Body, want)
		}
		return rec.Body.String()
	}
	const v1, v2 = "ubuntu-26.04-20261204-aaaaaaaaaaaa", "ubuntu-26.04-20261205-bbbbbbbbbbbb"
	shas := map[string]string{v1: strings.Repeat("a1", 32), v2: strings.Repeat("b2", 32)}
	manifest := func(version string) string {
		return fmt.Sprintf(`{"version":"%[1]s","artifact":"devbox-%[1]s.tar.zst","sha256":"%[2]s","compressed_bytes":5}`, version, shas[version])
	}
	register := func(host, version string) devbox.ImageUpload {
		t.Helper()
		var up devbox.ImageUpload
		if err := json.Unmarshal([]byte(post(host, "", manifest(version), http.StatusCreated)), &up); err != nil {
			t.Fatal(err)
		}
		return up
	}
	upload := func(up devbox.ImageUpload) {
		t.Helper()
		for _, u := range up.Uploads {
			body := map[string]string{"artifact": "12345", "manifest": manifest(up.Version), "sha256": up.SHA256}[u.Name]
			req, _ := http.NewRequest(http.MethodPut, u.URL, strings.NewReader(body))
			res, err := s3.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = res.Body.Close()
		}
	}
	var want []string
	recorded := func(step, action, host, version, retired string) {
		t.Helper()
		if action != "" {
			summary := fmt.Sprintf(`{"host": "%s", "sha256": "%s"}`, host, shas[version])
			if retired != "" {
				summary = fmt.Sprintf(`{"host": "%s", "sha256": "%s", "retired": "%s"}`, host, shas[version], retired)
			}
			want = append(want, strings.Join([]string{action, "devbox_image", version, "host_key", host, summary}, " "))
		}
		if got := auditedImages(t, f.d, account); !slices.Equal(got, want) {
			t.Fatalf("%s: recorded\n%s\nwant\n%s", step, strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	}
	row := func(version, wantRow string) {
		t.Helper()
		var got string
		if err := f.d.Owner.QueryRow(t.Context(), `SELECT concat_ws(' ', state, published_by, activated_by) FROM devbox_images WHERE version = $1`, version).Scan(&got); err != nil || got != wantRow {
			t.Fatalf("%s is %q (%v), want %q", version, got, err, wantRow)
		}
	}

	post("builder-a", "", `{"version":"../x"}`, http.StatusBadRequest)
	recorded("a bad manifest", "", "", "", "")
	up := register("builder-a", v1)
	recorded("registered", "devbox_image.register", "builder-a", v1, "")
	row(v1, "uploading builder-a ")
	post("builder-b", "/"+v1+"/activate", `{}`, http.StatusConflict)
	post("builder-b", "/no-such/activate", `{}`, http.StatusNotFound)
	recorded("activated before the upload, and no such image", "", "", "", "")
	upload(up)
	post("builder-b", "/"+v1+"/activate", `{}`, http.StatusOK)
	recorded("activated by another host", "devbox_image.activate", "builder-b", v1, "")
	row(v1, "active builder-a builder-b")
	post("builder-a", "/"+v1+"/activate", `{}`, http.StatusOK)
	post("builder-b", "", manifest(v1), http.StatusConflict)
	recorded("active already", "", "", "", "")
	row(v1, "active builder-a builder-b")

	upload(register("builder-b", v2))
	recorded("a second build", "devbox_image.register", "builder-b", v2, "")
	post("builder-b", "/"+v2+"/activate", `{}`, http.StatusOK)
	recorded("the second activated", "devbox_image.activate", "builder-b", v2, v1)
	post("builder-a", "/"+v1+"/activate", `{}`, http.StatusOK)
	recorded("the first activated again", "devbox_image.activate", "builder-a", v1, v2)
	row(v1, "active builder-a builder-a")
	row(v2, "retired builder-b builder-b")

	says := auditSays(t, h, "/audit")
	for _, sentence := range []string{
		"Host builder-a registered devbox image " + v1,
		"Host builder-b made devbox image " + v1 + " the one new devboxes install",
	} {
		if !slices.Contains(says, sentence) {
			t.Errorf("the audit log page lacks %q: %q", sentence, says)
		}
	}

	// A change that cannot be recorded does not happen.
	const v3 = "ubuntu-26.04-20261206-cccccccccccc"
	shas[v3] = strings.Repeat("c3", 32)
	failAudits(t, f.d)
	post("builder-a", "", manifest(v3), http.StatusInternalServerError)
	if n := countRows(t, f.d, `SELECT count(*) FROM devbox_images WHERE version = $1`, v3); n != 0 {
		t.Error("an image was registered with no record")
	}
	post("builder-b", "/"+v2+"/activate", `{}`, http.StatusInternalServerError)
	row(v1, "active builder-a builder-a")
	row(v2, "retired builder-b builder-b")
}
