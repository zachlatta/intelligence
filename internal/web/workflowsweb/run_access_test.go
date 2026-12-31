package workflowsweb

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/secretbroker"
)

// The Access panel is a V2 run's: its page has the panel's mount, with the run it is for, while a
// V1 run's page and an embedded run page have none.
func TestRunAccessPanelIsOnV2RunPagesOnly(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	f := seedRunAccess(t, h, d)
	page := func(path string) string {
		t.Helper()
		rec := call(t, h, http.MethodGet, path, "", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d", path, rec.Code)
		}
		return rec.Body.String()
	}
	live := page("/workflow-runs/" + f.Live)
	for _, want := range []string{`id="run-access"`, `data-run-access="` + f.Live + `"`, `data-run-ended="false"`} {
		if !strings.Contains(live, want) {
			t.Fatalf("V2 run page lacks %q", want)
		}
	}
	// The mount sits outside the sections the page swaps on refresh, so the panel keeps its state.
	main := strings.Index(live, `class="run-main"`)
	side := strings.Index(live, `id="run-side"`)
	if at := strings.Index(live, `id="run-access"`); at < main || at > side || strings.Contains(live[strings.Index(live, `<div id="ask">`):at], `id="run-access"`) {
		t.Fatalf("run-access is not in run-main outside #ask")
	}
	if ended := page("/workflow-runs/" + f.Ended); !strings.Contains(ended, `data-run-ended="true"`) {
		t.Fatal("an ended V2 run's panel does not say it ended")
	}
	if v1 := page("/workflow-runs/" + f.V1); strings.Contains(v1, "run-access") {
		t.Fatal("a V1 run page shows the Access panel")
	}
	if embed := page("/workflow-runs/" + f.Live + "?embed=1"); strings.Contains(embed, "run-access") {
		t.Fatal("an embedded run page shows the Access panel")
	}
}

