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

	"github.com/zachlatta/intelligence/internal/workflow"
)

var signoffVersionAttrRe = regexp.MustCompile(`data-version="([0-9a-f-]{36}:[0-9]+)"`)

type shownSignoff struct {
	ID             string   `json:"id"`
	Status         string   `json:"status"`
	Kind           string   `json:"kind"`
	StepTitle      string   `json:"stepTitle"`
	NeedsDecision  bool     `json:"needsDecision"`
	AskEventID     int64    `json:"askEventId"`
	SecretsPending []string `json:"secretsPending"`
	SignoffURL     string   `json:"signoffURL"`
	EmbedURL       string   `json:"embedURL"`
}

func showSignoff(t *testing.T, h http.Handler, token, ref string) shownSignoff {
	t.Helper()
	got := mcpOK(t, h, token, "show_signoff", map[string]any{"id": ref})
	var s shownSignoff
	if err := json.Unmarshal([]byte(got), &s); err != nil {
		t.Fatalf("show_signoff %s: %s %v", ref, got, err)
	}
	return s
}

// signoffPanel loads the signed panel at embedURL and returns its body and the version (the ask) it shows.
func signoffPanel(t *testing.T, h http.Handler, embedURL string) (string, string) {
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
		t.Errorf("sign-off panel set cookies: %+v", rec.Result().Cookies())
	}
	if csp := rec.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "form-action 'self'") {
		t.Errorf("sign-off panel CSP = %q", csp)
	}
	body := rec.Body.String()
	version := ""
	if m := signoffVersionAttrRe.FindStringSubmatch(body); len(m) == 2 {
		version = m[1]
	}
	return body, version
}

// decideSignoff posts the panel's form and returns the status and the redirect's query.
func decideSignoff(t *testing.T, h http.Handler, run, action string, form url.Values, headers map[string]string) (int, url.Values) {
	t.Helper()
	rec := call(t, anon(h), "POST", "/embed/form/signoffs/"+run+"/"+action, form.Encode(), headers)
	if rec.Code != http.StatusSeeOther {
		return rec.Code, nil
	}
	loc, err := url.Parse(rec.Header().Get("Location"))
	if err != nil || loc.Path != "/embed/signoffs/"+run {
		t.Fatalf("decide %s redirect = %q", action, rec.Header().Get("Location"))
	}
	if len(rec.Result().Cookies()) != 0 {
		t.Errorf("decide %s set cookies", action)
	}
	return rec.Code, loc.Query()
}

