package web

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/workflow"
)

func TestProposalReviewAndUndo(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	id := createWorkflow(t, h, workflow.Starting)
	body := `{"operation":"update","workflowId":"` + id + `","baseVersion":1,"summary":"Improve prompt","workflow":` + wfBody(t, "Changed", workflow.Starting) + `}`
	rec := call(t, anon(h), "POST", "/api/workflow-proposals", body, map[string]string{"Authorization": "Bearer " + key})
	if rec.Code != 201 {
		t.Fatalf("propose: %d %s", rec.Code, rec.Body)
	}
	var p struct{ ID, ApprovalURL string }
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(p.ApprovalURL, "/workflow-proposals/"+p.ID) {
		t.Fatalf("approval URL: %+v", p)
	}
	code, result := sqlPost(t, h, q("SELECT name FROM workflows WHERE id = '"+id+"'"))
	if code != 200 || result.Rows[0][0] == "Changed" {
		t.Fatal("proposal changed workflow")
	}
	for _, action := range []string{"approve", "reject", "undo"} {
		r := call(t, anon(h), "POST", "/api/workflow-proposals/"+p.ID+"/"+action, `{}`, map[string]string{"Authorization": "Bearer " + key})
		if r.Code != 401 {
			t.Fatalf("host can %s: %d", action, r.Code)
		}
	}
	page := get(t, h, "/workflow-proposals/"+p.ID, nil)
	if page.Code != 200 || !strings.Contains(page.Body.String(), "Changed") || !strings.Contains(page.Body.String(), "Before") {
		t.Fatalf("review: %d %s", page.Code, page.Body)
	}
	for _, action := range []string{"approve", "undo"} {
		r := call(t, h, "POST", "/api/workflow-proposals/"+p.ID+"/"+action, `{}`, sameOriginFetch)
		if r.Code != 200 {
			t.Fatalf("%s: %d %s", action, r.Code, r.Body)
		}
	}
	code, result = sqlPost(t, h, q("SELECT name, version FROM workflows WHERE id = '"+id+"'"))
	if code != 200 || result.Rows[0][0] != "Task from Intelligence" || result.Rows[0][1] != float64(3) {
		t.Fatalf("undo: %+v", result)
	}
	code, result = sqlPost(t, h, q("SELECT status, before_state IS NOT NULL, after_state IS NOT NULL, undone_at IS NOT NULL FROM workflow_proposals"))
	if code != 200 || len(result.Rows) != 1 || result.Rows[0][0] != "undone" || result.Rows[0][3] != true {
		t.Fatalf("audit: %+v", result)
	}
}

func TestDirectAndProposedDeletionUseTheSameVersionAndRunRules(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	for _, viaProposal := range []bool{false, true} {
		id := createWorkflow(t, h, workflow.Starting)
		run := startRun(t, h, id, "Terminal status is authoritative")
		if _, err := d.Owner.Exec(t.Context(), "UPDATE workflow_runs SET status='succeeded' WHERE id=$1", run); err != nil {
			t.Fatal(err)
		}
		if viaProposal {
			r := call(t, anon(h), "POST", "/api/workflow-proposals", `{"operation":"delete","summary":"Remove completed workflow","workflowId":"`+id+`","baseVersion":1}`, map[string]string{"Authorization": "Bearer " + key})
			if r.Code != 201 {
				t.Fatal(r.Body)
			}
			var p struct{ ID string }
			json.Unmarshal(r.Body.Bytes(), &p)
			r = call(t, h, "POST", "/api/workflow-proposals/"+p.ID+"/approve", `{}`, sameOriginFetch)
			if r.Code != 200 {
				t.Fatalf("proposal delete: %d %s", r.Code, r.Body)
			}
		} else {
			r := call(t, h, "DELETE", "/api/workflows/"+id, "", sameOriginFetch)
			if r.Code != 204 {
				t.Fatal(r.Body)
			}
		}
		var version, versions int
		if err := d.Owner.QueryRow(t.Context(), "SELECT version,(SELECT count(*) FROM workflow_versions WHERE workflow_id=w.id) FROM workflows w WHERE id=$1", id).Scan(&version, &versions); err != nil {
			t.Fatal(err)
		}
		if version != 1 || versions != 1 {
			t.Fatalf("deletion added a definition version: proposal=%v version=%d count=%d", viaProposal, version, versions)
		}
	}
}

