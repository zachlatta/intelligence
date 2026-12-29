package web

import (
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/audit"
)

// panelDecision is one decision a Bots panel offers, on a request made for it.
type panelDecision struct {
	path, id, action string
	extra            url.Values
}

func (d panelDecision) String() string { return d.path + "/" + d.action }

// panelDecisions has every kind of request a panel decides, with each of its decisions.
func (s *waitingCardSeeder) panelDecisions(t *testing.T) []panelDecision {
	t.Helper()
	undo := s.Card(t, "workflow_change", "short", "").ID
	s.reviewPanel(t, "workflow-proposals", undo)
	_, form := s.reviewPanel(t, "workflow-proposals", undo)
	s.submitPanel(t, "workflow-proposals", undo, "approve", form, 303)
	granted := s.Card(t, "token", "short", "").ID
	_, form = s.reviewPanel(t, "agent-tokens", granted)
	s.submitPanel(t, "agent-tokens", granted, "approve", form, 303)
	ids := s.BotGroup(t)
	decisions := []panelDecision{
		{"workflow-proposals", s.Card(t, "run", "short", "").ID, "approve", nil},
		{"workflow-proposals", s.Card(t, "run", "short", "").ID, "reject", nil},
		{"workflow-proposals", s.Card(t, "workflow_change", "short", "").ID, "approve", nil},
		{"workflow-proposals", s.Card(t, "bot_change", "short", "").ID, "approve", nil},
		{"workflow-proposals", undo, "undo", nil},
		{"bot-groups", ids[0], "approve", url.Values{"selected": ids[:]}},
		{"workflow-schedules", s.ScheduleOf(t), "approve", nil},
		{"workflow-schedules", s.ModelScheduleOf(t), "keep-model", nil},
		{"workflow-schedules", s.ScheduleOf(t), "delete", nil},
		{"agent-tokens", s.Card(t, "token", "short", "").ID, "approve", nil},
		{"agent-tokens", s.Card(t, "token", "short", "").ID, "deny", nil},
		{"agent-tokens", granted, "revoke", nil},
	}
	decisions = append(decisions, panelDecision{"signoffs", s.Question(t, nil).ID, "reply", url.Values{"text": {"Leave them."}}})
	for _, kind := range []string{"ordinary", "required", "parked"} {
		for _, action := range []string{"approve", "reply"} {
			answer := url.Values{"text": {"Check the dates."}}
			decisions = append(decisions, panelDecision{"signoffs", s.Signoff(t, kind).ID, action, answer})
		}
	}
	return decisions
}

// recorded is all that a decision could change.
func (s *waitingCardSeeder) recorded(t *testing.T) string {
	t.Helper()
	return s.SQL(t, `SELECT md5(jsonb_build_array(
  (SELECT jsonb_agg(to_jsonb(p) ORDER BY p.id) FROM workflow_proposals p),
  (SELECT jsonb_agg(to_jsonb(x) ORDER BY x.id) FROM workflow_schedules x),
  (SELECT jsonb_agg(to_jsonb(k) ORDER BY k.id) FROM agent_approval_tokens k),
  (SELECT jsonb_agg(jsonb_build_array(r.id, r.status, r.step) ORDER BY r.id) FROM workflow_runs r),
  (SELECT jsonb_agg(b.role ORDER BY b.id) FROM bots b),
  (SELECT count(*) FROM workflow_proposal_events),
  (SELECT count(*) FROM workflow_run_events),
  (SELECT count(*) FROM signoff_inline_attempts),
  (SELECT count(*) FROM audit_events))::text)`)
}

