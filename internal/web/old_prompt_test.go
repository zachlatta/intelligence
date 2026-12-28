package web

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/cli"
	"github.com/zachlatta/intelligence/internal/workflow"
)

const oldPromptGone = "the old prompt is gone"

func TestBotCLIShowsCurrentSettings(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	b := createBotForTest(t, h, "fern", "Fern", "")
	needsExec(t, d, `UPDATE bots SET legacy_prompt = true, comms_wakes_enabled = true, max_goals = 4 WHERE slug = 'fern'`)
	srv := httptest.NewServer(anon(h))
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	key := filepath.Join(dir, "host.key")
	if err := os.WriteFile(key, []byte(keyOf(t, h, "host-1")), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"HOST_SERVER": srv.URL, "HOST_KEY_FILE": key, "HOME": dir}
	for _, args := range [][]string{{"show", b.Slug}, {"show", b.ID, "--json"}, {"ls"}, {"list"}} {
		var out, errs bytes.Buffer
		if code := cli.BotCLI(t.Context(), args, func(k string) string { return env[k] }, strings.NewReader(""), &out, &errs, srv.Client()); code != 0 {
			t.Fatalf("%v exited %d: %s", args, code, errs.String())
		}
		if !strings.Contains(out.String(), "Fern") || strings.Contains(out.String(), "legacy_prompt") {
			t.Errorf("%v should show Fern without the retired setting", args)
		}
		if args[0] == "show" {
			for _, field := range []string{"comms_wakes_enabled", "max_goals", "owner_main", "avatar_color"} {
				if !strings.Contains(out.String(), field) {
					t.Errorf("%v missing %s", args, field)
				}
			}
		}
	}
}

// No route turns the old prompt on, for the owner, an agent's token, a host or an MCP client; each says why.
func TestNoRouteTurnsTheOldPromptOn(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	createBotForTest(t, h, "fern", "Fern", "")
	agent := tokenJSON(botToken(t, h, h.(*testServer).acct.ID, "create", "bot_edit"))
	const (
		made     = `{"slug":"maple","name":"Maple","provider":"claude","model":"claude-opus-5-5","bgProvider":"claude","bgModel":"claude-haiku-5-5","legacyPrompt":true}`
		changed  = `{"role":"Rests.","legacyPrompt":true}`
		proposal = "/api/workflow-proposals"
	)
	for name, c := range map[string]struct {
		as                 http.Handler
		method, path, body string
		headers            map[string]string
	}{
		"the owner makes a bot":        {h, http.MethodPost, "/api/bots", made, sameOriginFetch},
		"the owner changes one":        {h, http.MethodPut, "/api/bots/fern", changed, sameOriginFetch},
		"a token makes a bot":          {anon(h), http.MethodPost, "/api/bots", made, agent},
		"a token changes one":          {anon(h), http.MethodPut, "/api/bots/fern", changed, agent},
		"a host proposes a bot":        {anon(h), http.MethodPost, proposal, `{"operation":"bot_create","summary":"A bot","bot":` + made + `}`, hostJSON(key)},
		"a host proposes a change":     {anon(h), http.MethodPost, proposal, `{"operation":"bot_update","botSlug":"fern","summary":"Go back","bot":` + changed + `}`, hostJSON(key)},
		"a host proposes it for a few": {anon(h), http.MethodPost, proposal, `{"operation":"bot_update","botIds":["fern"],"summary":"Go back","bot":` + changed + `}`, hostJSON(key)},
	} {
		if rec := call(t, c.as, c.method, c.path, c.body, c.headers); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), oldPromptGone) {
			t.Errorf("%s = %d %s, want 400 that says %q", name, rec.Code, rec.Body, oldPromptGone)
		}
	}
	_, token := mintMCP(t, h)
	if failed, text := mcpCall(t, h, token, "propose_mutation", map[string]any{"operation": "bot_update", "botSlug": "fern", "summary": "Go back",
		"bot": map[string]any{"legacyPrompt": true}}); !failed || !strings.Contains(text, oldPromptGone) {
		t.Errorf("the MCP tool = %v %s, want it refused with %q", failed, text, oldPromptGone)
	}
	if n := needsValue[int](t, d, `SELECT (SELECT count(*) FROM workflow_proposals) + (SELECT count(*) FROM bots WHERE slug <> 'fern' OR role = 'Rests.')`); n != 0 {
		t.Errorf("%d things came of what was refused", n)
	}

	// A page from before the change still sends false with each save.
	rec := call(t, h, http.MethodPut, "/api/bots/fern", `{"role":"Rests.","legacyPrompt":false}`, sameOriginFetch)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "legacyPrompt") || !strings.Contains(rec.Body.String(), "Rests.") {
		t.Errorf("a save that says false = %d %s, want it saved, and nothing said of the setting", rec.Code, rec.Body)
	}
}

