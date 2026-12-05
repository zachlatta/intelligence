package web

import (
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
)

// testImageDigest is the runtime image tests publish (publishTestImage) so a host may mint a run
// credential for a container started from it.
var testImageDigest = "sha256:" + strings.Repeat("1", 64)

// publishTestImage records a runtime image by digest (sha256:<64 hex>), as `intelligence
// runtime-image publish` would; a second call for the same digest is a no-op.
func publishTestImage(t *testing.T, d dbtest.DB, digest string) string {
	t.Helper()
	ref := "ghcr.io/acme/intelligence-runtime@" + digest
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO runtime_images (digest, image, image_ref, version, source_commit, platform, versions,
		gateway_ca_sha256, catalog, catalog_captured_at, manifest, published_by, published_at)
		VALUES ($1, 'ghcr.io/acme/intelligence-runtime', $2, 'test', 'abc', 'linux/amd64', '{}'::jsonb, $3, '[]'::jsonb, now(), '{}'::jsonb, 'builder', now())
		ON CONFLICT (digest) DO NOTHING`, digest, ref, strings.Repeat("a", 64)); err != nil {
		t.Fatal(err)
	}
	return ref
}

// A host mints a run credential only for a container started from a published runtime image
// (runtime_images): an unpublished, malformed or missing image_digest is refused (403), for runs
// and Grimm sessions alike, before any credential exists.
func TestMintRunCredentialRequiresAPublishedImage(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	acct := h.(*testServer).fixture.acct
	key := keyOf(t, h, "host-a")
	var wf, run, session string
	if err := d.Owner.QueryRow(t.Context(), `INSERT INTO workflows (account_id, name, version, created_at, updated_at) VALUES ($1, 'task', 1, now(), now()) RETURNING id::text`, acct.ID).Scan(&wf); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at) VALUES ($1, 1, $2, '{"steps":[]}'::jsonb, now())`, wf, acct.ID); err != nil {
		t.Fatal(err)
	}
	if err := d.Owner.QueryRow(t.Context(), `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at, runtime)
		VALUES ($1, $2, 1, 'host-a', 'Run', 'in', 'running', now(), now(), 'container') RETURNING id::text`, acct.ID, wf).Scan(&run); err != nil {
		t.Fatal(err)
	}
	if err := d.Owner.QueryRow(t.Context(), `INSERT INTO grimm_sessions (account_id, host, repo, branch, runtime) VALUES ($1, 'host-a', '/srv/repo', 'grimm-1', 'container') RETURNING id::text`, acct.ID).Scan(&session); err != nil {
		t.Fatal(err)
	}
	publishTestImage(t, d, testImageDigest)
	hdr := map[string]string{"Authorization": "Bearer " + key}
	unpublished := "sha256:" + strings.Repeat("2", 64)
	for _, path := range []string{"/api/v2/runs/" + run + "/credentials", "/api/v2/grimm/sessions/" + session + "/credentials"} {
		for _, body := range []string{
			`{"container_id":"c1","generation":0}`,
			`{"container_id":"c1","generation":0,"image_digest":""}`,
			`{"container_id":"c1","generation":0,"image_digest":"sha256:abc"}`,
			`{"container_id":"c1","generation":0,"image_digest":"` + unpublished + `"}`,
		} {
			rec := call(t, anon(h), http.MethodPost, path, body, hdr)
			if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "published runtime image") {
				t.Fatalf("POST %s %s: %d %s, want 403", path, body, rec.Code, rec.Body)
			}
		}
		var n int
		if err := d.Owner.QueryRow(t.Context(), `SELECT count(*) FROM run_credentials`).Scan(&n); err != nil || n != 0 {
			t.Fatalf("%d credentials minted for refused images (%v)", n, err)
		}
	}
	for _, path := range []string{"/api/v2/runs/" + run + "/credentials", "/api/v2/grimm/sessions/" + session + "/credentials"} {
		rec := call(t, anon(h), http.MethodPost, path, `{"container_id":"c1","generation":0,"image_digest":"`+testImageDigest+`"}`, hdr)
		if rec.Code != http.StatusCreated {
			t.Fatalf("POST %s with a published image: %d %s", path, rec.Code, rec.Body)
		}
	}
}

// publishTestImageDigest publishes testImageDigest and returns it.
func publishTestImageDigest(t *testing.T, d dbtest.DB) string {
	t.Helper()
	publishTestImage(t, d, testImageDigest)
	return testImageDigest
}
