package web

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

const noLogins = "has no PDW or vault login"

// boxServer is a server whose host-1 is full and whose box-1, a burst devbox, has room.
func boxServer(t *testing.T) (http.Handler, dbtest.DB, string) {
	t.Helper()
	h, d := dbServer(t)
	one := sendReport(t, h, wfReport())
	box := sendReport(t, h, hostReport("box-1", "/w/app"))
	ownerExec(t, d, `UPDATE hosts SET ephemeral = true WHERE name = 'box-1'`)
	hostMinute(t, one, time.Now(), 97, 0.5)
	hostMinute(t, box, time.Now(), 1, 0.05)
	def := workflow.Starting
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	return h, d, createWorkflow(t, h, def)
}

func jsonBody(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func wantNoLoginsWarning(t *testing.T, what string, code int, body string) {
	t.Helper()
	if code != http.StatusConflict || !strings.Contains(body, "box-1") || !strings.Contains(body, noLogins) {
		t.Fatalf("%s = %d %s, want 409 with the warning", what, code, body)
	}
}

// A person may launch on a box by name: the page warns at the choice, and the route refuses with the
// same warning until the request says it was read.
func TestLaunchingOnABoxByNameWarnsFirst(t *testing.T) {
	t.Parallel()
	h, _, wf := boxServer(t)
	page := get(t, h, "/workflows", nil).Body.String()
	if !strings.Contains(page, `<option value="box-1" data-warning="box-1 is a burst devbox: it `+noLogins) || strings.Contains(page, `<option value="host-1" data-warning`) {
		t.Fatal("the composer does not mark exactly the box with its warning")
	}
	code, body := startRunOn(t, h, wf, "Fix the login page", "box-1")
	wantNoLoginsWarning(t, "launch", code, body)
	rec := call(t, h, http.MethodPost, "/api/workflow-runs",
		jsonBody(t, map[string]any{"workflowId": wf, "input": "Fix the login page", "host": "box-1", "acceptNoLogins": true}), sameOriginFetch)
	var out struct{ ID string }
	if err := json.Unmarshal(rec.Body.Bytes(), &out); rec.Code != http.StatusCreated || err != nil {
		t.Fatalf("accepted launch = %d %s", rec.Code, rec.Body)
	}
	if host, _ := runHost(t, h, out.ID); host != "box-1" || runField(t, h, out.ID, "burst_accepted_at") == nil {
		t.Fatalf("accepted run is on %s, accepted at %v", host, runField(t, h, out.ID, "burst_accepted_at"))
	}
}

func TestMovingToABoxByNameWarnsFirst(t *testing.T) {
	t.Parallel()
	h, _, wf := boxServer(t)
	run := startRun(t, h, wf, "Fix the login page")
	if s := runField(t, h, run, "status"); s != "queued" {
		t.Fatalf("run is %v, want queued", s)
	}
	code, body := moveHost(t, h, run, "box-1")
	wantNoLoginsWarning(t, "move", code, body)
	if host, _ := runHost(t, h, run); host != "host-1" {
		t.Fatalf("the refused move left the run on %s", host)
	}
	rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+run+"/host", `{"host":"box-1","acceptNoLogins":true}`, sameOriginFetch)
	if rec.Code != http.StatusOK {
		t.Fatalf("accepted move = %d %s", rec.Code, rec.Body)
	}
	if host, _ := runHost(t, h, run); host != "box-1" {
		t.Fatalf("the accepted move left the run on %s", host)
	}
}