// A proposal stored when a bot could have the old prompt opens on its page, in the panel and in Needs you. One that
// turns the prompt off is approved and undone, and says what did not come back; one that turns it on is refused, and
// stays to be turned down.
func TestStoredProposalsThatNameTheOldPromptOpen(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	filer := map[string]string{workflow.AgentHeader: knownFiler}
	stored := func(slug, before, proposed string) string {
		t.Helper()
		createBotForTest(t, h, slug, slug, "")
		id := proposeBotUpdateForTest(t, h, key, slug, "Change "+slug, map[string]any{"maxTurns": 3}, nil, filer)
		needsExec(t, d, `UPDATE workflow_proposals SET before_state = before_state || $2::jsonb, proposed_state = proposed_state || $3::jsonb WHERE id = $1`,
			id, `{"legacyPrompt":`+before+`}`, `{"legacyPrompt":`+proposed+`}`)
		return id
	}
	off, on, same := stored("fern", "true", "false"), stored("maple", "false", "true"), stored("clover", "false", "false")
	_, tok := issueAgentTokenGranting(t, h, key, `{"scope":"all","actions":["proposal-approve","proposal-approve-privileged"],"ttl":"2h","reason":"Review proposals"}`, `{}`)
	knownApprover(t, d)
	rows := needsRows(t, h)
	for id, names := range map[string]bool{off: true, on: true, same: false} {
		if page := proposalPageBody(t, h, id); strings.Contains(page, "Legacy prompt") != names {
			t.Errorf("the page of %s names the old prompt: %v, want %v", id, !names, names)
		}
		if panel := embedProposalBody(t, h, id); strings.Contains(panel, "Legacy prompt") != names {
			t.Errorf("the panel of %s names the old prompt: %v, want %v", id, !names, names)
		}
		if r := needOf(rows, id); r == nil || r.BotUpdate == nil || r.BotUpdate.OwnerOnly != names {
			t.Errorf("Needs you has %+v for %s, want it owner only: %v", r, id, names)
		}
		if !names {
			continue
		}
		if rec := call(t, anon(h), http.MethodPost, "/api/agent-token/proposals/"+id+"/approve", `{}`, tokenJSON(tok)); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "legacyPrompt") {
			t.Errorf("a token approves %s = %d %s, want 403", id, rec.Code, rec.Body)
		}
	}
	decide := func(id, action, body string) (int, string) {
		t.Helper()
		rec := call(t, h, http.MethodPost, "/api/workflow-proposals/"+id+"/"+action, body, sameOriginFetch)
		return rec.Code, rec.Body.String()
	}
	turns := func(slug string) int {
		t.Helper()
		return needsValue[int](t, d, `SELECT max_turns FROM bots WHERE slug = $1 AND NOT legacy_prompt`, slug)
	}

	for slug, id := range map[string]string{"fern": off, "clover": same} {
		if code, body := decide(id, "approve", `{}`); code != http.StatusOK || turns(slug) != 3 {
			t.Fatalf("approve %s = %d %s, at %d turns, want 3", slug, code, body, turns(slug))
		}
		if code, body := decide(id, "undo", `{}`); code != http.StatusOK || turns(slug) != 2 {
			t.Fatalf("undo %s = %d %s, at %d turns, want 2 again", slug, code, body, turns(slug))
		}
		if page := proposalPageBody(t, h, id); strings.Contains(page, "What did not come back") != (id == off) || strings.Contains(page, "The old prompt: it is gone") != (id == off) {
			t.Errorf("undone, the page of %s says that the old prompt did not come back: %v, want %v", slug, id != off, id == off)
		}
	}

	if code, body := decide(on, "approve", `{}`); code != http.StatusBadRequest || !strings.Contains(body, oldPromptGone) {
		t.Errorf("approve the one that turns it on = %d %s, want 400 that says %q", code, body, oldPromptGone)
	}
	if st := needsValue[string](t, d, `SELECT status FROM workflow_proposals WHERE id = $1`, on); st != "pending" || turns("maple") != 2 {
		t.Errorf("refused, it is %s and the bot at %d turns, want pending and 2", st, turns("maple"))
	}
	if code, body := decide(on, "reject", `{"reason":"Not now"}`); code != http.StatusOK {
		t.Errorf("turn it down = %d %s", code, body)
	}
}