func signoffEvents(t *testing.T, h http.Handler, run string) string {
	t.Helper()
	var out string
	if err := h.(*testServer).d.Owner.QueryRow(t.Context(), `SELECT coalesce(string_agg(kind, ',' ORDER BY id), '') FROM workflow_run_events
		WHERE run_id = $1 AND kind IN ('ask', 'reply', 'signoff_approved')`, run).Scan(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

func signoffAttempts(t *testing.T, h http.Handler, run string) map[string]int {
	t.Helper()
	rows, err := h.(*testServer).d.Owner.Query(t.Context(), `SELECT action || ':' || outcome FROM signoff_inline_attempts WHERE run_id = $1 ORDER BY id`, run)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out[s]++
	}
	return out
}

func runStatus(t *testing.T, h http.Handler, run string) string {
	t.Helper()
	var s string
	if err := h.(*testServer).d.Owner.QueryRow(t.Context(), `SELECT status FROM workflow_runs WHERE id = $1`, run).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

// v1SignoffWorkflow is a V1 workflow that builds, signs off (requireHumanSignoff as given) and lands.
func v1SignoffWorkflow(t *testing.T, h http.Handler, repo string, required bool) string {
	t.Helper()
	return createWorkflow(t, h, workflow.Definition{
		Host:    "host-1",
		Trigger: workflow.TriggerManual,
		Project: workflow.Project{Mode: workflow.ProjectFixed, Directory: repo},
		Orchestrator: workflow.Orchestrator{
			Provider: "claude", Model: "opus", Instructions: "Orchestrate.",
		},
		Steps: []workflow.Step{
			{ID: "build", Kind: workflow.KindStep, Title: "Build", Instructions: "Build {{input}}."},
			{ID: "signoff", Kind: workflow.KindSignoff, Title: "Zach's sign-off", Instructions: "Ask Zach to sign off.", RequireHumanSignoff: required},
			{ID: "land", Kind: workflow.KindStep, Title: "Land", Instructions: "Land it."},
		},
	})
}

// TestMCPShowSignoffOrdinaryV1: a V1 run asks on a sign-off step without requireHumanSignoff (as the
// Factory Task's sign-off does). show_signoff gives the chat a card whose signed panel shows the
// ask without cookies, with Approve sign-off and a separate Reply. Holding the tool's result (the
// link and the version) decides nothing without the owner's password, from any origin or credential.
// A reply with the password answers without approving; an identical re-ask is a new ask, so the
// panel that showed the old one is refused; the owner approves the new one with the password.
func TestMCPShowSignoffOrdinaryV1(t *testing.T) {
	t.Parallel()
	h, _ := dbServerWithPublicURL(t, "https://intel.example.test")
	host := sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := v1SignoffWorkflow(t, h, "/w/app", false)
	run := launchedRun(t, h, host, wf, "Fix the docs", "orch-1")
	_, token := mintMCP(t, h)

	// Not on a sign-off step: show_signoff says so.
	if got := mcpRaw(t, h, token, "tools/call", map[string]any{"name": "show_signoff", "arguments": map[string]any{"id": run}}); !strings.Contains(got, `"isError":true`) || !strings.Contains(got, "not on a sign-off step") {
		t.Errorf("show_signoff on a build step = %s", got)
	}
	if code, msg := move(t, h, key, run, map[string]string{"move": "next", "summary": "Built"}); code != http.StatusOK {
		t.Fatalf("next = %d %s", code, msg)
	}
	// On the step but not asked yet: nothing to decide.
	if s := showSignoff(t, h, token, run); s.NeedsDecision || s.EmbedURL != "" || s.Kind != workflow.SignoffOrdinary {
		t.Errorf("show_signoff before the ask = %+v", s)
	}
	if code, msg := move(t, h, key, run, map[string]string{"move": "ask", "note": "Approve the <b>docs</b> change?"}); code != http.StatusOK {
		t.Fatalf("ask = %d %s", code, msg)
	}
	succeed(t, host, host.command(), `{}`) // the ask's park

	var shown shownSignoff
	for _, ref := range []string{run, run[:8], strings.ToUpper(run[:8])} {
		shown = showSignoff(t, h, token, ref)
		if shown.ID != run || shown.Status != workflow.Waiting || shown.Kind != workflow.SignoffOrdinary || !shown.NeedsDecision ||
			shown.StepTitle != "Zach's sign-off" || shown.AskEventID == 0 || shown.SignoffURL != "https://intel.example.test/workflow-runs/"+run {
			t.Errorf("show_signoff %s = %+v", ref, shown)
		}
		if !strings.HasPrefix(shown.EmbedURL, "https://intel.example.test/embed/signoffs/"+run+"?ask="+jsonNumber(shown.AskEventID)+"&token=") {
			t.Fatalf("show_signoff %s embedURL = %q", ref, shown.EmbedURL)
		}
	}
	if ev := signoffEvents(t, h, run); ev != "ask" {
		t.Errorf("show_signoff wrote events: %s", ev)
	}
	tok := extractEmbedToken(t, shown.EmbedURL)
	// The token is a sign-off's: it opens no proposal, schedule or agent token panel.
	for _, path := range []string{"/embed/workflow-proposals/", "/embed/workflow-schedules/", "/embed/agent-tokens/"} {
		if b := call(t, anon(h), "GET", path+run+"?token="+url.QueryEscape(tok), "", nil).Body.String(); !strings.Contains(b, `data-state="invalid"`) {
			t.Errorf("a sign-off token opened %s", path)
		}
	}

	body, version := signoffPanel(t, h, shown.EmbedURL+"&theme=dark")
	for _, want := range []string{`data-state="ready"`, `data-kind="signoff"`, `data-theme="dark"`, "Approve the &lt;b&gt;docs&lt;/b&gt; change?",
		"Zach&#39;s sign-off", "Fix the docs", "host-1",
		`type="password"`, `name="password"`, `autocomplete="current-password"`,
		`action="/embed/form/signoffs/` + run + `/approve"`, `action="/embed/form/signoffs/` + run + `/reply"`, "Approve sign-off", "Reply without approving"} {
		if !strings.Contains(body, want) {
			t.Errorf("sign-off panel missing %q", want)
		}
	}
	if strings.Contains(body, "<b>docs</b>") {
		t.Errorf("sign-off panel renders the ask as HTML")
	}
	if version != run+":"+jsonNumber(shown.AskEventID) {
		t.Fatalf("panel version = %q, want the ask %d", version, shown.AskEventID)
	}

	form := func(extra url.Values) url.Values {
		f := url.Values{"token": {tok}, "version": {version}}
		for k, v := range extra {
			f[k] = v
		}
		return f
	}
	// What the MCP result alone gives decides nothing, from any origin or credential.
	mainCookie := signInAs(t, h)
	for name, tc := range map[string]struct {
		action  string
		form    url.Values
		headers map[string]string
		want    int
		err     string
	}{
		"no password":       {"approve", form(nil), opaqueForm, http.StatusSeeOther, "bad_password"},
		"no password reply": {"reply", form(url.Values{"text": {"Ship it"}}), opaqueForm, http.StatusSeeOther, "bad_password"},
		"wrong password":    {"approve", form(url.Values{"password": {"not the password"}}), opaqueForm, http.StatusSeeOther, "bad_password"},
		"MCP token as pw":   {"approve", form(url.Values{"password": {token}}), opaqueForm, http.StatusSeeOther, "bad_password"},
		"host key as pw":    {"approve", form(url.Values{"password": {key}}), opaqueForm, http.StatusSeeOther, "bad_password"},
		"bearer MCP token":  {"approve", form(url.Values{"password": {testPassword}}), map[string]string{"Authorization": "Bearer " + token, "Content-Type": "application/x-www-form-urlencoded", "Origin": "null"}, http.StatusUnauthorized, ""},
		"no link token":     {"approve", url.Values{"version": {version}, "password": {testPassword}}, opaqueForm, http.StatusUnauthorized, ""},
		"named cross-site":  {"approve", form(url.Values{"password": {testPassword}}), map[string]string{"Content-Type": "application/x-www-form-urlencoded", "Origin": "https://evil.example", "Sec-Fetch-Site": "cross-site", "Sec-Fetch-Mode": "navigate"}, http.StatusForbidden, ""},
		"fetch, not a form": {"approve", form(url.Values{"password": {testPassword}}), map[string]string{"Content-Type": "application/x-www-form-urlencoded", "Origin": "null", "Sec-Fetch-Mode": "cors"}, http.StatusForbidden, ""},
		"JSON body":         {"approve", form(url.Values{"password": {testPassword}}), map[string]string{"Content-Type": "application/json", "Origin": "null"}, http.StatusForbidden, ""},
	} {
		code, q := decideSignoff(t, h, run, tc.action, tc.form, tc.headers)
		if code != tc.want || (tc.err != "" && q.Get("err") != tc.err) {
			t.Errorf("%s: %d %v, want %d err=%s", name, code, q, tc.want, tc.err)
		}
	}
	// No JSON or main-API route decides with the presigned link, and the MCP has no decision tool.
	for _, path := range []string{"/embed/api/signoffs/" + run + "/approve", "/api/workflow-runs/" + run + "/reply"} {
		if r := call(t, anon(h), "POST", path, `{"text":"ok","approve":true}`, embedJSON(tok)); r.Code/100 == 2 {
			t.Errorf("POST %s with the presigned link = %d", path, r.Code)
		}
	}
	withMainCookie := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { r.AddCookie(mainCookie); anon(h).ServeHTTP(w, r) })
	if r := call(t, withMainCookie, "POST", "/embed/form/signoffs/"+run+"/approve", form(nil).Encode(), opaqueForm); strings.Contains(r.Header().Get("Location"), "decided=") {
		t.Errorf("a main session cookie decided inline without the password: %s", r.Header().Get("Location"))
	}
	for _, tool := range []string{"approve_signoff", "decide_signoff", "reply_signoff"} {
		if strings.Contains(mcpRaw(t, h, token, "tools/list", nil), `"`+tool+`"`) {
			t.Errorf("tools/list offers %s", tool)
		}
	}
	if ev, st := signoffEvents(t, h, run), runStatus(t, h, run); ev != "ask" || st != workflow.Waiting {
		t.Fatalf("a refused decision changed the run: %s %s", ev, st)
	}

	// A reply, with the password, answers without approving; an empty one is refused.
	if code, q := decideSignoff(t, h, run, "reply", form(url.Values{"password": {testPassword}, "text": {"  "}}), opaqueForm); code != http.StatusSeeOther || q.Get("err") != "refused" {
		t.Errorf("empty reply = %d %v", code, q)
	}
	code, q := decideSignoff(t, h, run, "reply", form(url.Values{"password": {testPassword}, "text": {"Shorten the title first."}, "theme": {"dark"}}), opaqueForm)
	if code != http.StatusSeeOther || q.Get("decided") != "reply" || q.Get("theme") != "dark" || q.Get("token") != tok {
		t.Fatalf("reply = %d %v", code, q)
	}
	if ev := signoffEvents(t, h, run); ev != "ask,reply" {
		t.Fatalf("after the inline reply the events are %s", ev)
	}
	cmd := nextMessage(t, host)
	if !strings.Contains(string(cmd.Args), "Zach replied to your note") || !strings.Contains(string(cmd.Args), "Shorten the title first.") || strings.Contains(string(cmd.Args), "approved") {
		t.Fatalf("orchestrator got %s", cmd.Args)
	}
	succeed(t, host, cmd, `{}`)
	body, _ = signoffPanel(t, h, shown.EmbedURL+"&decided=reply")
	if !strings.Contains(body, `data-decided="reply"`) || strings.Contains(body, `name="password"`) {
		t.Errorf("panel after the reply still decides: %s", body)
	}
	// The same form again: the ask it showed was answered.
	if code, q := decideSignoff(t, h, run, "approve", form(url.Values{"password": {testPassword}}), opaqueForm); code != http.StatusSeeOther || q.Get("err") != "changed" {
		t.Errorf("approve after the reply = %d %v, want err=changed", code, q)
	}

	// The run asks again in the same words: a new ask. The old panel's version decides nothing.
	if code, msg := move(t, h, key, run, map[string]string{"move": "ask", "note": "Approve the <b>docs</b> change?"}); code != http.StatusOK {
		t.Fatalf("re-ask = %d %s", code, msg)
	}
	succeed(t, host, host.command(), `{}`)
	if code, q := decideSignoff(t, h, run, "approve", form(url.Values{"password": {testPassword}}), opaqueForm); code != http.StatusSeeOther || q.Get("err") != "changed" {
		t.Errorf("approve of the earlier identical ask = %d %v, want err=changed", code, q)
	}
	again := showSignoff(t, h, token, run)
	if again.AskEventID <= shown.AskEventID || !again.NeedsDecision {
		t.Fatalf("show_signoff after the re-ask = %+v", again)
	}
	_, version2 := signoffPanel(t, h, again.EmbedURL)
	if version2 == version || version2 != run+":"+jsonNumber(again.AskEventID) {
		t.Fatalf("re-ask panel version = %q (was %q)", version2, version)
	}
	code, q = decideSignoff(t, h, run, "approve", url.Values{"token": {extractEmbedToken(t, again.EmbedURL)}, "version": {version2}, "password": {testPassword}, "text": {"Docs only."}}, opaqueForm)
	if code != http.StatusSeeOther || q.Get("decided") != "approve" {
		t.Fatalf("approve = %d %v", code, q)
	}
	if ev := signoffEvents(t, h, run); ev != "ask,reply,ask,reply,signoff_approved" {
		t.Fatalf("after the inline approval the events are %s", ev)
	}
	cmd = nextMessage(t, host)
	if !strings.Contains(string(cmd.Args), "Zach explicitly approved this sign-off step") || !strings.Contains(string(cmd.Args), "Docs only.") {
		t.Fatalf("orchestrator got %s", cmd.Args)
	}
	succeed(t, host, cmd, `{}`)
	if after := showSignoff(t, h, token, run); after.NeedsDecision || after.EmbedURL != "" || after.Status != workflow.Running {
		t.Errorf("show_signoff after approval = %+v", after)
	}
	counts := signoffAttempts(t, h, run)
	// Three wrong passwords; three without one (one with a main session cookie), an empty reply and
	// two stale approvals refused; one reply; one approval.
	if counts["approve:bad_password"] != 3 || counts["reply:refused"] != 2 || counts["approve:refused"] != 4 ||
		counts["reply:replied"] != 1 || counts["approve:approved"] != 1 || len(counts) != 5 {
		t.Errorf("inline attempts = %v", counts)
	}
	var asks int
	if err := h.(*testServer).d.Owner.QueryRow(t.Context(), `SELECT count(DISTINCT ask_event_id) FROM signoff_inline_attempts WHERE run_id = $1 AND outcome IN ('approved', 'replied')`, run).Scan(&asks); err != nil || asks != 2 {
		t.Errorf("decisions name %d asks (%v), want 2", asks, err)
	}
}

func jsonNumber(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}

// TestMCPShowSignoffRequiredV1: on a requireHumanSignoff step, an inline reply (with the password)
// does not let the run past; only Approve sign-off does, and then the orchestrator moves on.
func TestMCPShowSignoffRequiredV1(t *testing.T) {
	t.Parallel()
	h, _ := dbServerWithPublicURL(t, "https://intel.example.test")
	host := sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := v1SignoffWorkflow(t, h, "/w/app", true)
	run := launchedRun(t, h, host, wf, "Fix the docs", "orch-1")
	_, token := mintMCP(t, h)
	if code, msg := move(t, h, key, run, map[string]string{"move": "next", "summary": "Built"}); code != http.StatusOK {
		t.Fatalf("next = %d %s", code, msg)
	}
	ask := func() (shownSignoff, url.Values) {
		if code, msg := move(t, h, key, run, map[string]string{"move": "ask", "note": "Sign off the docs?"}); code != http.StatusOK {
			t.Fatalf("ask = %d %s", code, msg)
		}
		succeed(t, host, host.command(), `{}`)
		s := showSignoff(t, h, token, run)
		if s.Kind != workflow.SignoffRequired || !s.NeedsDecision || s.EmbedURL == "" {
			t.Fatalf("show_signoff = %+v", s)
		}
		body, version := signoffPanel(t, h, s.EmbedURL)
		if !strings.Contains(body, "Only Approve sign-off moves this run past the step") {
			t.Errorf("required sign-off panel does not say a reply will not approve: %s", body)
		}
		return s, url.Values{"token": {extractEmbedToken(t, s.EmbedURL)}, "version": {version}, "password": {testPassword}}
	}
	_, f := ask()
	f.Set("text", "Looks good, approved")
	if code, q := decideSignoff(t, h, run, "reply", f, opaqueForm); code != http.StatusSeeOther || q.Get("decided") != "reply" {
		t.Fatalf("reply = %d %v", code, q)
	}
	cmd := nextMessage(t, host)
	if !strings.Contains(string(cmd.Args), "WITHOUT approving sign-off") {
		t.Fatalf("orchestrator got %s", cmd.Args)
	}
	succeed(t, host, cmd, `{}`)
	if code, _ := move(t, h, key, run, map[string]string{"move": "next", "summary": "He said approved"}); code != http.StatusConflict {
		t.Fatalf("next after an inline reply = %d, want 409", code)
	}
	_, f = ask()
	if code, q := decideSignoff(t, h, run, "approve", f, opaqueForm); code != http.StatusSeeOther || q.Get("decided") != "approve" {
		t.Fatalf("approve = %d %v", code, q)
	}
	succeed(t, host, nextMessage(t, host), `{}`)
	if code, msg := move(t, h, key, run, map[string]string{"move": "next", "summary": "Approved"}); code != http.StatusOK {
		t.Fatalf("next after inline approval = %d %s", code, msg)
	}
}

// TestMCPShowSignoffLeavesSecretsToTheRunPage: a sign-off ask that waits on secrets gets no inline
// panel: show_signoff names the secrets (never values) and gives no embedURL, and a form posted
// anyway is refused, so a reply cannot dismiss them.
func TestMCPShowSignoffLeavesSecretsToTheRunPage(t *testing.T) {
	t.Parallel()
	h, d := dbServerWithPublicURL(t, "https://intel.example.test")
	key, run := setupRunningWorkflowWith(t, h, d, workflow.Step{ID: "signoff", Kind: workflow.KindSignoff, Title: "Sign-off", Instructions: "Ask."})
	_, token := mintMCP(t, h)
	if code, msg := moveAny(t, h, key, run, map[string]any{"move": "ask", "note": "Approve, and give me the token?", "secrets": []map[string]string{{"name": "Deploy token"}}}); code != http.StatusOK {
		t.Fatalf("ask with a secret = %d %s", code, msg)
	}
	s := showSignoff(t, h, token, run)
	if !s.NeedsDecision || s.EmbedURL != "" || len(s.SecretsPending) != 1 || s.SecretsPending[0] != "Deploy token" {
		t.Fatalf("show_signoff with a secret = %+v", s)
	}
	// A link signed for the run anyway (as one handed out before the secret was asked for).
	var account int64
	if err := d.Owner.QueryRow(t.Context(), `SELECT account_id FROM workflow_runs WHERE id = $1`, run).Scan(&account); err != nil {
		t.Fatal(err)
	}
	link := h.(*testServer).srv.embedSignoffURL(account, run, s.AskEventID)
	body, version := signoffPanel(t, h, link)
	if strings.Contains(body, `name="password"`) || !strings.Contains(body, "Deploy token") || version == "" {
		t.Errorf("panel of a run waiting on secrets: %s", body)
	}
	tok := extractEmbedToken(t, link)
	for _, action := range []string{"approve", "reply"} {
		code, q := decideSignoff(t, h, run, action, url.Values{"token": {tok}, "version": {version}, "password": {testPassword}, "text": {"no"}}, opaqueForm)
		if code != http.StatusSeeOther || q.Get("err") != "secrets" {
			t.Errorf("%s while secrets wait = %d %v, want err=secrets", action, code, q)
		}
	}
	var pending int
	if err := d.Owner.QueryRow(t.Context(), `SELECT count(*) FROM workflow_run_secrets WHERE run_id = $1 AND status = 'pending'`, run).Scan(&pending); err != nil || pending != 1 {
		t.Errorf("pending secrets after inline tries = %d (%v)", pending, err)
	}
	if st := runStatus(t, h, run); st != workflow.Waiting {
		t.Errorf("run is %s", st)
	}
}

// TestMCPSignoffInlineLockout: wrong passwords in any inline panel (agent token or sign-off) count
// against one budget per account; past it, the sign-off panel refuses even the right password.
func TestMCPSignoffInlineLockout(t *testing.T) {
	t.Parallel()
	h, _ := dbServerWithPublicURL(t, "https://intel.example.test")
	host := sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := v1SignoffWorkflow(t, h, "/w/app", false)
	run := launchedRun(t, h, host, wf, "Fix the docs", "orch-1")
	_, token := mintMCP(t, h)
	if code, msg := move(t, h, key, run, map[string]string{"move": "next", "summary": "Built"}); code != http.StatusOK {
		t.Fatalf("next = %d %s", code, msg)
	}
	if code, msg := move(t, h, key, run, map[string]string{"move": "ask", "note": "Sign off?"}); code != http.StatusOK {
		t.Fatalf("ask = %d %s", code, msg)
	}
	s := showSignoff(t, h, token, run)
	_, version := signoffPanel(t, h, s.EmbedURL)
	f := url.Values{"token": {extractEmbedToken(t, s.EmbedURL)}, "version": {version}}

	req := requestAgentToken(t, h, key, `{"scope":"all","actions":["approve"],"ttl":"1h"}`)
	at := showAgentToken(t, h, token, req.ID)
	_, atVersion := agentTokenPanel(t, h, at.EmbedURL)
	for range 3 {
		decideInline(t, h, req.ID, "deny", url.Values{"token": {extractEmbedToken(t, at.EmbedURL)}, "version": {atVersion}, "password": {"wrong"}}, opaqueForm)
	}
	for range workflow.MaxAgentTokenInlinePasswordFailures - 3 {
		f.Set("password", "wrong")
		if code, q := decideSignoff(t, h, run, "approve", f, opaqueForm); code != http.StatusSeeOther || q.Get("err") != "bad_password" {
			t.Fatalf("wrong password = %d %v", code, q)
		}
	}
	f.Set("password", testPassword)
	if code, q := decideSignoff(t, h, run, "approve", f, opaqueForm); code != http.StatusSeeOther || q.Get("err") != "locked" {
		t.Fatalf("right password after the budget = %d %v, want err=locked", code, q)
	}
	if code, q := decideInline(t, h, req.ID, "deny", url.Values{"token": {extractEmbedToken(t, at.EmbedURL)}, "version": {atVersion}, "password": {testPassword}}, opaqueForm); code != http.StatusSeeOther || q.Get("err") != "locked" {
		t.Fatalf("agent token panel after the shared budget = %d %v, want err=locked", code, q)
	}
	if ev := signoffEvents(t, h, run); ev != "ask" {
		t.Errorf("locked out, the run got %s", ev)
	}
}

// TestMCPOwnerInputListsParkedSignoffs: the owner-input guide's runs query lists runs waiting on an
// ask and runs parked for sign-off alike, saying which needs a sign-off, and sends agents to
// show_signoff.
func TestMCPOwnerInputListsParkedSignoffs(t *testing.T) {
	t.Parallel()
	h, d := dbServerWithPublicURL(t, "https://intel.example.test")
	host := sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := v1SignoffWorkflow(t, h, "/w/app", false)
	asking := launchedRun(t, h, host, wf, "Asks on build", "orch-1")
	if code, msg := move(t, h, key, asking, map[string]string{"move": "ask", "note": "Which file?"}); code != http.StatusOK {
		t.Fatalf("ask = %d %s", code, msg)
	}
	succeed(t, host, host.command(), `{}`)
	signing := launchedRun(t, h, host, wf, "Asks to sign off", "orch-2")
	if code, msg := move(t, h, key, signing, map[string]string{"move": "next", "summary": "Built"}); code != http.StatusOK {
		t.Fatalf("next = %d %s", code, msg)
	}
	if code, msg := move(t, h, key, signing, map[string]string{"move": "ask", "note": "Sign off?"}); code != http.StatusOK {
		t.Fatalf("ask = %d %s", code, msg)
	}
	succeed(t, host, host.command(), `{}`)
	parked := launchedRun(t, h, host, wf, "Parked for sign-off", "orch-3")
	// A V2 run parked for its sign-off, as the sign-off policy leaves it (TestV2SignoffMigrationNeedsZachAndParks plays it for real).
	if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET status = 'parked_signoff', step = 1, note = 'Please sign off the new table.' WHERE id = $1`, parked); err != nil {
		t.Fatal(err)
	}
	_, token := mintMCP(t, h)
	var res struct {
		Columns []struct {
			Name string `json:"name"`
		} `json:"columns"`
		Rows [][]any `json:"rows"`
	}
	if err := json.Unmarshal([]byte(mcpOK(t, h, token, "query", map[string]any{"query": ownerInputRunsSQL})), &res); err != nil {
		t.Fatal(err)
	}
	col := map[string]int{}
	for i, c := range res.Columns {
		col[c.Name] = i
	}
	got := map[string]string{}
	for _, r := range res.Rows {
		got[r[col["id"]].(string)] = r[col["status"]].(string) + " " + r[col["needs"]].(string)
	}
	want := map[string]string{asking: "waiting reply", signing: "waiting signoff", parked: "parked_signoff signoff"}
	for id, w := range want {
		if got[id] != w {
			t.Errorf("owner input run %s = %q, want %q (all %v)", id, got[id], w, got)
		}
	}
	guide := ownerInputGuide("https://intel.example.test")
	for _, w := range []string{"parked_signoff", "show_signoff"} {
		if !strings.Contains(guide, w) {
			t.Errorf("owner-input guide does not mention %s", w)
		}
	}
}

// TestMCPShowSignoffParkedV2: a V2 run whose change touches a migration parks for Zach's sign-off
// (parked_signoff, played for real). show_signoff shows it with the policy's reasons and the
// changed files; an inline reply leaves it needing approval, and Approve sign-off with the
// password lets the orchestrator move past the step.
func TestMCPShowSignoffParkedV2(t *testing.T) {
	t.Parallel()
	g := newV2RigWith(t, nil, func(c *Config) { c.PublicURL = "https://intel.example.test" })
	wf := g.workflow("Ship schema", signoffDefinition(g.repo, "", false))
	run, work := g.startedRun(wf, "Add a table")
	g.commit(work, "internal/db/migrations/20261205T0600_add_table.sql", "CREATE TABLE t (id int);\n")
	g.workMove(run, `{"move":"next","summary":"built it"}`)
	g.deliver()
	g.move(run, `{"move":"ask","note":"Please sign off the new table."}`)
	if status, _, _ := g.run(run); status != workflow.ParkedSignoff {
		t.Fatalf("after its ask the run is %s", status)
	}
	_, token := mintMCP(t, g.h)
	s := showSignoff(t, g.h, token, run[:8])
	if s.ID != run || s.Status != workflow.ParkedSignoff || s.Kind != workflow.SignoffParked || !s.NeedsDecision || s.EmbedURL == "" {
		t.Fatalf("show_signoff = %+v", s)
	}
	body, version := signoffPanel(t, g.h, s.EmbedURL)
	for _, want := range []string{"Please sign off the new table.", "migration: internal/db/migrations/20261205T0600_add_table.sql",
		"internal/db/migrations/20261205T0600_add_table.sql", "Only Approve sign-off moves this run past the step", "Ship schema"} {
		if !strings.Contains(body, want) {
			t.Errorf("parked sign-off panel missing %q", want)
		}
	}
	f := url.Values{"token": {extractEmbedToken(t, s.EmbedURL)}, "version": {version}, "password": {testPassword}, "text": {"Ship it"}}
	if code, q := decideSignoff(t, g.h, run, "approve", f, opaqueForm); code != http.StatusSeeOther || q.Get("decided") != "approve" {
		t.Fatalf("approve = %d %v", code, q)
	}
	if status, _, _ := g.run(run); status != workflow.Running {
		t.Fatalf("after inline approval the run is %s", status)
	}
	if code, body := g.moveCode(run, `{"move":"next","summary":"Zach signed off"}`); code != http.StatusOK {
		t.Fatalf("next after inline approval: %d %s", code, body)
	}
}

// TestMCPSignoffLinkIsBoundToItsAsk: a signed link opens the one ask it was signed for. Reopened
// in an old chat after the run asked again (for a secret this time), it shows the old ask in its
// own words, says it no longer waits on it, and shows nothing later: not the new question, not the
// secret's name, no controls. Its token decides nothing for the new ask, even naming it, and a
// link with its ask changed is invalid.
func TestMCPSignoffLinkIsBoundToItsAsk(t *testing.T) {
	t.Parallel()
	h, d := dbServerWithPublicURL(t, "https://intel.example.test")
	key, run := setupRunningWorkflowWith(t, h, d, workflow.Step{ID: "signoff", Kind: workflow.KindSignoff, Title: "Sign-off", Instructions: "Ask."})
	_, token := mintMCP(t, h)
	if code, msg := moveAny(t, h, key, run, map[string]any{"move": "ask", "note": "First question: approve the docs?"}); code != http.StatusOK {
		t.Fatalf("ask = %d %s", code, msg)
	}
	old := showSignoff(t, h, token, run)
	oldTok := extractEmbedToken(t, old.EmbedURL)
	_, oldVersion := signoffPanel(t, h, old.EmbedURL)
	// The owner replies on the run page; the run asks again, now for a secret.
	if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+run+"/reply", `{"text":"Which docs?"}`, sameOriginFetch); rec.Code/100 != 2 {
		t.Fatalf("reply = %d %s", rec.Code, rec.Body)
	}
	if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET status = 'running' WHERE id = $1`, run); err != nil {
		t.Fatal(err)
	}
	if code, msg := moveAny(t, h, key, run, map[string]any{"move": "ask", "note": "Second question: the billing key?", "secrets": []map[string]string{{"name": "Billing key"}}}); code != http.StatusOK {
		t.Fatalf("second ask = %d %s", code, msg)
	}
	body, version := signoffPanel(t, h, old.EmbedURL)
	if !strings.Contains(body, `data-state="replaced"`) || !strings.Contains(body, "First question: approve the docs?") || version != oldVersion {
		t.Errorf("old link after a new ask: %s", body)
	}
	for _, later := range []string{"Second question", "Billing key", `name="password"`, "Waiting on"} {
		if strings.Contains(body, later) {
			t.Errorf("old link shows %q from after its ask", later)
		}
	}
	now := showSignoff(t, h, token, run)
	if now.AskEventID == old.AskEventID {
		t.Fatal("the new ask has the old ask's id")
	}
	newVersion := run + ":" + jsonNumber(now.AskEventID)
	// The old token cannot name the new ask, and its own ask is no longer waited on.
	if code, _ := decideSignoff(t, h, run, "reply", url.Values{"token": {oldTok}, "version": {newVersion}, "password": {testPassword}, "text": {"x"}}, opaqueForm); code != http.StatusUnauthorized {
		t.Errorf("old token naming the new ask = %d, want 401", code)
	}
	if code, q := decideSignoff(t, h, run, "reply", url.Values{"token": {oldTok}, "version": {oldVersion}, "password": {testPassword}, "text": {"x"}}, opaqueForm); code != http.StatusSeeOther || q.Get("err") != "changed" {
		t.Errorf("old token on its own ask = %d %v, want err=changed", code, q)
	}
	u, _ := url.Parse(old.EmbedURL)
	q := u.Query()
	q.Set("ask", jsonNumber(now.AskEventID))
	u.RawQuery = q.Encode()
	if b, _ := signoffPanel(t, h, u.String()); !strings.Contains(b, `data-state="invalid"`) || strings.Contains(b, "Second question") {
		t.Errorf("old token with the new ask's id: %s", b)
	}
	var pending int
	if err := d.Owner.QueryRow(t.Context(), `SELECT count(*) FROM workflow_run_secrets WHERE run_id = $1 AND status = 'pending'`, run).Scan(&pending); err != nil || pending != 1 {
		t.Errorf("pending secrets = %d (%v)", pending, err)
	}
}

