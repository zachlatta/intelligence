package web

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runtimeimage"
)

func runtimeManifest() runtimeimage.Manifest {
	return runtimeimage.Manifest{
		Name: runtimeimage.Name, Version: "20261203-0123456789ab", Image: runtimeimage.DefaultRegistry,
		Digest: "sha256:" + strings.Repeat("1c", 32), Pushed: true, Platform: "linux/amd64", SourceCommit: strings.Repeat("a", 40),
		Versions:  map[string]string{"BASE_IMAGE": "ubuntu@sha256:x", "CLAUDE_VERSION": "2.1.332", "CODEX_VERSION": "0.173.0", "PASEO_VERSION": "0.18.2"},
		Inputs:    map[string]string{"agy": strings.Repeat("b", 64)},
		GatewayCA: strings.Repeat("c", 64),
		Catalog: []hostclient.Provider{
			{Name: "claude", Available: true, Models: []hostclient.Model{{ID: "claude-opus-5-5", Thinking: []string{"high"}}}},
			{Name: "codex", Available: true, Models: []hostclient.Model{{ID: "gpt-5.5"}}},
			{Name: "antigravity", Available: true, Models: []hostclient.Model{{ID: "gemini-4-neon"}}},
		},
		CatalogCapturedAt: time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC),
	}
}

// TestRuntimeImagePublish: only a permanent host named in RUNTIME_IMAGE_PUBLISHERS may publish a
// runtime image; a published one reads back through SQL with its catalog.
func TestRuntimeImagePublish(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.RuntimeImagePublishers = []string{"builder-host", "box-host"} })
	builderKey := keyOf(t, h, "builder-host")
	otherKey := keyOf(t, h, "other-host")
	boxKey := keyOf(t, h, "box-host")
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO hosts (name, last_seen, ephemeral) VALUES ('box-host', now(), true)
		ON CONFLICT (name) DO UPDATE SET ephemeral = true`); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(runtimeManifest())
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
		if rec := call(t, hh, http.MethodPost, "/api/runtime-images", string(raw), hdr); rec.Code != http.StatusForbidden && rec.Code != http.StatusUnauthorized {
			t.Errorf("%s: publish = %d %s, want 403/401", name, rec.Code, rec.Body)
		}
	}

	rec := call(t, anon(h), http.MethodPost, "/api/runtime-images", string(raw), bearer(builderKey))
	if rec.Code != http.StatusCreated {
		t.Fatalf("publish: %d %s", rec.Code, rec.Body)
	}
	var res struct {
		Digest, Ref string
		Created     bool
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil || res.Digest != runtimeManifest().Digest || res.Ref != runtimeManifest().Ref() || !res.Created {
		t.Fatalf("publish answered %+v (%v)", res, err)
	}
	if rec := call(t, anon(h), http.MethodPost, "/api/runtime-images", string(raw), bearer(builderKey)); rec.Code != http.StatusOK {
		t.Errorf("republish: %d %s, want 200", rec.Code, rec.Body)
	}
	other := runtimeManifest()
	other.Version = "another"
	raw2, _ := json.Marshal(other)
	if rec := call(t, anon(h), http.MethodPost, "/api/runtime-images", string(raw2), bearer(builderKey)); rec.Code != http.StatusConflict {
		t.Errorf("another manifest for the digest: %d %s, want 409", rec.Code, rec.Body)
	}
	bad := runtimeManifest()
	bad.GatewayCA = ""
	raw3, _ := json.Marshal(bad)
	if rec := call(t, anon(h), http.MethodPost, "/api/runtime-images", string(raw3), bearer(builderKey)); rec.Code != http.StatusBadRequest ||
		!strings.Contains(rec.Body.String(), "gateway CA") {
		t.Errorf("no gateway CA: %d %s, want 400 naming it", rec.Code, rec.Body)
	}
	var n int
	if err := d.Owner.QueryRow(t.Context(), `SELECT count(*) FROM runtime_images, jsonb_array_elements(catalog) p, jsonb_array_elements(p -> 'models') WHERE digest = $1`, res.Digest).Scan(&n); err != nil || n != 3 {
		t.Errorf("the catalog lists %d models (%v), want 3", n, err)
	}
}

// TestRuntimeImagePublishUnconfigured: with no publishers named, nobody may publish.
func TestRuntimeImagePublishUnconfigured(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v")
	raw, _ := json.Marshal(runtimeManifest())
	rec := call(t, anon(h), http.MethodPost, "/api/runtime-images", string(raw), map[string]string{"Authorization": "Bearer " + keyOf(t, h, "builder-host")})
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "RUNTIME_IMAGE_PUBLISHERS") {
		t.Errorf("publish with no publishers: %d %s, want 403 naming RUNTIME_IMAGE_PUBLISHERS", rec.Code, rec.Body)
	}
}

// TestRuntimeImagePublishIsAudited: a published image is recorded once, with the host that published
// it; a repeat, a refused one and one that cannot be recorded leave no record and no image.
func TestRuntimeImagePublishIsAudited(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.RuntimeImagePublishers = []string{"builder-host"} })
	key := keyOf(t, h, "builder-host")
	publish := func(m runtimeimage.Manifest, want int) {
		t.Helper()
		raw, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		if rec := call(t, anon(h), http.MethodPost, "/api/runtime-images", string(raw), map[string]string{"Authorization": "Bearer " + key}); rec.Code != want {
			t.Fatalf("publish: %d %s, want %d", rec.Code, rec.Body, want)
		}
	}
	m := runtimeManifest()
	bad, other := m, m
	bad.GatewayCA = ""
	other.Version = "another"
	publish(bad, http.StatusBadRequest)
	publish(m, http.StatusCreated)
	publish(m, http.StatusOK)
	publish(other, http.StatusConflict)
	want := []string{"runtime_image.publish runtime_image " + m.Digest + ` host_key builder-host {"host": "builder-host", "name": "` + m.Version + `"}`}
	if got := auditedImages(t, d, h.acct.ID); !slices.Equal(got, want) {
		t.Errorf("recorded %q, want %q", got, want)
	}
	if says, sentence := auditSays(t, h, "/audit"), "Host builder-host published runtime image "+m.Version; !slices.Contains(says, sentence) {
		t.Errorf("the audit log page lacks %q: %q", sentence, says)
	}

	failAudits(t, d)
	next := m
	next.Version, next.Digest = "20261204-ba9876543210", "sha256:"+strings.Repeat("2d", 32)
	publish(next, http.StatusInternalServerError)
	if n := countRows(t, d, `SELECT count(*) FROM runtime_images WHERE digest = $1`, next.Digest); n != 0 {
		t.Error("a runtime image was published with no record")
	}
}