func TestProposalCreateDeleteExpiryAndIsolation(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	headers := map[string]string{"Authorization": "Bearer " + key}
	propose := func(body string) string {
		r := call(t, anon(h), "POST", "/api/workflow-proposals", body, headers)
		if r.Code != 201 {
			t.Fatalf("propose: %d %s", r.Code, r.Body)
		}
		var p struct{ ID string }
		json.Unmarshal(r.Body.Bytes(), &p)
		return p.ID
	}
	decide := func(id, action string, want int) {
		r := call(t, h, "POST", "/api/workflow-proposals/"+id+"/"+action, `{}`, sameOriginFetch)
		if r.Code != want {
			t.Fatalf("%s: %d %s", action, r.Code, r.Body)
		}
	}
	p := propose(`{"operation":"create","summary":"New workflow","workflow":` + wfBody(t, "New", workflow.Starting) + `}`)
	// A different account cannot read, decide or withdraw the proposal.
	ts := h.(*testServer)
	other := extraAccountFor(t, ts, "other")
	cookie := sessionFor(t, ts.store, other)
	otherKey := joinHost(t, ts.store, other, "other-host")
	r := call(t, h, "GET", "/workflow-proposals/"+p, "", nil, cookie)
	if r.Code != 404 {
		t.Fatal("proposal leaked")
	}
	r = call(t, h, "POST", "/api/workflow-proposals/"+p+"/approve", `{}`, sameOriginFetch, cookie)
	if r.Code != 404 {
		t.Fatal("other account approved")
	}
	r = call(t, anon(h), "POST", "/api/workflow-proposals/"+p+"/withdraw", `{"reason":"No longer needed"}`, map[string]string{"Authorization": "Bearer " + otherKey})
	if r.Code != 404 {
		t.Fatal("other account withdrew")
	}
	pool, err := ts.store.Reader(t.Context(), other)
	if err != nil {
		t.Fatal(err)
	}
	var count int
	if err := pool.QueryRow(t.Context(), "SELECT count(*) FROM workflow_proposals").Scan(&count); err != nil || count != 0 {
		t.Fatalf("RLS: %d %v", count, err)
	}
	// Same account, another host still cannot withdraw the proposer's work.
	second := keyOf(t, h, "host-2")
	r = call(t, anon(h), "POST", "/api/workflow-proposals/"+p+"/withdraw", `{"reason":"No longer needed"}`, map[string]string{"Authorization": "Bearer " + second})
	if r.Code != 404 {
		t.Fatal("another proposer withdrew")
	}
	decide(p, "approve", 200)
	var wid string
	d.Owner.QueryRow(t.Context(), "SELECT workflow_id::text FROM workflow_proposals WHERE id=$1", p).Scan(&wid)
	decide(p, "approve", 409)
	del := propose(`{"operation":"delete","summary":"Remove new workflow","workflowId":"` + wid + `","baseVersion":1}`)
	decide(del, "approve", 200)
	if get(t, h, "/workflows/"+wid, nil).Code != 404 {
		t.Fatal("deleted workflow visible")
	}
	decide(del, "undo", 200)
	if get(t, h, "/workflows/"+wid, nil).Code != 200 {
		t.Fatal("undo did not restore")
	}
	decide(p, "undo", 409) // restoring deletion advanced the version
	exp := propose(`{"operation":"delete","summary":"Expire this","workflowId":"` + wid + `","baseVersion":2}`)
	if _, err := d.Owner.Exec(t.Context(), "UPDATE workflow_proposals SET expires_at=$2 WHERE id=$1", exp, time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	decide(exp, "approve", 409)
	var status string
	d.Owner.QueryRow(t.Context(), "SELECT status FROM workflow_proposals WHERE id=$1", exp).Scan(&status)
	if status != "expired" {
		t.Fatal(status)
	}
	// Undo a creation preserves its versions as a tombstone.
	created := propose(`{"operation":"create","summary":"Temporary workflow","workflow":` + wfBody(t, "Temporary", workflow.Starting) + `}`)
	decide(created, "approve", 200)
	decide(created, "undo", 200)
	decide(created, "undo", 409)
}

func TestProposalConcurrentApprovalAndUndoConflict(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	id := createWorkflow(t, h, workflow.Starting)
	r := call(t, anon(h), "POST", "/api/workflow-proposals", `{"operation":"update","summary":"Change once","workflowId":"`+id+`","baseVersion":1,"workflow":`+wfBody(t, "Changed", workflow.Starting)+`}`, map[string]string{"Authorization": "Bearer " + key})
	if r.Code != 201 {
		t.Fatal(r.Body)
	}
	var p struct{ ID string }
	json.Unmarshal(r.Body.Bytes(), &p)
	var wg sync.WaitGroup
	codes := make(chan int, 2)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := call(t, h, "POST", "/api/workflow-proposals/"+p.ID+"/approve", `{}`, sameOriginFetch)
			codes <- r.Code
		}()
	}
	wg.Wait()
	close(codes)
	sum := 0
	for c := range codes {
		sum += c
	}
	if sum != 609 {
		t.Fatalf("concurrent codes total: %d", sum)
	}
	r = call(t, h, "PUT", "/api/workflows/"+id, wfBody(t, "Later edit", workflow.Starting), sameOriginFetch)
	if r.Code != 200 {
		t.Fatal(r.Body)
	}
	r = call(t, h, "POST", "/api/workflow-proposals/"+p.ID+"/undo", `{}`, sameOriginFetch)
	if r.Code != 409 {
		t.Fatal("undo overwrote later work")
	}
	var name string
	d.Owner.QueryRow(t.Context(), "SELECT name FROM workflows WHERE id=$1", id).Scan(&name)
	if name != "Later edit" {
		t.Fatal(name)
	}
}

