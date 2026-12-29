package web

import (
	"maps"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/web/webtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

func TestBotsSignoffDecisions(t *testing.T) {
	t.Parallel()
	s := waitingCardServer(t)
	ts := s.Handler.(*testServer)
	session, err := ts.store.Session(t.Context(), ts.cookie.Value)
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"ordinary", "required", "parked"} {
		for _, action := range []string{"approve", "reply"} {
			for _, mode := range []string{"plain", "explicit", "without", "inferred", "blank"} {
				t.Run(kind+"/"+action+"/"+mode, func(t *testing.T) {
					s.checkSignoff(t, session.SessionID, kind, action, mode)
				})
			}
		}
	}
}

func (s *waitingCardSeeder) checkSignoff(t *testing.T, sessionID, kind, action, mode string) {
	t.Helper()
	id := s.Signoff(t, kind).ID
	inferred := mode == "inferred" || mode == "blank"
	if mode != "plain" {
		needsExec(t, s.DB, `INSERT INTO workflow_run_secrets (account_id,run_id,ask_event_id,name,inferred)
			SELECT account_id,run_id,id,'Example Portal',$2 FROM workflow_run_events WHERE run_id=$1 AND kind='ask'`, id, inferred)
	}
	page, form := s.reviewPanel(t, "signoffs", id)
	for _, suffix := range []string{"", "&compact=1"} {
		html, _ := signoffPanel(t, s.Handler, page+suffix, s.proofCookie(t))
		for _, want := range []string{`data-signoff-kind="` + kind + `"`, `data-action="approve"`, `data-action="reply"`} {
			if !strings.Contains(html, want) {
				t.Errorf("missing %s", want)
			}
		}
		if suffix != "" && !strings.Contains(html, `data-action="not-now"`) {
			t.Error("missing Not now on compact panel")
		}
		if strings.Contains(html, `name="password"`) || strings.Contains(html, "current-password") {
			t.Error("expected session confirmation")
		}
		if mode != "plain" && (!strings.Contains(html, `class="agent-asks"`) || strings.Contains(html, `name="withoutSecrets"`) == inferred) {
			t.Error("wrong secret controls")
		}
	}
	if action == "reply" {
		form.Set("text", "Please check the dates.")
	}
	if mode == "without" {
		form.Set("withoutSecrets", "1")
	}
	filled := mode == "explicit" || mode == "inferred"
	if filled {
		form.Set("secret:"+secretIDs(t, s.DB, id)[0], slotToken)
	}
	s.submitPanel(t, "signoffs", id, action, form, 303)
	want, outcome := "reply", "replied"
	if action == "approve" {
		want, outcome = "reply,signoff_approved", "approved"
	}
	if got := s.SQL(t, `SELECT string_agg(kind,',' ORDER BY id) FROM workflow_run_events WHERE run_id=$1
		AND kind IN ('reply','signoff_approved') AND caller->>'via'='bots_chat' AND caller->>'session_id'=$2`, id, sessionID); got != want {
		t.Errorf("session events = %q, want %q", got, want)
	}
	if got := signoffEvents(t, s.Handler, id); got != "ask,"+want {
		t.Errorf("events = %s", got)
	}
	if !maps.Equal(signoffAttempts(t, s.Handler, id), map[string]int{action + ":" + outcome: 1}) {
		t.Error("expected one audited decision")
	}
	if mode != "plain" {
		status := "dismissed"
		if filled {
			status = "stored"
		}
		if got := s.SQL(t, "SELECT status FROM workflow_run_secrets WHERE run_id=$1", id); got != status {
			t.Errorf("secret = %s, want %s", got, status)
		}
	}
}