// TestMCPSignoffDecisionAndAuditCommitTogether: an inline decision and its audit row are one
// transaction: when the audit row cannot be written, the sign-off is not given either.
func TestMCPSignoffDecisionAndAuditCommitTogether(t *testing.T) {
	t.Parallel()
	h, d := dbServerWithPublicURL(t, "https://intel.example.test")
	key, run := setupRunningWorkflowWith(t, h, d, workflow.Step{ID: "signoff", Kind: workflow.KindSignoff, Title: "Sign-off", Instructions: "Ask.", RequireHumanSignoff: true})
	_, token := mintMCP(t, h)
	if code, msg := moveAny(t, h, key, run, map[string]any{"move": "ask", "note": "Sign off?"}); code != http.StatusOK {
		t.Fatalf("ask = %d %s", code, msg)
	}
	s := showSignoff(t, h, token, run)
	_, version := signoffPanel(t, h, s.EmbedURL)
	f := url.Values{"token": {extractEmbedToken(t, s.EmbedURL)}, "version": {version}, "password": {testPassword}}
	// Make the audit row of a decision made impossible to write.
	if _, err := d.Owner.Exec(t.Context(), `CREATE FUNCTION refuse_decided_audit() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN IF NEW.outcome IN ('approved', 'replied') THEN RAISE EXCEPTION 'audit unavailable'; END IF; RETURN NEW; END $$;
		CREATE TRIGGER refuse_decided_audit BEFORE INSERT ON signoff_inline_attempts FOR EACH ROW EXECUTE FUNCTION refuse_decided_audit()`); err != nil {
		t.Fatal(err)
	}
	if code, _ := decideSignoff(t, h, run, "approve", f, opaqueForm); code != http.StatusInternalServerError {
		t.Fatalf("approve without its audit = %d, want 500", code)
	}
	if ev, st := signoffEvents(t, h, run), runStatus(t, h, run); ev != "ask" || st != workflow.Waiting {
		t.Fatalf("a decision whose audit failed still happened: %s %s", ev, st)
	}
	if _, err := d.Owner.Exec(t.Context(), `DROP TRIGGER refuse_decided_audit ON signoff_inline_attempts; DROP FUNCTION refuse_decided_audit()`); err != nil {
		t.Fatal(err)
	}
	if code, q := decideSignoff(t, h, run, "approve", f, opaqueForm); code != http.StatusSeeOther || q.Get("decided") != "approve" {
		t.Fatalf("approve = %d %v", code, q)
	}
	var n int
	if err := d.Owner.QueryRow(t.Context(), `SELECT count(*) FROM signoff_inline_attempts a JOIN workflow_run_events e ON e.id = a.ask_event_id
		WHERE a.run_id = $1 AND a.outcome = 'approved' AND e.kind = 'ask' AND e.id = $2`, run, s.AskEventID).Scan(&n); err != nil || n != 1 {
		t.Errorf("approved audit rows for the ask = %d (%v)", n, err)
	}
	if ev := signoffEvents(t, h, run); ev != "ask,reply,signoff_approved" {
		t.Errorf("events = %s", ev)
	}
}

