package web

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// Whether bots may run on a host is off for a new one, is set from the account page's session, and each change of it is
// audited. Who else may set it is TestWhoMaySwitchBotTurns.
func TestAHostIsAllowedToRunBotTurns(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	sendReport(t, h, hostReport("host-2", "/w/app"))
	allowed := func(want bool) {
		t.Helper()
		if code, r := sqlPost(t, h, q("SELECT bot_turns_allowed FROM hosts WHERE name = 'host-1'")); code != http.StatusOK || r.Rows[0][0] != want {
			t.Fatalf("bot_turns_allowed = %d %+v, want %v", code, r, want)
		}
		page := get(t, h, "/account", nil).Body.String()
		if !strings.Contains(page, `data-bot-turns-host="host-1"`) || strings.Contains(page, `data-bot-turns-host="host-1" checked`) != want {
			t.Fatalf("the account page should show host-1's bot turns as %v", want)
		}
	}
	const path = "/api/hosts/host-1/bot-turns"
	allowed(false)
	for _, on := range []string{"true", "true", "false"} { // the second changes nothing
		if rec := call(t, h, http.MethodPost, path, `{"allowed":`+on+`}`, sameOriginFetch); rec.Code != http.StatusNoContent {
			t.Fatalf("allowed %s = %d %s", on, rec.Code, rec.Body)
		}
		allowed(on == "true")
	}
	var changes int
	if err := d.Owner.QueryRow(t.Context(), `SELECT count(*) FROM audit_events WHERE action = 'host.update' AND object_id = 'host-1' AND summary->>'field' = 'bot_turns_allowed'`).Scan(&changes); err != nil || changes != 2 {
		t.Fatalf("%d changes audited (%v), want 2", changes, err)
	}

	ownerExec(t, d, "INSERT INTO hosts (name, last_seen) VALUES ('elsewhere', now())")
	for name, c := range map[string]struct {
		h          http.Handler
		path, body string
		header     map[string]string
		want       int
	}{
		"another account's host":        {h, "/api/hosts/elsewhere/bot-turns", `{"allowed":true}`, sameOriginFetch, http.StatusNotFound},
		"another account's host by key": {anon(h), "/api/hosts/elsewhere/bot-turns", `{"allowed":true}`, bearer(keyOf(t, h, "host-2")), http.StatusNotFound},
		"not a yes or no":               {h, path, `{"allowed":"yes"}`, sameOriginFetch, http.StatusBadRequest},
		"nothing said":                  {h, path, `{}`, sameOriginFetch, http.StatusBadRequest},
		"null":                          {h, path, `{"allowed":null}`, sameOriginFetch, http.StatusBadRequest},
		"another field":                 {h, path, `{"intermittent":true}`, sameOriginFetch, http.StatusBadRequest},
		"a field too many":              {h, path, `{"allowed":true,"other":true}`, sameOriginFetch, http.StatusBadRequest},
		"another site":                  {h, path, `{"allowed":true}`, map[string]string{"Content-Type": "application/json", "Sec-Fetch-Site": "cross-site"}, http.StatusForbidden},
		"nobody":                        {anon(h), path, `{"allowed":true}`, nil, http.StatusUnauthorized},
		"a key that is none":            {anon(h), path, `{"allowed":true}`, bearer("not-a-key"), http.StatusUnauthorized},
	} {
		if rec := call(t, c.h, http.MethodPost, c.path, c.body, c.header); rec.Code != c.want {
			t.Errorf("%s = %d %s, want %d", name, rec.Code, rec.Body, c.want)
		}
	}
	allowed(false)
}

// allowBotTurns allows host, which has reported, to run bots.
func allowBotTurns(t *testing.T, d dbtest.DB, host string) {
	t.Helper()
	if tag, err := d.Owner.Exec(t.Context(), "UPDATE hosts SET bot_turns_allowed = true WHERE name = $1", host); err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("allow %s: %v %v", host, tag, err)
	}
}