func TestBotsSignoffProtectsAccountPassword(t *testing.T) {
	t.Parallel()
	s := waitingCardServer(t)
	id := s.Signoff(t, "required").ID
	slot := s.ScanID(t, `INSERT INTO workflow_run_secrets (account_id,run_id,ask_event_id,name)
  SELECT account_id,run_id,id,'Example Portal' FROM workflow_run_events WHERE run_id=$1 AND kind='ask' RETURNING id::text`, id)
	page, form := s.reviewPanel(t, "signoffs", id)
	for _, action := range []string{"approve", "reply"} {
		for _, field := range []string{"text", "secret:" + slot} {
			for _, candidate := range []string{testPassword, "  " + testPassword + "\t"} {
				form.Set("secret:"+slot, slotToken)
				form.Set("text", "Please review.")
				form.Set(field, candidate)
				s.reviewPanel(t, "signoffs", id)
				form.Set("once", s.once["signoffs/"+id+"/"+action])
				code, q := decideSignoff(t, s.Handler, id, action, form, opaqueForm, s.proofCookie(t))
				if code != 303 || q.Get("err") != "password_as_secret" {
					t.Fatalf("%s %s: %d %s", action, field, code, q.Get("err"))
				}
				if signoffEvents(t, s.Handler, id) != "ask" || s.SQL(t, "SELECT status FROM workflow_run_secrets WHERE id=$1", slot) != "pending" {
					t.Fatal("expected pending ask and slot")
				}
				html, _ := signoffPanel(t, s.Handler, page+"&err=password_as_secret", s.proofCookie(t))
				assertNoLeak(t, s.DB, id, map[string]string{"panel": html, "redirect": q.Encode(), "attempts": s.SQL(t, "SELECT string_agg(a::text, ' ') FROM signoff_inline_attempts a")}, testPassword, slotToken)
			}
		}
	}
	if !maps.Equal(signoffAttempts(t, s.Handler, id), map[string]int{"approve:refused": 4, "reply:refused": 4}) {
		t.Error("expected an audit row for each refusal")
	}
}

func TestBotsSignoffSessionAndLink(t *testing.T) {
	t.Parallel()
	s := waitingCardServer(t)
	ts := s.Handler.(*testServer)
	id := s.Signoff(t, "ordinary").ID
	_, form := s.reviewPanel(t, "signoffs", id)
	_, token := mintMCP(t, s.Handler)
	shown := showSignoff(t, s.Handler, token, id)
	for prefix, tok := range map[string]string{"m1.": extractEmbedToken(t, shown.EmbedURL), "v1.": ts.srv.signEmbedToken(signoffScope(shown.AskEventID), s.AccountID, id)} {
		if !strings.HasPrefix(tok, prefix) {
			t.Fatal("unexpected link kind")
		}
		address := "/embed/signoffs/" + id + "?ask=" + s.ask(t, id) + "&token=" + tok
		for _, suffix := range []string{"", "&compact=1"} {
			html, _ := signoffPanel(t, s.Handler, address+suffix, s.proofCookie(t))
			if strings.Count(html, `name="password"`) != 2 || strings.Contains(html, `name="once"`) {
				t.Errorf("%s: expected an account password for each decision", prefix)
			}
		}
		for _, action := range []string{"approve", "reply"} {
			external := url.Values{"token": {tok}, "version": {form.Get("version")}, "text": {"Check the dates."}}
			if code, q := decideSignoff(t, s.Handler, id, action, external, opaqueForm); code != 303 || q.Get("err") != "bad_password" || signoffEvents(t, s.Handler, id) != "ask" {
				t.Fatalf("%s %s: %d %s", prefix, action, code, q.Get("err"))
			}
			if code, q := decideSignoff(t, s.Handler, id, action, external, opaqueForm, s.proofCookie(t)); code != 303 || q.Get("err") != "bad_password" || signoffEvents(t, s.Handler, id) != "ask" {
				t.Fatalf("%s %s with browser proof: %d %s", prefix, action, code, q.Get("err"))
			}
			external.Set("password", testPassword)
			external.Set("text", "Example "+testPassword+" note")
			if code, q := decideSignoff(t, s.Handler, id, action, external, opaqueForm); code != 303 || q.Get("err") != "password_as_secret" {
				t.Fatalf("%s %s: %d %s", prefix, action, code, q.Get("err"))
			}
		}
	}
	for range workflow.MaxInlinePasswordFailures {
		if err := ts.srv.wf.RecordSignoffInlineAttempt(t.Context(), s.AccountID, id, shown.AskEventID, "approve", "bad_password", ""); err != nil {
			t.Fatal(err)
		}
	}
	// Two panels show the same ask. Each button works once, and only the first decision applies.
	form.Set("once", s.once["signoffs/"+id+"/approve"])
	_, second := s.reviewPanel(t, "signoffs", id)
	s.submitPanel(t, "signoffs", id, "approve", form, 303)
	s.submitPanel(t, "signoffs", id, "approve", form, 403)
	if body := s.submitPanel(t, "signoffs", id, "approve", second, 409); !strings.Contains(body, "This sign-off changed") {
		t.Error("expected an explanation of the changed ask")
	}
	if got := signoffEvents(t, s.Handler, id); got != "ask,reply,signoff_approved" {
		t.Fatal(got)
	}
}