func TestProposalDeleteClearsDefaultAndUndoChecksDefaultConflict(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	id := createWorkflow(t, h, workflow.Starting)
	r := call(t, h, "PUT", "/api/workflows/"+id+"/default", `{"default":true}`, sameOriginFetch)
	if r.Code != 204 {
		t.Fatal(r.Body)
	}
	r = call(t, anon(h), "POST", "/api/workflow-proposals", `{"operation":"delete","summary":"Delete default","workflowId":"`+id+`","baseVersion":1}`, map[string]string{"Authorization": "Bearer " + key})
	if r.Code != 201 {
		t.Fatal(r.Body)
	}
	var p struct{ ID string }
	json.Unmarshal(r.Body.Bytes(), &p)
	r = call(t, h, "POST", "/api/workflow-proposals/"+p.ID+"/approve", `{}`, sameOriginFetch)
	if r.Code != 200 {
		t.Fatal(r.Body)
	}
	var chosen bool
	d.Owner.QueryRow(t.Context(), "SELECT is_default FROM workflows WHERE id=$1", id).Scan(&chosen)
	if chosen {
		t.Fatal("deleted workflow is still default")
	}
	other := createWorkflow(t, h, workflow.Starting)
	r = call(t, h, "PUT", "/api/workflows/"+other+"/default", `{"default":true}`, sameOriginFetch)
	if r.Code != 204 {
		t.Fatal(r.Body)
	}
	r = call(t, h, "POST", "/api/workflow-proposals/"+p.ID+"/undo", `{}`, sameOriginFetch)
	if r.Code != 409 {
		t.Fatalf("undo replaced default: %d %s", r.Code, r.Body)
	}
}

