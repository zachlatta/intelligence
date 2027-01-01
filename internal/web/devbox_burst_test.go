package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/devbox"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

func TestDevboxProposalApproveDenyHumanOnlyAndCreate(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	clock := &fakeClock{t: time.Date(2026, 11, 29, 14, 0, 0, 0, time.UTC)}
	fake := devbox.NewFakeProvider(devbox.ProviderHetznerAuction)
	rec := &devbox.Reconciler{
		DB:        d.Owner,
		Providers: map[string]devbox.Provider{fake.Name(): fake},
		Now:       clock.Now,
	}
	det := &devbox.Detector{
		DB:           d.Owner,
		Reconciler:   rec,
		ProviderName: fake.Name(),
		Now:          clock.Now,
	}
	h := newServer(t, d, d.Owner, "v", func(c *Config) {
		c.Now = clock.Now
		c.QueueInterval = time.Hour
		c.DevboxReconciler = rec
		c.DevboxDetector = det
	})

	// Enroll a primary host and fill it so runs queue.
	host := sendReport(t, h, hostReport("primary-1", "/w/app"))
	hostMinute(t, host, clock.Now().Add(-time.Minute), 97, 0.5)
	def := workflow.Starting
	def.Host = "primary-1"
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	wf := createWorkflow(t, h, def)

	allowOnBoxes(t, d, wf, "primary-1", "/w/app")
	startRun(t, h, wf, "task 1")
	startRun(t, h, wf, "task 2")

	// Advance 6 minutes so 2 runs are queued >= 5 min and run the detector.
	clock.Add(6 * time.Minute)
	props, err := det.Detect(context.Background())
	if err != nil || len(props) != 1 {
		t.Fatalf("Detect: err=%v len=%d", err, len(props))
	}
	pid := props[0].ID

	// 1. Host key cannot approve (human-only browser session required).
	key := keyOf(t, h, "primary-1")
	if w := call(t, anon(h), http.MethodPost, "/api/devbox/proposals/"+pid+"/approve", `{}`, map[string]string{"Authorization": "Bearer " + key}); w.Code != http.StatusUnauthorized {
		t.Fatalf("host-key approve = %d %s, want 401", w.Code, w.Body.String())
	}

	// 2. Cross-site request refused (CSRF guard).
	req := httptest.NewRequest(http.MethodPost, "/api/devbox/proposals/"+pid+"/approve", strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://evil.example")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("cross-site approve = %d %s, want 403", w.Code, w.Body.String())
	}

	// 3. Another account's browser session gets 404.
	bob := extraAccountFor(t, h, "bob")
	asBob := sessionFor(t, h.store, bob)
	if w := call(t, anon(h), http.MethodPost, "/api/devbox/proposals/"+pid+"/approve", `{}`, map[string]string{
		"Cookie":         asBob.String(),
		"Sec-Fetch-Site": "same-origin",
	}); w.Code != http.StatusNotFound {
		t.Fatalf("bob approve = %d %s, want 404", w.Code, w.Body.String())
	}

	// 4. Invalid caps return 400.
	if w := call(t, h, http.MethodPost, "/api/devbox/proposals/"+pid+"/approve", `{"idleTimeoutMin":300,"hardLifetimeMin":120}`, sameOriginFetch); w.Code != http.StatusBadRequest {
		t.Fatalf("invalid caps approve = %d %s, want 400", w.Code, w.Body.String())
	}

	// 5. Same-origin human approval with edited caps calls Create and returns the new devbox.
	w = call(t, h, http.MethodPost, "/api/devbox/proposals/"+pid+"/approve",
		`{"idleTimeoutMin":45,"hardLifetimeMin":360,"spendCapUsd":2.25}`, sameOriginFetch)
	if w.Code != http.StatusOK {
		t.Fatalf("approve = %d %s, want 200", w.Code, w.Body.String())
	}
	var resp approveDevboxProposalResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode approve response: %v", err)
	}
	if resp.ProposalID != pid || resp.DevboxID == "" || resp.State != "provisioning" {
		t.Fatalf("unexpected approve response: %+v", resp)
	}
	det.Wait() // Create runs in the background, after the response
	if resp.IdleTimeoutMin != 45 || resp.HardLifetimeMin != 360 || resp.SpendCapUSD != 2.25 {
		t.Fatalf("edited caps not applied: %+v", resp)
	}
	if len(fake.CreateReqs()) != 1 {
		t.Fatalf("FakeProvider.Create calls = %d, want 1", len(fake.CreateReqs()))
	}

	// Readable via /api/sql on devbox_proposal_status.
	code, sr := sqlPost(t, h, q(`SELECT effective_status, devbox_host_name, devbox_state FROM devbox_proposal_status WHERE id = '`+pid+`'`))
	if code != http.StatusOK || len(sr.Rows) != 1 || sr.Rows[0][0] != "approved" || sr.Rows[0][1] != resp.HostName {
		t.Fatalf("devbox_proposal_status SQL = %d %+v", code, sr)
	}

	// Second approve returns 409 Conflict.
	if w := call(t, h, http.MethodPost, "/api/devbox/proposals/"+pid+"/approve", `{}`, sameOriginFetch); w.Code != http.StatusConflict {
		t.Fatalf("second approve = %d %s, want 409", w.Code, w.Body.String())
	}

	// 6. Deny flow on a fresh proposal does not call Create.
	if _, err := d.Owner.Exec(context.Background(), `DELETE FROM devbox_instances WHERE id = $1`, resp.DevboxID); err != nil {
		t.Fatal(err)
	}
	props2, err := det.Detect(context.Background())
	if err != nil || len(props2) != 1 {
		t.Fatalf("second Detect: err=%v len=%d", err, len(props2))
	}
	if w := call(t, h, http.MethodPost, "/api/devbox/proposals/"+props2[0].ID+"/deny", `{}`, sameOriginFetch); w.Code != http.StatusNoContent {
		t.Fatalf("deny = %d %s, want 204", w.Code, w.Body.String())
	}
	if len(fake.CreateReqs()) != 1 {
		t.Fatalf("deny should not call Create; calls = %d", len(fake.CreateReqs()))
	}
}