func TestBotsSignoffRefusals(t *testing.T) {
	t.Parallel()
	s := waitingCardServer(t)
	ts := s.Handler.(*testServer)
	c := s.Signoff(t, "ordinary")
	id := c.ID
	s.Show(t, s.Bot(t, "garden", "Reviews the guide."), []webtest.WaitingCard{c})
	page, form := s.reviewPanel(t, "signoffs", id)
	for _, path := range []string{"/bots/garden", "/api/bots/mcp/resource?server=intelligence&uri=ui://intelligence/review"} {
		rec := get(t, s.Handler, path, nil)
		if rec.Code != 200 || rec.Header().Get("X-Frame-Options") != "SAMEORIGIN" || !strings.Contains(rec.Header().Get("Content-Security-Policy"), "frame-ancestors 'self'") {
			t.Errorf("framing policy on %s", path)
		}
	}
	pending := func() {
		t.Helper()
		if got := s.Decided(t, c); got != "ask" {
			t.Fatalf("events = %s", got)
		}
	}
	for k, v := range map[string]string{"Authorization": "Bearer example", "Origin": "https://evil.example", "Sec-Fetch-Mode": "cors", "Content-Type": "application/json", "missing": ""} {
		_, attempt := s.reviewPanel(t, "signoffs", id)
		once := s.once["signoffs/"+id+"/approve"]
		if once == "" {
			t.Fatal("missing one-time value")
		}
		attempt.Set("once", once)
		headers := maps.Clone(opaqueForm)
		if k == "missing" {
			delete(headers, "Origin")
		} else {
			headers[k] = v
		}
		want := 403
		if k == "Authorization" {
			want = 401
		}
		if code, _ := decideSignoff(t, s.Handler, id, "approve", attempt, headers, s.proofCookie(t)); code != want {
			t.Errorf("%s: %d, want %d", k, code, want)
		}
		pending()
	}
	form.Set("extra", "x")
	s.submitPanel(t, "signoffs", id, "approve", form, 400)
	form.Del("extra")
	pending()
	many := maps.Clone(form)
	many.Set("once", s.once["signoffs/"+id+"/approve"])
	for i := range workflow.MaxSignoffSecrets + 1 {
		many.Set("secret:"+strconv.Itoa(i), "example")
	}
	if code, q := decideSignoff(t, s.Handler, id, "approve", many, opaqueForm, s.proofCookie(t)); code != 303 || q.Get("err") != "secrets" {
		t.Errorf("secret field limit: %d %s", code, q.Get("err"))
	}
	pending()
	if got := s.SQL(t, "SELECT count(*)::text FROM audit_events WHERE action='approval_link.use' AND result='refused'"); got == "0" {
		t.Error("expected panel refusal audit")
	}

	other := extraAccountFor(t, ts, "other")
	cookie := sessionFor(t, ts.store, other)
	r := httptest.NewRequest("GET", "/api/bots/stream", nil)
	r.AddCookie(cookie)
	if _, ok := ts.srv.signedIn(httptest.NewRecorder(), r); !ok {
		t.Fatal("no session")
	}
	ask := parseAsk(s.ask(t, id))
	otherPage := ts.srv.embedSignoffURL(r, other.ID, id, ask)
	if rec := call(t, anon(s.Handler), "GET", otherPage, "", nil); rec.Code != 404 || strings.Contains(rec.Body.String(), "garden guide") {
		t.Error("expected account-specific panel")
	}
	_, stream := openBotStream(t, serve(t, s.Handler), cookie, "/api/bots/stream", "")
	var log runStreamLog
	log.read(t, stream, func(f sseFrame) bool {
		if strings.Contains(f.Data, id) || strings.Contains(f.Data, "token=b1.") {
			t.Error("another account's sign-off in stream")
		}
		return f.Event == "ready"
	})
	original := form.Get("token")
	parts := strings.Split(original, ".")
	parts[1] = strconv.FormatInt(other.ID, 10)
	invalid := strings.Replace(page, original, strings.Join(parts, "."), 1)
	if rec := call(t, anon(s.Handler), "GET", invalid, "", nil); rec.Code != 401 || strings.Contains(rec.Body.String(), "garden guide") {
		t.Error("expected invalid panel")
	}
	for _, tok := range []string{strings.Join(parts, "."), ts.srv.panelToken(r, embedScopeProposal, other.ID, id), ts.srv.panelToken(r, signoffScope(ask+1), other.ID, id)} {
		form.Set("token", tok)
		s.submitPanel(t, "signoffs", id, "approve", form, 401)
		pending()
	}
	form.Set("token", extractEmbedToken(t, otherPage))
	s.submitPanel(t, "signoffs", id, "approve", form, 403)
	pending()
	form.Set("token", original)
	otherRun := s.Signoff(t, "ordinary").ID
	form.Set("version", otherRun+":"+s.ask(t, id))
	s.submitPanel(t, "signoffs", otherRun, "approve", form, 401)
	if rec := call(t, anon(s.Handler), "GET", strings.Replace(page, id, otherRun, 1), "", nil); rec.Code != 401 {
		t.Error("expected invalid run")
	}
	pending()
	s.reviewPanel(t, "signoffs", id)
	form.Set("version", id+":"+s.ask(t, id))
	needsExec(t, s.DB, `INSERT INTO workflow_run_events (account_id,run_id,kind,step,text,at)
		SELECT account_id,run_id,kind,step,text,now() FROM workflow_run_events WHERE run_id=$1 AND kind='ask'`, id)
	if body := s.submitPanel(t, "signoffs", id, "approve", form, 409); !strings.Contains(body, "This sign-off changed") {
		t.Error("expected an explanation of the changed ask")
	}
	if s.Decided(t, c) != "ask,ask" || signoffEvents(t, s.Handler, otherRun) != "ask" {
		t.Fatal("expected both runs still waiting")
	}
	if err := ts.store.EndSession(t.Context(), ts.cookie.Value); err != nil {
		t.Fatal(err)
	}
	if html, _ := signoffPanel(t, s.Handler, page); !strings.Contains(html, `data-state="expired"`) {
		t.Error("expected expired panel")
	}
	s.submitPanel(t, "signoffs", id, "approve", form, 401)
	if s.Decided(t, c) != "ask,ask" {
		t.Fatal("expected pending ask")
	}
}

// An agent that shows a sign-off can tell its owner how to decide it, in Bots and in other hosts.
func TestBotsSignoffGuidesNameTheSession(t *testing.T) {
	t.Parallel()
	texts := map[string]string{
		"MCP instructions": mcpInstructions, "MCP readme": mcpReadme,
		"owner-input guide": ownerInputGuide("https://intelligence.example.com"),
	}
	for _, tool := range signoffMCPTools() {
		texts[tool.Name] = tool.Description
	}
	for name, text := range texts {
		text = strings.Join(strings.Fields(text), " ")
		for _, want := range []string{"signed-in session in Bots", "account password"} {
			if !strings.Contains(text, want) {
				t.Errorf("%s does not say %q", name, want)
			}
		}
	}
}
