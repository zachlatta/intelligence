package web

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

const (
	slotToken = "tok_NEVER_LEAK_INLINE"
	slotPEM   = "-----BEGIN KEY-----\nNEVER_LEAK_PEM\n-----END KEY-----"
)

// secretSignoff is a run on a sign-off step whose ask also asks for a token and a multiline key.
type secretSignoff struct {
	h        http.Handler
	d        dbtest.DB
	key, run string
	token    string // MCP
	shown    shownSignoff
	version  string
	ids      []string // the slots, in order
}

func askWithSecrets(t *testing.T, required bool, opts ...func(*Config)) *secretSignoff {
	t.Helper()
	h, d := dbServerWithPublicURL(t, "https://intel.example.test", append([]func(*Config){func(c *Config) { c.SecretBox = testSecretBox(t) }}, opts...)...)
	key, run := setupRunningWorkflowWith(t, h, d, workflow.Step{ID: "signoff", Kind: workflow.KindSignoff, Title: "Sign-off", Instructions: "Ask.", RequireHumanSignoff: required})
	_, token := mintMCP(t, h)
	g := &secretSignoff{h: h, d: d, key: key, run: run, token: token}
	g.ask(t)
	return g
}

func (g *secretSignoff) ask(t *testing.T) {
	t.Helper()
	if code, msg := moveAny(t, g.h, g.key, g.run, map[string]any{"move": "ask", "note": "Approve the release, and give me the keys?", "secrets": []map[string]any{
		{"name": "Deploy <b>token</b>", "purpose": `Reads "releases" <script>alert(1)</script>`, "username": "deployer"},
		{"name": "Signing key", "multiline": true},
	}}); code != http.StatusOK {
		t.Fatalf("ask with secrets = %d %s", code, msg)
	}
	g.shown = showSignoff(t, g.h, g.token, g.run)
	if g.shown.EmbedURL == "" {
		t.Fatalf("show_signoff with pending secrets gives no embedURL: %+v", g.shown)
	}
	_, g.version = signoffPanel(t, g.h, g.shown.EmbedURL)
	g.ids = nil
	for _, id := range secretIDs(t, g.d, g.run) {
		if g.secret(t, id, "status") == "pending" {
			g.ids = append(g.ids, id)
		}
	}
	if len(g.ids) != 2 {
		t.Fatalf("pending slots = %v", g.ids)
	}
}

