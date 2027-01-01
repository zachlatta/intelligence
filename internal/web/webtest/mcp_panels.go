package webtest

import (
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

const (
	MCPReviewAppURI = "ui://intelligence/review"
	SlotToken       = "tok_NEVER_LEAK_INLINE"
	SlotPEM         = "-----BEGIN KEY-----\nNEVER_LEAK_PEM\n-----END KEY-----"
)

// OpaqueForm is how a native form post arrives from a panel framed in an opaque-origin sandbox.
var OpaqueForm = map[string]string{
	"Content-Type":   "application/x-www-form-urlencoded",
	"Origin":         "null",
	"Sec-Fetch-Site": "cross-site",
	"Sec-Fetch-Mode": "navigate",
	"Sec-Fetch-Dest": "iframe",
}

var (
	agentTokenVersionAttrRe = regexp.MustCompile(`data-version="([0-9a-f]{32})"`)
	signoffVersionAttrRe    = regexp.MustCompile(`data-version="([0-9a-f-]{36}:[0-9]+)"`)
)

func ExtractEmbedToken(t *testing.T, rawURL string) string {
	t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatalf("parse embedURL %q: %v", rawURL, err)
	}
	tok := u.Query().Get("token")
	if tok == "" {
		t.Fatalf("embedURL %q missing token query param", rawURL)
	}
	return tok
}

func EmbedJSON(token string) map[string]string {
	return map[string]string{"Sec-Fetch-Site": "same-origin", "X-Embed-Token": token}
}

type ShownAgentToken struct {
	ID            string `json:"id"`
	Status        string `json:"status"`
	NeedsDecision bool   `json:"needsDecision"`
	AgentTokenURL string `json:"agentTokenURL"`
	EmbedURL      string `json:"embedURL"`
}

func ShowAgentToken(t *testing.T, h http.Handler, token, ref string) ShownAgentToken {
	t.Helper()
	got := MCPOK(t, h, token, "show_agent_token", map[string]any{"id": ref})
	var s ShownAgentToken
	if err := json.Unmarshal([]byte(got), &s); err != nil {
		t.Fatalf("show_agent_token %s: %s %v", ref, got, err)
	}
	return s
}

func AgentTokenPanel(t *testing.T, h http.Handler, embedURL string) (string, string) {
	t.Helper()
	u, err := url.Parse(embedURL)
	if err != nil {
		t.Fatal(err)
	}
	rec := Call(t, Anon(h), http.MethodGet, u.RequestURI(), "", nil)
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

func DecideInline(t *testing.T, h http.Handler, id, action string, form url.Values, headers map[string]string) (int, url.Values) {
	t.Helper()
	rec := Call(t, Anon(h), http.MethodPost, "/embed/form/agent-tokens/"+id+"/"+action, form.Encode(), headers)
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

type ShownSignoff struct {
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

func ShowSignoff(t *testing.T, h http.Handler, token, ref string) ShownSignoff {
	t.Helper()
	got := MCPOK(t, h, token, "show_signoff", map[string]any{"id": ref})
	var s ShownSignoff
	if err := json.Unmarshal([]byte(got), &s); err != nil {
		t.Fatalf("show_signoff %s: %s %v", ref, got, err)
	}
	return s
}

func SignoffPanel(t *testing.T, h http.Handler, embedURL string, cookies ...*http.Cookie) (string, string) {
	t.Helper()
	u, err := url.Parse(embedURL)
	if err != nil {
		t.Fatal(err)
	}
	rec := Call(t, Anon(h), http.MethodGet, u.RequestURI(), "", nil, cookies...)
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

func DecideSignoff(t *testing.T, h http.Handler, run, action string, form url.Values, headers map[string]string, cookies ...*http.Cookie) (int, url.Values) {
	t.Helper()
	rec := Call(t, Anon(h), http.MethodPost, "/embed/form/signoffs/"+run+"/"+action, form.Encode(), headers, cookies...)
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

func SignoffAttempts(t *testing.T, h http.Handler, run string) map[string]int {
	t.Helper()
	rows, err := serverOf(t, h).DB.Owner.Query(t.Context(), `SELECT (data->>'decision') || ':' || (data->>'outcome') FROM audit WHERE action = 'request.password_try' AND run_id = $1 ORDER BY id`, run)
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

func RunStatus(t *testing.T, h http.Handler, run string) string {
	t.Helper()
	return Value[string](t, serverOf(t, h).DB, `SELECT status FROM workflow_runs WHERE id = $1`, run)
}

func AgentTokenState(t *testing.T, h http.Handler, id string) (status, scope, scopeValue, actions string, ttl int, via, by string) {
	t.Helper()
	if err := serverOf(t, h).DB.Owner.QueryRow(t.Context(), `SELECT status, coalesce(scope, ''), coalesce(scope_value, ''),
		array_to_string(coalesce(actions, '{}'), ','), coalesce(ttl_seconds, 0), decided_via, decided_by
		FROM agent_approval_tokens WHERE id = $1`, id).Scan(&status, &scope, &scopeValue, &actions, &ttl, &via, &by); err != nil {
		t.Fatal(err)
	}
	return
}

type AgentTokenRequested struct {
	ID          string `json:"id"`
	ClaimSecret string `json:"claimSecret"`
	Status      string `json:"status"`
	Message     string `json:"message"`
}

func RequestAgentToken(t *testing.T, h http.Handler, key, body string) AgentTokenRequested {
	t.Helper()
	rec := Call(t, Anon(h), http.MethodPost, "/api/agent-tokens", body, HostJSON(key))
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /api/agent-tokens = %d %s", rec.Code, rec.Body)
	}
	var out AgentTokenRequested
	Decode(t, rec.Body.Bytes(), &out)
	return out
}

func MCPRaw(t *testing.T, h http.Handler, token, method string, params any) string {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	rec := Call(t, Anon(h), http.MethodPost, "/mcp", string(body), map[string]string{
		"Authorization": "Bearer " + token,
		"Content-Type":  "application/json",
	})
	return rec.Body.String()
}

func JSONNumber(n int64) string {
	return strconv.FormatInt(n, 10)
}
