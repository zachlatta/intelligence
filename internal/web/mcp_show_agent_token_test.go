package web

import (
	"encoding/json"
	"errors"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/workflow"
)

var agentTokenVersionAttrRe = regexp.MustCompile(`data-version="([0-9a-f]{32})"`)

type shownAgentToken struct {
	ID            string `json:"id"`
	Status        string `json:"status"`
	NeedsDecision bool   `json:"needsDecision"`
	AgentTokenURL string `json:"agentTokenURL"`
	EmbedURL      string `json:"embedURL"`
}

func showAgentToken(t *testing.T, h http.Handler, token, ref string) shownAgentToken {
	t.Helper()
	got := mcpOK(t, h, token, "show_agent_token", map[string]any{"id": ref})
	var s shownAgentToken
	if err := json.Unmarshal([]byte(got), &s); err != nil {
		t.Fatalf("show_agent_token %s: %s %v", ref, got, err)
	}
	return s
}

// agentTokenRows is every agent token row and inline attempt: what show_agent_token must leave alone.
func agentTokenRows(t *testing.T, h http.Handler) string {
	t.Helper()
	var out string
	if err := h.(*testServer).d.Owner.QueryRow(t.Context(), `SELECT coalesce((SELECT json_agg(to_jsonb(a) ORDER BY a.id) FROM agent_approval_tokens a), '[]')::text
		|| coalesce((SELECT json_agg(to_jsonb(i) ORDER BY i.id) FROM agent_token_inline_attempts i), '[]')::text`).Scan(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

// agentTokenPanel loads the signed panel at embedURL and returns its body and the version it shows.
func agentTokenPanel(t *testing.T, h http.Handler, embedURL string) (string, string) {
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
		t.Errorf("agent token panel set cookies: %+v", rec.Result().Cookies())
	}
	if csp := rec.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "form-action 'self'") {
		t.Errorf("agent token panel CSP = %q", csp)
	}
	body := rec.Body.String()
	version := ""
	if m := agentTokenVersionAttrRe.FindStringSubmatch(body); len(m) == 2 {
		version = m[1]
	}
	return body, version
}