var framedForm = map[string]string{"Content-Type": "application/x-www-form-urlencoded", "Origin": "null", "Sec-Fetch-Site": "cross-site", "Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "iframe"}

// Every decision takes the address, the cookie of the same browser and a form token for that very
// decision. With any of them missing or another's, nothing is decided and nothing recorded.
func TestBotsPanelDecidesOnlyInItsBrowser(t *testing.T) {
	t.Parallel()
	s := waitingCardServer(t)
	ts := s.Handler.(*testServer)
	proof := s.proofCookie(t)
	proofFor := func(c *http.Cookie) *http.Cookie {
		got := proofCookieOf(call(t, anon(s.Handler), "GET", "/bots", "", nil, c))
		if got == nil {
			t.Fatal("no proof cookie for another session")
		}
		return got
	}
	otherSession := proofFor(sessionFor(t, ts.store, ts.acct))
	otherAccount := proofFor(sessionFor(t, ts.store, extraAccountFor(t, s.Handler, "bob")))
	changed := *proof
	changed.Value = strings.Replace(changed.Value, "p1.", "p2.", 1)
	unsigned := *proof
	unsigned.Value = unsigned.Value[:strings.LastIndex(unsigned.Value, ".")+1] + strings.Repeat("A", 43)
	mainAsProof := &http.Cookie{Name: panelProofCookie, Value: ts.cookie.Value}

	for _, d := range s.panelDecisions(t) {
		page, form := s.reviewPanel(t, d.path, d.id)
		once := s.once[d.path+"/"+d.id+"/"+d.action]
		if once == "" {
			t.Fatalf("%s: no form token on the panel", d)
		}
		maps.Copy(form, d.extra)
		field := "version"
		if d.path == "workflow-proposals" {
			field = "revision"
		}
		revision := form.Get(field)
		post := func(once, revision string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
			f := maps.Clone(form)
			f.Set(field, revision)
			f.Del("once")
			if once != "" {
				f.Set("once", once)
			}
			return call(t, anon(s.Handler), "POST", "/embed/form/"+d.path+"/"+d.id+"/"+d.action, f.Encode(), framedForm, cookies...)
		}
		before := s.recorded(t)

		// Whoever has the address alone, or another browser's cookie, sees a link and no decision.
		for who, cookies := range map[string][]*http.Cookie{
			"no cookie":          nil,
			"the main cookie":    {ts.cookie},
			"it as the proof":    {mainAsProof},
			"another session's":  {otherSession},
			"another account's":  {otherAccount},
			"another version":    {&changed},
			"another signature":  {&unsigned},
			"two that are wrong": {otherSession, otherAccount},
		} {
			for _, compact := range []string{"", "&compact=1"} {
				rec := call(t, anon(s.Handler), "GET", page+compact, "", nil, cookies...)
				body := rec.Body.String()
				if rec.Code != 200 || strings.Contains(body, "<form") || strings.Contains(body, "<button") || strings.Contains(body, `name="once"`) || strings.Contains(body, "/embed/form/") {
					t.Errorf("%s, %s: a panel with a decision (%d)", d, who, rec.Code)
				}
				if !strings.Contains(body, "To decide here, open this request in your signed-in browser.") || !strings.Contains(body, `<a href="`+reviewPages[d.path]+d.id+`"`) {
					t.Errorf("%s, %s: no link to the request's own page", d, who)
				}
				if proofCookieOf(rec) != nil {
					t.Errorf("%s, %s: a panel gave out a cookie", d, who)
				}
			}
			if rec := post(once, revision, cookies...); rec.Code != http.StatusForbidden || proofCookieOf(rec) != nil {
				t.Errorf("%s, %s: posted = %d, want 403", d, who, rec.Code)
			}
		}

		act := panelAction{s.AccountID, strings.Split(proof.Value, ".")[2], d.path, d.id, revision, d.action}
		now := time.Now()
		mint := func(change func(*panelAction), at time.Time) string {
			other := act
			change(&other)
			return ts.srv.panelActions.mint(other, at)
		}
		for what, token := range map[string]string{
			"no form token":         "",
			"one never given":       strings.Repeat("A", 43),
			"another account's":     mint(func(a *panelAction) { a.account++ }, now),
			"another session's":     mint(func(a *panelAction) { a.session = "11111111-1111-4111-8111-111111111111" }, now),
			"another kind's":        mint(func(a *panelAction) { a.kind += "x" }, now),
			"another request's":     mint(func(a *panelAction) { a.item = "11111111-2222-4333-8444-555555555555" }, now),
			"another version's":     mint(func(a *panelAction) { a.revision += "9" }, now),
			"another decision's":    mint(func(a *panelAction) { a.decision += "x" }, now),
			"one that is too old":   mint(func(*panelAction) {}, now.Add(-panelActionTTL)),
			"the panel's own token": form.Get("token"),
		} {
			rec := post(token, revision, proof)
			if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `data-state="changed"`) || !strings.Contains(rec.Body.String(), reviewPages[d.path]+d.id) {
				t.Errorf("%s with %s = %d, want 403 and a way on", d, what, rec.Code)
			}
		}
		// A token used for another version is spent. (The address of a group or a sign-off is itself for one version.)
		if spent := mint(func(*panelAction) {}, now); d.path != "bot-groups" && d.path != "signoffs" {
			for _, rev := range []string{revision + "9", revision} {
				if rec := post(spent, rev, proof); rec.Code != http.StatusForbidden {
					t.Errorf("%s: a token used for version %q = %d", d, rev, rec.Code)
				}
			}
		}
		if s.recorded(t) != before {
			t.Fatalf("%s: a refusal changed or recorded something", d)
		}

		if rec := post(once, revision, otherAccount, proof); rec.Code != http.StatusSeeOther || !strings.Contains(rec.Header().Get("Location"), "decided="+d.action) {
			t.Fatalf("%s in its browser = %d %s", d, rec.Code, rec.Body)
		}
		after := s.recorded(t)
		if after == before {
			t.Errorf("%s: nothing was decided", d)
		}
		if rec := post(once, revision, proof); rec.Code != http.StatusForbidden {
			t.Errorf("%s again = %d, want 403", d, rec.Code)
		}
		if s.recorded(t) != after {
			t.Errorf("%s: the second of two changed something", d)
		}
	}
	session := strings.Split(proof.Value, ".")[2]
	if n := s.SQL(t, `SELECT (
  (SELECT count(*) FROM workflow_proposal_events WHERE caller->>'via'='bots_chat' AND caller->>'session_id'=$1) +
  (SELECT count(*) FROM workflow_run_events WHERE caller->>'via'='bots_chat' AND caller->>'session_id'=$1) +
  (SELECT count(*) FROM audit_events WHERE summary->>'via'='bots_chat' AND summary->>'session_id'=$1))::text`, session); n == "" || n == "0" {
		t.Error("the decisions do not name their session")
	}
}