// What the panel reads, it reads through /api/sql: each approval of the run with what was
// requested (access, delivery, source) beside the approval's own state, and the run's runtime.
// Another account reads none of it.
func TestRunAccessReadsThroughSQL(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	f := seedRunAccess(t, h, d)
	got := sqlQuery(t, h, `SELECT catalog_name, scope, requested_access, requested_delivery, request_source, run_runtime, effective_status, actionable
		FROM secret_approval_status WHERE id = '`+f.PDWApproval+`'`)
	if !strings.Contains(got, `["pdw","per_run","read","proxy","workflow","container","pending",true]`) {
		t.Fatalf("PDW approval as the panel reads it: %s", got)
	}
	got = sqlQuery(t, h, `SELECT catalog_name, scope, requested_access, requested_delivery, effective_status FROM secret_approval_status WHERE id = '`+f.ProxyApproval+`'`)
	if !strings.Contains(got, `["example/STATUS_API_KEY","per_use",null,"proxy","pending"]`) {
		t.Fatalf("proxy approval as the panel reads it: %s", got)
	}
	// What the live grants allow, beside what was asked: the run asked PDW for read-only (so it is,
	// whatever the grant), and the proxy secret as a proxy, while one grant pins exec_env.
	got = sqlQuery(t, h, `SELECT live_grants, grant_accesses, possible_deliveries FROM secret_approval_status WHERE id = '`+f.PDWApproval+`'`)
	if !strings.Contains(got, `[1,["write"],["proxy"]]`) {
		t.Fatalf("PDW approval's grants: %s", got)
	}
	got = sqlQuery(t, h, `SELECT live_grants, possible_deliveries FROM secret_approval_status WHERE id = '`+f.ProxyApproval+`'`)
	if !strings.Contains(got, `[2,["exec_env","proxy"]]`) {
		t.Fatalf("proxy approval's possible deliveries: %s", got)
	}
	// A request that does not ask for read-only: the grant decides, and it allows write.
	if _, err := d.Owner.Exec(t.Context(), `UPDATE secret_requests SET access = NULL WHERE run_id = $1 AND name = 'pdw'`, f.Live); err != nil {
		t.Fatal(err)
	}
	got = sqlQuery(t, h, `SELECT requested_access, grant_accesses FROM secret_approval_status WHERE id = '`+f.PDWApproval+`'`)
	if !strings.Contains(got, `[null,["write"]]`) {
		t.Fatalf("PDW approval with no access asked: %s", got)
	}
	got = sqlQuery(t, h, `SELECT effective_status, actionable FROM secret_approval_status WHERE id = '`+f.EndedApproval+`'`)
	if !strings.Contains(got, `["run_ended",false]`) {
		t.Fatalf("ended run's approval: %s", got)
	}
	got = sqlQuery(t, h, `SELECT id::text, state, revoke_reason FROM ssh_grant_status WHERE run_id = '`+f.Ended+`'`)
	if !strings.Contains(got, `"revoked","run_ended"`) {
		t.Fatalf("ended run's grant: %s", got)
	}
	got = sqlQuery(t, h, `SELECT state FROM ssh_grant_status WHERE id = '`+f.ExpiredGrant+`'`)
	if !strings.Contains(got, `"expired"`) {
		t.Fatalf("expired grant: %s", got)
	}

	headers, _, _ := otherAccount(t, h, d)
	for _, rel := range []string{"secret_approval_status", "ssh_grant_status", "ssh_targets", "ssh_sessions", "secret_requests"} {
		rec := call(t, anon(h), http.MethodPost, "/api/sql", q(`SELECT count(*) FROM `+rel), headers)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"rows":[[0]]`) {
			t.Fatalf("another account reads %s: %d %s", rel, rec.Code, rec.Body)
		}
	}
}

// The panel's actions are the existing owner-only routes. Two decisions of one approval at once
// (two tabs) decide it once; a stale decision, one of an ended run, a grant to an ended or V1 run,
// a second revocation, another account's, a host key's, a signed-out and a cross-site request all
// change nothing, and no refusal repeats the command it was given.
func TestRunAccessConcurrentAndStaleActions(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	f := seedRunAccess(t, h, d)
	ctx := t.Context()

	var wg sync.WaitGroup
	codes := make([]int, 6)
	for i := range codes {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			verb := "approve"
			if i%2 == 1 {
				verb = "deny"
			}
			codes[i] = call(t, h, http.MethodPost, "/api/secret-approvals/"+f.PDWApproval+"/"+verb, "{}", sameOriginFetch).Code
		}(i)
	}
	wg.Wait()
	ok := 0
	for _, c := range codes {
		switch c {
		case http.StatusNoContent:
			ok++
		case http.StatusNotFound:
		default:
			t.Fatalf("concurrent decision answered %d", c)
		}
	}
	if ok != 1 {
		t.Fatalf("%d concurrent decisions took effect, want 1 (%v)", ok, codes)
	}
	// A tab still showing it as waiting: the decision is stale.
	if rec := call(t, h, http.MethodPost, "/api/secret-approvals/"+f.PDWApproval+"/approve", "{}", sameOriginFetch); rec.Code != http.StatusNotFound {
		t.Fatalf("stale decision = %d", rec.Code)
	}
	// An ended run's approval is no decision.
	if rec := call(t, h, http.MethodPost, "/api/secret-approvals/"+f.EndedApproval+"/approve", "{}", sameOriginFetch); rec.Code != http.StatusConflict {
		t.Fatalf("ended run's approval = %d", rec.Code)
	}

	const command = "printf synthetic-marker-7f3a"
	exp := time.Now().Add(20 * time.Minute).UTC().Format(time.RFC3339)
	grant := func(run, cmd string) string {
		return `{"run_id":"` + run + `","target":"web-1","command":"` + cmd + `","reason":"","expires_at":"` + exp + `"}`
	}
	for name, tc := range map[string]struct {
		body string
		hdr  map[string]string
		want int
	}{
		"ended run":     {grant(f.Ended, command), sameOriginFetch, http.StatusBadRequest},
		"V1 run":        {grant(f.V1, command), sameOriginFetch, http.StatusBadRequest},
		"removed":       {strings.Replace(grant(f.Live, command), "web-1", "old-db", 1), sameOriginFetch, http.StatusNotFound},
		"cross-site":    {grant(f.Live, command), map[string]string{"Sec-Fetch-Site": "cross-site"}, http.StatusForbidden},
		"too long":      {strings.Replace(grant(f.Live, command), exp, time.Now().Add(25*time.Hour).UTC().Format(time.RFC3339), 1), sameOriginFetch, http.StatusBadRequest},
		"a credential":  {grant(f.Live, "deploy --token igt_"+strings.Repeat("A", 43)), sameOriginFetch, http.StatusBadRequest},
		"signed out":    {grant(f.Live, command), nil, http.StatusUnauthorized},
		"unknown field": {strings.Replace(grant(f.Live, command), `"reason"`, `"private_key":"x","reason"`, 1), sameOriginFetch, http.StatusBadRequest},
	} {
		hh := h
		if name == "signed out" {
			hh = anon(h)
		}
		rec := call(t, hh, http.MethodPost, "/api/ssh-grants", tc.body, tc.hdr)
		if rec.Code != tc.want {
			t.Fatalf("%s: %d %s, want %d", name, rec.Code, rec.Body, tc.want)
		}
		if body := rec.Body.String(); strings.Contains(body, "synthetic-marker") || strings.Contains(body, "igt_") {
			t.Fatalf("%s: the refusal repeats the command: %s", name, body)
		}
	}
	headers, hostKey, _ := otherAccount(t, h, d)
	if rec := call(t, anon(h), http.MethodPost, "/api/ssh-grants", grant(f.Live, command), headers); rec.Code != http.StatusNotFound {
		t.Fatalf("another account grants: %d", rec.Code)
	}
	if rec := call(t, anon(h), http.MethodPost, "/api/ssh-grants", grant(f.Live, command), map[string]string{"Authorization": "Bearer " + hostKey}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("a host key grants: %d", rec.Code)
	}
	if rec := call(t, anon(h), http.MethodPost, "/api/secret-approvals/"+f.ProxyApproval+"/approve", "{}", headers); rec.Code != http.StatusNotFound {
		t.Fatalf("another account decides: %d", rec.Code)
	}

	// A target removed and replaced under its name while the owner reviews a grant: the grant
	// names the target it reviewed by id, so it cannot reach the new machine.
	if rec := call(t, h, http.MethodDelete, "/api/ssh-targets/"+f.Target, "", sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("remove target: %d %s", rec.Code, rec.Body)
	}
	replacementKey, replacementFingerprint := synthHostKey(t)
	replacementTarget := secretbroker.SSHTarget{Name: "web-1", Address: "web-2.example.com", Login: "ops", HostKeys: []string{replacementKey}}
	replacement := sshTargetBodyOf(t, replacementTarget, true, reviewDigest(t, replacementTarget), replacementFingerprint)
	rec := call(t, h, http.MethodPost, "/api/ssh-targets", replacement, sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("replace target: %d %s", rec.Code, rec.Body)
	}
	var newTarget struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &newTarget)
	withID := func(id string) string {
		return strings.Replace(grant(f.Live, command), `"target":"web-1"`, `"target":"web-1","target_id":"`+id+`"`, 1)
	}
	if rec := call(t, h, http.MethodPost, "/api/ssh-grants", withID(f.Target), sameOriginFetch); rec.Code != http.StatusNotFound {
		t.Fatalf("grant of the reviewed, since removed target = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, h, http.MethodPost, "/api/ssh-grants", strings.Replace(withID(newTarget.ID), `"target":"web-1"`, `"target":"old-db"`, 1), sameOriginFetch); rec.Code != http.StatusNotFound {
		t.Fatalf("grant whose name and id disagree = %d", rec.Code)
	}
	if rec := call(t, h, http.MethodPost, "/api/ssh-grants", withID("not-a-uuid"), sameOriginFetch); rec.Code != http.StatusNotFound {
		t.Fatalf("grant with a bad target id = %d", rec.Code)
	}
	var n int
	if err := d.Owner.QueryRow(ctx, `SELECT count(*) FROM ssh_grants WHERE target_id = $1`, newTarget.ID).Scan(&n); err != nil || n != 0 {
		t.Fatalf("grants of the replacement target: %d %v", n, err)
	}
	rec = call(t, h, http.MethodPost, "/api/ssh-grants", withID(newTarget.ID), sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("grant of the reviewed target by id = %d %s", rec.Code, rec.Body)
	}
	if err := d.Owner.QueryRow(ctx, `SELECT count(*) FROM ssh_grants WHERE target_id = $1`, newTarget.ID).Scan(&n); err != nil || n != 1 {
		t.Fatalf("grants of the replacement target: %d %v", n, err)
	}
	// Removing a target revoked its grants, so the run's live grant is the one just made.
	var liveGrant string
	if err := d.Owner.QueryRow(ctx, `SELECT id::text FROM ssh_grants WHERE target_id = $1`, newTarget.ID).Scan(&liveGrant); err != nil {
		t.Fatal(err)
	}
	f.LiveGrant = liveGrant

	// Two tabs revoking one grant at once: it is revoked once.
	codes = codes[:4]
	for i := range codes {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			codes[i] = call(t, h, http.MethodPost, "/api/ssh-grants/"+f.LiveGrant+"/revoke", "{}", sameOriginFetch).Code
		}(i)
	}
	wg.Wait()
	ok = 0
	for _, c := range codes {
		if c == http.StatusNoContent {
			ok++
		} else if c != http.StatusNotFound {
			t.Fatalf("concurrent revoke answered %d", c)
		}
	}
	if ok != 1 {
		t.Fatalf("%d revocations took effect (%v)", ok, codes)
	}
	if rec := call(t, h, http.MethodPost, "/api/ssh-grants/"+f.RunGrant+"/revoke", "{}", sameOriginFetch); rec.Code != http.StatusNotFound {
		t.Fatalf("revoking a grant its run's end revoked = %d", rec.Code)
	}

	// The exact-command grant the panel makes by default, then the run ends under it.
	rec = call(t, h, http.MethodPost, "/api/ssh-grants", grant(f.Live, command), sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("grant: %d %s", rec.Code, rec.Body)
	}
	if _, err := d.Owner.Exec(ctx, `UPDATE workflow_runs SET status = 'canceled' WHERE id = $1`, f.Live); err != nil {
		t.Fatal(err)
	}
	if got := sqlQuery(t, h, `SELECT count(*) FROM ssh_grant_status WHERE run_id = '`+f.Live+`' AND state = 'live'`); !strings.Contains(got, `"rows":[[0]]`) {
		t.Fatalf("live grants after the run ended: %s", got)
	}
	if rec := call(t, h, http.MethodPost, "/api/secret-approvals/"+f.ProxyApproval+"/approve", "{}", sameOriginFetch); rec.Code != http.StatusConflict {
		t.Fatalf("approval after the run was canceled = %d", rec.Code)
	}
	// Nothing about a grant's command went into the run's events.
	if err := d.Owner.QueryRow(context.Background(), `SELECT count(*) FROM workflow_run_events WHERE run_id = $1 AND text LIKE '%synthetic-marker%'`, f.Live).Scan(&n); err != nil || n != 0 {
		t.Fatalf("command in run events: %d %v", n, err)
	}
}
