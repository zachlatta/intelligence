package v2web

import (
	"net/http"
	"strings"
	"testing"
)

// A host mints a run credential only for a container started from a published runtime image
// (images of kind runtime): an unpublished, malformed or missing image_digest is refused (403) before any
// credential exists.
func TestMintRunCredentialRequiresAPublishedImage(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	acct := h.(*testServer).Fixture.Account
	key := keyOf(t, h, "host-a")
	var wf, run string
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
	publishTestImage(t, d, testImageDigest)
	hdr := map[string]string{"Authorization": "Bearer " + key}
	unpublished := "sha256:" + strings.Repeat("2", 64)
	for _, path := range []string{"/api/v2/runs/" + run + "/credentials"} {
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
	for _, path := range []string{"/api/v2/runs/" + run + "/credentials"} {
		rec := call(t, anon(h), http.MethodPost, path, `{"container_id":"c1","generation":0,"image_digest":"`+testImageDigest+`"}`, hdr)
		if rec.Code != http.StatusCreated {
			t.Fatalf("POST %s with a published image: %d %s", path, rec.Code, rec.Body)
		}
	}
}
