package web

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/secretbroker"
)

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
	if err := d.Owner.QueryRow(t.Context(), `SELECT status, generation, restored FROM containers WHERE run_id = $1 AND current`, run).Scan(&phase, &gen, &restoredCol); err != nil ||
		phase != "creating" || gen != 1 {
		t.Fatalf("its container: %s %d (%v)", phase, gen, err)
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
	if tok.Repo != "github.com/acme/app" || len(gc.Reqs) != 1 || gc.Reqs[0].Host != "host-a" || gc.Reqs[0].ContainerID != c1 || gc.Reqs[0].RunToken != root {
		t.Fatalf("broker got %+v", tok)
	}
	post("/api/v2/run-credentials/git-credential", `{"container_id":"`+c1+`","host":"gitlab.com","path":"acme/app"}`, hdr(keyA, root), http.StatusBadRequest)
	gc.Err = &secretbroker.DeniedError{Reason: "github.com/acme/other is not granted to this run"}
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

// reportingRun is a V2 run on host-a, and how host-a reports its container of a generation in a phase. more is added to
// the report.
func reportingRun(t *testing.T) (d dbtest.DB, run string, report func(gen int, phase, more string) int) {
	t.Helper()
	d = dbtest.New(t)
	h := newServer(t, d, d.Owner, "v", func(*Config) {})
	acct := h.fixture.acct
	key := keyOf(t, h, "host-a")
	if err := d.Owner.QueryRow(t.Context(), `WITH w AS (INSERT INTO workflows (account_id, name, version, created_at, updated_at) VALUES ($1, 'task', 1, now(), now()) RETURNING id),
		v AS (INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at) SELECT id, 1, $1, '{"steps":[]}', now() FROM w)
		INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at, runtime)
		SELECT $1, id, 1, 'host-a', 'Run', 'in', 'running', now(), now(), 'container' FROM w RETURNING id::text`, acct.ID).Scan(&run); err != nil {
		t.Fatal(err)
	}
	return d, run, func(gen int, phase, more string) int {
		return call(t, anon(h), http.MethodPost, "/api/v2/runs/"+run+"/container",
			`{"container_id":"ir-`+run[:8]+run[9:13]+`-g`+itoa(gen)+`","generation":`+itoa(gen)+`,"phase":"`+phase+`"`+more+`}`, map[string]string{"Authorization": "Bearer " + key}).Code
	}
}

// A removed container stays removed: a late report of its own generation (a start that ended after
// its run's removal: failed, ready, cloning) is refused and changes nothing, while the removal
// itself may be reported again, and a newer generation's reports go on as ever.
func TestRunContainerRemovedStaysRemoved(t *testing.T) {
	t.Parallel()
	d, run, said := reportingRun(t)
	report := func(gen int, phase string, want int) {
		t.Helper()
		if got := said(gen, phase, `,"detail":"x"`); got != want {
			t.Fatalf("%s at generation %d: %d, want %d", phase, gen, got, want)
		}
	}
	row := func() (int, string, bool) {
		var gen int
		var phase string
		var removed bool
		if err := d.Owner.QueryRow(t.Context(), `SELECT generation, status, removed_at IS NOT NULL FROM containers WHERE run_id = $1 AND current`, run).Scan(&gen, &phase, &removed); err != nil {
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

// The next container of a run starts afresh, with what is the run's from the one before: its image and commit when the
// report leaves them out, and when it was last at work. The one before stays, and its host's late word of it is refused.
func TestARunKeepsTheContainersItHad(t *testing.T) {
	t.Parallel()
	d, run, report := reportingRun(t)
	sha := strings.Repeat("a", 40)
	// The scheduler knew of generation 1 by its credential alone, and armed its cleanup.
	ownerExec(t, d, `INSERT INTO containers (kind, status, run_id, account_id, host, container_id, generation, cleanup_status, cleanup)
		SELECT 'run', 'creating', id, account_id, host, 'ir-' || left(replace(id::text, '-', ''), 12) || '-g1', 1, 'superseded', '{"reason": "moved"}' FROM workflow_runs WHERE id = $1`, run)
	for range 2 { // said twice, it is one
		if code := report(0, "ready", `,"image":"img","head":"`+sha+`","restored":"`+sha+`"`); code != http.StatusOK {
			t.Fatal(code)
		}
	}
	if code := report(0, "stopped", ""); code != http.StatusOK {
		t.Fatal(code)
	}
	ownerExec(t, d, `UPDATE containers SET running = true, cpu_rate = 1, cpu_sampled_at = now(), cpu_busy_at = now(), gateway_open_at = now(), gateway_called_at = now(),
		state = '{"cpu_usage_usec": 5}' WHERE current`)
	all := func(want ...string) {
		t.Helper()
		rows, err := d.Owner.Query(t.Context(), `SELECT concat_ws(' ', generation, current, status, nullif(image, ''), nullif(left(commit_sha, 2), ''), nullif(left(restored, 2), ''), ready_at IS NOT NULL, running, cpu_rate, cpu_sampled_at IS NOT NULL, state,
			CASE WHEN num_nulls(cpu_busy_at, gateway_open_at, gateway_called_at) = 0 THEN 'at work' END, cleanup_status) FROM containers ORDER BY generation`)
		if err != nil {
			t.Fatal(err)
		}
		got, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got, want) {
			t.Errorf("containers\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	}
	all(`0 t stopped img aa aa t t 1 t {"cpu_usage_usec": 5} at work `, `1 f creating f f {} superseded`)
	if code := report(1, "cloning", ""); code != http.StatusOK {
		t.Fatal(code)
	}
	all(`0 f stopped img aa aa t t 1 t {"cpu_usage_usec": 5} at work `, `1 t cloning img aa f f {} at work superseded`)
	if code := report(0, "failed", ""); code != http.StatusConflict {
		t.Errorf("a late report of the one before: %d", code)
	}
}

// Two reports of a run's containers at once, before it has any, both land.
func TestTheFirstReportsOfARunsContainersMayMeet(t *testing.T) {
	t.Parallel()
	d, run, report := reportingRun(t)
	codes := make(chan int, 8)
	for range cap(codes) {
		go func() { codes <- report(0, "creating", "") }()
	}
	for range cap(codes) {
		if code := <-codes; code != http.StatusOK {
			t.Errorf("a report met another: %d", code)
		}
	}
	if n := countRows(t, d, `SELECT count(*) FROM containers WHERE run_id = $1`, run); n != 1 {
		t.Errorf("%d containers", n)
	}
}

// The next container of a run is reported while a move has the run and then arms the cleanup of the one before it: the
// report waits for the run with no container taken, so they never wait for each other.
func TestAContainersReportLocksTheRunFirst(t *testing.T) {
	t.Parallel()
	d, run, report := reportingRun(t)
	if code := report(0, "ready", ""); code != http.StatusOK {
		t.Fatal(code)
	}
	tx, err := d.Owner.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(t.Context(), `SELECT 1 FROM workflow_runs WHERE id = $1 FOR UPDATE`, run); err != nil {
		t.Fatal(err)
	}
	done := make(chan int, 1)
	go func() { done <- report(1, "creating", "") }()
	eventually(t, "the report to wait for the run", func() bool {
		return needsValue[bool](t, d, `SELECT EXISTS (SELECT FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock')`)
	})
	if _, err := tx.Exec(t.Context(), `SELECT 1 FROM containers WHERE run_id = $1 FOR UPDATE NOWAIT`, run); err != nil {
		t.Errorf("the report holds the container while it waits for the run: %v", err)
	}
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	if code := <-done; code != http.StatusOK {
		t.Errorf("the report: %d", code)
	}
}