// opaqueForm is how a native form post arrives from a panel framed in T3 Code's sandbox.
var opaqueForm = map[string]string{"Content-Type": "application/x-www-form-urlencoded", "Origin": "null", "Sec-Fetch-Site": "cross-site", "Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "iframe"}

// decideInline posts the panel's form and returns the status and the redirect's query.
func decideInline(t *testing.T, h http.Handler, id, action string, form url.Values, headers map[string]string) (int, url.Values) {
	t.Helper()
	rec := call(t, anon(h), "POST", "/embed/form/agent-tokens/"+id+"/"+action, form.Encode(), headers)
	if rec.Code != http.StatusSeeOther {
		return rec.Code, nil
	}
	loc, err := url.Parse(rec.Header().Get("Location"))
	if err != nil || loc.Path != "/embed/agent-tokens/"+id {
		t.Fatalf("decide %s redirect = %q", action, rec.Header().Get("Location"))
	}
	if len(rec.Result().Cookies()) != 0 {
		t.Errorf("decide %s set cookies", action)
	}
	return rec.Code, loc.Query()
}

func agentTokenState(t *testing.T, h http.Handler, id string) (status, scope, scopeValue, actions string, ttl int, via, by string) {
	t.Helper()
	if err := h.(*testServer).d.Owner.QueryRow(t.Context(), `SELECT status, coalesce(scope, ''), coalesce(scope_value, ''),
		array_to_string(coalesce(actions, '{}'), ','), coalesce(ttl_seconds, 0), decided_via, decided_by
		FROM agent_approval_tokens WHERE id = $1`, id).Scan(&status, &scope, &scopeValue, &actions, &ttl, &via, &by); err != nil {
		t.Fatal(err)
	}
	return
}

func inlineAttempts(t *testing.T, h http.Handler, id string) []string {
	t.Helper()
	rows, err := h.(*testServer).d.Owner.Query(t.Context(), `SELECT action || ':' || outcome FROM agent_token_inline_attempts WHERE token_id = $1 ORDER BY id`, id)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}

// TestMCPShowAgentTokenNeedsTheOwnerToDecide: an agent asks for a token; show_agent_token gives
// the chat a card whose signed panel shows exactly what was asked (who, why, the workflow by name
// and id, the actions, the lifetime from approval) without cookies, and decides it inline like
// the other mutations' panels: by native form post with the presigned link, never asking for the
// account password again. Bearer credentials, a missing link, named cross-site origins, fetches
// and JSON bodies decide nothing. The owner narrows the actions and lifetime and approves;
// widening is refused; the decision is the same one-time claim and audit as on /agent-tokens; a
// repeat is refused.
func TestMCPShowAgentTokenDecidesInlineWithoutThePassword(t *testing.T) {
	t.Parallel()
	h, d := dbServerWithPublicURL(t, "https://intel.example.test")
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := scheduleWorkflow(t, h)
	req := requestAgentToken(t, h, key, `{"scope":"workflow","scopeValue":"`+wf+`","actions":["approve","input"],"ttl":"8h","reason":"Approve the <b>docs</b> sign-offs while Zach is away"}`)
	if !strings.Contains(req.Message, "show_agent_token") {
		t.Errorf("request message does not say how to show it inline: %s", req.Message)
	}
	_, token := mintMCP(t, h)
	before := agentTokenRows(t, h)

	var shown shownAgentToken
	for _, ref := range []string{req.ID, req.ID[:8], strings.ToUpper(req.ID[:8])} {
		raw := mcpOK(t, h, token, "show_agent_token", map[string]any{"id": ref})
		for _, secret := range []string{req.ClaimSecret, "iaptc_", "iapt_", "claim_hash", "token_hash", "claimSecret"} {
			if strings.Contains(raw, secret) {
				t.Fatalf("show_agent_token result has %q: %s", secret, raw)
			}
		}
		shown = showAgentToken(t, h, token, ref)
		if shown.ID != req.ID || shown.Status != "pending" || !shown.NeedsDecision ||
			shown.AgentTokenURL != "https://intel.example.test/agent-tokens#token-"+req.ID {
			t.Errorf("show_agent_token %s = %+v", ref, shown)
		}
		if !strings.HasPrefix(shown.EmbedURL, "https://intel.example.test/embed/agent-tokens/"+req.ID+"?token=") {
			t.Fatalf("show_agent_token %s embedURL = %q", ref, shown.EmbedURL)
		}
	}
	if after := agentTokenRows(t, h); after != before {
		t.Errorf("show_agent_token changed agent tokens:\nbefore %s\nafter  %s", before, after)
	}
	tok := extractEmbedToken(t, shown.EmbedURL)

	body, version := agentTokenPanel(t, h, shown.EmbedURL+"&theme=dark")
	for _, want := range []string{`data-state="ready"`, `data-kind="agent_token"`, `data-theme="dark"`, "agent-helper", "host-1",
		"Approve the &lt;b&gt;docs&lt;/b&gt; sign-offs while Zach is away", "Task from Intelligence", wf,
		"approve", "Approve a waiting run’s sign-off step", "input", "Reply to a run’s ask", "8 hours from approval",
		`value="approve" checked`, `value="input" checked`,
		`formaction="/embed/form/agent-tokens/` + req.ID + `/approve"`, `formaction="/embed/form/agent-tokens/` + req.ID + `/deny"`} {
		if !strings.Contains(body, want) {
			t.Errorf("agent token panel missing %q", want)
		}
	}
	if version == "" {
		t.Fatalf("agent token panel has no data-version: %s", body)
	}
	for _, unwanted := range []string{"<b>docs</b>", req.ClaimSecret, "iaptc_", `value="deny"`, `value="30d"`, `value="all"`,
		`type="password"`, `name="password"`, "Too many wrong passwords"} {
		if strings.Contains(body, unwanted) {
			t.Errorf("agent token panel has %q (it may only keep or narrow what was asked)", unwanted)
		}
	}

	form := func(extra url.Values) url.Values {
		f := url.Values{"token": {tok}, "version": {version}}
		for k, v := range extra {
			f[k] = v
		}
		return f
	}
	// Bearer credentials, a missing link, named cross-site origins, fetches and JSON bodies decide
	// nothing.
	mainCookie := signInAs(t, h)
	for name, tc := range map[string]struct {
		form    url.Values
		headers map[string]string
		want    int
	}{
		"bearer MCP token":  {form(nil), map[string]string{"Authorization": "Bearer " + token, "Content-Type": "application/x-www-form-urlencoded", "Origin": "null"}, http.StatusUnauthorized},
		"bearer host key":   {form(nil), map[string]string{"Authorization": "Bearer " + key, "Content-Type": "application/x-www-form-urlencoded", "Origin": "null"}, http.StatusUnauthorized},
		"no link token":     {url.Values{"version": {version}}, opaqueForm, http.StatusUnauthorized},
		"forged link token": {url.Values{"version": {version}, "token": {tok + "x"}}, opaqueForm, http.StatusUnauthorized},
		"named cross-site":  {form(nil), map[string]string{"Content-Type": "application/x-www-form-urlencoded", "Origin": "https://evil.example", "Sec-Fetch-Site": "cross-site", "Sec-Fetch-Mode": "navigate"}, http.StatusForbidden},
		"fetch, not a form": {form(nil), map[string]string{"Content-Type": "application/x-www-form-urlencoded", "Origin": "null", "Sec-Fetch-Mode": "cors"}, http.StatusForbidden},
		"JSON body":         {form(nil), map[string]string{"Content-Type": "application/json", "Origin": "null"}, http.StatusForbidden},
	} {
		if code, q := decideInline(t, h, req.ID, "approve", tc.form, tc.headers); code != tc.want {
			t.Errorf("%s: %d %v, want %d", name, code, q, tc.want)
		}
	}
	// No JSON or main-API route decides with the presigned link, and the MCP has no decision tool.
	for _, path := range []string{"/embed/api/agent-tokens/" + req.ID + "/approve", "/api/agent-tokens/" + req.ID + "/approve"} {
		if r := call(t, anon(h), "POST", path, `{}`, embedJSON(tok)); r.Code == http.StatusOK {
			t.Errorf("POST %s with the presigned link = %d", path, r.Code)
		}
	}
	withMainCookie := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { r.AddCookie(mainCookie); anon(h).ServeHTTP(w, r) })
	if r := call(t, withMainCookie, "POST", "/embed/form/agent-tokens/"+req.ID+"/approve", url.Values{"version": {version}}.Encode(), opaqueForm); r.Code == http.StatusSeeOther && strings.Contains(r.Header().Get("Location"), "decided=") {
		t.Errorf("a main session cookie decided inline without the presigned link: %s", r.Header().Get("Location"))
	}
	for _, tool := range []string{"approve_agent_token", "decide_agent_token"} {
		if strings.Contains(mcpRaw(t, h, token, "tools/list", nil), `"`+tool+`"`) {
			t.Errorf("tools/list offers %s", tool)
		}
	}
	if status, _, _, _, _, _, _ := agentTokenState(t, h, req.ID); status != "pending" {
		t.Fatalf("a refused decision changed the request: %s", status)
	}
	if code, _ := claimAgentToken(t, h, key, req.ID, req.ClaimSecret); code != http.StatusAccepted {
		t.Fatalf("claim after refused decisions = %d, want 202", code)
	}

	// Widening is refused.
	for name, extra := range map[string]url.Values{
		"an action not asked": {"actions": {"approve", "deny"}},
		"a longer lifetime":   {"ttl": {"30d"}},
		"every run":           {"scope": {"all"}},
		"another workflow":    {"scope": {"workflow"}, "scopeValue": {otherWorkflow(t, h)}},
	} {
		code, q := decideInline(t, h, req.ID, "approve", form(extra), opaqueForm)
		if code != http.StatusSeeOther || q.Get("err") != "too_wide" {
			t.Errorf("approve with %s = %d %v, want err=too_wide", name, code, q)
		}
	}
	b, _ := agentTokenPanel(t, h, "https://intel.example.test/embed/agent-tokens/"+req.ID+"?token="+url.QueryEscape(tok)+"&err=too_wide")
	if !strings.Contains(b, "only keep or narrow") {
		t.Errorf("panel does not say why it refused: %s", b)
	}

	// The owner narrows to input for one hour and approves, with no password.
	code, q := decideInline(t, h, req.ID, "approve", form(url.Values{"actions": {"input"}, "ttl": {"1h"}, "note": {"Docs only"}, "theme": {"dark"}}), opaqueForm)
	if code != http.StatusSeeOther || q.Get("decided") != "approve" || q.Get("theme") != "dark" || q.Get("token") != tok {
		t.Fatalf("approve = %d %v", code, q)
	}
	status, scope, value, actions, ttl, via, by := agentTokenState(t, h, req.ID)
	if status != "approved" || scope != "workflow" || value != wf || actions != "input" || ttl != 3600 || via != "mcp_card" || by != "account:someone" {
		t.Fatalf("approved = %s %s %s %s %d via %s by %s", status, scope, value, actions, ttl, via, by)
	}
	var expiresIn time.Duration
	if err := d.Owner.QueryRow(t.Context(), `SELECT expires_at - decided_at FROM agent_approval_tokens WHERE id = $1`, req.ID).Scan(&expiresIn); err != nil || expiresIn != time.Hour {
		t.Fatalf("lifetime from approval = %s %v", expiresIn, err)
	}
	counts := map[string]int{}
	for _, a := range inlineAttempts(t, h, req.ID) {
		counts[a]++
	}
	// Four widenings refused; one approval.
	if counts["approve:refused"] != 4 || counts["approve:approved"] != 1 || len(counts) != 2 {
		t.Errorf("inline attempts = %v", counts)
	}

	// The panel shows the effective grant and no controls.
	body, _ = agentTokenPanel(t, h, shown.EmbedURL+"&decided=approve")
	for _, want := range []string{`data-decided="approve"`, "Approved", "Waiting for the agent to claim it", "Docs only", "input"} {
		if !strings.Contains(body, want) {
			t.Errorf("panel after approval missing %q", want)
		}
	}
	if strings.Contains(body, `id="decide-form"`) {
		t.Errorf("panel after approval still offers a decision")
	}
	after := showAgentToken(t, h, token, req.ID)
	if after.Status != "approved" || after.NeedsDecision || after.EmbedURL != "" {
		t.Errorf("show_agent_token after approval = %+v", after)
	}

	// A repeat is refused; the token comes only from the one-time claim, as before.
	if code, q := decideInline(t, h, req.ID, "approve", form(nil), opaqueForm); code != http.StatusConflict || q.Get("decided") != "" {
		t.Errorf("repeated approve = %d %v, want err=changed", code, q)
	}
	if code, q := decideInline(t, h, req.ID, "deny", form(nil), opaqueForm); code != http.StatusConflict || q.Get("decided") != "" {
		t.Errorf("deny after approve = %d %v, want err=changed", code, q)
	}
	code, agentToken := claimAgentToken(t, h, key, req.ID, req.ClaimSecret)
	if code != http.StatusOK || !strings.HasPrefix(agentToken, workflow.AgentTokenPrefix) {
		t.Fatalf("claim = %d", code)
	}
	if code, _ := claimAgentToken(t, h, key, req.ID, req.ClaimSecret); code != http.StatusConflict {
		t.Fatalf("second claim = %d, want 409", code)
	}
	body, _ = agentTokenPanel(t, h, shown.EmbedURL)
	if !strings.Contains(body, "Active") || strings.Contains(body, agentToken) {
		t.Errorf("panel after the claim: %s", body)
	}
	if strings.Contains(mcpOK(t, h, token, "show_agent_token", map[string]any{"id": req.ID}), agentToken[:12]) {
		t.Errorf("show_agent_token leaks the token")
	}

	// Revocation shows on the panel.
	if r := call(t, h, http.MethodPost, "/api/agent-tokens/"+req.ID+"/revoke", `{"reason":"done"}`, sameOriginFetch); r.Code != http.StatusOK {
		t.Fatalf("revoke = %d", r.Code)
	}
	if body, _ = agentTokenPanel(t, h, shown.EmbedURL); !strings.Contains(body, "Revoked") {
		t.Errorf("panel after revoke: %s", body)
	}
}

