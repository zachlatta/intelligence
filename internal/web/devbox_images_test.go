package web

import (
	"context"
	"encoding/json"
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

// TestDevboxImageRoutes: only a publisher host (DEVBOXES_IMAGE_PUBLISHERS) may register a build
// and activate it; a devbox (ephemeral) host or a signed-in browser cannot, even if named.
func TestDevboxImageRoutes(t *testing.T) {
	t.Parallel()
	f := newDevboxMonitorFixture(t)
	h := f.h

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
		Publishers: []string{"builder-host", f.inst.HostName},
	}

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
