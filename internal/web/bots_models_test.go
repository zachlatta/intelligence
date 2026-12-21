package web

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// TestBotOnAModelGroup: a bot made with a model group (POST /api/bots modelGroup) starts each
// turn on the group's best eligible model for its host, from the same suggestion engine as
// workflows, recorded as a suggestion the bot requested; SQL reads the group on the bot and the
// suggestion on the turn; the pages show the group and offer it in the forms; and the group
// cannot be deleted while a bot runs on it.
func TestBotOnAModelGroup(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	ts := h.(*testServer)
	rep := wfReport()
	rep.Paseo.Providers = withStartingOrchestrator([]hostclient.Provider{{Name: "codex", Available: true, Models: []hostclient.Model{{ID: "sol", Thinking: []string{"high"}}}}})
	sendReport(t, h, rep)
	for _, s := range []string{
		`INSERT INTO usage_accounts(provider,account,first_seen,last_seen) VALUES('codex','one',now(),now())`,
		`INSERT INTO usage_sources(host,provider,account,ok,received_at) VALUES('host-1','codex','one',true,now())`,
		`INSERT INTO usage_readings(provider,account,window_id,window_seconds,used_pct,resets_at,first_observed,last_observed) VALUES('codex','one','7d',604800,30,now()+interval '1 day',now(),now())`,
		`INSERT INTO usage_active(host,provider,account,since,until) VALUES('host-1','codex','one',now(),now())`,
	} {
		if _, err := d.Owner.Exec(t.Context(), s); err != nil {
			t.Fatal(err)
		}
	}
	body, _ := json.Marshal(map[string]any{"name": "Frontier Models", "members": []any{map[string]any{"provider": "codex", "model": "sol", "thinking": "high", "login": "one", "longWindow": "7d", "enabled": true}}})
	rec := call(t, h, http.MethodPost, "/api/model-groups", string(body), sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("group %d %s", rec.Code, rec.Body)
	}
	var g workflow.ModelGroup
	decodeBotBody(t, rec.Body.Bytes(), &g)

	rec = call(t, h, http.MethodPost, "/api/bots", `{"slug":"chief","name":"Chief","modelGroup":"Frontier Models"}`, sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create %d %s", rec.Code, rec.Body)
	}
	var b bot.Bot
	decodeBotBody(t, rec.Body.Bytes(), &b)
	if b.ModelGroupID != g.ID || b.ModelGroup != "Frontier Models" || b.BGModelGroupID != g.ID || b.Provider != "" {
		t.Fatalf("bot = %+v", b)
	}
	if rec := call(t, h, http.MethodPost, "/api/bots/chief/messages", `{"text":"What needs me today?"}`, sameOriginFetch); rec.Code != http.StatusCreated {
		t.Fatalf("message %d %s", rec.Code, rec.Body)
	}
	if err := ts.srv.botEngine.Pass(t.Context()); err != nil {
		t.Fatal(err)
	}
	var raw []byte
	if err := d.Owner.QueryRow(t.Context(), `SELECT args FROM commands WHERE kind = $1`, hostclient.BotTurnStartKind).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var a hostclient.BotTurnStartArgs
	decodeBotBody(t, raw, &a)
	if a.Provider != "codex" || a.Model != "sol" || a.Thinking != "high" || a.Mode == "" {
		t.Fatalf("start args = %+v", a)
	}

	code, res := sqlPost(t, h, q(`SELECT s.model_group, s.model_group_token, s.bg_model_group, t.provider, t.model, w.requested_by, w.host
		FROM bot_status s JOIN bot_turns t ON t.bot_id = s.id JOIN workflow_model_suggestions w ON w.id = t.model_suggestion_id
		WHERE s.slug = 'chief' AND t.model_group_id = s.model_group_id`))
	if code != http.StatusOK || len(res.Rows) != 1 {
		t.Fatalf("sql = %d %+v", code, res)
	}
	if r := res.Rows[0]; r[0] != "Frontier Models" || r[1] != g.Token || r[2] != "Frontier Models" || r[3] != "codex" || r[4] != "sol" ||
		r[5] != "bot:"+b.ID || r[6] != "host-1" {
		t.Fatalf("sql row = %v", r)
	}

	// The pages name the group and offer it.
	if page := get(t, h, "/bots", nil).Body.String(); !strings.Contains(page, ">Frontier Models</span>") ||
		!strings.Contains(page, `<option value="`+g.ID+`" selected>Frontier Models</option>`) {
		t.Fatalf("roster lacks the group: %s", page)
	}
	page := get(t, h, "/bots/chief", nil).Body.String()
	if !strings.Contains(page, `title="foreground model group">Frontier Models</span>`) || strings.Count(page, `<option value="`+g.ID+`" selected>`) != 2 {
		t.Fatalf("bot page lacks the group: %s", page)
	}

	// The group cannot go while the bot uses it.
	rec = call(t, h, http.MethodDelete, "/api/model-groups/"+g.ID, "", sameOriginFetch)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "bot chief") {
		t.Fatalf("delete used group = %d %s", rec.Code, rec.Body)
	}
	rec = call(t, h, http.MethodPut, "/api/bots/chief", `{"modelGroup":"","bgModelGroup":"","provider":"codex","model":"sol","bgProvider":"codex","bgModel":"sol"}`, sameOriginFetch)
	if rec.Code != http.StatusOK {
		t.Fatalf("to fixed = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, h, http.MethodDelete, "/api/model-groups/"+g.ID, "", sameOriginFetch); rec.Code/100 != 2 {
		t.Fatalf("delete unused group = %d %s", rec.Code, rec.Body)
	}
}