func (g *secretSignoff) secret(t *testing.T, id, column string) string {
	t.Helper()
	var s string
	if err := g.d.Owner.QueryRow(t.Context(), `SELECT coalesce(to_jsonb(s)->>$2, '') FROM workflow_run_secrets s WHERE id = $1`, id, column).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

// form is the panel's form as the owner filled it in; a browser posts a text area's newlines as CRLF.
func (g *secretSignoff) form(t *testing.T, extra url.Values) url.Values {
	t.Helper()
	f := url.Values{"token": {extractEmbedToken(t, g.shown.EmbedURL)}, "version": {g.version}, "password": {testPassword},
		"secret:" + g.ids[0]: {slotToken}, "secret:" + g.ids[1]: {strings.ReplaceAll(slotPEM, "\n", "\r\n")}}
	for k, v := range extra {
		if v == nil {
			f.Del(k)
			continue
		}
		f[k] = v
	}
	return f
}

// refused posts f and checks it is turned back with err, nothing stored, answered or dismissed.
func (g *secretSignoff) refused(t *testing.T, name, action string, f url.Values, wantErr string) {
	t.Helper()
	before := signoffEvents(t, g.h, g.run)
	rec := call(t, anon(g.h), "POST", "/embed/form/signoffs/"+g.run+"/"+action, f.Encode(), opaqueForm)
	loc := rec.Header().Get("Location")
	u, err := url.Parse(loc)
	if err != nil || rec.Code != http.StatusSeeOther || u.Query().Get("err") != wantErr {
		t.Errorf("%s: %d %s, want err=%s", name, rec.Code, loc, wantErr)
	}
	page := ""
	if err == nil {
		page = call(t, anon(g.h), "GET", u.RequestURI(), "", nil).Body.String()
	}
	for where, text := range map[string]string{"redirect": loc, "response": rec.Body.String(), "panel": page} {
		for _, v := range []string{slotToken, url.QueryEscape(slotToken), "NEVER_LEAK_PEM", testPassword} {
			if strings.Contains(text, v) {
				t.Errorf("%s: %q reached the %s", name, v, where)
			}
		}
	}
	for _, id := range g.ids {
		if st := g.secret(t, id, "status"); st != "pending" {
			t.Errorf("%s: slot is %s, want pending", name, st)
		}
	}
	if ev := signoffEvents(t, g.h, g.run); ev != before {
		t.Errorf("%s: events went from %s to %s", name, before, ev)
	}
}

func (g *secretSignoff) stored(t *testing.T) {
	t.Helper()
	for i, want := range []string{slotToken, slotPEM} {
		if st, by := g.secret(t, g.ids[i], "status"), g.secret(t, g.ids[i], "stored_by"); st != "stored" || by == "" {
			t.Errorf("slot %d is %s, stored by %q", i, st, by)
		}
		if _, got, msg := fetchSecretAs(t, g.h, g.key, g.run, g.ids[i]); got != want {
			t.Errorf("the run's host fetches slot %d as %q (%s), want %q", i, got, msg, want)
		}
	}
}

// TestMCPSignoffWithSecretsInline: a sign-off ask that also asks for secrets is framed in the chat.
// The panel shows each slot as the agent's words beside a masked field, and the owner stores the
// values and approves with one password. The values are sealed as on the run page and appear in no
// tool result, event, command, log, URL or answer.
func TestMCPSignoffWithSecretsInline(t *testing.T) {
	t.Parallel()
	g := askWithSecrets(t, true)
	logs := captureServerLog(t)
	if !g.shown.NeedsDecision || len(g.shown.SecretsPending) != 2 || g.shown.SecretsPending[1] != "Signing key" {
		t.Fatalf("show_signoff = %+v", g.shown)
	}
	for _, compact := range []string{"", "&compact=1"} {
		body, _ := signoffPanel(t, g.h, g.shown.EmbedURL+compact)
		for _, want := range []string{
			"Deploy &lt;b&gt;token&lt;/b&gt;", "&lt;script&gt;alert(1)&lt;/script&gt;", "deployer", "Signing key",
			"written by the agent, not by Intelligence", "Never type your Intelligence password",
			`type="password" id="secret-` + g.ids[0] + `" name="secret:` + g.ids[0] + `"`,
			`<textarea class="masked" id="secret-` + g.ids[1] + `" name="secret:` + g.ids[1] + `"`,
			`autocomplete="new-password"`, `autocomplete="current-password"`, `name="withoutSecrets"`,
			`formaction="/embed/form/signoffs/` + g.run + `/approve"`, `formaction="/embed/form/signoffs/` + g.run + `/reply"`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("panel%s misses %q", compact, want)
			}
		}
		for _, bad := range []string{"<b>token</b>", "<script>alert"} {
			if strings.Contains(body, bad) {
				t.Errorf("panel%s renders the agent's text as HTML: %q", compact, bad)
			}
		}
		// Enter in a field presses the form's first submit button: a disabled one, so it decides nothing.
		if first := body[strings.Index(body, `<button type="submit"`):]; !strings.HasPrefix(first, `<button type="submit" disabled`) {
			t.Errorf("panel%s: Enter would press %.120s", compact, first)
		}
	}

	code, q := decideSignoff(t, g.h, g.run, "approve", g.form(t, url.Values{"text": {"Ship it"}, "compact": {"1"}}), opaqueForm)
	if code != http.StatusSeeOther || q.Get("decided") != "approve" || q.Get("compact") != "1" {
		t.Fatalf("approve with secrets = %d %v", code, q)
	}
	if ev := signoffEvents(t, g.h, g.run); ev != "ask,reply,signoff_approved" {
		t.Errorf("events = %s", ev)
	}
	g.stored(t)
	if n := signoffAttempts(t, g.h, g.run); n["approve:approved"] != 1 || len(n) != 1 {
		t.Errorf("attempts = %v", n)
	}
	var cmd, attempts string
	if err := g.d.Owner.QueryRow(t.Context(), `SELECT args->>'text' FROM commands WHERE kind = 'send_message' ORDER BY created_at DESC LIMIT 1`).Scan(&cmd); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(cmd, "explicitly approved") || !strings.Contains(cmd, "intelligence secret env --run "+g.run) || !strings.Contains(cmd, "Ship it") {
		t.Errorf("orchestrator message = %q", cmd)
	}
	if err := g.d.Owner.QueryRow(t.Context(), `SELECT coalesce(string_agg(a::text, ' '), '') FROM signoff_inline_attempts a`).Scan(&attempts); err != nil {
		t.Fatal(err)
	}
	after, _ := signoffPanel(t, g.h, g.shown.EmbedURL+"&decided=approve")
	assertNoLeak(t, g.d, g.run, map[string]string{
		"orchestrator message": cmd, "attempts": attempts, "redirect": q.Encode(), "panel": after, "logs": logs(),
		"show_signoff": mcpRaw(t, g.h, g.token, "tools/call", map[string]any{"name": "show_signoff", "arguments": map[string]any{"id": g.run}}),
		"query":        mcpOK(t, g.h, g.token, "query", map[string]any{"query": "SELECT * FROM workflow_run_secrets"}),
	}, slotToken, "NEVER_LEAK_PEM", testPassword)
}