// otherWorkflow is a second workflow of the account.
func otherWorkflow(t *testing.T, h http.Handler) string {
	t.Helper()
	return scheduleWorkflow(t, h)
}

// mcpRaw is the raw JSON-RPC answer to method.
func mcpRaw(t *testing.T, h http.Handler, token, method string, params any) string {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	rec := call(t, anon(h), http.MethodPost, "/mcp", string(body), map[string]string{"Authorization": "Bearer " + token, "Content-Type": "application/json"})
	return rec.Body.String()
}

// TestAgentTokenInlineDenyNarrowRunAndStale: the owner denies inline; a request decided on
// /agent-tokens while its panel was open is refused there as changed and the panel redraws it; an
// "every run" request narrows to one run; an expired request and an expired grant show as such.
func TestAgentTokenInlineDenyNarrowRunAndStale(t *testing.T) {
	t.Parallel()
	h, d := dbServerWithPublicURL(t, "https://intel.example.test")
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := scheduleWorkflow(t, h)
	_, token := mintMCP(t, h)

	// Deny.
	denied := requestAgentToken(t, h, key, `{"scope":"all","actions":["approve"],"ttl":"1h","reason":"Everything"}`)
	s := showAgentToken(t, h, token, denied.ID)
	body, v := agentTokenPanel(t, h, s.EmbedURL)
	if !strings.Contains(body, "Every run") {
		t.Errorf("panel misses the scope: %s", body)
	}
	code, q := decideInline(t, h, denied.ID, "deny", url.Values{"token": {extractEmbedToken(t, s.EmbedURL)}, "version": {v}, "note": {"Too broad"}}, opaqueForm)
	if code != http.StatusSeeOther || q.Get("decided") != "deny" {
		t.Fatalf("deny = %d %v", code, q)
	}
	if status, _, _, _, _, via, _ := agentTokenState(t, h, denied.ID); status != "denied" || via != "mcp_card" {
		t.Fatalf("denied = %s via %s", status, via)
	}
	if code, _ := claimAgentToken(t, h, key, denied.ID, denied.ClaimSecret); code != http.StatusForbidden {
		t.Errorf("claim of a denied request = %d, want 403", code)
	}
	if body, _ := agentTokenPanel(t, h, s.EmbedURL); !strings.Contains(body, "Denied") || !strings.Contains(body, "Too broad") || strings.Contains(body, `name="password"`) {
		t.Errorf("panel after deny: %s", body)
	}

	// Decided elsewhere while the panel was open: refused as changed.
	elsewhere := requestAgentToken(t, h, key, `{"scope":"workflow","scopeValue":"`+wf+`","actions":["approve","deny"],"ttl":"2h"}`)
	s = showAgentToken(t, h, token, elsewhere.ID)
	_, v = agentTokenPanel(t, h, s.EmbedURL)
	if r := call(t, h, http.MethodPost, "/api/agent-tokens/"+elsewhere.ID+"/approve", `{"actions":["deny"]}`, sameOriginFetch); r.Code != http.StatusOK {
		t.Fatalf("browser approve = %d %s", r.Code, r.Body)
	}
	code, q = decideInline(t, h, elsewhere.ID, "approve", url.Values{"token": {extractEmbedToken(t, s.EmbedURL)}, "version": {v}}, opaqueForm)
	if code != http.StatusConflict || q.Get("decided") != "" {
		t.Fatalf("inline approve after a browser decision = %d %v", code, q)
	}
	if _, _, _, actions, _, via, _ := agentTokenState(t, h, elsewhere.ID); actions != "deny" || via != "browser" {
		t.Errorf("the browser's decision was changed: %s via %s", actions, via)
	}
	if body, _ := agentTokenPanel(t, h, s.EmbedURL+"&err=changed"); !strings.Contains(body, "changed since") || !strings.Contains(body, "deny") || strings.Contains(body, `name="password"`) {
		t.Errorf("panel after a decision elsewhere: %s", body)
	}

	// A refusal comes back with the defaults: it says so, with them in sight.
	wide := requestAgentToken(t, h, key, `{"scope":"workflow","scopeValue":"`+wf+`","actions":["approve","deny"],"ttl":"2h"}`)
	s = showAgentToken(t, h, token, wide.ID)
	_, v = agentTokenPanel(t, h, s.EmbedURL)
	for want, more := range map[string]url.Values{"too_wide": {"scope": {"all"}}, "refused": {"actions": nil, "actionsShown": {"1"}}} {
		form := url.Values{"token": {extractEmbedToken(t, s.EmbedURL)}, "version": {v}, "actions": {"approve"}}
		maps.Copy(form, more)
		if code, q := decideInline(t, h, wide.ID, "approve", form, opaqueForm); code != http.StatusSeeOther || q.Get("err") != want {
			t.Fatalf("%s = %d %v", want, code, q)
		}
	}
	if body, _ := agentTokenPanel(t, h, s.EmbedURL+"&compact=1"); !strings.Contains(body, `<details class="compact-more">`) {
		t.Errorf("the choices are open before any refusal: %s", body)
	}
	for _, code := range []string{"too_wide", "refused", "unfamiliar"} {
		body, _ := agentTokenPanel(t, h, s.EmbedURL+"&compact=1&err="+code)
		if !strings.Contains(body, "Nothing was approved. Your choices and note were reset to the defaults: check them again.") || strings.Contains(body, "Check what you narrowed it to") {
			t.Errorf("%s: the panel does not say what was reset: %s", code, body)
		}
		if !strings.Contains(body, `<details class="compact-more" open>`) {
			t.Errorf("%s: the reset choices are out of sight", code)
		}
	}

	// "Every run" narrowed to one run of the account.
	run := startRun(t, h, wf, "Fix the docs")
	all := requestAgentToken(t, h, key, `{"scope":"all","actions":["approve","deny","input"],"ttl":"7d"}`)
	s = showAgentToken(t, h, token, all.ID)
	_, v = agentTokenPanel(t, h, s.EmbedURL)
	code, q = decideInline(t, h, all.ID, "approve", url.Values{"token": {extractEmbedToken(t, s.EmbedURL)}, "version": {v},
		"scope": {"run"}, "scopeValue": {run}, "actions": {"approve", "deny"}}, opaqueForm)
	if code != http.StatusSeeOther || q.Get("decided") != "approve" {
		t.Fatalf("narrow to a run = %d %v", code, q)
	}
	if _, scope, value, actions, ttl, _, _ := agentTokenState(t, h, all.ID); scope != "run" || value != run || actions != "approve,deny" || ttl != 7*24*3600 {
		t.Errorf("narrowed = %s %s %s %d", scope, value, actions, ttl)
	}

	// An expired request: no decision, and the panel says so.
	late := requestAgentToken(t, h, key, `{"scope":"all","actions":["input"],"ttl":"1h"}`)
	s = showAgentToken(t, h, token, late.ID)
	_, v = agentTokenPanel(t, h, s.EmbedURL)
	if _, err := d.Owner.Exec(t.Context(), `UPDATE agent_approval_tokens SET request_expires_at = now() - interval '1 minute' WHERE id = $1`, late.ID); err != nil {
		t.Fatal(err)
	}
	code, q = decideInline(t, h, late.ID, "approve", url.Values{"token": {extractEmbedToken(t, s.EmbedURL)}, "version": {v}}, opaqueForm)
	if code != http.StatusConflict || q.Get("decided") != "" {
		t.Errorf("approve of an expired request = %d %v", code, q)
	}
	if body, _ := agentTokenPanel(t, h, s.EmbedURL); !strings.Contains(body, "ended before it was decided") || strings.Contains(body, `name="password"`) {
		t.Errorf("panel of an expired request: %s", body)
	}
	if after := showAgentToken(t, h, token, late.ID); after.Status != "request_expired" || after.NeedsDecision || after.EmbedURL != "" {
		t.Errorf("show_agent_token of an expired request = %+v", after)
	}

	// An expired grant.
	if _, err := d.Owner.Exec(t.Context(), `UPDATE agent_approval_tokens SET expires_at = now() - interval '1 minute' WHERE id = $1`, all.ID); err != nil {
		t.Fatal(err)
	}
	s = showAgentToken(t, h, token, all.ID)
	if s.Status != "expired" {
		t.Errorf("show_agent_token of an expired grant = %+v", s)
	}
}