// A run proposed for a box: its proposer (the CLI prints it) and its reviewer are both warned, one
// click among others does not approve it, and approving it on its own page does.
func TestApprovingARunOnABoxWarnsFirst(t *testing.T) {
	t.Parallel()
	h, d, wf := boxServer(t)
	propose := func(host string) (id, warning string) {
		t.Helper()
		rec := call(t, anon(h), http.MethodPost, "/api/workflow-proposals",
			jsonBody(t, map[string]string{"operation": "run", "workflowId": wf, "input": "Fix it", "summary": "Fix " + host, "host": host}),
			map[string]string{"Authorization": "Bearer " + keyOf(t, h, "host-1")})
		var out struct{ ID, Warning string }
		if err := json.Unmarshal(rec.Body.Bytes(), &out); rec.Code != http.StatusCreated || err != nil {
			t.Fatalf("propose = %d %s", rec.Code, rec.Body)
		}
		return out.ID, out.Warning
	}
	if _, warning := propose("host-1"); warning != "" {
		t.Fatalf("a permanent host was warned about: %s", warning)
	}
	id, warning := propose("box-1")
	if !strings.Contains(warning, noLogins) {
		t.Fatalf("warning = %q", warning)
	}
	page := get(t, h, "/workflow-proposals/"+id, nil).Body.String()
	if !strings.Contains(page, `id="host-warning"`) || !strings.Contains(page, noLogins) || !strings.Contains(page, "data-accept-no-logins") {
		t.Fatal("the proposal page does not warn")
	}
	rec := call(t, h, http.MethodPost, "/api/workflow-proposals/"+id+"/approve", `{}`, sameOriginFetch)
	wantNoLoginsWarning(t, "approve", rec.Code, rec.Body.String())
	rec = call(t, h, http.MethodPost, "/api/workflow-proposals/approve-batch", `{"ids":["`+id+`"]}`, sameOriginFetch)
	if !strings.Contains(rec.Body.String(), `"status":"conflict"`) || !strings.Contains(rec.Body.String(), noLogins) {
		t.Fatalf("batch approve = %d %s", rec.Code, rec.Body)
	}
	rec = call(t, h, http.MethodPost, "/api/workflow-proposals/"+id+"/approve", `{"acceptNoLogins":true}`, sameOriginFetch)
	if rec.Code != http.StatusOK {
		t.Fatalf("accepted approve = %d %s", rec.Code, rec.Body)
	}
	var host string
	if err := d.Owner.QueryRow(t.Context(), `SELECT host FROM workflow_runs WHERE burst_accepted_at IS NOT NULL`).Scan(&host); err != nil || host != "box-1" {
		t.Fatalf("approved run on %q: %v", host, err)
	}
}

