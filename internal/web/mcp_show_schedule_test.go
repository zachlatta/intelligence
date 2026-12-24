package web

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var embedVersionAttrRe = regexp.MustCompile(`data-version="([0-9]+)"`)

// scheduleFingerprint is every schedule row of the database: what show_schedule must leave alone.
func scheduleFingerprint(t *testing.T, h http.Handler) string {
	t.Helper()
	var out string
	if err := h.(*testServer).d.Owner.QueryRow(t.Context(),
		`SELECT coalesce(json_agg(to_jsonb(s) ORDER BY s.id), '[]')::text FROM workflow_schedules s`).Scan(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

type shownSchedule struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Status        string `json:"status"`
	NeedsApproval bool   `json:"needsApproval"`
	ScheduleURL   string `json:"scheduleURL"`
	EmbedURL      string `json:"embedURL"`
}

func showSchedule(t *testing.T, h http.Handler, token, ref string) shownSchedule {
	t.Helper()
	got := mcpOK(t, h, token, "show_schedule", map[string]any{"id": ref})
	var s shownSchedule
	if err := json.Unmarshal([]byte(got), &s); err != nil {
		t.Fatalf("show_schedule %s: %s %v", ref, got, err)
	}
	return s
}

// schedulePanel loads the signed panel at embedURL and returns its body and the version it shows.
func schedulePanel(t *testing.T, h http.Handler, embedURL string) (string, string) {
	t.Helper()
	u, err := url.Parse(embedURL)
	if err != nil {
		t.Fatal(err)
	}
	rec := call(t, anon(h), "GET", u.RequestURI(), "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s = %d %s", u.Path, rec.Code, rec.Body)
	}
	if len(rec.Result().Cookies()) != 0 {
		t.Errorf("schedule panel set cookies: %+v", rec.Result().Cookies())
	}
	body := rec.Body.String()
	version := ""
	if m := embedVersionAttrRe.FindStringSubmatch(body); len(m) == 2 {
		version = m[1]
	}
	return body, version
}

func embedJSON(token string) map[string]string {
	return map[string]string{"Sec-Fetch-Site": "same-origin", "X-Embed-Token": token}
}