// TestMCPSignoffWithSecretsReply: Send reply stores the secrets without approving, with or without text.
func TestMCPSignoffWithSecretsReply(t *testing.T) {
	t.Parallel()
	g := askWithSecrets(t, true)
	if code, q := decideSignoff(t, g.h, g.run, "reply", g.form(t, nil), opaqueForm); code != http.StatusSeeOther || q.Get("decided") != "reply" {
		t.Fatalf("reply with secrets = %d %v", code, q)
	}
	g.stored(t)
	if ev := signoffEvents(t, g.h, g.run); ev != "ask,reply" {
		t.Errorf("a reply with secrets: events = %s", ev)
	}
}

// TestMCPSignoffSecretsRefusals: what the run page refuses, the panel refuses, storing nothing: a
// slot left blank, a value also in the note. So is the account password typed in a slot (an
// agent may name a slot so as to get it), and every wrong password counts to the lockout.
func TestMCPSignoffSecretsRefusals(t *testing.T) {
	t.Parallel()
	g := askWithSecrets(t, false)
	logs := captureServerLog(t)
	slot0, slot1 := "secret:"+g.ids[0], "secret:"+g.ids[1]
	for _, action := range []string{"approve", "reply"} {
		g.refused(t, "all blank", action, g.form(t, url.Values{slot0: {""}, slot1: {""}, "text": {"no"}}), "secrets")
		g.refused(t, "no slots posted", action, g.form(t, url.Values{slot0: nil, slot1: nil, "text": {"no"}}), "secrets")
		g.refused(t, "one blank", action, g.form(t, url.Values{slot1: {""}}), "secrets")
		g.refused(t, "without them, yet filled in", action, g.form(t, url.Values{"withoutSecrets": {"1"}}), "secrets")
		g.refused(t, "a slot of no ask", action, g.form(t, url.Values{slot1: nil, "secret:33333333-4444-4555-8666-777777777777": {"x"}}), "secrets")
		g.refused(t, "value in the note", action, g.form(t, url.Values{"text": {"it is " + slotToken}}), "secret_in_text")
		g.refused(t, "account password as a secret", action, g.form(t, url.Values{slot0: {" " + testPassword}}), "password_as_secret")
		g.refused(t, "no password", action, g.form(t, url.Values{"password": nil}), "bad_password")
	}
	g.refused(t, "reply without them and no text", "reply", g.form(t, url.Values{slot0: nil, slot1: nil, "withoutSecrets": {"1"}}), "refused")
	for range workflow.MaxInlinePasswordFailures {
		g.refused(t, "wrong password", "approve", g.form(t, url.Values{"password": {"not the password"}}), "bad_password")
	}
	g.refused(t, "right password, locked out", "approve", g.form(t, nil), "locked")
	var attempts string
	if err := g.d.Owner.QueryRow(t.Context(), `SELECT string_agg(a::text, ' ') FROM signoff_inline_attempts a`).Scan(&attempts); err != nil {
		t.Fatal(err)
	}
	assertNoLeak(t, g.d, g.run, map[string]string{"attempts": attempts, "logs": logs()}, slotToken, "NEVER_LEAK_PEM", testPassword)
}