// TestAgentTokenInlineRefusesOtherAccounts: another account's MCP token cannot show the request;
// a link signed for another account opens nothing and decides nothing; and wrong passwords typed
// into the sign-off panel never lock the agent token panel, which asks for no password.
func TestAgentTokenInlineRefusesOtherAccounts(t *testing.T) {
	t.Parallel()
	h, _ := dbServerWithPublicURL(t, "https://intel.example.test")
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	_, token := mintMCP(t, h)
	req := requestAgentToken(t, h, key, `{"scope":"all","actions":["approve"],"ttl":"1h"}`)
	s := showAgentToken(t, h, token, req.ID)
	tok := extractEmbedToken(t, s.EmbedURL)
	_, v := agentTokenPanel(t, h, s.EmbedURL)

	other := otherAccountToken(t, h, "someone-else")
	mcpRefused(t, h, other, "show_agent_token", map[string]any{"id": req.ID}, "no agent token request")
	mcpRefused(t, h, token, "show_agent_token", map[string]any{"id": ""}, "id is required")
	mcpRefused(t, h, token, "show_agent_token", map[string]any{"id": "not a uuid"}, "request id")

	ts := h.(*testServer)
	var otherID int64
	if err := ts.d.Owner.QueryRow(t.Context(), `SELECT id FROM accounts WHERE username = 'someone-else'`).Scan(&otherID); err != nil {
		t.Fatal(err)
	}
	forged := ts.srv.signEmbedToken(embedScopeAgentToken, otherID, req.ID)
	if b, _ := agentTokenPanel(t, h, "https://intel.example.test/embed/agent-tokens/"+req.ID+"?token="+url.QueryEscape(forged)); !strings.Contains(b, `data-state="not-found"`) {
		t.Errorf("another account's link opened the request: %s", b)
	}
	if code, q := decideInline(t, h, req.ID, "approve", url.Values{"token": {forged}, "version": {v}}, opaqueForm); code == http.StatusSeeOther && q.Get("decided") != "" {
		t.Errorf("another account's link decided: %v", q)
	}
	// A schedule's or proposal's signature opens no agent token panel.
	if b, _ := agentTokenPanel(t, h, "https://intel.example.test/embed/agent-tokens/"+req.ID+"?token="+url.QueryEscape(ts.srv.signEmbedToken(embedScopeSchedule, ts.acct.ID, req.ID))); !strings.Contains(b, `data-state="invalid"`) {
		t.Errorf("a schedule-scoped signature opened the panel: %s", b)
	}
	if b := call(t, anon(h), "GET", "/embed/workflow-schedules/"+req.ID+"?token="+url.QueryEscape(tok), "", nil).Body.String(); !strings.Contains(b, `data-state="invalid"`) {
		t.Errorf("an agent token signature opened a schedule panel")
	}

	if status, _, _, _, _, _, _ := agentTokenState(t, h, req.ID); status != "pending" {
		t.Fatalf("another account's link decided: %s", status)
	}
	// Wrong passwords typed into the sign-off panel never lock the agent token panel, which asks
	// for none: the account's own link still decides.
	for range workflow.MaxInlinePasswordFailures {
		if _, err := ts.d.Owner.Exec(t.Context(), `INSERT INTO agent_token_inline_attempts (token_id, account_id, action, outcome, detail, at)
			VALUES ($1, $2, 'approve', 'bad_password', '', now())`, req.ID, ts.acct.ID); err != nil {
			t.Fatal(err)
		}
	}
	if code, q := decideInline(t, h, req.ID, "approve", url.Values{"token": {tok}, "version": {v}}, opaqueForm); code != http.StatusSeeOther || q.Get("decided") != "approve" {
		t.Fatalf("approve after earlier wrong passwords = %d %v", code, q)
	}
}