// Only a signed-in Bots page or request gives out the proof cookie, and it holds no credential.
func TestBotsPanelProofCookieIsGivenOnlyToTheSignedInBrowser(t *testing.T) {
	t.Parallel()
	s := waitingCardServer(t)
	ts := s.Handler.(*testServer)
	s.Bot(t, "garden-helper", "Waters the beds.")
	session, err := ts.store.Session(t.Context(), ts.cookie.Value)
	if err != nil {
		t.Fatal(err)
	}
	proposal := s.Card(t, "run", "short", "").ID
	page, _ := s.reviewPanel(t, "workflow-proposals", proposal)
	_, mcp := mintMCP(t, s.Handler)

	resource := "/api/bots/mcp/resource?server=intelligence&uri=ui://intelligence/review"
	for _, path := range []string{"/bots", "/bots/needs-you", "/bots/garden-helper", "/bots/channels", resource, "/api/bots/unknown"} {
		c := proofCookieOf(call(t, anon(s.Handler), "GET", path, "", nil, ts.cookie))
		if path == "/api/bots/unknown" {
			if c != nil {
				t.Errorf("%s: a route that is not one gave a cookie", path)
			}
			continue
		}
		if c == nil {
			t.Errorf("%s gave no proof cookie", path)
			continue
		}
		if c.Path != "/embed" || c.SameSite != http.SameSiteNoneMode || !c.Secure || !c.HttpOnly || c.Partitioned || c.Domain != "" || c.Expires.Unix() != session.ExpiresAt.Unix() || c.MaxAge <= 0 {
			t.Errorf("%s: cookie attributes %s", path, strings.Replace(c.String(), c.Value, "...", 1))
		}
		if strings.Contains(c.Value, ts.cookie.Value) || len(strings.Split(c.Value, ".")) != 6 || strings.Split(c.Value, ".")[1] != strconv.FormatInt(s.AccountID, 10) || strings.Split(c.Value, ".")[2] != session.SessionID {
			t.Errorf("%s: the cookie does not name its session, or holds the main cookie", path)
		}
		for _, value := range []string{"", "Bearer x", "Bearer " + mcp, "Bearer " + s.HostKey} {
			if proofCookieOf(call(t, anon(s.Handler), "GET", path, "", map[string]string{"Authorization": value}, ts.cookie)) != nil {
				t.Errorf("%s gave a cookie to a request with an Authorization header", path)
			}
		}
		if proofCookieOf(call(t, anon(s.Handler), "GET", path, "", nil)) != nil || proofCookieOf(call(t, anon(s.Handler), "GET", path, "", nil, c)) != nil {
			t.Errorf("%s gave a cookie to a browser that is not signed in", path)
		}
	}
	srv := serve(t, s.Handler)
	for _, path := range []string{"/api/bots/garden-helper/stream", "/api/comms/stream", "/api/bots/stream"} {
		resp, _ := openBotStream(t, srv, ts.cookie, path, "")
		_ = resp.Body.Close()
		if !strings.Contains(strings.Join(resp.Header.Values("Set-Cookie"), "\n"), panelProofCookie+"=p1.") {
			t.Errorf("%s gave no proof cookie before its first event", path)
		}
	}
	for _, path := range []string{"/", "/bots-shell", "/account", "/workflow-proposals/" + proposal, page, page + "&compact=1", "/embed/embed.js"} {
		if proofCookieOf(call(t, anon(s.Handler), "GET", path, "", nil, ts.cookie, s.proofCookie(t))) != nil {
			t.Errorf("%s gave a proof cookie", path)
		}
	}
	for _, headers := range []map[string]string{nil, {"Authorization": "Bearer " + mcp}} {
		h := map[string]string{"Content-Type": "application/json"}
		maps.Copy(h, headers)
		if proofCookieOf(call(t, anon(s.Handler), "POST", "/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, h, ts.cookie)) != nil {
			t.Error("/mcp gave a proof cookie")
		}
	}
	// It opens nothing but a panel.
	proof := s.proofCookie(t)
	for _, name := range []string{panelProofCookie, sessionCookie} {
		if rec := call(t, anon(s.Handler), "GET", "/bots", "", nil, &http.Cookie{Name: name, Value: proof.Value}); rec.Code == 200 {
			t.Errorf("the proof cookie as %s opened Bots", name)
		}
	}
}

// Signing out and a new password end the cookie and every form token given out.
func TestBotsPanelProofEndsWithTheSession(t *testing.T) {
	t.Parallel()
	for name, end := range map[string]func(*testing.T, *waitingCardSeeder) *httptest.ResponseRecorder{
		"sign out": func(t *testing.T, s *waitingCardSeeder) *httptest.ResponseRecorder {
			return call(t, s.Handler, "DELETE", "/api/session", "", sameOriginFetch)
		},
		"new password": func(t *testing.T, s *waitingCardSeeder) *httptest.ResponseRecorder {
			return call(t, s.Handler, "PUT", "/api/account/password", `{"current":"`+testPassword+`","password":"a much longer new password"}`, sameOriginFetch)
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := waitingCardServer(t)
			id := s.Card(t, "run", "short", "").ID
			page, form := s.reviewPanel(t, "workflow-proposals", id)
			proof := s.proofCookie(t)
			rec := end(t, s)
			if rec.Code >= 300 {
				t.Fatalf("%s = %d %s", name, rec.Code, rec.Body)
			}
			c := proofCookieOf(rec)
			if c == nil || c.MaxAge != -1 || c.Value != "" || c.Path != "/embed" || c.SameSite != http.SameSiteNoneMode || !c.Secure || !c.HttpOnly {
				t.Errorf("the proof cookie is not cleared: %v", c)
			}
			if body := call(t, anon(s.Handler), "GET", page, "", nil, proof).Body.String(); !strings.Contains(body, `data-state="expired"`) || strings.Contains(body, "<form") {
				t.Error("the panel still works")
			}
			s.submitPanel(t, "workflow-proposals", id, "approve", form, 401)
			if got := s.SQL(t, "SELECT status FROM workflow_proposals WHERE id=$1", id); got != "pending" {
				t.Errorf("the request is %s", got)
			}
		})
	}
}