// TestMCPSignoffWithoutSecrets: the owner may answer without the secrets, saying so: they are
// dismissed and the run is told. A server that cannot store them offers only that.
func TestMCPSignoffWithoutSecrets(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		opts []func(*Config)
		want string
	}{
		"left out":   {nil, `type="checkbox" id="without-secrets"`},
		"no storage": {[]func(*Config){func(c *Config) { c.SecretBox = nil }}, `type="hidden" name="withoutSecrets" value="1"`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := askWithSecrets(t, true, tc.opts...)
			body, _ := signoffPanel(t, g.h, g.shown.EmbedURL)
			if !strings.Contains(body, tc.want) || strings.Contains(body, `name="secret:`) != (tc.opts == nil) {
				t.Errorf("panel: %s", body)
			}
			f := g.form(t, url.Values{"secret:" + g.ids[0]: nil, "secret:" + g.ids[1]: nil, "withoutSecrets": {"1"}})
			if code, q := decideSignoff(t, g.h, g.run, "approve", f, opaqueForm); code != http.StatusSeeOther || q.Get("decided") != "approve" {
				t.Fatalf("approve without the secrets = %d %v", code, q)
			}
			if st := g.secret(t, g.ids[0], "status"); st != "dismissed" {
				t.Errorf("slot is %s, want dismissed", st)
			}
			var cmd string
			if err := g.d.Owner.QueryRow(t.Context(), `SELECT args->>'text' FROM commands WHERE kind = 'send_message' ORDER BY created_at DESC LIMIT 1`).Scan(&cmd); err != nil || !strings.Contains(cmd, "without providing the requested secret(s)") {
				t.Errorf("orchestrator message = %q %v", cmd, err)
			}
		})
	}
}

// TestSignoffSecretsOnAParkedRun: a V2 run parked for its sign-off takes the secrets it asked for,
// in the panel and on its page alike.
func TestSignoffSecretsOnAParkedRun(t *testing.T) {
	t.Parallel()
	for _, where := range []string{"panel", "run page"} {
		t.Run(where, func(t *testing.T) {
			t.Parallel()
			g := newV2RigWith(t, nil, func(c *Config) { c.PublicURL, c.SecretBox = "https://intel.example.test", testSecretBox(t) })
			run, work := g.startedRun(g.workflow("Ship schema", signoffDefinition(g.repo, "", true)), "Add a table")
			g.commit(work, "internal/db/migrations/20261205T0600_add_table.sql", "CREATE TABLE t (id int);\n")
			g.workMove(run, `{"move":"next","summary":"built it"}`)
			g.deliver()
			g.move(run, `{"move":"ask","note":"Sign off the table?","secrets":[{"name":"Deploy token"}]}`)
			if status, _, _ := g.run(run); status != workflow.ParkedSignoff {
				t.Fatalf("after its ask the run is %s", status)
			}
			id := secretIDs(t, g.d, run)[0]
			if where == "panel" {
				_, token := mintMCP(t, g.h)
				s := showSignoff(t, g.h, token, run)
				_, version := signoffPanel(t, g.h, s.EmbedURL)
				f := url.Values{"token": {extractEmbedToken(t, s.EmbedURL)}, "version": {version}, "password": {testPassword}, "secret:" + id: {slotToken}}
				if code, q := decideSignoff(t, g.h, run, "approve", f, opaqueForm); code != http.StatusSeeOther || q.Get("decided") != "approve" {
					t.Fatalf("approve = %d %v", code, q)
				}
			} else if rec := call(t, g.h, http.MethodPost, "/api/workflow-runs/"+run+"/secrets", `{"secrets":[{"id":"`+id+`","value":"`+slotToken+`"}],"approve":true}`, sameOriginFetch); rec.Code != http.StatusNoContent {
				t.Fatalf("store and approve = %d %s", rec.Code, rec.Body)
			}
			if ev := signoffEvents(t, g.h, run); ev != "ask,reply,signoff_approved" {
				t.Errorf("events = %s", ev)
			}
			assertNoLeak(t, g.d, run, nil, slotToken)
		})
	}
}

// TestMCPSignoffSecretsOfAnotherAsk: a secret still pending from another ask is not the panel's to
// take or dismiss: such a run is answered on its page.
func TestMCPSignoffSecretsOfAnotherAsk(t *testing.T) {
	t.Parallel()
	g := askWithSecrets(t, false)
	if _, err := g.d.Owner.Exec(t.Context(), `UPDATE workflow_run_secrets SET ask_event_id = (SELECT min(id) FROM workflow_run_events WHERE run_id = $2 AND kind <> 'ask') WHERE id = $1`, g.ids[0], g.run); err != nil {
		t.Fatal(err)
	}
	if s := showSignoff(t, g.h, g.token, g.run); s.EmbedURL != "" || len(s.SecretsPending) != 2 {
		t.Errorf("show_signoff = %+v", s)
	}
	if body, _ := signoffPanel(t, g.h, g.shown.EmbedURL); strings.Contains(body, `name="password"`) {
		t.Errorf("panel still decides: %s", body)
	}
	g.refused(t, "approve", "approve", g.form(t, nil), "elsewhere")
}