// Bots are let onto a host by the owner's signed-in browser, or by an agent whose approval token may edit bots. A host's key never lets them,
// onto its own host or another, or an agent on a host that may not run bots could open it for itself; but it closes
// one, so that anything can. Each change is audited with who made it, and a refused attempt changes nothing.
func TestWhoMaySwitchBotTurns(t *testing.T) {
	t.Parallel()
	const keyRefusal = "only the owner's signed-in browser, or an agent approval token that may edit bots (bot_edit), turns bot turns on for a host: a host key may only turn them off"
	for name, c := range map[string]struct {
		as      func(t *testing.T, h http.Handler, account int64) (http.Handler, map[string]string)
		on, off int // the answers
		why     string
		actor   string // of the audit records
		used    bool   // the token's uses are recorded
	}{
		"the owner's browser": {func(_ *testing.T, h http.Handler, _ int64) (http.Handler, map[string]string) {
			return h, sameOriginFetch
		},
			http.StatusNoContent, http.StatusNoContent, "", "browser", false},
		"the host's own key": {func(t *testing.T, h http.Handler, _ int64) (http.Handler, map[string]string) {
			return anon(h), bearer(keyOf(t, h, "host-1"))
		}, http.StatusForbidden, http.StatusNoContent, keyRefusal, "host_key", false},
		"another host's key": {func(t *testing.T, h http.Handler, _ int64) (http.Handler, map[string]string) {
			return anon(h), bearer(keyOf(t, h, "host-2"))
		}, http.StatusForbidden, http.StatusNoContent, keyRefusal, "host_key", false},
		"a host key beside the owner's session": {func(t *testing.T, h http.Handler, _ int64) (http.Handler, map[string]string) {
			return h, bearer(keyOf(t, h, "host-1"))
		}, http.StatusForbidden, http.StatusNoContent, keyRefusal, "host_key", false},
		"a token that may edit bots": {func(t *testing.T, h http.Handler, account int64) (http.Handler, map[string]string) {
			return anon(h), tokenJSON(botToken(t, h, account, "bot_edit"))
		}, http.StatusNoContent, http.StatusNoContent, "", "agent_token", true},
		"a token that may not edit bots": {func(t *testing.T, h http.Handler, account int64) (http.Handler, map[string]string) {
			return anon(h), tokenJSON(botToken(t, h, account, "create", "launch", "input", "bot_delete", "bot_unarchive"))
		}, http.StatusForbidden, http.StatusForbidden, "it needs bot_edit", "", true},
		"a token for some workflows": {func(t *testing.T, h http.Handler, account int64) (http.Handler, map[string]string) {
			return anon(h), tokenJSON(scopedBotToken(t, h, account, "workflows", "", "bot_edit"))
		}, http.StatusForbidden, http.StatusForbidden, "scope all", "", true},
		"a token that is none": {func(_ *testing.T, h http.Handler, _ int64) (http.Handler, map[string]string) {
			return anon(h), tokenJSON("iapt_0123456789abcdef")
		}, http.StatusUnauthorized, http.StatusUnauthorized, "", "", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h, d := dbServer(t)
			sendReport(t, h, wfReport())
			sendReport(t, h, hostReport("host-2", "/w/app"))
			caller, header := c.as(t, h, h.(*testServer).acct.ID)
			for i, step := range []struct {
				on   bool
				want int
			}{{true, c.on}, {false, c.off}} {
				ownerExec(t, d, "UPDATE hosts SET bot_turns_allowed = $1", !step.on)
				rec := call(t, caller, http.MethodPost, "/api/hosts/host-1/bot-turns", fmt.Sprintf(`{"allowed":%v}`, step.on), header)
				if rec.Code != step.want {
					t.Fatalf("allowed %v = %d %s, want %d", step.on, rec.Code, rec.Body, step.want)
				}
				done := step.want == http.StatusNoContent
				if !done && !strings.Contains(rec.Body.String(), c.why) {
					t.Errorf("allowed %v says %s, want %q", step.on, rec.Body, c.why)
				}
				var one, two bool
				var changes, uses int
				if err := d.Owner.QueryRow(t.Context(), `SELECT (SELECT bot_turns_allowed FROM hosts WHERE name = 'host-1'), (SELECT bot_turns_allowed FROM hosts WHERE name = 'host-2'),
						(SELECT count(*) FROM audit_events WHERE action = 'host.update' AND result = 'done' AND object_id = 'host-1' AND actor_kind = $1
							AND summary->>'field' = 'bot_turns_allowed' AND (summary->>'after')::boolean = $2 AND (summary->>'before')::boolean <> $2),
						(SELECT count(*) FROM agent_approval_token_uses WHERE action = 'bot_host_turns' AND allowed = $3 AND (refusal <> '') <> $3)`,
					c.actor, step.on, done).Scan(&one, &two, &changes, &uses); err != nil {
					t.Fatal(err)
				}
				if one != (step.on == done) || two == step.on {
					t.Errorf("allowed %v: host-1 is %v and host-2 %v", step.on, one, two)
				}
				if (changes == 1) != done {
					t.Errorf("allowed %v: %d changes audited for %s", step.on, changes, c.actor)
				}
				if want := i + 1; c.used && uses != want || !c.used && uses != 0 {
					t.Errorf("allowed %v: %d token uses recorded", step.on, uses)
				}
			}
		})
	}
}