// A cookie from before a new password proves nothing, even for an address made after it.
func TestBotsPanelProofIsOfThePresentPassword(t *testing.T) {
	t.Parallel()
	s := waitingCardServer(t)
	ts := s.Handler.(*testServer)
	proof := s.proofCookie(t)
	r := httptest.NewRequest("GET", "/embed/x", nil)
	r.AddCookie(proof)
	v := viewer{acct: ts.acct, sessionID: strings.Split(proof.Value, ".")[2]}
	if !ts.srv.panelProven(r, v) {
		t.Fatal("a good cookie proves nothing")
	}
	for _, method := range []string{http.MethodPost, http.MethodHead} {
		req := r.Clone(t.Context())
		req.Method = method
		if c := ts.srv.controls(req, v, "bot-groups", "group", "version", "approve"); len(c.once) != 0 {
			t.Errorf("%s issued a form token", method)
		}
	}
	v.passwordChanged = time.Now().Add(time.Second)
	if ts.srv.panelProven(r, v) {
		t.Error("a cookie older than the password still proves the browser")
	}
	v.passwordChanged = time.Time{}
	now := ts.srv.cfg.Now
	ts.srv.cfg.Now = func() time.Time { return now().Add(400 * 24 * time.Hour) }
	if ts.srv.panelProven(r, v) {
		t.Error("a cookie past its session's end still proves the browser")
	}
	ts.srv.cfg.Now = now
	v.sessionID = ""
	if ts.srv.panelProven(r, v) {
		t.Error("a viewer with no browser session is proven")
	}
}