// TestMCPSignoffSecretInNoteHoweverWritten: a secret repeated in the note is refused however the two
// copies' line ends (a browser posts CRLF) and outer whitespace differ, and reaches no event or command.
func TestMCPSignoffSecretInNoteHoweverWritten(t *testing.T) {
	t.Parallel()
	crlf := strings.ReplaceAll(slotPEM, "\n", "\r\n")
	for name, tc := range map[string]struct{ token, pem, note string }{
		"CRLF in both":                   {slotToken, crlf, "Here it is:\r\n" + crlf + "\r\nthanks"},
		"LF in the note":                 {slotToken, crlf, "Here it is:\n" + slotPEM + "\nthanks"},
		"lone CR in the note":            {slotToken, crlf, "Here it is: " + strings.ReplaceAll(slotPEM, "\n", "\r")},
		"trailing newline in the secret": {slotToken, crlf + "\r\n", crlf + "\r\n"},
		"whitespace around the secret":   {" \t" + slotToken + " \r\n", crlf, "it is " + slotToken + "."},
	} {
		for _, action := range []string{"approve", "reply"} {
			t.Run(name+"/"+action, func(t *testing.T) {
				t.Parallel()
				g := askWithSecrets(t, false)
				commands := func() (n int, all string) {
					if err := g.d.Owner.QueryRow(t.Context(), `SELECT count(*), coalesce(string_agg(args::text, ' '), '') FROM commands`).Scan(&n, &all); err != nil {
						t.Fatal(err)
					}
					return n, all
				}
				before, _ := commands()
				g.refused(t, name, action, g.form(t, url.Values{"secret:" + g.ids[0]: {tc.token}, "secret:" + g.ids[1]: {tc.pem}, "text": {tc.note}}), "secret_in_text")
				after, sent := commands()
				if after != before {
					t.Errorf("commands went from %d to %d", before, after)
				}
				assertNoLeak(t, g.d, g.run, map[string]string{"commands": sent}, slotToken, "NEVER_LEAK_PEM")
			})
		}
	}
}

// TestMCPSignoffKeepsSecretWhitespace: the leak check trims only its own copy; the host gets the
// value with its outer whitespace, and a note that does not repeat it is taken.
func TestMCPSignoffKeepsSecretWhitespace(t *testing.T) {
	t.Parallel()
	g := askWithSecrets(t, false)
	pem := strings.ReplaceAll(slotPEM, "\n", "\r\n") + "\r\n"
	if code, q := decideSignoff(t, g.h, g.run, "approve", g.form(t, url.Values{"secret:" + g.ids[1]: {pem}, "text": {"Line one\r\nLine two"}}), opaqueForm); code != http.StatusSeeOther || q.Get("decided") != "approve" {
		t.Fatalf("approve = %d %v", code, q)
	}
	if _, got, msg := fetchSecretAs(t, g.h, g.key, g.run, g.ids[1]); got != slotPEM+"\n" {
		t.Errorf("the host fetches %q (%s), want the trailing newline kept", got, msg)
	}
}

// TestRunPageSecretInNoteHoweverWritten: the run page's route makes the same check.
func TestRunPageSecretInNoteHoweverWritten(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ pem, note string }{
		"CRLF in the note":               {slotPEM, strings.ReplaceAll(slotPEM, "\n", "\r\n")},
		"trailing newline in the secret": {slotPEM + "\n", "key: " + slotPEM},
	} {
		for _, approve := range []bool{true, false} {
			g := askWithSecrets(t, false)
			before := signoffEvents(t, g.h, g.run)
			body, err := json.Marshal(map[string]any{"text": tc.note, "approve": approve, "secrets": []map[string]string{{"id": g.ids[0], "value": slotToken}, {"id": g.ids[1], "value": tc.pem}}})
			if err != nil {
				t.Fatal(err)
			}
			rec := call(t, g.h, http.MethodPost, "/api/workflow-runs/"+g.run+"/secrets", string(body), sameOriginFetch)
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "secret value") || strings.Contains(rec.Body.String(), "NEVER_LEAK_PEM") {
				t.Errorf("%s, approve %v: %d %s", name, approve, rec.Code, rec.Body)
			}
			if ev := signoffEvents(t, g.h, g.run); ev != before || g.secret(t, g.ids[1], "status") != "pending" {
				t.Errorf("%s, approve %v: events %s, slot %s", name, approve, ev, g.secret(t, g.ids[1], "status"))
			}
			assertNoLeak(t, g.d, g.run, nil, "NEVER_LEAK_PEM")
		}
	}
}