// TestAgentTokenInlineFailsClosedOnUnknownPermissions: a permission added to agent_approval_tokens
// that the inline review does not know (a list of workflows, say) makes the panel refuse to
// approve and say so; deny still works. Approving there would grant what the panel never showed.
func TestAgentTokenInlineFailsClosedOnUnknownPermissions(t *testing.T) {
	t.Parallel()
	h, d := dbServerWithPublicURL(t, "https://intel.example.test")
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	_, token := mintMCP(t, h)
	req := requestAgentToken(t, h, key, `{"scope":"all","actions":["approve"],"ttl":"1h"}`)
	if _, err := d.Owner.Exec(t.Context(), `ALTER TABLE agent_approval_tokens ADD COLUMN requested_launch_workflow_ids uuid[] NOT NULL DEFAULT '{}'`); err != nil {
		t.Fatal(err)
	}
	// Even the empty default of a new column must block approval.
	s := showAgentToken(t, h, token, req.ID)
	body, _ := agentTokenPanel(t, h, s.EmbedURL)
	if !strings.Contains(body, "cannot show") || strings.Contains(body, `/approve"`) {
		t.Fatal("an empty unknown column allowed approval")
	}
	if _, err := d.Owner.Exec(t.Context(), `UPDATE agent_approval_tokens SET requested_launch_workflow_ids = ARRAY['99999999-8888-7777-6666-555555555555']::uuid[] WHERE id = $1`, req.ID); err != nil {
		t.Fatal(err)
	}
	body, v := agentTokenPanel(t, h, s.EmbedURL)
	if !strings.Contains(body, "cannot show") || !strings.Contains(body, "requested_launch_workflow_ids") || strings.Contains(body, `/approve"`) {
		t.Fatalf("panel with an unknown permission: %s", body)
	}
	form := url.Values{"token": {extractEmbedToken(t, s.EmbedURL)}, "version": {v}}
	if code, q := decideInline(t, h, req.ID, "approve", form, opaqueForm); code != http.StatusSeeOther || q.Get("err") != "unfamiliar" {
		t.Fatalf("approve with an unknown permission = %d %v", code, q)
	}
	if status, _, _, _, _, _, _ := agentTokenState(t, h, req.ID); status != "pending" {
		t.Fatalf("approved a request with an unknown permission: %s", status)
	}
	if code, q := decideInline(t, h, req.ID, "deny", form, opaqueForm); code != http.StatusSeeOther || q.Get("decided") != "deny" {
		t.Errorf("deny with an unknown permission = %d %v", code, q)
	}
}