func bearer(token string) map[string]string {
	return map[string]string{"Authorization": "Bearer " + token, "Content-Type": "application/json"}
}

// `intelligence hosts bot-turns <host> off` works on any enrolled host with that host's key; on takes an agent approval token, and
// without one it says so and asks nothing of the server.
func TestTheHostsCLISwitchesBotTurns(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	sendReport(t, h, hostReport("host-2", "/w/app"))
	dir := t.TempDir()
	write := func(name, content string) string {
		t.Helper()
		file := filepath.Join(dir, name)
		if err := errors.Join(os.MkdirAll(filepath.Dir(file), 0o700), os.WriteFile(file, []byte(content+"\n"), 0o600)); err != nil {
			t.Fatal(err)
		}
		return file
	}
	account := h.(*testServer).acct.ID
	editor, other := botToken(t, h, account, "bot_edit"), botToken(t, h, account, "create")
	srv := httptest.NewServer(anon(h))
	t.Cleanup(srv.Close)
	env := map[string]string{"HOST_SERVER": srv.URL, "HOST_KEY_FILE": write("host.key", keyOf(t, h, "host-2")), "HOME": dir}
	run := func(want int, says string, args ...string) {
		t.Helper()
		var out, errOut bytes.Buffer
		code := workflow.HostsCLI(t.Context(), append([]string{"bot-turns"}, args...), func(k string) string { return env[k] }, &out, &errOut, srv.Client())
		if all := out.String() + errOut.String(); code != want || !strings.Contains(all, says) {
			t.Fatalf("bot-turns %v = %d %q, want %d and %q", args, code, all, want, says)
		}
	}
	allowed := func(want bool) {
		t.Helper()
		if code, r := sqlPost(t, h, q("SELECT bot_turns_allowed FROM hosts WHERE name = 'host-1'")); code != http.StatusOK || r.Rows[0][0] != want {
			t.Fatalf("bot_turns_allowed = %d %+v, want %v", code, r, want)
		}
	}
	const on, off = "bots may run on host-1", "no bot turn starts on host-1 any more"

	run(1, "the owner's signed-in browser", "host-1", "on") // no token here
	run(1, "no agent approval token here", "host-1", "on")
	allowed(false)
	allowBotTurns(t, d, "host-1")
	run(0, off, "host-1", "off") // with the host's key
	allowed(false)

	file := write("editor.token", editor)
	env["PASEO_AGENT_ID"] = "agent-helper" // a token's use says who makes it; the key above needed no name
	run(0, on, "host-1", "on", "--token-file", file)
	allowed(true)
	run(0, off, "--token-file="+file, "host-1", "off")
	allowed(false)
	env["INTELLIGENCE_AGENT_TOKEN"] = editor
	run(0, on, "host-1", "on")
	allowed(true)
	run(0, off, "host-1", "off")
	allowed(false)
	env["INTELLIGENCE_AGENT_TOKEN"] = other
	run(1, "it needs bot_edit", "host-1", "on")
	allowed(false)
	delete(env, "INTELLIGENCE_AGENT_TOKEN")
	write(".config/intelligence/agent-tokens/one.token", editor)
	run(0, on, "host-1", "on") // the only one saved
	allowed(true)
	write(".config/intelligence/agent-tokens/two.token", other)
	run(1, "choose one with --token", "host-1", "on")
	run(1, "it needs bot_edit", "host-1", "on", "--token", "two")
	run(0, on, "host-1", "on", "--token", "one")

	run(1, "no such host", "nobody", "off")
	run(2, "want on or off", "host-1", "maybe")
	run(2, "usage", "host-1")
	run(2, "usage", "host-1", "on", "--nope")
}
