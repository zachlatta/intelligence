package web

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// frontierGroup reports host-1 with Claude Opus and Codex Sol on login one, both metered and
// active, and saves them as the "Frontier Models" group (token frontier_models_model).
func frontierGroup(t *testing.T) (http.Handler, workflow.ModelGroup) {
	t.Helper()
	h, d := dbServer(t)
	rep := wfReport()
	rep.Paseo.Providers = withStartingOrchestrator([]hostclient.Provider{
		{Name: "claude", Available: true, Models: []hostclient.Model{{ID: "opus", Label: "Claude Opus 5.5", Thinking: []string{"medium"}}}},
		{Name: "codex", Available: true, Models: []hostclient.Model{{ID: "sol", Thinking: []string{"high"}}}},
	})
	sendReport(t, h, rep)
	for _, p := range []string{"claude", "codex"} {
		for _, q := range []string{
			`INSERT INTO usage_accounts(provider,account,first_seen,last_seen) VALUES($1,'one',now(),now())`,
			`INSERT INTO usage_sources(host,provider,account,ok,received_at) VALUES('host-1',$1,'one',true,now())`,
			`INSERT INTO usage_readings(provider,account,window_id,window_seconds,used_pct,resets_at,first_observed,last_observed) VALUES($1,'one','7d',604800,30,now()+interval '1 day',now(),now())`,
			`INSERT INTO usage_active(host,provider,account,since,until) VALUES('host-1',$1,'one',now(),now())`,
		} {
			if _, err := d.Owner.Exec(t.Context(), q, p); err != nil {
				t.Fatal(err)
			}
		}
	}
	member := func(p, model, think string) map[string]any {
		return map[string]any{"provider": p, "model": model, "thinking": think, "login": "one", "longWindow": "7d", "enabled": true}
	}
	body, _ := json.Marshal(map[string]any{"name": "Frontier Models", "members": []any{member("claude", "opus", "medium"), member("codex", "sol", "high")}})
	rec := call(t, h, "POST", "/api/model-groups", string(body), sameOriginFetch)
	if rec.Code != 201 {
		t.Fatalf("create %d %s", rec.Code, rec.Body)
	}
	var g workflow.ModelGroup
	if err := json.Unmarshal(rec.Body.Bytes(), &g); err != nil || g.Token != "frontier_models_model" {
		t.Fatalf("group: %v %+v", err, g)
	}
	return h, g
}

func decodeChoice(t *testing.T, body []byte) workflow.ModelChoice {
	t.Helper()
	var c workflow.ModelChoice
	if err := json.Unmarshal(body, &c); err != nil {
		t.Fatalf("choice: %v %s", err, body)
	}
	return c
}