// TestAgentTokenKnownColumnsMatchTheSchema: the inline review's known columns are exactly the
// table's, and the card's (mcp_app.ts AGENT_TOKEN_FIELDS) exactly the status view's, so adding a
// permission column fails here until whoever adds it shows it in the panel and the card.
func TestAgentTokenKnownColumnsMatchTheSchema(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	_ = h
	cols := func(rel string) []string {
		rows, err := d.Owner.Query(t.Context(), `SELECT column_name FROM information_schema.columns WHERE table_schema = 'public' AND table_name = $1 ORDER BY column_name`, rel)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var c string
			if err := rows.Scan(&c); err != nil {
				t.Fatal(err)
			}
			out = append(out, c)
		}
		return out
	}
	if got, want := workflow.AgentTokenKnownColumns(), cols("agent_approval_tokens"); !slices.Equal(got, want) {
		t.Errorf("inline review knows %v,\nagent_approval_tokens has %v", got, want)
	}
	card := mcpAppAgentTokenFields(t)
	slices.Sort(card)
	if want := cols("agent_approval_token_status"); !slices.Equal(card, want) {
		t.Errorf("the card knows %v,\nagent_approval_token_status has %v", card, want)
	}
}

var agentTokenFieldsRe = regexp.MustCompile(`(?s)const AGENT_TOKEN_FIELDS = new Set\(\[(.*?)\]\)`)