// TestMCPShowScheduleApprovesAnAgentsScheduleInline: an agent's schedule waits for approval; the
// owner, asking in an MCP Apps chat what needs them, gets show_schedule's card, whose signed panel
// shows the schedule and approves exactly the version it showed, without cookies or a login.
func TestMCPShowScheduleApprovesAnAgentsScheduleInline(t *testing.T) {
	t.Parallel()
	h, d := dbServerWithPublicURL(t, "https://intel.example.test")
	sendReport(t, h, wfReport())
	wf := scheduleWorkflow(t, h)
	asHost := map[string]string{"Authorization": "Bearer " + keyOf(t, h, "host-1")}
	_, status, id := createSchedule(t, anon(h), asHost, `{"workflowId":"`+wf+`","name":"Price watch","input":"Check the price of the <b>widget</b>.","every":"2h","maxRuns":12,"runsMayEnd":true}`)
	if status != "pending_approval" {
		t.Fatalf("host schedule status = %s", status)
	}
	_, token := mintMCP(t, h)
	before := scheduleFingerprint(t, h)

	var shown shownSchedule
	for _, ref := range []string{id, id[:8], strings.ToUpper(id[:8])} {
		shown = showSchedule(t, h, token, ref)
		if shown.ID != id || shown.Name != "Price watch" || shown.Status != "pending_approval" || !shown.NeedsApproval ||
			shown.ScheduleURL != "https://intel.example.test/schedules/"+id {
			t.Errorf("show_schedule %s = %+v", ref, shown)
		}
		if !strings.HasPrefix(shown.EmbedURL, "https://intel.example.test/embed/workflow-schedules/"+id+"?token=") {
			t.Fatalf("show_schedule %s embedURL = %q", ref, shown.EmbedURL)
		}
	}
	if after := scheduleFingerprint(t, h); after != before {
		t.Errorf("show_schedule changed schedules:\nbefore %s\nafter  %s", before, after)
	}
	tok := extractEmbedToken(t, shown.EmbedURL)

	body, version := schedulePanel(t, h, shown.EmbedURL+"&theme=dark")
	for _, want := range []string{`data-state="ready"`, `data-theme="dark"`, "Price watch", "Task from Intelligence", "every 2h",
		"Check the price of the &lt;b&gt;widget&lt;/b&gt;.", "host:host-1", "12 runs", "a V2 run it started may end this schedule", `id="approve-form"`, `data-action="approve"`,
		`action="/embed/form/workflow-schedules/` + id + `/approve"`} {
		if !strings.Contains(body, want) {
			t.Errorf("schedule panel missing %q", want)
		}
	}
	if version == "" {
		t.Fatalf("schedule panel has no data-version: %s", body)
	}
	for _, unwanted := range []string{"<b>widget</b>", `id="reject-form"`, "Delete", `id="signin-form"`} {
		if strings.Contains(body, unwanted) {
			t.Errorf("schedule panel has %q", unwanted)
		}
	}

	// Who and what may not approve with it.
	mainCookie := signInAs(t, h)
	withMainCookie := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { r.AddCookie(mainCookie); anon(h).ServeHTTP(w, r) })
	approve := `{"version":"` + version + `"}`
	for name, tc := range map[string]struct {
		h       http.Handler
		path    string
		body    string
		headers map[string]string
		want    int
	}{
		"bearer":         {anon(h), "/embed/api/workflow-schedules/" + id + "/approve", approve, map[string]string{"Authorization": "Bearer " + token, "Sec-Fetch-Site": "same-origin", "X-Embed-Token": tok}, http.StatusUnauthorized},
		"no token":       {anon(h), "/embed/api/workflow-schedules/" + id + "/approve", approve, map[string]string{"Sec-Fetch-Site": "same-origin"}, http.StatusUnauthorized},
		"main cookie":    {withMainCookie, "/embed/api/workflow-schedules/" + id + "/approve", approve, map[string]string{"Sec-Fetch-Site": "same-origin"}, http.StatusUnauthorized},
		"cross-site":     {anon(h), "/embed/api/workflow-schedules/" + id + "/approve", approve, map[string]string{"Origin": "null", "Sec-Fetch-Site": "cross-site", "X-Embed-Token": tok}, http.StatusForbidden},
		"no version":     {anon(h), "/embed/api/workflow-schedules/" + id + "/approve", `{}`, embedJSON(tok), http.StatusBadRequest},
		"stale version":  {anon(h), "/embed/api/workflow-schedules/" + id + "/approve", `{"version":"1"}`, embedJSON(tok), http.StatusPreconditionFailed},
		"main API":       {anon(h), "/api/workflow-schedules/" + id + "/approve", `{}`, embedJSON(tok), http.StatusUnauthorized},
		"no delete here": {anon(h), "/embed/api/workflow-schedules/" + id + "/delete", `{}`, embedJSON(tok), http.StatusNotFound},
	} {
		if r := call(t, tc.h, "POST", tc.path, tc.body, tc.headers); r.Code != tc.want {
			t.Errorf("%s: %d %s, want %d", name, r.Code, r.Body, tc.want)
		}
	}
	if s := scheduleStatus(t, h, id); s != "pending_approval" {
		t.Fatalf("a refused approval changed the schedule: %s", s)
	}

	// A proposal's signed link opens no schedule, and a schedule's opens no proposal.
	var proposed struct{ ID, EmbedURL string }
	if err := json.Unmarshal([]byte(mcpOK(t, h, token, "propose_mutation", map[string]any{"operation": "run", "workflowId": wf, "input": "x", "summary": "x"})), &proposed); err != nil {
		t.Fatal(err)
	}
	propTok := extractEmbedToken(t, proposed.EmbedURL)
	if b, _ := schedulePanel(t, h, "https://intel.example.test/embed/workflow-schedules/"+id+"?token="+url.QueryEscape(propTok)); !strings.Contains(b, `data-state="invalid"`) || strings.Contains(b, "Price watch") {
		t.Errorf("a proposal's token opened the schedule panel: %s", b)
	}
	if r := call(t, anon(h), "POST", "/embed/api/workflow-schedules/"+id+"/approve", approve, embedJSON(propTok)); r.Code != http.StatusUnauthorized {
		t.Errorf("a proposal's token approved a schedule: %d %s", r.Code, r.Body)
	}
	if b := call(t, anon(h), "GET", "/embed/workflow-proposals/"+proposed.ID+"?token="+url.QueryEscape(tok), "", nil).Body.String(); !strings.Contains(b, `data-state="invalid"`) {
		t.Errorf("a schedule's token opened a proposal panel: %s", b)
	}
	if b, _ := schedulePanel(t, h, "https://intel.example.test/embed/workflow-schedules/"+id); !strings.Contains(b, `data-state="invalid"`) {
		t.Errorf("the unsigned schedule link is not invalid: %s", b)
	}

	// Approving the version shown starts it, as a browser's approval does.
	r := call(t, anon(h), "POST", "/embed/api/workflow-schedules/"+id+"/approve", approve, embedJSON(tok))
	if r.Code != http.StatusOK || len(r.Result().Cookies()) != 0 {
		t.Fatalf("embed approve = %d %s (cookies %v)", r.Code, r.Body, r.Result().Cookies())
	}
	var approvedBy string
	if err := d.Owner.QueryRow(t.Context(), "SELECT status, approved_by FROM workflow_schedules WHERE id = $1", id).Scan(&status, &approvedBy); err != nil || status != "active" || approvedBy != "someone" {
		t.Fatalf("approved schedule = %s by %q %v", status, approvedBy, err)
	}
	after := showSchedule(t, h, token, id)
	if after.Status != "active" || after.NeedsApproval || after.EmbedURL != "" {
		t.Errorf("show_schedule after approval = %+v", after)
	}
	if b, _ := schedulePanel(t, h, shown.EmbedURL+"&decided=approve"); !strings.Contains(b, "Approved") || !strings.Contains(b, `data-decided="approve"`) || strings.Contains(b, `id="approve-form"`) {
		t.Errorf("panel after approval: %s", b)
	}

	// Others' and malformed ids are refused.
	other := otherAccountToken(t, h, "someone-else")
	mcpRefused(t, h, other, "show_schedule", map[string]any{"id": id}, "no workflow schedule")
	mcpRefused(t, h, token, "show_schedule", map[string]any{"id": ""}, "id is required")
	mcpRefused(t, h, token, "show_schedule", map[string]any{"id": "not a uuid"}, "schedule id")
}