// Any agent with the host's key, or a signed-in browser, can ask a model group for a model
// outside a workflow run. The suggestion is recorded and charged like a run's, without a run.
func TestModelSuggestionWithoutARun(t *testing.T) {
	t.Parallel()
	h, g := frontierGroup(t)
	key := keyOf(t, h, "host-1")
	asHost := map[string]string{"Authorization": "Bearer " + key}

	rec := call(t, anon(h), "POST", "/api/model-suggestions", `{"group":"frontier_models_model"}`, asHost)
	if rec.Code != 200 {
		t.Fatalf("suggest: %d %s", rec.Code, rec.Body)
	}
	c := decodeChoice(t, rec.Body.Bytes())
	if !c.Eligible || c.Provider != "claude" || c.Model != "opus" || c.Thinking != "medium" || c.Login != "one" || c.Host != "host-1" ||
		c.Token != "frontier_models_model" || c.GroupID != g.ID || c.Group != "Frontier Models" || c.SuggestionID == "" ||
		c.Launch != "--provider claude/opus --mode bypassPermissions --thinking medium" || c.Label != "Claude Opus 5.5" ||
		!strings.Contains(c.Message, c.Launch) || !strings.Contains(c.Message, "host-1") {
		t.Fatalf("choice: %+v", c)
	}
	// The allocation lowers the Claude pool's score, so the next request goes to Codex.
	rec = call(t, anon(h), "POST", "/api/model-suggestions", `{"group":"Frontier models"}`, asHost)
	if c = decodeChoice(t, rec.Body.Bytes()); rec.Code != 200 || c.Provider != "codex" || c.Launch != "--provider codex/sol --mode full-access --thinking high" {
		t.Fatalf("by name: %d %+v", rec.Code, c)
	}
	// The group by its {{token}} or id, and an excluded route skipped.
	for _, group := range []string{"{{frontier_models_model}}", g.ID} {
		body, _ := json.Marshal(map[string]any{"group": group, "exclude": []string{"codex/sol"}})
		rec = call(t, anon(h), "POST", "/api/model-suggestions", string(body), asHost)
		if c = decodeChoice(t, rec.Body.Bytes()); rec.Code != 200 || c.Provider != "claude" || c.GroupID != g.ID {
			t.Fatalf("group %q: %d %+v", group, rec.Code, c)
		}
	}
	// Nothing eligible: an answer, not an error, and no host command or run state.
	rec = call(t, anon(h), "POST", "/api/model-suggestions", `{"group":"frontier_models_model","exclude":["codex/sol","claude/opus"]}`, asHost)
	if c = decodeChoice(t, rec.Body.Bytes()); rec.Code != 200 || c.Eligible || c.Provider != "" || c.Launch != "" || !strings.Contains(c.Message, "No eligible model in frontier_models_model") {
		t.Fatalf("none eligible: %d %+v", rec.Code, c)
	}

	// A signed-in browser may omit the host: the best candidate on any of the account's hosts.
	rec = call(t, h, "POST", "/api/model-suggestions", `{"group":"frontier_models_model"}`, sameOriginFetch)
	if c = decodeChoice(t, rec.Body.Bytes()); rec.Code != 200 || !c.Eligible || c.Host != "host-1" {
		t.Fatalf("session: %d %s", rec.Code, rec.Body)
	}

	// MCP clients get the same choice.
	tokenID, token := mintMCP(t, h)
	text := mcpOK(t, h, token, "suggest_model", map[string]any{"group": "frontier_models_model", "host": "host-1"})
	if c = decodeChoice(t, []byte(text)); !c.Eligible || c.Host != "host-1" || c.Launch == "" {
		t.Fatalf("mcp: %s", text)
	}
	mcpRefused(t, h, token, "suggest_model", map[string]any{"group": "nope"}, "no model group")
	mcpRefused(t, h, token, "suggest_model", map[string]any{}, "group is required")

	code, r := sqlPost(t, h, q(`SELECT requested_by, count(*), bool_and(run_id IS NULL AND step IS NULL), bool_and(host='host-1')
		FROM workflow_model_suggestions GROUP BY 1 ORDER BY 1`))
	if code != 200 || len(r.Rows) != 3 ||
		r.Rows[0][0] != "host:host-1" || r.Rows[0][1] != float64(5) || r.Rows[0][2] != true || r.Rows[0][3] != true ||
		r.Rows[1][0] != "mcp:"+tokenID || r.Rows[1][1] != float64(1) ||
		r.Rows[2][0] != "session" || r.Rows[2][1] != float64(1) {
		t.Fatalf("recorded: %d %+v", code, r)
	}
	code, r = sqlPost(t, h, q(`SELECT (SELECT count(*) FROM workflow_run_events), (SELECT count(*) FROM workflow_model_waits), (SELECT count(*) FROM commands WHERE kind='switch_login')`))
	if code != 200 || r.Rows[0][0] != float64(0) || r.Rows[0][1] != float64(0) || r.Rows[0][2] != float64(0) {
		t.Fatalf("side effects: %d %+v", code, r)
	}

	for _, tc := range []struct {
		body string
		code int
		want string
	}{
		{`{"group":"missing_model"}`, 400, "no model group"},
		{`{}`, 400, "group is required"},
		{`{"group":"frontier_models_model","host":"elsewhere"}`, 400, "not one of this account's hosts"},
	} {
		rec = call(t, anon(h), "POST", "/api/model-suggestions", tc.body, asHost)
		if rec.Code != tc.code || !strings.Contains(rec.Body.String(), tc.want) {
			t.Fatalf("%s: %d %s", tc.body, rec.Code, rec.Body)
		}
	}
	if rec = call(t, anon(h), "POST", "/api/model-suggestions", `{"group":"frontier_models_model"}`, nil); rec.Code != 401 {
		t.Fatalf("anonymous: %d %s", rec.Code, rec.Body)
	}
	// Another account's key cannot reach this account's group.
	ts := h.(*testServer)
	other := extraAccountFor(t, ts, "group-borrower")
	rec = call(t, anon(h), "POST", "/api/model-suggestions", `{"group":"frontier_models_model"}`, sameOriginFetch, sessionFor(t, ts.store, other))
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "no model group") {
		t.Fatalf("cross-account: %d %s", rec.Code, rec.Body)
	}
}