func mcpAppAgentTokenFields(t *testing.T) []string {
	t.Helper()
	b, err := os.ReadFile("ts/mcp_app.ts")
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	m := agentTokenFieldsRe.FindStringSubmatch(src)
	if len(m) != 2 {
		t.Fatal("mcp_app.ts has no AGENT_TOKEN_FIELDS")
	}
	var out []string
	for _, f := range strings.Split(m[1], ",") {
		if f = strings.Trim(strings.TrimSpace(f), `"`); f != "" {
			out = append(out, f)
		}
	}
	return out
}

// An agent asked what needs the owner's input must find agent token requests and show each with
// show_agent_token, and know that only the human decides it, in the card, without a password.
func TestMCPGuidesShowingAgentTokensThroughShowAgentToken(t *testing.T) {
	t.Parallel()
	guide := ownerInputGuide("https://intel.example.test")
	for _, want := range []string{"show_agent_token", "agent_approval_token_status", "effective_status = 'pending'", "/agent-tokens#token-<id>"} {
		if !strings.Contains(guide, want) {
			t.Errorf("owner-input guide missing %q", want)
		}
	}
	for _, want := range []string{"show_agent_token"} {
		if !strings.Contains(mcpInstructions, want) {
			t.Errorf("MCP instructions missing %q", want)
		}
	}
	for name, text := range map[string]string{"owner-input guide": guide, "MCP instructions": mcpInstructions, "MCP readme": mcpReadme} {
		for _, line := range strings.Split(text, "\n") {
			if strings.Contains(line, "agent token") && strings.Contains(line, "password") {
				t.Errorf("%s still says agent token requests take a password: %s", name, line)
			}
		}
	}
	for _, tool := range agentTokenMCPTools() {
		if strings.Contains(tool.Description, "password") {
			t.Errorf("%s description still mentions a password: %s", tool.Name, tool.Description)
		}
	}
	if !strings.Contains(mcpReadme, "`show_agent_token`") {
		t.Errorf("MCP readme does not name show_agent_token")
	}
	var found bool
	for _, tool := range mcpTools() {
		if tool.Name == "show_agent_token" {
			found = true
			if tool.Annotations["readOnlyHint"] != true || tool.Meta["ui"].(map[string]any)["resourceUri"] != mcpReviewAppURI {
				t.Errorf("show_agent_token tool = %+v", tool)
			}
		}
	}
	if !found {
		t.Fatal("tools/list has no show_agent_token")
	}
}