// A panel another app shows is a plain form: no cookie, no form token and no check of its frames.
func TestOtherAppsPanelsNeedNoBrowserProof(t *testing.T) {
	t.Parallel()
	s := waitingCardServer(t)
	ts := s.Handler.(*testServer)
	r := httptest.NewRequest("GET", "/mcp", nil)
	actAs(r, s.AccountID, audit.Actor{Kind: audit.ActorMCP, ID: s.mcpTokenID(t)})
	for path, kind := range map[string]string{"workflow-proposals": "run", "agent-tokens": "token", "signoffs": "signoff", "workflow-schedules": ""} {
		id := ""
		if kind == "" {
			id = s.ScheduleOf(t)
		} else {
			id = s.Card(t, kind, "short", "").ID
		}
		u, err := url.Parse(s.address(t, r, path, id))
		if err != nil || !strings.HasPrefix(u.Query().Get("token"), "m1.") {
			t.Fatalf("%s: no MCP address", path)
		}
		for _, compact := range []string{"", "&compact=1"} {
			plain := call(t, anon(s.Handler), "GET", u.RequestURI()+compact, "", nil).Body.String()
			with := call(t, anon(s.Handler), "GET", u.RequestURI()+compact, "", nil, s.proofCookie(t), ts.cookie).Body.String()
			if plain != with {
				t.Errorf("%s: a cookie changes the panel", path)
			}
			// Only the hidden default submitters are disabled. Every decision
			// must still work without browser proof in other apps.
			const guard = `<button type="submit" disabled hidden></button>`
			want := map[string]int{"workflow-proposals": 2, "agent-tokens": 1, "signoffs": 2, "workflow-schedules": 0}
			if got := strings.Count(plain, guard); got != want[path] {
				t.Errorf("%s%s: %d Enter guards, want %d", path, compact, got, want[path])
			}
			plain = strings.ReplaceAll(plain, guard, "")
			for _, no := range []string{"data-bots", `name="once"`, "data-post", "data-framed", "signed-in browser", "dialog", " disabled"} {
				if strings.Contains(plain, no) {
					t.Errorf("%s: the panel has %s", path, no)
				}
			}
			if !strings.Contains(plain, `method="POST" action="/embed/form/`+path+"/"+id+"/") {
				t.Errorf("%s: no plain form", path)
			}
		}
	}
	if n := len(ts.srv.panelActions.held); n != 0 {
		t.Errorf("%d form tokens were made", n)
	}
	id := s.Card(t, "run", "short", "").ID
	token := ts.srv.panelToken(r, embedScopeProposal, s.AccountID, id)
	s.submitPanel(t, "workflow-proposals", id, "approve", url.Values{"token": {token}, "revision": {"1"}, "once": {"x"}}, 400)
	s.submitPanel(t, "workflow-proposals", id, "approve", url.Values{"token": {token}, "revision": {"1"}}, 303)
}