func TestProposalStaleWithdrawReject(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	id := createWorkflow(t, h, workflow.Starting)
	propose := func() string {
		r := call(t, anon(h), http.MethodPost, "/api/workflow-proposals", `{"operation":"delete","workflowId":"`+id+`","baseVersion":1,"summary":"Remove unused workflow"}`, map[string]string{"Authorization": "Bearer " + key})
		if r.Code != 201 {
			t.Fatalf("propose: %d %s", r.Code, r.Body)
		}
		var p struct{ ID string }
		json.Unmarshal(r.Body.Bytes(), &p)
		return p.ID
	}
	withdrawn := propose()
	rejected := propose()
	stale := propose()
	r := call(t, anon(h), "POST", "/api/workflow-proposals/"+withdrawn+"/withdraw", `{"reason":"No longer needed"}`, map[string]string{"Authorization": "Bearer " + key})
	if r.Code != 200 {
		t.Fatalf("withdraw: %d %s", r.Code, r.Body)
	}
	r = call(t, h, "POST", "/api/workflow-proposals/"+rejected+"/reject", `{}`, sameOriginFetch)
	if r.Code != 200 {
		t.Fatalf("reject: %d", r.Code)
	}
	r = call(t, h, "PUT", "/api/workflows/"+id, wfBody(t, "New version", workflow.Starting), sameOriginFetch)
	if r.Code != 200 {
		t.Fatal(r.Body)
	}
	page := get(t, h, "/workflow-proposals/"+stale, nil).Body.String()
	if !strings.Contains(page, "The workflow changed after this was proposed. Read its latest state and propose again.") || strings.Contains(page, "Approve change") {
		t.Fatalf("stale proposal lacks guidance or still offers approval: %s", page)
	}
	for _, p := range []string{withdrawn, rejected, stale} {
		r = call(t, h, "POST", "/api/workflow-proposals/"+p+"/approve", `{}`, sameOriginFetch)
		if r.Code != 409 {
			t.Fatalf("approve invalid: %d %s", r.Code, r.Body)
		}
	}
	code, result := sqlPost(t, h, q("SELECT effective_status FROM workflow_proposal_status WHERE id='"+stale+"'"))
	if code != 200 || len(result.Rows) != 1 || result.Rows[0][0] != "stale" {
		t.Fatalf("effective status: %d %+v", code, result)
	}
}

