package botsweb

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/cli"
)

// TestAboutYouOverTheAPIAndCLI: what the owner tells one bot reaches every bot, by the commands the bots
// run on their host: ops passes it on, chief adds it, the owner reverts it. Nobody else changes it.
func TestAboutYouOverTheAPIAndCLI(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	ts := h.(*testServer)
	acct := ts.Account.ID
	hostKey := keyOf(t, h, "host-1")
	owner := func(method, path, body string, want int, into any) {
		t.Helper()
		rec := call(t, h, method, path, body, sameOriginFetch)
		if rec.Code != want {
			t.Fatalf("%s %s = %d %s, want %d", method, path, rec.Code, rec.Body, want)
		}
		if into != nil {
			decodeBotBody(t, rec.Body.Bytes(), into)
		}
	}
	for _, b := range []string{`"slug":"chief","name":"Chief","primary":true`, `"slug":"ops","name":"Ops"`} {
		owner(http.MethodPost, "/api/bots", `{`+b+`,"provider":"claude","model":"m","bgProvider":"claude","bgModel":"m"}`, http.StatusCreated, nil)
	}
	says := func(b, text string) (turn string, message int64) {
		t.Helper()
		var m bot.Message
		owner(http.MethodPost, "/api/bots/"+b+"/messages", fmt.Sprintf(`{"text":%q}`, text), http.StatusCreated, &m)
		if _, err := ts.App.Bots().StartTurn(t.Context(), acct, m.TurnID, "host-1", "agent-"+b); err != nil {
			t.Fatal(err)
		}
		return m.TurnID, m.ID
	}

	srv := httptest.NewServer(anon(h))
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	for name, content := range map[string]string{"key": hostKey, "session": ts.Cookie.Value} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// cli runs a command as the agent of bot b does.
	cli := func(b string, args ...string) (code int, out, errOut string) {
		t.Helper()
		env := map[string]string{"HOST_SERVER": srv.URL, "HOST_KEY_FILE": filepath.Join(dir, "key"), "HOME": dir, "PASEO_AGENT_ID": "agent-" + b}
		var stdout, stderr bytes.Buffer
		code = cli.BotCLI(t.Context(), append([]string{"profile"}, args...), func(k string) string { return env[k] }, strings.NewReader(""), &stdout, &stderr, srv.Client())
		return code, stdout.String(), stderr.String()
	}

	ops, said := says("ops", "Always use metric units, all of you.")
	if code, _, errOut := cli("ops", "append", "--turn", ops, "--text", "Prefers metric units.", "--reason", "Said so"); code == 0 || !strings.Contains(errOut, "profile note") {
		t.Errorf("another bot's append = %d %s, want a refusal that says how", code, errOut)
	}
	code, out, errOut := cli("ops", "note", "--turn", ops, "--text", "Prefers metric units.")
	var note bot.ProfileNote
	if err := json.Unmarshal([]byte(out), &note); code != 0 || err != nil || note.OwnerMessageID != said {
		t.Fatalf("note = %d %s %s", code, out, errOut)
	}
	chief, _ := says("chief", "Good morning.")
	if code, _, errOut := cli("ops", "append", "--turn", chief, "--text", "Mine.", "--reason", "Test"); code == 0 || !strings.Contains(errOut, "another agent") {
		t.Errorf("ops naming chief's turn = %d %s, want a refusal", code, errOut)
	}
	if code, out, errOut := cli("chief", "append", "--turn", chief, "--text", "Prefers metric units.", "--reason", "Told Ops", "--note", fmt.Sprint(note.ID)); code != 0 || !strings.Contains(out, `"changed": true`) {
		t.Fatalf("append = %d %s %s", code, out, errOut)
	}
	sum := bot.SHA256("- Prefers metric units.")
	for _, args := range [][]string{{"get"}, {"get", "--turn", chief}} {
		if code, out, errOut := cli("chief", args...); code != 0 || out != "- Prefers metric units.\n" || !strings.Contains(errOut, sum) {
			t.Errorf("%v = %d %q %q", args, code, out, errOut)
		}
	}
	if code, out, errOut := cli("chief", "write", "--turn", chief, "--content", "Metric units, always.", "--expect", sum, "--reason", "Shorter"); code != 0 {
		t.Fatalf("write = %d %s %s", code, out, errOut)
	}

	// Reads are SQL: who, why, in which turn and on which words.
	_, res := sqlPost(t, h, q(`SELECT r.actor, r.reason, b.name, m.body FROM bot_owner_rule_revisions r JOIN bot_turns t ON t.id = r.turn_id JOIN bots b ON b.id = t.bot_id
		JOIN bot_messages m ON m.id = r.evidence_message_id WHERE r.revision = 1`))
	if got := fmt.Sprint(res.Rows); got != "[[bot:chief Told Ops Chief Always use metric units, all of you.]]" {
		t.Errorf("the first update reads %s", got)
	}
	if _, res = sqlPost(t, h, q(`SELECT status, text FROM bot_owner_profile_notes`)); fmt.Sprint(res.Rows) != "[[added Prefers metric units.]]" {
		t.Errorf("the note reads %v", res.Rows)
	}

	// Outside a turn only the owner's session writes it.
	_, mcp := mintMCP(t, h)
	edit := botToken(t, h, acct, "bot_edit", "create", "input")
	writes := []struct{ method, path, body string }{
		{http.MethodPut, "/api/bots/profile", `{"content":"Injected."}`},
		{http.MethodPut, "/api/bots/owner-rules", `{"content":"Injected."}`},
		{http.MethodPost, "/api/bots/profile/revert", `{"revision":2}`},
	}
	for who, token := range map[string]string{"an agent token": edit, "a host key": hostKey, "an MCP token": mcp, "no such token": "nonsense"} {
		for _, w := range writes {
			if rec := call(t, anon(h), w.method, w.path, w.body, tokenJSON(token)); rec.Code != http.StatusForbidden {
				t.Errorf("%s: %s %s = %d, want 403", who, w.method, w.path, rec.Code)
			}
		}
	}
	for _, w := range writes {
		if rec := call(t, anon(h), w.method, w.path, w.body, sameOriginFetch); rec.Code != http.StatusUnauthorized {
			t.Errorf("signed out: %s %s = %d, want 401", w.method, w.path, rec.Code)
		}
		if rec := call(t, h, w.method, w.path, w.body, map[string]string{"Content-Type": "application/json", "Sec-Fetch-Site": "cross-site"}); rec.Code != http.StatusForbidden {
			t.Errorf("from another site: %s %s = %d, want 403", w.method, w.path, rec.Code)
		}
	}
	if _, res := sqlPost(t, h, q(`SELECT count(*) FROM audit WHERE action = 'grant.use' AND permission = 'bot_owner_rules_edit' AND result = 'refused'`)); fmt.Sprint(res.Rows) != "[[3]]" {
		t.Errorf("%v of the token's attempts are recorded, want 3", res.Rows)
	}
	for _, token := range []string{edit, mcp} {
		if rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+chief+"/owner-profile", `{"op":"append","text":"x","reason":"x"}`, tokenJSON(token)); rec.Code != http.StatusUnauthorized && rec.Code != http.StatusForbidden {
			t.Errorf("a token in chief's turn = %d, want a refusal", rec.Code)
		}
	}

	// The owner reverts, by either name reads the same, and sets it with their session.
	var got bot.OwnerRules
	owner(http.MethodPost, "/api/bots/profile/revert", `{"revision":2}`, http.StatusOK, &got)
	if got.Content != "- Prefers metric units." || got.Revision != 3 || !strings.HasPrefix(got.UpdatedBy, "account:") {
		t.Errorf("reverted = %+v", got)
	}
	owner(http.MethodPost, "/api/bots/profile/revert", `{"revision":2}`, http.StatusConflict, nil)
	owner(http.MethodPut, "/api/bots/profile", `{"content":"Set.","expectSha256":"`+got.SHA256+`"}`, http.StatusOK, nil)
	for _, path := range []string{"/api/bots/profile", "/api/bots/owner-rules"} {
		if owner(http.MethodGet, path, "", http.StatusOK, &got); got.Content != "Set." {
			t.Errorf("%s = %+v", path, got)
		}
	}
	if code, out, errOut := cli("chief", "set", "--content", "By the CLI.", "--session-file", filepath.Join(dir, "session")); code != 0 {
		t.Errorf("set = %d %s %s", code, out, errOut)
	}
	if code, _, _ := cli("chief", "set", "--content", "By a host.", "--session-file", filepath.Join(dir, "key")); code == 0 {
		t.Error("set with a host's key worked")
	}
	rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+chief+"/owner-profile", `{"op":"nothing"}`, hostJSON(hostKey))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("an unknown op = %d, want 400", rec.Code)
	}
	if rec := call(t, anon(h), http.MethodGet, "/api/bot-turns/"+chief+"/owner-profile", "", map[string]string{"Authorization": "Bearer " + hostKey}); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "By the CLI.") {
		t.Errorf("a turn's GET = %d %s", rec.Code, rec.Body)
	}
}