// TestMCPSignoffBrowser runs testdata/mcp_signoff_browser.py in headless Chromium against synthetic
// runs waiting on a sign-off: an MCP Apps host renders show_signoff's card at 390 and 760 px, in T3
// Code's opaque-origin sandbox behind a host that knows only prefixed tool names (as PDW lists them),
// and in a same-origin sandbox. Only the owner's password decides: the MCP result alone changes
// nothing; the owner replies without approving one, approves another, and a parked V2 sign-off shows
// as such. Skipped unless MCP_APP_BROWSER_OUT is set (What's New captures its screenshots).
func TestMCPSignoffBrowser(t *testing.T) {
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
	h, d := dbServerWithPublicURL(t, baseURL)
	srv := &httptest.Server{Listener: ln, Config: &http.Server{Handler: anon(h)}}
	srv.Start()
	t.Cleanup(srv.Close)

	host := sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	asked := func(required bool, input, agent, note string) string {
		wf := v1SignoffWorkflow(t, h, "/w/"+agent, required)
		run := launchedRun(t, h, host, wf, input, agent)
		if code, msg := move(t, h, key, run, map[string]string{"move": "next", "summary": "Built"}); code != http.StatusOK {
			t.Fatalf("next = %d %s", code, msg)
		}
		if code, msg := move(t, h, key, run, map[string]string{"move": "ask", "note": note}); code != http.StatusOK {
			t.Fatalf("ask = %d %s", code, msg)
		}
		succeed(t, host, host.command(), `{}`)
		return run
	}
	ordinary := asked(false, "Tidy the docs index", "orch-a", "Approve the docs change? It renames two pages and fixes their links.")
	required := asked(true, "Rotate the docs search key", "orch-b", "Sign off the key rotation?")
	parked := asked(false, "Add the billing table", "orch-c", "Please sign off the new billing table.")
	// Parked as a V2 run's sign-off leaves it (TestMCPShowSignoffParkedV2 plays it for real).
	if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET status = 'parked_signoff', runtime = 'container' WHERE id = $1`, parked); err != nil {
		t.Fatal(err)
	}
	_, token := mintMCP(t, h)

	cmd := exec.CommandContext(t.Context(), "uv", "run", "--with", "playwright", "python",
		filepath.Join("testdata", "mcp_signoff_browser.py"), baseURL, token, testPassword, ordinary, required, parked, out)
	cmd.Env = os.Environ()
	b, err := cmd.CombinedOutput()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 77 {
			t.Skipf("playwright/chromium unavailable: %s", strings.TrimSpace(string(b)))
		}
		t.Fatalf("MCP sign-off browser check failed: %v\n%s", err, b)
	}
	if ev := signoffEvents(t, h, ordinary); ev != "ask,reply" {
		t.Errorf("ordinary run events = %s", ev)
	}
	if ev := signoffEvents(t, h, required); ev != "ask,reply,signoff_approved" {
		t.Errorf("required run events = %s", ev)
	}
}
