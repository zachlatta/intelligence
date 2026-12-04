package web

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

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