func TestProposalsPageMatchesFullViewWithoutLoadingStateBlobs(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	hdr := map[string]string{"Authorization": "Bearer " + key}
	propose := func(body string) string {
		t.Helper()
		r := call(t, anon(h), http.MethodPost, "/api/workflow-proposals", body, hdr)
		if r.Code != http.StatusCreated {
			t.Fatalf("propose: %d %s", r.Code, r.Body)
		}
		var p struct{ ID string }
		if err := json.Unmarshal(r.Body.Bytes(), &p); err != nil {
			t.Fatal(err)
		}
		return p.ID
	}

	wfID := createWorkflow(t, h, workflow.Starting)
	// 1. Pending workflow create
	createID := propose(`{"operation":"create","summary":"Add release workflow","workflow":` + wfBody(t, "Release", workflow.Starting) + `}`)
	// 2. Applied workflow update (has BaseVersion and ResultVersion)
	appliedUpd := propose(`{"operation":"update","workflowId":"` + wfID + `","baseVersion":1,"summary":"Update prompt","workflow":` + wfBody(t, "Updated flow", workflow.Starting) + `}`)
	if r := call(t, h, http.MethodPost, "/api/workflow-proposals/"+appliedUpd+"/approve", `{}`, sameOriginFetch); r.Code != http.StatusOK {
		t.Fatalf("approve update: %d %s", r.Code, r.Body)
	}
	// 3. Undone workflow update (has UndoState ResultVersion overriding AppliedState)
	undoneUpd := propose(`{"operation":"update","workflowId":"` + wfID + `","baseVersion":2,"summary":"Second update","workflow":` + wfBody(t, "Reverted flow", workflow.Starting) + `}`)
	if r := call(t, h, http.MethodPost, "/api/workflow-proposals/"+undoneUpd+"/approve", `{}`, sameOriginFetch); r.Code != http.StatusOK {
		t.Fatalf("approve second update: %d %s", r.Code, r.Body)
	}
	if r := call(t, h, http.MethodPost, "/api/workflow-proposals/"+undoneUpd+"/undo", `{}`, sameOriginFetch); r.Code != http.StatusOK {
		t.Fatalf("undo second update: %d %s", r.Code, r.Body)
	}
	// 4. Approved workflow run (has StartedRunID) and a pending workflow run depending on it
	approvedRunProp := propose(`{"operation":"run","workflowId":"` + wfID + `","summary":"Run migration","input":"Do the work"}`)
	if r := call(t, h, http.MethodPost, "/api/workflow-proposals/"+approvedRunProp+"/approve", `{}`, sameOriginFetch); r.Code != http.StatusOK {
		t.Fatalf("approve run: %d %s", r.Code, r.Body)
	}
	pendingRunProp := propose(`{"operation":"run","workflowId":"` + wfID + `","summary":"Follow-up task","input":"After first","dependsOn":["` + approvedRunProp + `"]}`)
	// 5. Pending bot create proposal
	botProp := propose(`{"operation":"bot_create","summary":"Create helper bot","bot":{"slug":"helper-bot","name":"Helper Bot","role":"Helps out","provider":"claude","model":"claude-opus-5-5","bgProvider":"claude","bgModel":"claude-haiku-4-5","host":"host-1","repo":"/w/app","runtime":"paseo"}}`)
	_ = createID
	_ = pendingRunProp
	_ = botProp

	v := viewer{pool: d.Owner}
	for _, wid := range []string{"", wfID} {
		full, err := readProposalViews(t.Context(), v, "", wid)
		if err != nil {
			t.Fatalf("readProposalViews(%q): %v", wid, err)
		}
		light, err := readProposalListViews(t.Context(), v, wid)
		if err != nil {
			t.Fatalf("readProposalListViews(%q): %v", wid, err)
		}
		if len(light) != len(full) || len(light) == 0 {
			t.Fatalf("wid=%q: len(light)=%d len(full)=%d", wid, len(light), len(full))
		}
		for i, p := range light {
			if p.BeforeState != nil || p.AfterState != nil || p.AppliedState != nil || p.UndoState != nil ||
				p.BeforeBot != nil || p.AfterBot != nil || p.AppliedBot != nil || p.UndoBot != nil ||
				p.RawBefore != "" || p.RawAfter != "" || len(p.Changes) != 0 || p.Input != "" || len(p.SecretSlots) != 0 {
				t.Errorf("light[%d] (%s) loaded heavy detail fields: before=%v after=%v applied=%v undo=%v bot=%v/%v raw=%d/%d changes=%d input=%d slots=%d",
					i, p.ID, p.BeforeState != nil, p.AfterState != nil, p.AppliedState != nil, p.UndoState != nil,
					p.BeforeBot != nil, p.AfterBot != nil, len(p.RawBefore), len(p.RawAfter), len(p.Changes), len(p.Input), len(p.SecretSlots))
			}
		}
		ids := make([]string, len(full))
		for i := range full {
			ids[i] = full[i].ID
		}
		up, down, err := readProposalDependencyCounts(t.Context(), v.pool, ids)
		if err != nil {
			t.Fatal(err)
		}
		for i := range full {
			full[i].Dependencies, full[i].Dependents = up[full[i].ID], down[full[i].ID]
			light[i].Dependencies, light[i].Dependents = up[light[i].ID], down[light[i].ID]
		}
		var fullBuf, lightBuf strings.Builder
		if err := proposalTmpl.ExecuteTemplate(&fullBuf, "proposals", full); err != nil {
			t.Fatal(err)
		}
		if err := proposalTmpl.ExecuteTemplate(&lightBuf, "proposals", light); err != nil {
			t.Fatal(err)
		}
		if lightBuf.String() != fullBuf.String() {
			t.Fatalf("wid=%q: /workflow-proposals HTML diverged from full proposal views", wid)
		}
		path := "/workflow-proposals"
		if wid != "" {
			path += "?workflow=" + wid
		}
		rec := get(t, h, path, nil)
		if rec.Code != http.StatusOK || rec.Body.String() != fullBuf.String() {
			t.Fatalf("GET %s: code=%d html mismatch=%v", path, rec.Code, rec.Body.String() != fullBuf.String())
		}
	}
}