// A person proposes a box by hand with nothing queued: human-only like approve, with the same
// guards, and the proposal reads back through /api/sql. Approving returns before Create does.
func TestDevboxProposeByHand(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	clock := &fakeClock{t: time.Now().UTC()} // devbox_proposal_status expires against the database clock
	fake := devbox.NewFakeProvider(devbox.ProviderHetznerAuction)
	rec := &devbox.Reconciler{DB: d.Owner, Providers: map[string]devbox.Provider{fake.Name(): fake}, Now: clock.Now}
	det := &devbox.Detector{DB: d.Owner, Reconciler: rec, ProviderName: fake.Name(), Now: clock.Now}
	h := newServer(t, d, d.Owner, "v", func(c *Config) {
		c.Now = clock.Now
		c.QueueInterval = time.Hour
		c.DevboxReconciler = rec
		c.DevboxDetector = det
	})
	t.Cleanup(det.Wait)
	sendReport(t, h, hostReport("primary-1", "/w/app"))

	// Host keys and cross-site requests cannot propose.
	key := keyOf(t, h, "primary-1")
	if w := call(t, anon(h), http.MethodPost, "/api/devbox/proposals", `{}`, map[string]string{"Authorization": "Bearer " + key}); w.Code != http.StatusUnauthorized {
		t.Fatalf("host-key propose = %d %s, want 401", w.Code, w.Body.String())
	}
	req := httptest.NewRequest(http.MethodPost, "/api/devbox/proposals", strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://evil.example")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("cross-site propose = %d %s, want 403", w.Code, w.Body.String())
	}
	if w := call(t, h, http.MethodPost, "/api/devbox/proposals", `{"bogus":1}`, sameOriginFetch); w.Code != http.StatusBadRequest {
		t.Fatalf("unknown field = %d %s, want 400", w.Code, w.Body.String())
	}

	// Nothing queued and no machine full: a person says why, and still gets a quote.
	if w := call(t, h, http.MethodPost, "/api/devbox/proposals", `{}`, sameOriginFetch); w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "short reason") {
		t.Fatalf("propose with no reason = %d %s, want 422 asking for one", w.Code, w.Body.String())
	}
	if w := call(t, h, http.MethodPost, "/api/devbox/proposals", `{"reason":"`+strings.Repeat("x", devbox.MaxReasonLen+1)+`"}`, sameOriginFetch); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "140") {
		t.Fatalf("propose with a reason too long = %d %s, want 400 naming the limit", w.Code, w.Body.String())
	}
	w = call(t, h, http.MethodPost, "/api/devbox/proposals", `{"reason":"a <b>test</b>"}`, sameOriginFetch)
	if w.Code != http.StatusOK {
		t.Fatalf("propose = %d %s, want 200", w.Code, w.Body.String())
	}
	var prop proposeDevboxResponse
	if err := json.Unmarshal(w.Body.Bytes(), &prop); err != nil {
		t.Fatal(err)
	}
	if prop.ProposalID == "" || prop.HourlyUSD != fake.DefaultSpec.HourlyUSD || prop.RAMGiB != 64 || !strings.Contains(prop.TriggerReason, `for "a <b>test</b>" with nothing waiting`) {
		t.Fatalf("propose response = %+v", prop)
	}
	code, sr := sqlPost(t, h, q(`SELECT effective_status FROM devbox_proposal_status WHERE id = '`+prop.ProposalID+`'`))
	if code != http.StatusOK || len(sr.Rows) != 1 || sr.Rows[0][0] != "pending" {
		t.Fatalf("devbox_proposal_status SQL = %d %+v", code, sr)
	}

	// One pending proposal at a time.
	if w := call(t, h, http.MethodPost, "/api/devbox/proposals", `{}`, sameOriginFetch); w.Code != http.StatusConflict {
		t.Fatalf("second propose = %d %s, want 409", w.Code, w.Body.String())
	}

	// Approve answers while Create is still running.
	release := make(chan struct{})
	fake.SetCreateHook(func(context.Context, devbox.CreateReq) error { <-release; return nil })
	w = call(t, h, http.MethodPost, "/api/devbox/proposals/"+prop.ProposalID+"/approve", `{}`, sameOriginFetch)
	close(release)
	if w.Code != http.StatusOK {
		t.Fatalf("approve = %d %s, want 200", w.Code, w.Body.String())
	}
	var appr approveDevboxProposalResponse
	if err := json.Unmarshal(w.Body.Bytes(), &appr); err != nil {
		t.Fatal(err)
	}
	if appr.State != "provisioning" || appr.DevboxID == "" {
		t.Fatalf("approve response = %+v", appr)
	}
	det.Wait()
	code, sr = sqlPost(t, h, q(`SELECT devbox_state, (SELECT provider_instance_id FROM devbox_instances WHERE id = devbox_id) FROM devbox_proposal_status WHERE id = '`+prop.ProposalID+`'`))
	if code != http.StatusOK || len(sr.Rows) != 1 || sr.Rows[0][0] != "provisioning" || sr.Rows[0][1] == "" {
		t.Fatalf("after Create: %d %+v", code, sr)
	}

	// A box running: the active-box limit.
	if w := call(t, h, http.MethodPost, "/api/devbox/proposals", `{}`, sameOriginFetch); w.Code != http.StatusConflict ||
		!strings.Contains(w.Body.String(), "maximum active") {
		t.Fatalf("propose with a box running = %d %s, want 409", w.Code, w.Body.String())
	}
}