// The embedded card warns too, and its form carries the acceptance.
func TestTheEmbeddedCardWarnsAboutABox(t *testing.T) {
	t.Parallel()
	h, d, wf := boxServer(t)
	rec := call(t, anon(h), http.MethodPost, "/api/workflow-proposals",
		jsonBody(t, map[string]string{"operation": "run", "workflowId": wf, "input": "Fix it", "summary": "Fix it", "host": "box-1"}),
		map[string]string{"Authorization": "Bearer " + keyOf(t, h, "host-1")})
	var p struct{ ID string }
	if err := json.Unmarshal(rec.Body.Bytes(), &p); rec.Code != http.StatusCreated || err != nil {
		t.Fatalf("propose = %d %s", rec.Code, rec.Body)
	}
	tok := h.(*testServer).srv.signEmbedToken(embedScopeProposal, h.(*testServer).acct.ID, p.ID)
	page := get(t, anon(h), "/embed/workflow-proposals/"+p.ID+"?token="+tok, nil).Body.String()
	if !strings.Contains(page, `id="host-warning"`) || !strings.Contains(page, `name="acceptNoLogins" value="true"`) {
		t.Fatal("the embedded card does not warn")
	}
	form := map[string]string{"Content-Type": "application/x-www-form-urlencoded", "Origin": "http://example.com", "Sec-Fetch-Mode": "navigate"}
	path := "/embed/form/workflow-proposals/" + p.ID + "/approve"
	count := func() (n int) {
		if err := d.Owner.QueryRow(t.Context(), `SELECT count(*) FROM workflow_runs WHERE host = 'box-1'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	call(t, anon(h), http.MethodPost, path, "revision=1&token="+tok, form)
	if count() != 0 {
		t.Fatal("approved without the acceptance")
	}
	rec = call(t, anon(h), http.MethodPost, path, "revision=1&acceptNoLogins=true&token="+tok, form)
	if count() != 1 {
		t.Fatalf("accepted approve = %d %s %s", rec.Code, rec.Header().Get("Location"), rec.Body)
	}
}

// The owner changes which work may go to a box; an agent and another account cannot.
func TestTheOwnerChangesTheWorkAllowedOnBoxes(t *testing.T) {
	t.Parallel()
	h, _, wf := boxServer(t)
	list := func() [][]any {
		t.Helper()
		code, r := sqlPost(t, h, q(`SELECT value->>'workflow_id', value->>'repository', updated_by FROM settings WHERE scope = 'devbox_work' ORDER BY key`))
		if code != http.StatusOK {
			t.Fatalf("sql = %d", code)
		}
		return r.Rows
	}
	body := func(workflow, repo string) string {
		return jsonBody(t, map[string]string{"workflowId": workflow, "repository": repo})
	}
	const path = "/api/devbox/allowed-work"
	key := map[string]string{"Authorization": "Bearer " + keyOf(t, h, "host-1")}
	if rec := call(t, anon(h), http.MethodPost, path, body(wf, "acme/app"), key); rec.Code != http.StatusUnauthorized {
		t.Fatalf("host key = %d", rec.Code)
	}
	bob := map[string]string{"Cookie": sessionFor(t, h.(*testServer).store, extraAccountFor(t, h.(*testServer), "bob")).String(), "Sec-Fetch-Site": "same-origin"}
	if rec := call(t, anon(h), http.MethodPost, path, body(wf, "acme/app"), bob); rec.Code != http.StatusNotFound {
		t.Fatalf("another account = %d %s", rec.Code, rec.Body)
	}
	for _, bad := range []string{"", "app", "https://github.com/acme/app", "acme/app/x"} {
		if rec := call(t, h, http.MethodPost, path, body(wf, bad), sameOriginFetch); rec.Code != http.StatusBadRequest {
			t.Fatalf("repository %q = %d", bad, rec.Code)
		}
	}
	if got := list(); len(got) != 0 {
		t.Fatalf("refused requests listed %v", got)
	}
	for range 2 { // again is no error
		if rec := call(t, h, http.MethodPost, path, body(wf, " Acme/App "), sameOriginFetch); rec.Code != http.StatusNoContent {
			t.Fatalf("allow = %d %s", rec.Code, rec.Body)
		}
	}
	if got := list(); len(got) != 1 || got[0][0] != wf || got[0][1] != "acme/app" || got[0][2] == "" {
		t.Fatalf("listed %v", got)
	}
	if page := get(t, h, "/hosts", nil).Body.String(); !strings.Contains(page, `data-devbox-disallow="`+wf+`" data-repository="acme/app"`) {
		t.Fatal("/hosts does not show the listed work")
	}
	if rec := call(t, anon(h), http.MethodDelete, path+"/"+wf+"/acme/app", "", bob); rec.Code != http.StatusNotFound {
		t.Fatalf("another account's delete = %d", rec.Code)
	}
	if rec := call(t, h, http.MethodDelete, path+"/"+wf+"/acme/app", "", sameOriginFetch); rec.Code != http.StatusNoContent || len(list()) != 0 {
		t.Fatalf("remove = %d %s, left %v", rec.Code, rec.Body, list())
	}
}

// allowOnBoxes lists workflow wf on a GitHub repository, the origin host reports for dir, as work the
// system may put on a burst devbox.
func allowOnBoxes(t *testing.T, d dbtest.DB, wf, host, dir string) {
	t.Helper()
	ownerExec(t, d, `UPDATE hosts SET projects = coalesce((SELECT jsonb_agg(p) FROM jsonb_array_elements(projects) p WHERE p->>'directory' <> $2), '[]')
		|| jsonb_build_array(jsonb_build_object('directory', $2::text, 'name', 'app', 'kind', 'git', 'originUrl', 'https://github.com/acme/app'))
		WHERE name = $1`, host, dir)
	ownerExec(t, d, `INSERT INTO settings (account_id, scope, key, value) SELECT account_id, 'devbox_work', id || '/acme/app', jsonb_build_object('workflow_id', id, 'repository', 'acme/app') FROM workflows WHERE id = $1
		ON CONFLICT DO NOTHING`, wf)
}