func (s *waitingCardSeeder) mcpTokenID(t *testing.T) string {
	t.Helper()
	id, _ := mintMCP(t, s.Handler)
	return id
}

func TestPanelRefusalPageSaysNothingWasKept(t *testing.T) {
	t.Parallel()
	s := waitingCardServer(t)
	proof := s.proofCookie(t)
	for _, d := range s.panelDecisions(t) {
		_, form := s.reviewPanel(t, d.path, d.id)
		maps.Copy(form, d.extra)
		form.Set("theme", "dark")
		form.Set("once", "used")
		rec := call(t, anon(s.Handler), "POST", "/embed/form/"+d.path+"/"+d.id+"/"+d.action, form.Encode(), framedForm, proof)
		body := rec.Body.String()
		for _, want := range []string{`data-state="changed"`, `data-theme="dark"`, `id="err"`, "Nothing was recorded. What you typed or chose was not kept."} {
			if !strings.Contains(body, want) {
				t.Errorf("%s: %d, no %s in %s", d, rec.Code, want, body)
			}
		}
		if strings.Contains(body, "<form") || strings.Contains(body, "submit") {
			t.Errorf("%s: something is left to send: %s", d, body)
		}
	}
}

func TestPanelActionsAreBounded(t *testing.T) {
	t.Parallel()
	var held panelActions
	now := time.Now()
	act := panelAction{account: 1, session: "a", kind: "k", item: "i", revision: "1", decision: "approve"}
	first := held.mint(act, now)
	for i := range maxPanelActionsOfUser {
		held.mint(act, now.Add(time.Duration(i+1)*time.Millisecond))
	}
	if len(held.held) != maxPanelActionsOfUser {
		t.Errorf("one session holds %d", len(held.held))
	}
	if held.use(first, act, now) {
		t.Error("the oldest is still held")
	}
	other := act
	other.session = "b"
	last := held.mint(other, now.Add(time.Second))
	if len(held.held) != maxPanelActionsOfUser+1 {
		t.Errorf("another session took a place: %d", len(held.held))
	}
	if !held.use(last, other, now.Add(time.Second)) || held.use(last, other, now.Add(time.Second)) {
		t.Error("a token works once")
	}
	held.mint(act, now.Add(time.Hour))
	if len(held.held) != 1 {
		t.Errorf("%d held after all but one ended", len(held.held))
	}
	if held.use("", act, now) || (&panelActions{}).use(first, act, now) {
		t.Error("a token never given works")
	}
}

