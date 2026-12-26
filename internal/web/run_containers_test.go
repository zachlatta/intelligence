package web

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/devbox"
	"github.com/zachlatta/intelligence/internal/secretbroker"
)

// fakeS3 is a bucket that takes presigned PUTs and serves GETs and HEADs, ignoring signatures.
type fakeS3 struct {
	mu      sync.Mutex
	objects map[string][]byte
	srv     *httptest.Server
}

func newFakeS3(t *testing.T) *fakeS3 {
	t.Helper()
	f := &fakeS3{objects: map[string][]byte{}}
	f.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := signedRequest(r, "test-secret"); err != nil {
			_, _ = io.Copy(io.Discard, r.Body)
			http.Error(w, "SignatureDoesNotMatch: "+err.Error(), http.StatusForbidden)
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		switch r.Method {
		case http.MethodPut:
			b, _ := io.ReadAll(r.Body)
			f.objects[r.URL.Path] = b
		case http.MethodGet, http.MethodHead:
			b, ok := f.objects[r.URL.Path]
			if !ok {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Length", itoa(len(b)))
			if r.Method == http.MethodGet {
				_, _ = w.Write(b)
			}
		case http.MethodDelete:
			delete(f.objects, r.URL.Path)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }

func sha256Hex(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

func (f *fakeS3) store() *devbox.ObjectStore {
	return &devbox.ObjectStore{Endpoint: f.srv.URL, Region: "test", Bucket: "checkpoints", AccessKeyID: "AKIDTEST",
		SecretAccessKey: "test-secret", HTTP: f.srv.Client()}
}

func (f *fakeS3) count() int { f.mu.Lock(); defer f.mu.Unlock(); return len(f.objects) }

type fakeGitCreds struct {
	mu   sync.Mutex
	reqs []secretbroker.GitHubCredentialRequest
	err  error
}

func (f *fakeGitCreds) GitHubCredential(_ context.Context, req secretbroker.GitHubCredentialRequest) (secretbroker.GitHubToken, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reqs = append(f.reqs, req)
	if f.err != nil {
		return secretbroker.GitHubToken{}, f.err
	}
	return secretbroker.GitHubToken{Repo: req.Repo, Profile: "read", ExpiresAt: time.Now().Add(time.Hour)}, nil
}

// A host reports its run container's phases, checkpoints the run to object storage with presigned
// URLs, and a new container generation restores the latest complete one; a stale generation,
// another host, a V1 run and a run without a credential are refused.
func TestRunContainerRoutes(t *testing.T) {
	t.Parallel()
	s3 := newFakeS3(t)
	gc := &fakeGitCreds{}
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.RunCheckpoints = s3.store(); c.GitCredentials = gc })
	acct := h.fixture.acct
	keyA := keyOf(t, h, "host-a")
	keyB := keyOf(t, h, "host-b")
	var wf, run, v1 string
	if err := d.Owner.QueryRow(t.Context(), `INSERT INTO workflows (account_id, name, version, created_at, updated_at) VALUES ($1, 'task', 1, now(), now()) RETURNING id::text`, acct.ID).Scan(&wf); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at) VALUES ($1, 1, $2, '{"steps":[]}'::jsonb, now())`, wf, acct.ID); err != nil {
		t.Fatal(err)
	}
	for _, q := range []struct {
		runtime string
		dst     *string
	}{{"container", &run}, {"paseo", &v1}} {
		if err := d.Owner.QueryRow(t.Context(), `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at, runtime)
			VALUES ($1, $2, 1, 'host-a', 'Run', 'in', 'running', now(), now(), $3) RETURNING id::text`, acct.ID, wf, q.runtime).Scan(q.dst); err != nil {
			t.Fatal(err)
		}
	}
	hdr := func(k string, root ...string) map[string]string {
		m := map[string]string{"Authorization": "Bearer " + k}
		if len(root) > 0 {
			m[runTokenHeader] = root[0]
		}
		return m
	}
	post := func(path, body string, hd map[string]string, want int) []byte {
		t.Helper()
		rec := call(t, anon(h), http.MethodPost, path, body, hd)
		if rec.Code != want {
			t.Fatalf("POST %s: %d %s, want %d", path, rec.Code, rec.Body, want)
		}
		return rec.Body.Bytes()
	}
	head1 := strings.Repeat("a", 40)
	head2 := strings.Repeat("b", 40)

	// Phases: only the run's host, only a container run, never an older generation.
	c0 := "ir-" + run[:8] + run[9:13] + "-g0"
	post("/api/v2/runs/"+run+"/container", `{"container_id":"`+c0+`","generation":0,"phase":"creating","image":"img@sha256:1"}`, hdr(keyA), http.StatusOK)
	post("/api/v2/runs/"+run+"/container", `{"container_id":"`+c0+`","generation":0,"phase":"creating"}`, hdr(keyB), http.StatusForbidden)
	post("/api/v2/runs/"+v1+"/container", `{"container_id":"`+c0+`","generation":0,"phase":"creating"}`, hdr(keyA), http.StatusConflict)
	post("/api/v2/runs/"+run+"/container", `{"container_id":"`+c0+`","generation":0,"phase":"sleeping"}`, hdr(keyA), http.StatusBadRequest)
	post("/api/v2/runs/"+run+"/container", `{"container_id":"`+c0+`","generation":0,"phase":"ready","head":"`+head1+`","detail":"checkout from the saved copy in 14.2 s"}`, hdr(keyA), http.StatusOK)
	// How it made its checkout is in its phases, and on its page.
	if n := countRows(t, d, `SELECT count(*) FROM run_container_events WHERE run_id = $1::uuid AND phase = 'ready' AND detail LIKE 'checkout from the saved copy in %'`, run); n != 1 {
		t.Fatalf("%d ready phases say where the checkout is from", n)
	}
	if page := call(t, h, http.MethodGet, "/workflow-runs/"+run, "", nil).Body.String(); !strings.Contains(page, "Repository from the saved copy in 14.2 s") {
		t.Fatal("the run's page does not say where its checkout is from")
	}

	var cred credentialJSON
	_ = json.Unmarshal(post("/api/v2/runs/"+run+"/credentials", `{"container_id":"`+c0+`","generation":0,"image_digest":"`+publishTestImageDigest(t, d)+`"}`, hdr(keyA), http.StatusCreated), &cred)
	root := cred.Token
	if cred.AccountID == 0 || countRows(t, d, `SELECT count(*) FROM workflow_runs WHERE id = $1::uuid AND account_id = $2`, run, cred.AccountID) != 1 {
		t.Fatalf("the credential's account is %d, not the run's", cred.AccountID)
	}

	// No checkpoint yet.
	post("/api/v2/runs/"+run+"/checkpoints/latest", `{"container_id":"`+c0+`"}`, hdr(keyA, root), http.StatusNotFound)
	post("/api/v2/runs/"+run+"/checkpoints/latest", `{"container_id":"`+c0+`"}`, hdr(keyA), http.StatusUnauthorized)

	bundle := []byte("# v2 git bundle\nfake")
	diff := []byte("diff --git a/x b/x\n")
	cp := func(head string, files ...[]byte) (string, []checkpointFileJSON) {
		t.Helper()
		var fs []string
		for i, b := range files {
			kind := []string{"bundle", "diff"}[i]
			fs = append(fs, `{"kind":"`+kind+`","bytes":`+itoa(len(b))+`,"sha256":"`+sha256Hex(b)+`"}`)
		}
		var out struct {
			CheckpointID string               `json:"checkpoint_id"`
			Files        []checkpointFileJSON `json:"files"`
		}
		_ = json.Unmarshal(post("/api/v2/runs/"+run+"/checkpoints", `{"container_id":"`+c0+`","reason":"next","step":1,"head":"`+head+`",
			"branch":"wf-task-1","base":"main","base_commit":"`+head1+`","start_base":"`+head1+`","files":[`+strings.Join(fs, ",")+`]}`, hdr(keyA, root), http.StatusCreated), &out)
		return out.CheckpointID, out.Files
	}
	put := func(u string, b []byte) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPut, u, bytes.NewReader(b))
		resp, err := s3.srv.Client().Do(req)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("PUT: %v", err)
		}
		_ = resp.Body.Close()
	}
	id1, files := cp(head2, bundle, diff)
	if len(files) != 2 || !strings.Contains(files[0].URL, "X-Amz-Signature=") {
		t.Fatalf("upload urls %+v", files)
	}
	// Incomplete: one file is missing, so it neither completes nor restores.
	put(files[0].URL, bundle)
	post("/api/v2/runs/"+run+"/checkpoints/"+id1+"/complete", `{"container_id":"`+c0+`"}`, hdr(keyA, root), http.StatusConflict)
	post("/api/v2/runs/"+run+"/checkpoints/latest", `{"container_id":"`+c0+`"}`, hdr(keyA, root), http.StatusNotFound)
	put(files[1].URL, diff)
	post("/api/v2/runs/"+run+"/checkpoints/"+id1+"/complete", `{"container_id":"`+c0+`"}`, hdr(keyA, root), http.StatusOK)
	if s3.count() != 2 {
		t.Fatalf("%d objects in the bucket", s3.count())
	}
	// A bad checkpoint: no files, a short head, a diff twice, a URL given, a start base that is no commit id.
	for _, body := range []string{
		`{"container_id":"` + c0 + `","reason":"next","head":"` + head2 + `","start_base":"main","files":[{"kind":"bundle","bytes":1,"sha256":"` + sha256Hex(bundle) + `"}]}`,
		`{"container_id":"` + c0 + `","reason":"next","head":"` + head2 + `","files":[]}`,
		`{"container_id":"` + c0 + `","reason":"next","head":"abc","files":[{"kind":"bundle","bytes":1,"sha256":"` + sha256Hex(bundle) + `"}]}`,
		`{"container_id":"` + c0 + `","reason":"later","head":"` + head2 + `","files":[{"kind":"bundle","bytes":1,"sha256":"` + sha256Hex(bundle) + `"}]}`,
		`{"container_id":"` + c0 + `","reason":"next","head":"` + head2 + `","files":[{"kind":"diff","bytes":1,"sha256":"` + sha256Hex(bundle) + `"},{"kind":"diff","bytes":1,"sha256":"` + sha256Hex(bundle) + `"}]}`,
	} {
		post("/api/v2/runs/"+run+"/checkpoints", body, hdr(keyA, root), http.StatusBadRequest)
	}

	// The container is killed. Its credential goes; the next generation restores the checkpoint.
	post("/api/v2/run-credentials/revoke", `{"container_id":"`+c0+`","reason":"container_exit"}`, hdr(keyA, root), http.StatusOK)
	post("/api/v2/runs/"+run+"/checkpoints/latest", `{"container_id":"`+c0+`"}`, hdr(keyA, root), http.StatusUnauthorized)
	c1 := strings.TrimSuffix(c0, "-g0") + "-g1"
	_ = json.Unmarshal(post("/api/v2/runs/"+run+"/credentials", `{"container_id":"`+c1+`","generation":1,"image_digest":"`+publishTestImageDigest(t, d)+`"}`, hdr(keyA), http.StatusCreated), &cred)
	root = cred.Token
	post("/api/v2/runs/"+run+"/container", `{"container_id":"`+c1+`","generation":1,"phase":"creating"}`, hdr(keyA), http.StatusOK)
	post("/api/v2/runs/"+run+"/container", `{"container_id":"`+c0+`","generation":0,"phase":"stopped"}`, hdr(keyA), http.StatusConflict)
	var latest struct {
		CheckpointID string               `json:"checkpoint_id"`
		Head         string               `json:"head"`
		Branch       string               `json:"branch"`
		StartBase    string               `json:"start_base"`
		Files        []checkpointFileJSON `json:"files"`
	}
	_ = json.Unmarshal(post("/api/v2/runs/"+run+"/checkpoints/latest", `{"container_id":"`+c1+`"}`, hdr(keyA, root), http.StatusOK), &latest)
	if latest.CheckpointID != id1 || latest.Head != head2 || latest.Branch != "wf-task-1" || latest.StartBase != head1 || len(latest.Files) != 2 {
		t.Fatalf("latest %+v", latest)
	}
	resp, err := s3.srv.Client().Get(latest.Files[0].URL)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if latest.Files[0].Kind != "bundle" || !bytes.Equal(got, bundle) {
		t.Fatalf("restored %q", got)
	}
	// Another host cannot read it with the credential.
	post("/api/v2/runs/"+run+"/checkpoints/latest", `{"container_id":"`+c1+`"}`, hdr(keyB, root), http.StatusForbidden)

	var phase, restoredCol string
	var gen int
	if err := d.Owner.QueryRow(t.Context(), `SELECT phase, generation, restored FROM run_containers WHERE run_id = $1`, run).Scan(&phase, &gen, &restoredCol); err != nil ||
		phase != "creating" || gen != 1 {
		t.Fatalf("run_containers: %s %d (%v)", phase, gen, err)
	}
	var events int
	_ = d.Owner.QueryRow(t.Context(), `SELECT count(*) FROM run_container_events WHERE run_id = $1`, run).Scan(&events)
	if events != 3 {
		t.Fatalf("%d events", events)
	}

	// Git credentials go to the broker with the credential, the host and the container.
	var tok struct {
		Repo string `json:"repo"`
	}
	_ = json.Unmarshal(post("/api/v2/run-credentials/git-credential", `{"container_id":"`+c1+`","host":"github.com","path":"acme/app.git"}`, hdr(keyA, root), http.StatusOK), &tok)
	if tok.Repo != "github.com/acme/app" || len(gc.reqs) != 1 || gc.reqs[0].Host != "host-a" || gc.reqs[0].ContainerID != c1 || gc.reqs[0].RunToken != root {
		t.Fatalf("broker got %+v", tok)
	}
	post("/api/v2/run-credentials/git-credential", `{"container_id":"`+c1+`","host":"gitlab.com","path":"acme/app"}`, hdr(keyA, root), http.StatusBadRequest)
	gc.err = &secretbroker.DeniedError{Reason: "github.com/acme/other is not granted to this run"}
	body := post("/api/v2/run-credentials/git-credential", `{"container_id":"`+c1+`","host":"github.com","path":"acme/other"}`, hdr(keyA, root), http.StatusForbidden)
	if !strings.Contains(string(body), "not granted") {
		t.Fatalf("refusal %s", body)
	}
}

// Without object storage or a broker the routes say so rather than fail later.
func TestRunContainerRoutesUnconfigured(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	key := keyOf(t, h, "host-a")
	hd := map[string]string{"Authorization": "Bearer " + key}
	for _, p := range []string{"/api/v2/runs/00000000-0000-4000-8000-000000000000/checkpoints/latest", "/api/v2/run-credentials/git-credential"} {
		body := `{"container_id":"c"}`
		if strings.Contains(p, "git-credential") {
			body = `{"container_id":"c","host":"github.com","path":"a/b"}`
		}
		if rec := call(t, anon(h), http.MethodPost, p, body, hd); rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s: %d %s", p, rec.Code, rec.Body)
		}
	}
}

// A removed container stays removed: a late report of its own generation (a start that ended after
// its run's removal: failed, ready, cloning) is refused and changes nothing, while the removal
// itself may be reported again, and a newer generation's reports go on as ever.
func TestRunContainerRemovedStaysRemoved(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v", func(*Config) {})
	acct := h.fixture.acct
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
	report := func(gen int, phase string, want int) {
		t.Helper()
		c := "ir-" + run[:8] + run[9:13] + "-g" + itoa(gen)
		rec := call(t, anon(h), http.MethodPost, "/api/v2/runs/"+run+"/container",
			`{"container_id":"`+c+`","generation":`+itoa(gen)+`,"phase":"`+phase+`","detail":"x"}`, map[string]string{"Authorization": "Bearer " + key})
		if rec.Code != want {
			t.Fatalf("%s at generation %d: %d %s, want %d", phase, gen, rec.Code, rec.Body, want)
		}
	}
	row := func() (int, string, bool) {
		var gen int
		var phase string
		var removed bool
		if err := d.Owner.QueryRow(t.Context(), `SELECT generation, phase, removed_at IS NOT NULL FROM run_containers WHERE run_id = $1`, run).Scan(&gen, &phase, &removed); err != nil {
			t.Fatal(err)
		}
		return gen, phase, removed
	}
	report(0, "creating", http.StatusOK)
	report(0, "cloning", http.StatusOK)
	// A removal that failed is not removed: the removal can run again and say removed.
	report(0, "failed", http.StatusOK)
	report(0, "collecting", http.StatusOK)
	report(0, "removed", http.StatusOK)
	for _, late := range []string{"failed", "ready", "cloning", "collecting"} {
		report(0, late, http.StatusConflict)
		if gen, phase, removed := row(); gen != 0 || phase != "removed" || !removed {
			t.Fatalf("after a late %s: generation %d %s removed=%v", late, gen, phase, removed)
		}
	}
	report(0, "removed", http.StatusOK) // a removal run again
	if _, phase, removed := row(); phase != "removed" || !removed {
		t.Fatalf("after the removal again: %s removed=%v", phase, removed)
	}
	report(1, "creating", http.StatusOK)
	if gen, phase, removed := row(); gen != 1 || phase != "creating" || removed {
		t.Fatalf("a newer generation: generation %d %s removed=%v", gen, phase, removed)
	}
	report(1, "ready", http.StatusOK)
}