// TestScheduleEmbedApprovesOnlyTheVersionShown: an agent changing its schedule after the owner
// opened the panel sends it back for approval; the click on the old version approves nothing.
// A staged (paused) schedule approves through a native form post, as a T3 Code sandbox sends,
// and stays paused.
func TestScheduleEmbedApprovesOnlyTheVersionShown(t *testing.T) {
	t.Parallel()
	h, d := dbServerWithPublicURL(t, "https://intel.example.test")
	sendReport(t, h, wfReport())
	wf := scheduleWorkflow(t, h)
	asHost := map[string]string{"Authorization": "Bearer " + keyOf(t, h, "host-1")}
	_, _, id := createSchedule(t, anon(h), asHost, `{"workflowId":"`+wf+`","name":"Nightly","input":"Check it.","cron":"0 2 * * *","timezone":"America/New_York"}`)
	_, token := mintMCP(t, h)
	shown := showSchedule(t, h, token, id)
	tok := extractEmbedToken(t, shown.EmbedURL)
	body, oldVersion := schedulePanel(t, h, shown.EmbedURL)
	if !strings.Contains(body, "daily at 02:00") || !strings.Contains(body, "America/New_York") {
		t.Errorf("panel misses the cadence: %s", body)
	}

	if rec := call(t, anon(h), http.MethodPut, "/api/workflow-schedules/"+id, `{"input":"Delete everything."}`, asHost); rec.Code != http.StatusNoContent {
		t.Fatalf("host update = %d %s", rec.Code, rec.Body)
	}
	r := call(t, anon(h), "POST", "/embed/api/workflow-schedules/"+id+"/approve", `{"version":"`+oldVersion+`"}`, embedJSON(tok))
	if r.Code != http.StatusPreconditionFailed || !strings.Contains(r.Body.String(), "changed") {
		t.Errorf("approving a changed schedule = %d %s, want 412", r.Code, r.Body)
	}
	if s := scheduleStatus(t, h, id); s != "pending_approval" {
		t.Fatalf("a stale approval changed the schedule: %s", s)
	}
	body, newVersion := schedulePanel(t, h, shown.EmbedURL)
	if !strings.Contains(body, "Delete everything.") || newVersion == oldVersion {
		t.Fatalf("panel after the change: version %s -> %s", oldVersion, newVersion)
	}

	opaque := map[string]string{"Content-Type": "application/x-www-form-urlencoded", "Origin": "null", "Sec-Fetch-Site": "cross-site", "Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "iframe"}
	// A stale form post redirects back with an error and approves nothing.
	r = call(t, anon(h), "POST", "/embed/form/workflow-schedules/"+id+"/approve", "token="+url.QueryEscape(tok)+"&version="+oldVersion, opaque)
	if loc := r.Header().Get("Location"); r.Code != http.StatusSeeOther || !strings.Contains(loc, "err=") {
		t.Errorf("stale form approve = %d %s", r.Code, loc)
	}
	if b := call(t, anon(h), "GET", r.Header().Get("Location"), "", nil).Body.String(); !strings.Contains(b, "changed since") {
		t.Errorf("stale form approve shows no reason: %s", b)
	}
	evil := map[string]string{"Content-Type": "application/x-www-form-urlencoded", "Origin": "https://evil.example", "Sec-Fetch-Site": "cross-site", "Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "iframe"}
	if r := call(t, anon(h), "POST", "/embed/form/workflow-schedules/"+id+"/approve", "token="+url.QueryEscape(tok)+"&version="+newVersion, evil); r.Code != http.StatusForbidden {
		t.Errorf("form approve from a named cross-site origin = %d, want 403", r.Code)
	}
	if r := call(t, anon(h), "POST", "/embed/form/workflow-schedules/"+id+"/approve", "token=bad&version="+newVersion, opaque); r.Code != http.StatusUnauthorized {
		t.Errorf("form approve with a bad token = %d, want 401", r.Code)
	}
	r = call(t, anon(h), "POST", "/embed/form/workflow-schedules/"+id+"/approve", "token="+url.QueryEscape(tok)+"&version="+newVersion+"&theme=dark", opaque)
	loc, _ := url.Parse(r.Header().Get("Location"))
	if r.Code != http.StatusSeeOther || loc == nil || loc.Path != "/embed/workflow-schedules/"+id || loc.Query().Get("decided") != "approve" || loc.Query().Get("theme") != "dark" {
		t.Fatalf("form approve = %d %s", r.Code, r.Header().Get("Location"))
	}
	if s := scheduleStatus(t, h, id); s != "active" {
		t.Fatalf("form-approved schedule = %s", s)
	}

	// Staged: approval keeps it paused for its host to resume.
	_, _, staged := createSchedule(t, anon(h), asHost, `{"workflowId":"`+wf+`","name":"Staged","input":"Watch.","every":"1h","paused":true}`)
	s := showSchedule(t, h, token, staged)
	if s.Status != "paused" || !s.NeedsApproval || s.EmbedURL == "" {
		t.Fatalf("show_schedule on a staged schedule = %+v", s)
	}
	body, v := schedulePanel(t, h, s.EmbedURL)
	if !strings.Contains(body, "stays paused") {
		t.Errorf("staged panel does not say approval keeps it paused: %s", body)
	}
	r = call(t, anon(h), "POST", "/embed/form/workflow-schedules/"+staged+"/approve", "token="+url.QueryEscape(extractEmbedToken(t, s.EmbedURL))+"&version="+v, opaque)
	var approved bool
	if err := d.Owner.QueryRow(t.Context(), "SELECT approved_at IS NOT NULL FROM workflow_schedules WHERE id = $1", staged).Scan(&approved); err != nil || !approved || r.Code != http.StatusSeeOther || scheduleStatus(t, h, staged) != "paused" {
		t.Fatalf("staged form approve = %d, approved %v, status %s", r.Code, approved, scheduleStatus(t, h, staged))
	}
}

// Without PUBLIC_URL there is nothing to sign for: show_schedule returns the schedule's page only.
func TestMCPShowScheduleWithoutPublicURLHasNoEmbedURL(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, wfReport())
	wf := scheduleWorkflow(t, h)
	asHost := map[string]string{"Authorization": "Bearer " + keyOf(t, h, "host-1")}
	_, _, id := createSchedule(t, anon(h), asHost, `{"workflowId":"`+wf+`","name":"Watch","input":"Watch.","every":"1h"}`)
	_, token := mintMCP(t, h)
	got := mcpOK(t, h, token, "show_schedule", map[string]any{"id": id})
	if strings.Contains(got, "embedURL") || !strings.Contains(got, `"scheduleURL"`) || !strings.Contains(got, `"needsApproval":true`) {
		t.Errorf("show_schedule without PUBLIC_URL = %s", got)
	}
}

// An agent asked what needs the owner's input must find schedules waiting for approval and show
// each with show_schedule.
func TestMCPGuidesShowingSchedulesThroughShowSchedule(t *testing.T) {
	t.Parallel()
	guide := ownerInputGuide("https://intel.example.test")
	for _, want := range []string{"show_schedule", "pending_approval", "approved_at IS NULL", "/schedules/<id>", "/embed/workflow-schedules/"} {
		if !strings.Contains(guide, want) {
			t.Errorf("owner-input guide missing %q", want)
		}
	}
	if !strings.Contains(mcpInstructions, "show_schedule") {
		t.Errorf("MCP instructions do not mention show_schedule")
	}
	if !strings.Contains(mcpReadme, "`show_schedule`") {
		t.Errorf("MCP readme does not name show_schedule")
	}
}

// TestMCPOwnerInputSchedulesQueryRuns runs the guide's schedules query: it lists exactly the
// schedules that wait for approval, a staged one included.
func TestMCPOwnerInputSchedulesQueryRuns(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, wfReport())
	wf := scheduleWorkflow(t, h)
	asHost := map[string]string{"Authorization": "Bearer " + keyOf(t, h, "host-1")}
	_, _, pending := createSchedule(t, anon(h), asHost, `{"workflowId":"`+wf+`","name":"Pending","input":"x","every":"1h"}`)
	_, _, staged := createSchedule(t, anon(h), asHost, `{"workflowId":"`+wf+`","name":"Staged","input":"x","every":"1h","paused":true}`)
	_, _, mine := createSchedule(t, h, sameOriginFetch, `{"workflowId":"`+wf+`","name":"Mine","input":"x","every":"1h"}`)
	_, token := mintMCP(t, h)
	got := mcpOK(t, h, token, "query", map[string]any{"query": ownerInputSchedulesSQL})
	if !strings.Contains(got, pending) || !strings.Contains(got, staged) || strings.Contains(got, mine) || !strings.Contains(got, `"rowCount":2`) {
		t.Errorf("owner-input schedules = %s", got)
	}
}

