package web

import (
	"net/http"
	"strings"
	"testing"
)

// What an agent wrote in a request that its token is refused is in the answer, and never in audit, where nobody could
// take it out again: the rows say why in Intelligence's own words, and the owner's pages go on showing them.
func TestARefusedTokensWordsAreNotInAudit(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	host := sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := agentTokenSignoffWorkflow(t, h, "/w/app")
	run := launchedRun(t, h, host, wf, "Print the signs", "orch-1")
	_, check := botWithRoutine(t, h, "scout")
	const words = "hunter2-correct-horse"
	wide, token := issueAgentToken(t, h, key, everyTokenUse)
	_, launch := issueAgentToken(t, h, key, `{"scope":"workflow","scopeValue":"`+wf+`","actions":["launch"],"launchRepos":["/w/app"],"ttl":"1h"}`)
	_, settings := issueAgentToken(t, h, key, `{"scope":"all","actions":["bot_routine_edit"],"ttl":"1h"}`)
	_, bots := issueAgentToken(t, h, key, `{"scope":"all","actions":["bot_edit","input"],"ttl":"1h"}`)

	for _, u := range []struct{ what, method, path, body, token, permission, why string }{
		{"no operation", "POST", "/api/agent-token/proposals", `{"summary":"Pause it"}`, token, "propose", "a token alone files only"},
		{"words for an operation", "POST", "/api/agent-token/proposals", `{"operation":"the password is ` + words + `, use it","summary":"x"}`, token, "propose", "a token alone files only"},
		{"an operation of its own route", "POST", "/api/agent-token/proposals", `{"operation":"update","summary":"x"}`, token, "propose", "a token alone files only"},
		{"a login in a clone URL", "POST", "/api/agent-token/workflows/" + wf + "/runs", `{"input":"Go","repo":"https://deploy:` + words + `@git.example.com/acme/app.git"}`, launch, "launch", "launches only in …, not …"},
		{"words for a condition", "POST", "/api/agent-token/workflows/" + wf + "/runs", `{"input":"Go","dependencyCondition":"` + words + `"}`, launch, "launch", ""},
		{"an action it has not", "POST", "/api/agent-token/runs/" + run + "/approve", `{"text":"` + words + `"}`, bots, "approve", "does not allow approve (it allows input, bot_edit)"},
		{"words for a hold", "POST", "/api/agent-token/runs/" + run + "/approve", `{"text":"Yes","hold":"` + words + `"}`, token, "approve", ""},
		{"words for a provider", "POST", "/api/agent-token/proposals", `{"operation":"plan_update","summary":"x","plan":{"provider":"` + words + `","enabled":true}}`, settings, "plan_edit", ""},
		{"words for a definition", "POST", "/api/agent-token/workflows", `{"name":"New","definition":{"steps":[{"kind":"` + words + `"}]}}`, token, "create", ""},
		{"words for a routine's status", "PUT", "/api/bots/scout/routines/" + check.ID, `{"status":"` + words + `"}`, settings, "", ""},
		{"a bot to delete", "DELETE", "/api/bots/scout", ``, settings, "bot_delete", "does not allow bot_delete: it needs bot_delete"},
	} {
		had := needsValue[int64](t, d, `SELECT max(id) FROM audit`)
		hdr := tokenJSON(u.token)
		hdr["Idempotency-Key"] = "the key is " + words
		rec := call(t, anon(h), u.method, u.path, u.body, hdr)
		if rec.Code/100 != 4 {
			t.Errorf("%s = %d %s, want it refused", u.what, rec.Code, rec.Body)
		}
		got := needsValue[string](t, d, `SELECT coalesce(string_agg(concat_ws('|', permission, result, data->>'refusal'), E'\n'), '') FROM audit WHERE id > $1 AND action = 'grant.use'`, had)
		if u.permission != "" && (!strings.HasPrefix(got, u.permission+"|refused|") || !strings.Contains(got, u.why) || strings.HasSuffix(got, "|")) {
			t.Errorf("%s is recorded as %q, want %s refused: %s", u.what, got, u.permission, u.why)
		}
		if strings.Contains(u.body, words) && strings.Contains(u.why, "not …") && !strings.Contains(rec.Body.String(), words) {
			t.Errorf("%s: the answer does not say what was refused: %s", u.what, rec.Body)
		}
	}
	if rows := needsValue[string](t, d, `SELECT coalesce(string_agg(a::text, E'\n'), '') FROM audit a WHERE strpos(a::text, $1) > 0`, words); rows != "" {
		t.Errorf("audit has what the agent wrote:\n%s", rows)
	}

	for _, path := range []string{"/audit", "/audit?object=" + wide, "/agent-tokens", "/agent-tokens?token=" + wide} {
		page := get(t, h, path, nil)
		if page.Code != http.StatusOK || strings.Contains(page.Body.String(), words) {
			t.Errorf("GET %s = %d, want 200 without the agent's words", path, page.Code)
		}
		if !strings.Contains(page.Body.String(), "a token alone files only changes to a bot") {
			t.Errorf("GET %s does not say why", path)
		}
	}
}