// TestMCPOwnerInputAgentTokensQueryRuns runs the guide's agent token query: it lists exactly the
// requests still waiting on the owner.
func TestMCPOwnerInputAgentTokensQueryRuns(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	waiting := requestAgentToken(t, h, key, `{"scope":"all","actions":["approve"],"ttl":"1h"}`)
	decided := requestAgentToken(t, h, key, `{"scope":"all","actions":["approve"],"ttl":"1h"}`)
	if r := call(t, h, http.MethodPost, "/api/agent-tokens/"+decided.ID+"/deny", `{}`, sameOriginFetch); r.Code != http.StatusOK {
		t.Fatal(r.Code)
	}
	_, token := mintMCP(t, h)
	got := mcpOK(t, h, token, "query", map[string]any{"query": ownerInputAgentTokensSQL})
	if !strings.Contains(got, waiting.ID) || strings.Contains(got, decided.ID) || !strings.Contains(got, `"rowCount":1`) {
		t.Errorf("owner-input agent tokens = %s", got)
	}
}

// TestMCPAgentTokenBrowser runs testdata/mcp_agent_token_browser.py in headless Chromium against
// synthetic requests: an MCP Apps host renders show_agent_token's card, which frames the panel
// without login or cookies, both with allow-same-origin and in T3 Code's opaque-origin sandbox
// behind a PDW-style tool-name prefix. The panel opens with every action asked checked and no
// password field; a fetch of its form changes nothing; the owner narrows and approves, and denies; a
// decision made on /agent-tokens, an ended request and a server without an embed origin show as
// such. Skipped unless MCP_APP_BROWSER_OUT is set (What's New captures its screenshots).
func TestMCPAgentTokenBrowser(t *testing.T) {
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

	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := scheduleWorkflow(t, h)
	asAgent := func(agent, body string) agentTokenRequested {
		rec := call(t, h, http.MethodPost, "/api/agent-tokens", body, map[string]string{"Authorization": "Bearer " + key, "Content-Type": "application/json", workflow.AgentHeader: agent})
		var out agentTokenRequested
		if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &out) != nil {
			t.Fatalf("request = %d %s", rec.Code, rec.Body)
		}
		return out
	}
	approve := asAgent("agent-docs", `{"scope":"workflow","scopeValue":"`+wf+`","actions":["approve","input"],"ttl":"8h","reason":"Approve the docs sign-offs while I am away"}`)
	deny := asAgent("agent-broad", `{"scope":"all","actions":["approve","deny","input"],"ttl":"24h","reason":"Handle everything"}`)
	elsewhere := asAgent("agent-docs", `{"scope":"workflow","scopeValue":"`+wf+`","actions":["approve","deny"],"ttl":"2h"}`)
	ended := asAgent("agent-late", `{"scope":"all","actions":["input"],"ttl":"1h"}`)
	if _, err := d.Owner.Exec(t.Context(), `UPDATE agent_approval_tokens SET request_expires_at = now() - interval '1 minute' WHERE id = $1`, ended.ID); err != nil {
		t.Fatal(err)
	}
	fallback := asAgent("agent-docs", `{"scope":"all","actions":["approve"],"ttl":"1h"}`)
	_, token := mintMCP(t, h)

	cmd := exec.CommandContext(t.Context(), "uv", "run", "--with", "playwright", "python",
		filepath.Join("testdata", "mcp_agent_token_browser.py"), baseURL, token, "someone", testPassword,
		approve.ID, deny.ID, elsewhere.ID, ended.ID, fallback.ID, out)
	cmd.Env = os.Environ()
	b, err := cmd.CombinedOutput()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 77 {
			t.Skipf("playwright/chromium unavailable: %s", strings.TrimSpace(string(b)))
		}
		t.Fatalf("MCP agent token browser check failed: %v\n%s", err, b)
	}
	for id, want := range map[string]string{
		approve.ID:   "approved workflow input 3600 mcp_card",
		deny.ID:      "denied   0 mcp_card",
		elsewhere.ID: "approved workflow deny 7200 browser",
		ended.ID:     "pending   0 ",
		fallback.ID:  "pending   0 ",
	} {
		status, scope, _, actions, ttl, via, _ := agentTokenState(t, h, id)
		if got := strings.Join([]string{status, scope, actions, strconv.Itoa(ttl), via}, " "); got != want {
			t.Errorf("request %s = %q, want %q", id, got, want)
		}
	}
	if code, _ := claimAgentToken(t, h, key, approve.ID, approve.ClaimSecret); code != http.StatusOK {
		t.Errorf("claim after inline approval = %d", code)
	}
}