// TestMCPScheduleApprovalBrowser runs testdata/mcp_schedule_browser.py in headless Chromium: an
// MCP Apps host renders show_schedule's card, which frames the presigned schedule panel without any
// login or cookies; Approve there starts the schedule and the card turns Approved, both with
// allow-same-origin and in T3 Code's opaque-origin sandbox. Skipped unless MCP_APP_BROWSER_OUT is
// set (What's New captures its screenshots).
func TestMCPScheduleApprovalBrowser(t *testing.T) {
	t.Parallel()
	out := os.Getenv("MCP_APP_BROWSER_OUT")
	if out == "" {
		t.Skip("MCP_APP_BROWSER_OUT not set")
	}
	if _, err := exec.LookPath("uv"); err != nil {
		t.Skip("uv not available")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	baseURL := "http://" + ln.Addr().String()
	h, _ := dbServerWithPublicURL(t, baseURL)
	srv := &httptest.Server{Listener: ln, Config: &http.Server{Handler: anon(h)}}
	srv.Start()
	t.Cleanup(srv.Close)

	sendReport(t, h, wfReport())
	wf := scheduleWorkflow(t, h)
	asHost := map[string]string{"Authorization": "Bearer " + keyOf(t, h, "host-1")}
	_, _, first := createSchedule(t, anon(h), asHost, `{"workflowId":"`+wf+`","name":"Weekly dependency report","input":"List the dependencies with new releases this week.\n\nOpen one issue per major upgrade, with its changelog.","cron":"0 9 * * 1","timezone":"America/New_York","maxRuns":26,"source":"agent:release-helper"}`)
	_, _, second := createSchedule(t, anon(h), asHost, `{"workflowId":"`+wf+`","name":"Nightly link check","input":"Check every link on the docs site.","every":"24h"}`)
	_, token := mintMCP(t, h)

	cmd := exec.CommandContext(t.Context(), "uv", "run", "--with", "playwright", "python",
		filepath.Join("testdata", "mcp_schedule_browser.py"), baseURL, token, first, second, out)
	cmd.Env = os.Environ()
	b, err := cmd.CombinedOutput()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 77 {
			t.Skipf("playwright/chromium unavailable: %s", strings.TrimSpace(string(b)))
		}
		t.Fatalf("MCP schedule browser check failed: %v\n%s", err, b)
	}
	for _, id := range []string{first, second} {
		if s := scheduleStatus(t, h, id); s != "active" {
			t.Errorf("schedule %s = %s, want active", id, s)
		}
	}
}