func TestDevboxProposeUnconfigured(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v")
	if w := call(t, h, http.MethodPost, "/api/devbox/proposals", `{}`, sameOriginFetch); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("propose without devboxes = %d %s, want 503", w.Code, w.Body.String())
	}
}

func TestBurstRehomingMovesUnlaunchedQueuedRunsOntoReadyDevbox(t *testing.T) {
	t.Parallel()
	f := newPlacementFleet(t)

	// Fill host-a and host-b so runs on host-a queue.
	f.load(t, "host-a", 97, 0.5)
	f.load(t, "host-b", 97, 0.5)

	allowOnBoxes(t, f.d, f.wf, "host-a", "/w/app")
	run1 := startRun(t, f.h, f.wf, "burst candidate")
	if s := runField(t, f.h, run1, "status"); s != "queued" {
		t.Fatalf("run1 status = %v, want queued", s)
	}

	var accountID int64
	if err := f.d.Owner.QueryRow(context.Background(), `SELECT account_id FROM host_keys WHERE host = 'host-a'`).Scan(&accountID); err != nil {
		t.Fatal(err)
	}

	// 1. A ready devbox WITHOUT /w/app must NOT receive run1.
	otherDevbox := sendReport(t, f.h, hostReport("devbox-norepo", "/w/other"))
	if _, err := f.d.Owner.Exec(context.Background(), `UPDATE hosts SET ephemeral = true WHERE name = 'devbox-norepo'`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.Owner.Exec(context.Background(), `INSERT INTO devbox_instances
		(account_id, host_name, provider, state, hourly_usd, created_at, ready_at, hard_expires_at)
		VALUES ($1, 'devbox-norepo', 'hetzner_auction', 'ready', 0.18, $2, $2, $3)`,
		accountID, f.clock.Now(), f.clock.Now().Add(8*time.Hour)); err != nil {
		t.Fatal(err)
	}
	hostMinute(t, otherDevbox, f.clock.Now().Add(-time.Minute), 5, 0.1)
	if host, _ := runHost(t, f.h, run1); host != "host-a" {
		t.Fatalf("run1 moved to %s without /w/app, want host-a", host)
	}

	// 2. A devbox WITH /w/app that is still 'provisioning' must NOT receive run1.
	burst := sendReport(t, f.h, hostReport("devbox-ready-1", "/w/app"))
	if _, err := f.d.Owner.Exec(context.Background(), `UPDATE hosts SET ephemeral = true WHERE name = 'devbox-ready-1'`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.Owner.Exec(context.Background(), `INSERT INTO devbox_instances
		(account_id, host_name, provider, state, hourly_usd, created_at, hard_expires_at)
		VALUES ($1, 'devbox-ready-1', 'hetzner_auction', 'provisioning', 0.18, $2, $3)`,
		accountID, f.clock.Now(), f.clock.Now().Add(8*time.Hour)); err != nil {
		t.Fatal(err)
	}
	hostMinute(t, burst, f.clock.Now().Add(-time.Minute), 5, 0.1)
	if host, _ := runHost(t, f.h, run1); host != "host-a" {
		t.Fatalf("run1 moved to provisioning devbox %s, want host-a", host)
	}

	// 3. Once devbox-ready-1 transitions to 'ready', the very next queue pass immediately re-homes
	// run1 (without waiting 30m for ReplaceAfter) and starts it on devbox-ready-1.
	if _, err := f.d.Owner.Exec(context.Background(), `UPDATE devbox_instances SET state = 'ready', ready_at = $1 WHERE host_name = 'devbox-ready-1'`, f.clock.Now()); err != nil {
		t.Fatal(err)
	}
	f.clock.Add(time.Minute)
	f.load(t, "host-a", 97, 0.5)                   // keep host-a fresh & full
	allowOnBoxes(t, f.d, f.wf, "host-a", "/w/app") // the new report has no origin
	rep := hostReport("devbox-ready-1", "/w/app")
	if ack := burst.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	hostMinute(t, burst, f.clock.Now().Add(-time.Minute), 5, 0.1)

	if host, chosen := runHost(t, f.h, run1); host != "devbox-ready-1" || !chosen {
		t.Fatalf("run1 on %s (chosen %v), want devbox-ready-1", host, chosen)
	}
	if s := runField(t, f.h, run1, "status"); s == "queued" {
		t.Fatalf("run1 still queued after re-homing to ready devbox: %v", runField(t, f.h, run1, "queue_reason"))
	}
	if cmd := burst.command(); cmd.Kind != hostclient.CreateWorkspaceKind {
		t.Fatalf("devbox-ready-1 got command %s, want create_workspace", cmd.Kind)
	}
	moves := f.moves(t, run1)
	if len(moves) != 1 || moves[0][0] != "host-a" || moves[0][1] != "devbox-ready-1" || moves[0][2] != "burst" {
		t.Fatalf("workflow_run_host_moves = %+v, want [[host-a devbox-ready-1 burst]]", moves)
	}

	// 4. A draining devbox must NOT receive new queued runs.
	if _, err := f.d.Owner.Exec(context.Background(), `UPDATE hosts SET lifecycle = 'draining' WHERE name = 'devbox-ready-1'`); err != nil {
		t.Fatal(err)
	}
	run2 := startRun(t, f.h, f.wf, "should stay queued while draining")
	f.clock.Add(time.Minute)
	f.load(t, "host-a", 97, 0.5)
	allowOnBoxes(t, f.d, f.wf, "host-a", "/w/app") // the new report has no origin
	hostMinute(t, burst, f.clock.Now().Add(-time.Minute), 5, 0.1)
	if host, _ := runHost(t, f.h, run2); host != "host-a" {
		t.Fatalf("run2 moved to draining devbox %s, want host-a", host)
	}
}