func TestValidFrameOrigin(t *testing.T) {
	t.Parallel()
	own := []string{"https://Intelligence.Example.com", "localhost:8080", "proxy.example.com, [2001:db8::1]:8443"}
	for raw, want := range map[string]string{
		"https://pdw.example.com":           "https://pdw.example.com",
		" https://PDW.example.com:443/a?b ": "https://pdw.example.com",
		"https://pdw.example.com.:8443":     "https://pdw.example.com:8443",
		"http://127.0.0.1:9000":             "http://127.0.0.1:9000",
		"http://localhost:9000":             "http://localhost:9000",
		"http://[::1]:9000":                 "http://[::1]:9000",
		"https://[2001:db8:0:0::2]":         "https://[2001:db8::2]",

		// this server, however it is written
		"https://intelligence.example.com":        "",
		"https://INTELLIGENCE.example.COM":        "",
		"https://intelligence.example.com.":       "",
		"https://intelligence.example.com:443":    "",
		"https://intelligence.example.com:0443":   "",
		"https://intelligence.example.com:":       "",
		"https://intelligence.example.com./embed": "",
		"http://localhost:8080":                   "",
		"https://LOCALHOST.:8080":                 "",
		"https://proxy.example.com":               "",
		"https://[2001:db8::1]:8443":              "",
		"https://[2001:0DB8:0:0:0:0:0:1]:8443":    "",

		// more than one host, or one a browser reads as another
		"https://*":                     "",
		"https://*.example.com":         "",
		"https://pdw.*.com":             "",
		"https://%2a.example.com":       "",
		"https://pdw.example.com:*":     "",
		"https://pdw.example.com:0":     "",
		"https://pdw.example.com:99999": "",
		"https://pdw..example.com":      "",
		"https://2130706433":            "",
		"https://0x7f000001":            "",
		"https://127.1":                 "",
		"https://127.0.0.1.":            "https://127.0.0.1",
		"https://ｐdw.example.com":       "",
		"https://pdw.example.com;x":     "",
		"https://a b.example.com":       "",
		"https://someone@example.com":   "",

		"http://pdw.example.com":     "",
		"javascript:alert(1)":        "",
		"data:text/html,x":           "",
		"https:":                     "",
		"https://":                   "",
		"https:///path":              "",
		"":                           "",
		"*":                          "",
		"'self'":                     "",
		"//intelligence.example.com": "",
	} {
		if got := validFrameOrigin(raw, own...); got != want {
			t.Errorf("validFrameOrigin(%q) = %q, want %q", raw, got, want)
		}
	}
	// Our own review card frames our origin, and only that.
	if csp := botMCPResourceCSP([]string{"https://intelligence.example.com"}); !strings.Contains(csp, "; frame-src https://intelligence.example.com; frame-ancestors 'self'") {
		t.Errorf("the review card's policy: %s", csp)
	}
	csp := botMCPResourceCSP([]string{"https://intelligence.example.com", "https://*.example.com", "https://pdw.example.com"}, own...)
	if !strings.Contains(csp, "; frame-src https://pdw.example.com; ") {
		t.Errorf("another card's policy: %s", csp)
	}
}

// A card's frame stays on this site: a Bots page frames this site and the Outliner it is set to, kept on a device or not.
func TestBotsPagesFrameOnlyThisSiteAndTheOutliner(t *testing.T) {
	t.Parallel()
	for outliner, want := range map[string]string{
		"":                             `<meta http-equiv="Content-Security-Policy" content="frame-src 'self'">`,
		"https://outliner.example.com": `<meta http-equiv="Content-Security-Policy" content="frame-src 'self' https://outliner.example.com">`,
	} {
		h, _ := dbServerWithPublicURL(t, "https://intelligence.example.com", func(c *Config) { c.OutlinerURL = outliner })
		seedBotPages(t, h)
		topic := ownerPosts(t, h, "/api/comms/topics", `{"channel":"general","topic":"Garden","text":"Review the guide"}`).Topic.ID
		for _, path := range []string{"/bots", "/bots/chief", "/bots/chief/pages/weekly-plan", "/bots/channels", "/bots/channels/general", "/bots/channels/general/" + topic, "/bots-shell"} {
			rec := get(t, h, path, nil)
			if rec.Code != 200 || rec.Header().Get("Content-Security-Policy") != "frame-ancestors 'self'" || rec.Header().Get("X-Frame-Options") != "SAMEORIGIN" {
				t.Errorf("%s: status %d, frame policy %q, options %q", path, rec.Code, rec.Header().Get("Content-Security-Policy"), rec.Header().Get("X-Frame-Options"))
			}
			body := rec.Body.String()
			if at := strings.Index(body, want); at < 0 || at > strings.Index(body, "<script") || strings.Count(body, "http-equiv") != 1 {
				t.Errorf("%s with the Outliner at %q: no %s before its scripts", path, outliner, want)
			}
		}
	}
}
