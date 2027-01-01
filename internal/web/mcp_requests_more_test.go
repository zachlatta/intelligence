package web

import (
	"encoding/json"
	"maps"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/runcreds"
	"github.com/zachlatta/intelligence/internal/schedule"
	"github.com/zachlatta/intelligence/internal/web/webtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

func pendingInput(t *testing.T, h *testServer) string {
	t.Helper()
	s, err := h.srv.wf.CreateStandingInput(t.Context(), h.acct.ID, workflow.StandingInputRequest{Text: "Read the guide.\nUse the second example.", Repo: "/w/library", Expires: "4h"}, "host:example:helper", false)
	if err != nil {
		t.Fatal(err)
	}
	return s.ID
}

func TestStandingInputCard(t *testing.T) {
	t.Parallel()
	h := rentalServer(t, "https://example.test")
	id := pendingInput(t, h)
	p := openRequest(t, h, "show_standing_input", id, false)
	p.refuseForeign(t, h, id, "withdraw")
	for _, part := range []string{"/w/library", "Read the guide.\nUse the second example.", "host:example:helper", "Expires"} {
		if !strings.Contains(p.html, part) {
			t.Errorf("missing %s", part)
		}
	}
	ownerExec(t, h.d, "UPDATE workflow_standing_inputs SET text='Read a different guide' WHERE id=$1", id)
	p.post(t, h, "approve", 409)
	p.post(t, h, "withdraw", 409)
	p = openRequest(t, h, "show_standing_input", id, false)
	p.post(t, h, "approve", 303)
	p.post(t, h, "withdraw", 409)
	id = pendingInput(t, h)
	p = openRequest(t, h, "show_standing_input", id, true)
	p.post(t, h, "withdraw", 303)
	p.post(t, h, "withdraw", 403)
	id = pendingInput(t, h)
	p = openRequest(t, h, "show_standing_input", id, false)
	ownerExec(t, h.d, "UPDATE workflow_standing_inputs SET created_at=now()-interval '1 day',expires_at=now()-interval '1 hour' WHERE id=$1", id)
	p.post(t, h, "approve", 409)
	p.post(t, h, "withdraw", 409)
	assertSurfaces(t, h, "standing_input")
}

func TestRunAccessCard(t *testing.T) {
	t.Parallel()
	h := rentalServer(t, "https://example.test")
	f := webtest.SeedRunAccess(t, h, h.d)
	ownerExec(t, h.d, `UPDATE secret_catalog SET vault_item_id='private-fixture-value' WHERE name='example/STATUS_API_KEY'`)
	p := openRequest(t, h, "show_run_access", f.ProxyApproval, false)
	p.refuseForeign(t, h, f.ProxyApproval, "deny")
	for _, word := range []string{"example/STATUS_API_KEY", "one use", f.Live, "exec_env", "workflow"} {
		if !strings.Contains(p.html, word) {
			t.Errorf("missing %s", word)
		}
	}
	ownerExec(t, h.d, `UPDATE secret_approvals SET why='Check another item' WHERE id=$1`, f.ProxyApproval)
	p.post(t, h, "approve", 409)
	p.post(t, h, "deny", 409)
	p = openRequest(t, h, "show_run_access", f.ProxyApproval, false)
	ownerExec(t, h.d, `UPDATE secret_catalog SET name='example/OTHER_KEY' WHERE name='example/STATUS_API_KEY'`)
	p.post(t, h, "approve", 409)
	p = openRequest(t, h, "show_run_access", f.ProxyApproval, false)
	ownerExec(t, h.d, `UPDATE secret_grants SET revoked_at=now(),revoked_by='reviewer' WHERE delivery='exec_env'`)
	p.post(t, h, "approve", 409)
	p = openRequest(t, h, "show_run_access", f.ProxyApproval, false)
	p.post(t, h, "deny", 303)
	p.post(t, h, "approve", 409)
	p = openRequest(t, h, "show_run_access", f.PDWApproval, true)
	if !strings.Contains(p.html, "PDW") || !strings.Contains(p.html, "read-only") {
		t.Fatal("PDW scope missing")
	}
	p.post(t, h, "approve", 303)
	p.post(t, h, "approve", 403)
	assertSurfaces(t, h, "run_access")
}

func TestRunAccessCardEndsWithRun(t *testing.T) {
	t.Parallel()
	h := rentalServer(t, "https://example.test")
	f := webtest.SeedRunAccess(t, h, h.d)
	p := openRequest(t, h, "show_run_access", f.PDWApproval, false)
	ownerExec(t, h.d, "UPDATE workflow_runs SET status='succeeded',finished_at=now() WHERE id=$1", f.Live)
	p.post(t, h, "approve", 409)
	p.post(t, h, "deny", 409)
}

func hostReview(t *testing.T, h *testServer, wf, name string) string {
	t.Helper()
	f := machineFixture{h, h.d, wf, map[string]string{"Authorization": "Bearer " + keyOf(t, h, "host-1")}}
	id := f.approved(t, name)
	f.ask(t, id, `{"host":"auto","why":"Choose a free machine"}`)
	return id
}

func TestScheduleCardClockExpiry(t *testing.T) {
	t.Parallel()
	h := rentalServer(t, "https://example.test")
	sendReport(t, h, wfReport())
	f := machineFixture{h, h.d, scheduleWorkflow(t, h), map[string]string{"Authorization": "Bearer " + keyOf(t, h, "host-1")}}
	id := hostReview(t, h, f.wf, "Review the archive")
	f.ask(t, id, `{"provider":"claude","model":"claude-opus-5-5"}`)
	expires := h.srv.cfg.Now().Add(time.Minute).Truncate(time.Microsecond)
	ownerExec(t, h.d, "UPDATE workflow_schedules SET expires_at=$2 WHERE id=$1", id, expires)
	p := openRequest(t, h, "show_schedule", id, false)
	// Advance both clocks without writing the row or changing the signed version.
	h.srv.cfg.Now = func() time.Time { return expires }
	h.srv.schedules.Now = h.srv.cfg.Now
	r := httptest.NewRequest("GET", "/", nil)
	result, address, err := h.srv.mcpShowSchedule(r, h.acct.ID, id)
	if err != nil || result["needsApproval"] != false || address != "" || result["embedURL"] != nil {
		t.Error("expired schedule advertised a decision")
	}
	page := call(t, anon(h), "GET", "/embed/workflow-schedules/"+id+"?"+p.fields.Encode(), "", nil)
	if page.Code != 200 || strings.Contains(page.Body.String(), "data-action=") || !strings.Contains(page.Body.String(), "expired") {
		t.Error("the open panel should explain expiry without actions")
	}
	for _, action := range []string{"keep-host", "approve-host", "keep-model", "approve"} {
		p.post(t, h, action, 409)
	}
	sc, err := schedule.Load(t.Context(), h.d.Owner, id)
	if err != nil || sc.PendingModel == nil || sc.PendingHost == nil {
		t.Fatal("expiry changed a pending decision")
	}
}

func TestScheduleResumeDecisionCounts(t *testing.T) {
	t.Parallel()
	h := rentalServer(t, "https://example.test")
	sendReport(t, h, wfReport())
	wf := scheduleWorkflow(t, h)
	asHost := map[string]string{"Authorization": "Bearer " + keyOf(t, h, "host-1")}
	code, _, id := createSchedule(t, anon(h), asHost, `{"workflowId":"`+wf+`","name":"Read reports","input":"Read","every":"2h","paused":true}`)
	if code != 201 {
		t.Fatal("create paused schedule")
	}
	post := func(action, body string) {
		t.Helper()
		if rec := call(t, h, "POST", "/api/workflow-schedules/"+id+"/"+action, body, sameOriginFetch); rec.Code != 204 {
			t.Fatalf("%s: %d", action, rec.Code)
		}
	}
	check := func() {
		t.Helper()
		code, res := sqlPost(t, h, q(countsSQL))
		if code != 200 || len(res.Rows) != 1 || res.Rows[0][0] != "schedule" || res.Rows[0][1] != "web" || res.Rows[0][2] != float64(1) {
			t.Error("only the first resume should count as a web approval")
		}
	}
	post("resume", versionBody(shownVersion(t, h, id, "resume")))
	check()
	post("pause", "{}")
	post("resume", "{}")
	check()
}

// An approved action records both a proposal event and a schedule audit entry.
// Only the proposal is a decision, even when deleting a pending schedule.
func TestScheduleActionDecisionCounts(t *testing.T) {
	t.Parallel()
	for _, action := range scheduleActions {
		t.Run(action, func(t *testing.T) {
			t.Parallel()
			f := actionFixture(t, action)
			if action == "delete" {
				wf := needsValue[string](t, f.d, "SELECT workflow_id::text FROM workflow_schedules WHERE id=$1", f.ids[0])
				code, _, id := createSchedule(t, anon(f.h), hostJSON(f.key), `{"workflowId":"`+wf+`","name":"Review inventory","input":"Read","every":"2h","paused":true}`)
				if code != 201 {
					t.Fatal("create pending schedule")
				}
				f.ids[0] = id
			}
			id := f.actionID(action)
			_, key := mintMCP(t, f.h)
			var p proposedAnswer
			result := mcpOK(t, f.h, key, "show_proposal", map[string]any{"id": id})
			if json.Unmarshal([]byte(result), &p) != nil {
				t.Fatal("invalid schedule action result")
			}
			panel, err := url.Parse(p.EmbedURL)
			if err != nil || panel.Query().Get("token") == "" {
				t.Fatal("missing schedule action panel")
			}
			form := url.Values{"token": {panel.Query().Get("token")}, "revision": {"1"}, "password": {testPassword}}
			headers := map[string]string{"Sec-Fetch-Site": "same-origin", "Content-Type": "application/x-www-form-urlencoded"}
			if r := call(t, anon(f.h), "POST", "/embed/form/workflow-proposals/"+id+"/approve", form.Encode(), headers); r.Code != 303 {
				t.Fatalf("approve action: %d", r.Code)
			}
			f.wantStatus(id, "applied")
			if action == "resume" || action == "delete" {
				field, want := "granted_approval", "false"
				if action == "delete" {
					field, want = "waiting", "true"
				}
				if !needsValue[bool](t, f.d, `SELECT EXISTS (SELECT FROM audit WHERE action=$1 AND data->>'proposal_id'=$2 AND data->>$3::text=$4)`, "workflow_schedule."+action, id, field, want) {
					t.Errorf("missing %s=%s on proposal audit", field, want)
				}
			}
			code, res := sqlPost(t, f.h, q(countsSQL))
			if code != 200 || len(res.Rows) != 1 || res.Rows[0][0] != "schedule_"+action || res.Rows[0][1] != "mcp_card" || res.Rows[0][2] != float64(1) {
				t.Error("expected exactly one schedule action decision from the card")
			}
		})
	}
}

func TestRunAccessCardApplicablePolicy(t *testing.T) {
	t.Parallel()
	h := rentalServer(t, "https://example.test")
	f := webtest.SeedRunAccess(t, h, h.d)
	ownerExec(t, h.d, "UPDATE secret_requests SET access=NULL WHERE run_id=$1 AND name='pdw'", f.Live)
	ownerExec(t, h.d, `UPDATE secret_grants SET revoked_at=now(), revoked_by='reviewer'
 WHERE catalog_id=(SELECT catalog_id FROM secret_approvals WHERE id=$1)`, f.PDWApproval)
	grant := func(kind, principal, access string) {
		t.Helper()
		ownerExec(t, h.d, `INSERT INTO secret_grants(account_id,catalog_id,principal_kind,principal,access,granted_by,granted_at)
 SELECT a.account_id,a.catalog_id,$2,$3,$4,'reviewer',r.created_at-interval '1 minute'
 FROM secret_approvals a JOIN workflow_runs r ON r.id=a.run_id WHERE a.id=$1`, f.PDWApproval, kind, principal, access)
	}
	grant("repo", "example/elsewhere", "write")
	p := openRequest(t, h, "show_run_access", f.PDWApproval, false)
	if !strings.Contains(p.html, "No matching live grant") || strings.Contains(p.html, "may read and write") {
		t.Error("an unrelated repository cannot supply access")
	}
	grant("v2_workflows", "all", "read")
	var wf string
	if err := h.d.Owner.QueryRow(t.Context(), "SELECT workflow_id::text FROM workflow_runs WHERE id=$1", f.Live).Scan(&wf); err != nil {
		t.Fatal(err)
	}
	grant("workflow", wf, "write")
	p = openRequest(t, h, "show_run_access", f.PDWApproval, false)
	if !strings.Contains(p.html, "may read and write") {
		t.Error("expected the specific workflow grant")
	}
	ownerExec(t, h.d, "UPDATE secret_grants SET revoked_at=now(),revoked_by='reviewer' WHERE principal_kind='workflow' AND principal=$1", wf)
	p.post(t, h, "approve", 409)
	p = openRequest(t, h, "show_run_access", f.PDWApproval, false)
	if !strings.Contains(p.html, "read-only") || !strings.Contains(p.html, "gateway proxy") || strings.Contains(p.html, "may read and write") {
		t.Error("expected standing read after revocation")
	}
	ownerExec(t, h.d, "UPDATE secret_grants SET revoked_at=now(),revoked_by='reviewer' WHERE principal_kind='v2_workflows'")
	p.post(t, h, "approve", 409)
	p = openRequest(t, h, "show_run_access", f.PDWApproval, false)
	if !strings.Contains(p.html, "No matching live grant") || strings.Contains(p.html, "may read and write") {
		t.Error("missing grant was described as permission")
	}
}

func TestScheduleHostCard(t *testing.T) {
	t.Parallel()
	h := rentalServer(t, "https://example.test")
	sendReport(t, h, wfReport())
	wf := scheduleWorkflow(t, h)
	id := hostReview(t, h, wf, "Morning report")
	p := openRequest(t, h, "show_schedule", id, false)
	if !strings.Contains(p.html, "Choose a free machine") {
		t.Fatal("reason missing")
	}
	p.refuseForeign(t, h, id, "keep-host")
	legacy := p
	legacy.fields = maps.Clone(p.fields)
	legacy.fields.Set("token", h.srv.signEmbedToken(embedScopeSchedule, h.acct.ID, id))
	legacy.post(t, h, "approve-host", 401)
	ownerExec(t, h.d, `UPDATE workflow_schedules SET pending_host=pending_host || '{"why":"More space"}'::jsonb WHERE id=$1`, id)
	p.post(t, h, "approve-host", 409)
	p.post(t, h, "keep-host", 409)
	p = openRequest(t, h, "show_schedule", id, false)
	p.post(t, h, "approve-host", 303)
	p.post(t, h, "keep-host", 409)
	s, err := schedule.Load(t.Context(), h.d.Owner, id)
	if err != nil || s.Host != "auto" || s.PendingHost != nil {
		t.Fatal("host approval did not apply")
	}
	id = hostReview(t, h, wf, "Evening report")
	p = openRequest(t, h, "show_schedule", id, true)
	p.post(t, h, "keep-host", 303)
	p.post(t, h, "keep-host", 403)
	assertSurfaces(t, h, "schedule_host")
	id = hostReview(t, h, wf, "Closing report")
	p = openRequest(t, h, "show_schedule", id, false)
	ownerExec(t, h.d, `UPDATE workflow_schedules SET expires_at=now()-interval '1 minute' WHERE id=$1`, id)
	p.post(t, h, "approve-host", 409)
	p.post(t, h, "keep-host", 409)
}

const countsSQL = `SELECT kind, surface, count(*) AS decisions
FROM approval_decisions
WHERE decided_at >= now() - interval '30 days'
GROUP BY kind, surface
ORDER BY kind, surface`

func assertSurfaces(t *testing.T, h *testServer, kind string) {
	t.Helper()
	code, res := sqlPost(t, h, q(countsSQL))
	got := map[any]any{}
	for _, r := range res.Rows {
		if r[0] == kind {
			got[r[1]] = r[2]
		}
	}
	if code != 200 || got["bots_chat"] != float64(1) || got["mcp_card"] != float64(1) {
		t.Errorf("missing %s decision surfaces %d %v", kind, code, got)
	}
}

func TestApprovalDecisionCounts(t *testing.T) {
	t.Parallel()
	h := rentalServer(t, "https://example.test")
	_, token := mintMCP(t, h)
	_, r := botWithRoutine(t, h, "library")
	change := fileMCP(t, h, token, map[string]any{"operation": "bot_routine_update", "botSlug": "library", "routineId": r.ID, "summary": "Adjust timing", "routine": map[string]any{"every": "7h"}})
	mustDecide(t, h, change.ID, "reject")
	modelsForTest(t, h)
	group := fileMCP(t, h, token, map[string]any{"operation": "model_group_create", "summary": "Choose a reader", "modelGroup": map[string]any{"name": "Reading", "members": []any{map[string]any{"provider": "claude", "model": "claude-opus-5-5", "thinking": "high", "login": "one", "longWindow": "7d"}}}})
	mustDecide(t, h, group.ID, "approve")
	code, res := sqlPost(t, h, q(countsSQL))
	if code != 200 || len(res.Rows) != 2 || res.Rows[0][0] != "bot_routine_update" || res.Rows[1][0] != "model_group_create" {
		t.Fatalf("missing proposal decisions (%d) %v", code, res.Rows)
	}
	for _, row := range res.Rows {
		if row[1] != "web" || row[2] != float64(1) {
			t.Fatal("unexpected decision count")
		}
	}
	dbtest.EditAudit(t, h.d.Owner, `UPDATE audit SET at=now()-interval '31 days' WHERE action LIKE 'request.%' AND request_id=$1`, change.ID)
	code, res = sqlPost(t, h, q(countsSQL))
	if code != 200 || len(res.Rows) != 1 || res.Rows[0][0] != "model_group_create" {
		t.Fatal("expected only recent decisions")
	}
}
func TestScheduleHostAndModelCard(t *testing.T) {
	t.Parallel()
	h := rentalServer(t, "https://example.test")
	sendReport(t, h, wfReport())
	f := machineFixture{h, h.d, scheduleWorkflow(t, h), map[string]string{"Authorization": "Bearer " + keyOf(t, h, "host-1")}}
	for _, first := range []string{"keep-model", "approve-host"} {
		id := hostReview(t, h, f.wf, "Choose "+first)
		f.ask(t, id, `{"provider":"claude","model":"claude-opus-5-5"}`)
		p := openRequest(t, h, "show_schedule", id, false)
		for _, action := range []string{"approve-host", "keep-host", "approve", "keep-model"} {
			if !strings.Contains(p.html, `data-action="`+action+`"`) {
				t.Fatalf("missing %s", action)
			}
		}
		p.post(t, h, first, 303)
		p.post(t, h, first, 409)
		sc, err := schedule.Load(t.Context(), h.d.Owner, id)
		if err != nil || (sc.PendingModel != nil) != (first == "approve-host") || (sc.PendingHost != nil) != (first == "keep-model") {
			t.Fatal("the other decision must still wait")
		}
		if sc.PendingHost != nil {
			p = openRequest(t, h, "show_schedule", id, false)
			p.post(t, h, "approve-host", 303)
		} else {
			_, key := mintMCP(t, h)
			got := mcpOK(t, h, key, "show_schedule", map[string]any{"id": id})
			if !strings.Contains(got, "embedURL") {
				t.Fatal("expected ordinary model panel")
			}
		}
	}
}
func TestOwnerCardCredentialRefusals(t *testing.T) {
	t.Parallel()
	h := rentalServer(t, "https://example.test")
	f := webtest.SeedRunAccess(t, h, h.d)
	var wf string
	if err := h.d.Owner.QueryRow(t.Context(), "SELECT workflow_id::text FROM workflow_runs WHERE id=$1", f.Live).Scan(&wf); err != nil {
		t.Fatal(err)
	}
	key := keyOf(t, h, "host-1")
	_, agent := issueAgentToken(t, h, key, `{"scope":"all","actions":["approve"],"ttl":"1h","reason":"Inspect requests"}`)
	_, turn := startedBotTurn(t, h, "helper")
	session := grantBotSession(t, h, key, turn, `{"op":"request","scope":"all","actions":["proposal-reject"],"ttl":"1d","reason":"Review changes"}`)
	root, _, err := (&runcreds.Store{DB: h.d.Owner}).Mint(t.Context(), runcreds.MintRequest{AccountID: h.acct.ID, Host: "host-1", Owner: runcreds.Owner{RunID: f.Live}, ContainerID: "ir-sample", Generation: 1})
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct{ tool, id, approve, no string }{
		{"show_devbox", rental(t, h), "approve", "deny"},
		{"show_run_access", f.PDWApproval, "approve", "deny"},
		{"show_standing_input", pendingInput(t, h), "approve", "withdraw"},
		{"show_schedule", hostReview(t, h, wf, "Daily"), "approve-host", "keep-host"},
	}
	rows := graphRows(t, h, ownerInputRequestsSQL)
	if len(rows) != 4 {
		t.Fatalf("expected rental, input and two access requests, got %d", len(rows))
	}
	for _, tc := range cases {
		p := openRequest(t, h, tc.tool, tc.id, false)
		for _, action := range []string{tc.approve, tc.no} {
			for _, cred := range []string{key, agent, session, root.Reveal()} {
				headers := maps.Clone(framedForm)
				headers["Authorization"] = "Bearer " + cred
				w := call(t, anon(h), "POST", p.path+action, p.fields.Encode(), headers, h.cookie)
				if w.Code != 401 || strings.Contains(w.Body.String(), cred) || strings.Contains(w.Body.String(), p.fields.Get("token")) {
					t.Fatalf("%s %s bad credential refusal (%d)", tc.tool, action, w.Code)
				}
			}
		}
	}
}
