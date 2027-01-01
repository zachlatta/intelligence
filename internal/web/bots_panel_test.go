package web

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/web/webtest"
)

func TestPanelAuthHeader(t *testing.T) {
	t.Parallel()
	for _, header := range []http.Header{{"Authorization": {""}}, {"authorization": {"Bearer sample"}}, {"AUTHORIZATION": {"", "Bearer sample"}}} {
		r := httptest.NewRequest("GET", "/", nil)
		r.Header = header
		w := httptest.NewRecorder()
		if refuseEmbedAuthHeader(w, r) || w.Code != 401 {
			t.Errorf("approval panel accepted %v", header)
		}
	}
}

func TestBotsPanelStreamAuthentication(t *testing.T) {
	t.Parallel()
	h, _ := dbServerWithPublicURL(t, "https://example.test")
	ts := h.(*testServer)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	_, agent := issueAgentToken(t, h, key, `{"scope":"all","actions":["approve"],"ttl":"1h","reason":"Check garden requests"}`)
	_, turn := startedBotTurn(t, h, "garden-helper")
	botSession := grantBotSession(t, h, key, turn, `{"op":"request","scope":"all","actions":["proposal-reject"],"ttl":"1d","reason":"Review proposals"}`)
	_, mcp := mintMCP(t, h)
	ended := sessionFor(t, ts.store, ts.acct)
	if err := ts.store.EndSession(t.Context(), ended.Value); err != nil {
		t.Fatal(err)
	}
	srv := serve(t, h)
	for _, path := range []string{"/api/bots/garden-helper/stream", "/api/comms/stream", "/api/bots/stream"} {
		resp, _ := openBotStream(t, srv, ts.cookie, path, "")
		_ = resp.Body.Close()
		if resp.StatusCode != 200 || resp.Header.Get("Cache-Control") != "private, no-store" {
			t.Errorf("%s: status %d cache %q", path, resp.StatusCode, resp.Header.Get("Cache-Control"))
		}
		for _, cookie := range []*http.Cookie{nil, ended, ts.cookie} {
			for _, values := range [][]string{nil, {""}, {"  "}, {"Bearer " + key}, {"Bearer " + mcp}, {"Bearer " + agent}, {"Bearer " + botSession}, {"", "Bearer sample"}} {
				if cookie == ts.cookie && values == nil {
					continue
				}
				r := httptest.NewRequest("GET", path, nil)
				ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
				r = r.WithContext(ctx)
				if cookie != nil {
					r.AddCookie(cookie)
				}
				if values != nil {
					r.Header["aUthORiZation"] = values
				}
				w := httptest.NewRecorder()
				anon(h).ServeHTTP(w, r)
				cancel()
				if w.Code != 401 || w.Header().Get("Cache-Control") != "private, no-store" || strings.Contains(w.Body.String(), "embedURL") || strings.Contains(w.Body.String(), "/embed/") {
					t.Errorf("%s status %d, want refusal", path, w.Code)
				}
			}
		}
	}
}

// waitingCardSeeder also holds what a signed-in browser does: its proof cookie, and the form token of
// each decision on the panels it read last.
type waitingCardSeeder struct {
	*webtest.WaitingCards
	proof *http.Cookie
	once  map[string]string
}

func waitingCardServer(t *testing.T) *waitingCardSeeder {
	t.Helper()
	return &waitingCardSeeder{once: map[string]string{}, WaitingCards: webtest.NewWaitingCards(t, func(url string) http.Handler {
		h, _ := dbServerWithPublicURL(t, url, func(c *Config) {
			c.EmbedSigningKey = []byte("test-embed-signing-key-32-bytes!!")
			c.SecretBox = testSecretBox(t)
		})
		return h
	})}
}

func (s *waitingCardSeeder) ask(t *testing.T, run string) string {
	t.Helper()
	return s.SQL(t, `SELECT max(id)::text FROM workflow_run_events WHERE run_id = $1::uuid AND kind = 'ask'`, run)
}

func documentedCardCountSQL(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile("../../docs/workflows.md")
	if err != nil {
		t.Fatal(err)
	}
	_, after, ok := strings.Cut(string(raw), "-- decisions made in Bots chat")
	query, _, ended := strings.Cut(after, "```")
	if !ok || !ended {
		t.Fatal("docs/workflows.md has no query that counts decisions made in Bots chat")
	}
	return query
}

// cardCounts runs the documented query as the owner reads: read-only, own rows.
func (s *waitingCardSeeder) cardCounts(t *testing.T) map[string]float64 {
	t.Helper()
	code, res := sqlPost(t, s.Handler, q(documentedCardCountSQL(t)))
	if code != http.StatusOK {
		t.Fatalf("the documented query = %d %+v", code, res)
	}
	out := map[string]float64{}
	for _, row := range res.Rows {
		n, _ := row[2].(float64)
		out[fmt.Sprint(row[0], " ", row[1])] = n
	}
	return out
}

// proofCookie is the cookie the Bots page gives the signed-in browser.
func (s *waitingCardSeeder) proofCookie(t *testing.T) *http.Cookie {
	t.Helper()
	if s.proof == nil {
		s.proof = proofCookieOf(get(t, s.Handler, "/bots", nil))
		if s.proof == nil {
			t.Fatal("the Bots page gave no proof cookie")
		}
	}
	return s.proof
}

func proofCookieOf(rec *httptest.ResponseRecorder) *http.Cookie {
	for _, c := range rec.Result().Cookies() {
		if c.Name == panelProofCookie {
			return c
		}
	}
	return nil
}

var onceRe = regexp.MustCompile(`data-action="([a-z-]+)"[^>]* name="once" value="([^"]+)"`)

func (s *waitingCardSeeder) keepOnce(path, id, body string) {
	for _, m := range onceRe.FindAllStringSubmatch(body, -1) {
		s.once[path+"/"+id+"/"+m[1]] = m[2]
	}
}

// reviewPanel opens the same address a signed-in browser receives and reads the version in the form.
func (s *waitingCardSeeder) reviewPanel(t *testing.T, path, id string) (string, url.Values) {
	t.Helper()
	ts := s.Handler.(*testServer)
	a := ts.srv
	r := httptest.NewRequest("GET", "/api/bots/stream", nil)
	r.AddCookie(ts.cookie)
	if _, ok := a.signedIn(httptest.NewRecorder(), r); !ok {
		t.Fatal("no session")
	}
	address := s.address(t, r, path, id)
	u, err := url.Parse(address)
	if err != nil {
		t.Fatal("bad address")
	}
	page := call(t, anon(s.Handler), "GET", u.RequestURI()+"&compact=1", "", nil, s.proofCookie(t))
	if strings.Contains(page.Body.String(), `name="password"`) || strings.Contains(page.Body.String(), "current-password") {
		t.Errorf("%s: signed-in panel asked for the account password", path)
	}
	field := "version"
	if path == "workflow-proposals" {
		field = "revision"
	}
	version := regexp.MustCompile(`name="` + field + `" value="([^"]+)"`).FindStringSubmatch(page.Body.String())
	if len(version) != 2 || page.Code != 200 {
		t.Fatalf("%s: no %s on panel (%d)", path, field, page.Code)
	}
	s.keepOnce(path, id, page.Body.String())
	return u.RequestURI(), url.Values{"token": {u.Query().Get("token")}, field: {version[1]}}
}

// address is the panel address the server signs for r's viewer.
func (s *waitingCardSeeder) address(t *testing.T, r *http.Request, path, id string) string {
	t.Helper()
	a := s.Handler.(*testServer).srv
	var address string
	switch path {
	case "workflow-proposals":
		address = a.embedProposalURL(r, s.AccountID, id)
	case "agent-tokens":
		address = a.embedAgentTokenURL(r, s.AccountID, id)
	case "workflow-schedules":
		address = a.embedScheduleURL(r, s.AccountID, id)
	case "signoffs":
		address = a.embedSignoffURL(r, s.AccountID, id, parseAsk(s.ask(t, id)))
	case "bot-groups":
		members, err := a.wf.BotChangeGroup(t.Context(), s.AccountID, id)
		if err != nil || len(members) < 2 {
			t.Fatalf("group = %d: %v", len(members), err)
		}
		address = a.groupURL(r, s.AccountID, id, members)
	}
	return address
}

func (s *waitingCardSeeder) submitPanel(t *testing.T, path, id, action string, form url.Values, want int) string {
	t.Helper()
	headers := map[string]string{"Content-Type": "application/x-www-form-urlencoded", "Origin": "null", "Sec-Fetch-Site": "cross-site", "Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "iframe"}
	var cookies []*http.Cookie
	if strings.HasPrefix(form.Get("token"), "b1.") {
		cookies = append(cookies, s.proofCookie(t))
		if !form.Has("once") {
			form = maps.Clone(form)
			form.Set("once", s.once[path+"/"+id+"/"+action])
		}
	}
	rec := call(t, anon(s.Handler), "POST", "/embed/form/"+path+"/"+id+"/"+action, form.Encode(), headers, cookies...)
	if strings.Contains(rec.Body.String(), `name="once"`) {
		t.Errorf("%s/%s: POST %d returned a form token", path, action, rec.Code)
	}
	if rec.Code != want || want == 303 && !strings.Contains(rec.Header().Get("Location"), "decided="+action) {
		t.Errorf("%s/%s: status %d, want %d and the expected outcome", path, action, rec.Code, want)
	}
	return rec.Body.String()
}

func TestBotsPanelChannelPostHasNoUndo(t *testing.T) {
	t.Parallel()
	s := waitingCardServer(t)
	ts := s.Handler.(*testServer)
	id := proposeBot(t, s.Handler, s.HostKey, "agent-1", postProposal(map[string]any{"channel": "general", "topic": "Plan", "text": "Start on Monday."}))
	page, form := s.reviewPanel(t, "workflow-proposals", id)
	s.submitPanel(t, "workflow-proposals", id, "approve", form, 303)
	rec := call(t, anon(s.Handler), "GET", page+"&compact=1", "", nil, s.proofCookie(t))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "Approved · posted") || strings.Contains(rec.Body.String(), `data-action="undo"`) {
		t.Error("the original panel should show the posted message's status without Undo")
	}
	r := httptest.NewRequest("GET", "/api/bots/stream", nil)
	r.AddCookie(ts.cookie)
	if _, ok := ts.srv.signedIn(httptest.NewRecorder(), r); !ok {
		t.Fatal("no session")
	}
	card, ok, err := ts.srv.reviewResult(r, s.AccountID, botStreamCard{}, "proposal", id, []byte(`{"status":"applied"}`))
	if err != nil || !ok || card.Meta != nil {
		t.Errorf("expected a posted message's card without an Undo address, ok=%v err=%v", ok, err)
	}
}

func TestBotCardDecisionsAreCounted(t *testing.T) {
	t.Parallel()
	s := waitingCardServer(t)
	ts := s.Handler.(*testServer)
	var applied, granted string
	decide := func(path, id, action string, extra url.Values) {
		_, form := s.reviewPanel(t, path, id)
		for k, v := range extra {
			form[k] = v
		}
		field := "version"
		if path == "workflow-proposals" {
			field = "revision"
		}
		shown := form.Get(field)
		form.Del(field)
		want := 403
		if path == "bot-groups" || path == "signoffs" {
			want = 409 // the address itself is for one version
		}
		s.submitPanel(t, path, id, action, form, want)
		form.Set(field, shown)
		s.reviewPanel(t, path, id)
		form.Set("unexpected", "yes")
		s.submitPanel(t, path, id, action, form, 400)
		form.Del("unexpected")
		s.submitPanel(t, path, id, action, form, 303)
	}
	applied = s.Card(t, "workflow_change", "short", "").ID
	decide("workflow-proposals", applied, "approve", nil)
	decide("workflow-proposals", applied, "undo", nil)
	decide("workflow-proposals", s.Card(t, "run", "short", "").ID, "reject", nil)
	ids := s.BotGroup(t)
	decide("bot-groups", ids[0], "approve", url.Values{"selected": ids[:]})
	granted = s.Card(t, "token", "short", "").ID
	decide("agent-tokens", granted, "approve", nil)
	decide("agent-tokens", granted, "revoke", nil)
	decide("agent-tokens", s.Card(t, "token", "short", "").ID, "deny", nil)
	decide("workflow-schedules", s.ScheduleOf(t), "approve", nil)
	decide("workflow-schedules", s.ModelScheduleOf(t), "keep-model", nil)
	decide("workflow-schedules", s.ScheduleOf(t), "delete", nil)
	for _, action := range []string{"approve", "reply"} {
		decide("signoffs", s.Card(t, "signoff", "short", "").ID, action, url.Values{"text": {"Check the dates."}})
	}
	decide("signoffs", s.Question(t, nil).ID, "reply", url.Values{"text": {"Leave them."}})
	code, totals := sqlPost(t, ts, q(countsSQL))
	counts := map[string]float64{}
	for _, row := range totals.Rows {
		if row[1] == "bots_chat" {
			counts[row[0].(string)] += row[2].(float64)
		}
	}
	if code != 200 || counts["schedule"] != 2 || counts["schedule_model"] != 1 || counts["agent_token"] != 3 || counts["signoff"] != 2 || counts["bot_update"] != 2 {
		t.Errorf("unexpected owner decisions %d %v", code, counts)
	}
	got := s.cardCounts(t)
	for what, want := range map[string]float64{"proposal approved": 3, "proposal rejected": 1, "proposal undone": 1, "agent token approve": 1, "agent token deny": 1, "agent token revoke": 1, "schedule approve": 1, "schedule keep_model": 1, "schedule delete": 1, "sign-off approve": 1, "sign-off reply": 1, "question reply": 1} {
		if got[what] != want {
			t.Errorf("%s = %v, want %v", what, got[what], want)
		}
		delete(got, what)
	}
	if len(got) > 0 {
		t.Errorf("extra counts: %v", got)
	}
	session, err := ts.store.Session(t.Context(), ts.cookie.Value)
	if err != nil {
		t.Fatal(err)
	}
	for _, where := range []struct{ table, field string }{{"workflow_run_events", "caller"}, {"audit", "client"}, {"audit", "data"}} {
		if s.SQL(t, "SELECT bool_and(coalesce("+where.field+"->>'session_id','')=$1)::text FROM "+where.table+" WHERE "+where.field+"->>'via'='bots_chat'", session.SessionID) != "true" {
			t.Errorf("%s.%s: session not recorded", where.table, where.field)
		}
	}
}

func TestBotsPanelSessionAndAuthority(t *testing.T) {
	t.Parallel()
	s := waitingCardServer(t)
	ts := s.Handler.(*testServer)
	session, err := ts.store.Session(t.Context(), ts.cookie.Value)
	if err != nil {
		t.Fatal(err)
	}
	id := s.Card(t, "run", "short", "").ID
	page, form := s.reviewPanel(t, "workflow-proposals", id)
	parts := strings.Split(form.Get("token"), ".")
	if len(parts) != 6 || parts[0] != "b1" || parts[4] != session.SessionID || strings.Contains(page, ts.cookie.Value) {
		t.Fatal("expected Bots address with session id")
	}
	issued, _ := strconv.ParseInt(parts[2], 10, 64)
	expires, _ := strconv.ParseInt(parts[3], 10, 64)
	if expires-issued/1e6 != 86400 {
		t.Fatal("expected 24h address")
	}
	other := s.Card(t, "token", "short", "").ID
	_, grant := s.reviewPanel(t, "agent-tokens", other)
	r := httptest.NewRequest("GET", "/mcp", nil)
	actAs(r, s.AccountID, audit.Actor{Kind: audit.ActorMCP, ID: "11111111-1111-4111-8111-111111111111"})
	mcp := ts.srv.panelToken(r, embedScopeProposal, s.AccountID, id)
	s.submitPanel(t, "workflow-proposals", id, "undo", url.Values{"token": {mcp}, "revision": {"1"}}, 403)
	grant.Set("token", ts.srv.panelToken(r, embedScopeAgentToken, s.AccountID, other))
	s.submitPanel(t, "agent-tokens", other, "revoke", grant, 403)
	for _, path := range []string{"workflow-proposals", "workflow-schedules"} {
		target := id
		if path == "workflow-schedules" {
			target = s.ScheduleOf(t)
		}
		_, fields := s.reviewPanel(t, path, target)
		rec := call(t, anon(s.Handler), "POST", "/embed/api/"+path+"/"+target+"/approve", `{}`, embedJSON(fields.Get("token")))
		if rec.Code != 401 {
			t.Errorf("JSON %s accepted Bots address: %d", path, rec.Code)
		}
	}
	ts.srv.embedSignKey = []byte("new MCP key")
	if _, err := ts.srv.verifyEmbedToken(t.Context(), embedScopeProposal, id, form.Get("token")); err != nil {
		t.Fatal(err)
	}
	if err := ts.store.EndSession(t.Context(), ts.cookie.Value); err != nil {
		t.Fatal(err)
	}
	rec := call(t, anon(s.Handler), "GET", page, "", nil)
	if !strings.Contains(rec.Body.String(), `data-state="expired"`) {
		t.Fatal("ended session still usable")
	}
	s.submitPanel(t, "workflow-proposals", id, "approve", form, 401)
}

func TestBotCardGroupAndDoubleSubmission(t *testing.T) {
	t.Parallel()
	s := waitingCardServer(t)
	ids := s.BotGroup(t)
	_, form := s.reviewPanel(t, "bot-groups", ids[0])
	form["selected"] = []string{ids[0], "11111111-2222-4333-8444-555555555555"}
	s.submitPanel(t, "bot-groups", ids[0], "approve", form, 400)
	s.reviewPanel(t, "bot-groups", ids[0])
	form["selected"] = ids[:]
	if _, err := s.DB.Owner.Exec(t.Context(), "UPDATE workflow_proposals SET revision=revision+1 WHERE id=$1", ids[1]); err != nil {
		t.Fatal(err)
	}
	s.submitPanel(t, "bot-groups", ids[0], "approve", form, 409)
	if s.SQL(t, "SELECT status FROM workflow_proposals WHERE id=$1", ids[0]) != "pending" {
		t.Fatal("partial group approval")
	}
	_, form = s.reviewPanel(t, "bot-groups", ids[0])
	form["selected"] = []string{ids[0]}
	s.submitPanel(t, "bot-groups", ids[0], "reject", form, 303)
	if s.SQL(t, "SELECT status FROM workflow_proposals WHERE id=$1", ids[1]) != "pending" {
		t.Fatal("unchecked request decided")
	}
	run := s.Card(t, "run", "short", "")
	_, form = s.reviewPanel(t, "workflow-proposals", run.ID)
	form.Set("revision", "2")
	s.submitPanel(t, "workflow-proposals", run.ID, "approve", form, 403)
	form.Set("revision", "1")
	s.reviewPanel(t, "workflow-proposals", run.ID)
	s.submitPanel(t, "workflow-proposals", run.ID, "approve", form, 303)
	s.submitPanel(t, "workflow-proposals", run.ID, "approve", form, 403)
	if s.SQL(t, "SELECT count(*)::text FROM audit WHERE request_id=$1 AND action='request.decided' AND data->>'decision'='approved'", run.ID) != "1" {
		t.Fatal("expected one approval")
	}
}

func TestBotCardGrantExpiry(t *testing.T) {
	t.Parallel()
	s := waitingCardServer(t)
	id := s.Card(t, "token", "short", "").ID
	_, form := s.reviewPanel(t, "agent-tokens", id)
	s.submitPanel(t, "agent-tokens", id, "approve", form, 303)
	_, form = s.reviewPanel(t, "agent-tokens", id)
	if _, err := s.DB.Owner.Exec(t.Context(), "UPDATE agent_approval_tokens SET expires_at=now()-interval '1 second', decided_at=now()-interval '2 hours' WHERE id=$1", id); err != nil {
		t.Fatal(err)
	}
	s.submitPanel(t, "agent-tokens", id, "revoke", form, 409)
	if s.SQL(t, "SELECT revoked_at::text FROM agent_approval_tokens WHERE id=$1", id) != "" {
		t.Fatal("expired grant revoked")
	}
}

func TestBotsPanelCredentials(t *testing.T) {
	t.Parallel()
	for _, change := range []string{
		"UPDATE accounts SET password_changed_at=clock_timestamp()+interval '1 second' WHERE id=$1",
		"UPDATE credentials SET expires_at=clock_timestamp()-interval '1 second' WHERE kind='session' AND account_id=$1",
	} {
		s := waitingCardServer(t)
		id := s.Card(t, "run", "short", "").ID
		page, form := s.reviewPanel(t, "workflow-proposals", id)
		run := s.Signoff(t, "required")
		link, fields := s.reviewPanel(t, "signoffs", run.ID)
		if _, err := s.DB.Owner.Exec(t.Context(), change, s.AccountID); err != nil {
			t.Fatal(err)
		}
		rec := call(t, anon(s.Handler), "GET", page, "", nil)
		if !strings.Contains(rec.Body.String(), `data-state="expired"`) {
			t.Fatal("expired address still available")
		}
		s.submitPanel(t, "workflow-proposals", id, "approve", form, 401)
		if html, _ := signoffPanel(t, s.Handler, link); !strings.Contains(html, `data-state="expired"`) {
			t.Error("expected expired sign-off")
		}
		s.submitPanel(t, "signoffs", run.ID, "approve", fields, 401)
		if s.Decided(t, run) != "ask" {
			t.Error("expected pending sign-off")
		}
	}
}

func TestBotCardScheduleState(t *testing.T) {
	t.Parallel()
	s := waitingCardServer(t)
	const path = "workflow-schedules"
	id := s.ModelScheduleOf(t)
	_, form := s.reviewPanel(t, path, id)
	if _, err := s.DB.Owner.Exec(t.Context(), `UPDATE workflow_schedules SET updated_at=updated_at+interval '1 minute' WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	s.submitPanel(t, path, id, "keep-model", form, 303)
	id = s.ModelScheduleOf(t)
	_, form = s.reviewPanel(t, path, id)
	if _, err := s.DB.Owner.Exec(t.Context(), `UPDATE workflow_schedules SET input=input || ' Revised.' WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	s.submitPanel(t, path, id, "keep-model", form, 409)
	_, form = s.reviewPanel(t, path, id)
	if _, err := s.DB.Owner.Exec(t.Context(), `UPDATE workflow_schedules SET pending_model=jsonb_set(pending_model,'{model}','"another"') WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	s.submitPanel(t, path, id, "keep-model", form, 409)
	id = s.ScheduleOf(t)
	_, form = s.reviewPanel(t, path, id)
	s.submitPanel(t, path, id, "approve", form, 303)
	if rec := call(t, anon(s.Handler), "PUT", "/api/workflow-schedules/"+id, `{"input":"Water at noon."}`, hostJSON(s.HostKey)); rec.Code != 204 {
		t.Fatalf("edit schedule: %d %s", rec.Code, rec.Body)
	}
	page, form := s.reviewPanel(t, path, id)
	rec := call(t, anon(s.Handler), "GET", page+"&compact=1", "", nil, s.proofCookie(t))
	if strings.Contains(rec.Body.String(), `data-action="delete"`) || !strings.Contains(rec.Body.String(), `data-action="open"`) {
		t.Fatal("an edited schedule should open in Intelligence")
	}
	s.submitPanel(t, path, id, "delete", form, 403) // it offers no such decision
}

func TestBotCardMCPIdentity(t *testing.T) {
	t.Parallel()
	s := waitingCardServer(t)
	id := s.Card(t, "token", "short", "").ID
	tokenID, token := mintMCP(t, s.Handler)
	result := showAgentToken(t, s.Handler, token, id)
	u, err := url.Parse(result.EmbedURL)
	if err != nil {
		t.Fatal("invalid panel address")
	}
	signed := u.Query().Get("token")
	if !strings.HasPrefix(signed, "m1.") || !strings.Contains(signed, "."+tokenID+".") {
		t.Fatal("missing MCP token id")
	}
	_, form := s.reviewPanel(t, "agent-tokens", id)
	form.Set("token", signed)
	s.submitPanel(t, "agent-tokens", id, "deny", form, 303)
	if s.SQL(t, `SELECT count(*)::text FROM audit WHERE object_id=$1 AND action='agent_token.deny' AND data->>'via'='mcp_card' AND data->>'mcp_token_id'=$2 AND NOT data?'session_id'`, id, tokenID) != "1" {
		t.Fatal("missing MCP actor")
	}
}

func TestBotCardGroupRefusal(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		status  int
		message string
		checked int
	}{
		{400, "Select at least one bot", 0},
		{409, "another request here changes the same bot", 2},
	} {
		t.Run(strconv.Itoa(tc.status), func(t *testing.T) {
			s := waitingCardServer(t)
			s.Bot(t, "gardener", "Waters the beds.")
			first, second := s.ChangeRole(t, "gardener"), s.ChangeRole(t, "gardener")
			const path = "bot-groups"
			page, form := s.reviewPanel(t, path, first)
			before := maps.Clone(s.once)
			if tc.checked != 0 {
				form["selected"] = []string{first, second}
			}
			body := s.submitPanel(t, path, first, "approve", form, tc.status)
			if !strings.Contains(body, tc.message) || strings.Count(body, `name="selected"`) != 2 || strings.Count(body, " checked") != tc.checked {
				t.Error("expected the refusal and the submitted choices")
			}
			getAgain := call(t, anon(s.Handler), "GET", page, "", nil, s.proofCookie(t))
			s.keepOnce(path, first, getAgain.Body.String())
			for _, action := range []string{"approve", "reject"} {
				key := path + "/" + first + "/" + action
				if getAgain.Code != 200 || s.once[key] == "" || s.once[key] == before[key] {
					t.Errorf("no fresh %s token on the next GET", action)
				}
			}
			form["selected"] = []string{second}
			s.submitPanel(t, path, first, "approve", form, 303)
			if s.SQL(t, "SELECT decided_at::text FROM workflow_proposals WHERE id=$1", first) != "" || s.Decided(t, webtest.WaitingCard{ID: second}) != "applied" {
				t.Fatal("expected only the second change")
			}
		})
	}
}

func TestBotCardGroupAtomicity(t *testing.T) {
	t.Parallel()
	for reason, edit := range map[string]string{
		"expired": `UPDATE workflow_proposals SET created_at=now()-interval '8 days', expires_at=now()-interval '1 day' WHERE id=$1`,
		"file changed": `INSERT INTO bot_files (account_id,bot_id,path,content,sha256,origin_class)
            SELECT account_id,bot_id,'NOTES.md','New notes',encode(sha256('New notes'::bytea),'hex'),'owner' FROM workflow_proposals WHERE id=$1`,
		"bot changed": `UPDATE bots SET role='Tends the orchard.', updated_at=updated_at+interval '1 second' WHERE id=(SELECT bot_id FROM workflow_proposals WHERE id=$1)`,
	} {
		t.Run(reason, func(t *testing.T) {
			s := waitingCardServer(t)
			var ids [2]string
			if reason == "file changed" {
				// The group remains pending in SQL. Only StaleUpdateTx compares the files.
				for i, slug := range []string{"oak", "elm"} {
					s.Bot(t, slug, "Checks the trees.")
					ids[i] = s.Propose(t, map[string]any{"operation": "bot_update", "botSlug": slug, "summary": "Record tree height", "reason": "Asked for it", "bot": map[string]any{"files": map[string]string{"NOTES.md": "Measure in May."}}})
				}
			} else {
				ids = s.BotGroup(t)
			}
			_, form := s.reviewPanel(t, "bot-groups", ids[0])
			form["selected"] = ids[:]
			if _, err := s.DB.Owner.Exec(t.Context(), edit, ids[1]); err != nil {
				t.Fatal(err)
			}
			wf := s.Handler.(*testServer).srv.wf
			notices, push := &noticeRecorder{}, &depPushRecorder{}
			wf.Notify, wf.NotifyAccount, wf.Push = notices, "someone", push
			snapshot := func() string {
				return s.SQL(t, `SELECT jsonb_build_array(
  (SELECT jsonb_agg(to_jsonb(p) ORDER BY p.id) FROM workflow_proposals p),
  (SELECT jsonb_agg(b.role ORDER BY b.id) FROM bots b),
  (SELECT count(*) FROM audit WHERE action LIKE 'request.%'),
  (SELECT count(*) FROM notices),
  (SELECT count(*) FROM bot_files),
  (SELECT count(*) FROM bot_messages))::text`)
			}
			before := snapshot()
			body := s.submitPanel(t, "bot-groups", ids[0], "approve", form, 409)
			if reason == "file changed" && !strings.Contains(body, "bot changed") {
				t.Error("expected stale bot refusal")
			}
			if snapshot() != before || len(notices.snapshot()) != 0 {
				t.Error("refused group left changes, events or notices")
			}
			push.Mu.Lock()
			defer push.Mu.Unlock()
			if len(push.Msgs) != 0 {
				t.Error("refused group sent pushes")
			}
		})
	}
}

func (s *waitingCardSeeder) liveGroups(t *testing.T) []botGroupResult {
	t.Helper()
	ts := s.Handler.(*testServer)
	r := httptest.NewRequest("GET", "/api/bots/stream", nil)
	r.AddCookie(ts.cookie)
	v, ok := ts.srv.signedIn(httptest.NewRecorder(), r)
	if !ok {
		t.Fatal("missing session")
	}
	groups, err := ts.srv.groupResults(r, v)
	if err != nil {
		t.Fatal(err)
	}
	live, err := ts.srv.withReviewCards(r, v, needsYou{GroupResults: groups})
	if err != nil {
		t.Fatal(err)
	}
	return live.GroupResults
}

func TestBotCardGroupReopen(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		rejectBoth  bool
		sameSession bool
	}{
		{name: "another session"},
		{name: "one sibling stays", rejectBoth: true},
		{name: "same session again", sameSession: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := waitingCardServer(t)
			ts := s.Handler.(*testServer)
			ids := s.BotGroup(t)
			_, form := s.reviewPanel(t, "bot-groups", ids[0])
			form["selected"] = ids[1:]
			if tc.rejectBoth {
				form["selected"] = ids[:]
			}
			s.submitPanel(t, "bot-groups", ids[0], "reject", form, 303)
			if groups := s.liveGroups(t); len(groups) != 1 || len(groups[0].Cards) != len(form["selected"]) {
				t.Fatal("expected the selected rejections")
			}

			cookie := ts.cookie
			if !tc.sameSession {
				cookie = sessionFor(t, ts.store, ts.acct)
			}
			decide := func(action string) {
				t.Helper()
				rec := call(t, anon(s.Handler), "POST", "/api/workflow-proposals/"+ids[1]+"/"+action, `{}`, sameOriginFetch, cookie)
				if rec.Code != http.StatusOK {
					t.Fatalf("%s = %d %s", action, rec.Code, rec.Body)
				}
			}
			decide("reopen")
			if tc.sameSession {
				_, form = s.reviewPanel(t, "bot-groups", ids[0])
				form["selected"] = ids[1:]
				s.submitPanel(t, "bot-groups", ids[0], "approve", form, 303)
			} else {
				decide("approve")
			}
			groups := s.liveGroups(t)
			switch {
			case tc.rejectBoth:
				if len(groups) != 1 || len(groups[0].Cards) != 1 || groups[0].Cards[0].ID != ids[0] ||
					len(groups[0].Members) != 1 || groups[0].Members[0] != ids[0] {
					t.Fatal("expected only the sibling that stayed rejected")
				}
			case tc.sameSession:
				if len(groups) != 1 || len(groups[0].Cards) != 1 || groups[0].Cards[0].ID != ids[1] ||
					groups[0].Cards[0].Meta["intelligence/review"]["embedURL"] == "" {
					t.Fatal("expected the new approval with Undo exactly once")
				}
			default:
				if len(groups) != 0 {
					t.Error("expected no result or Undo address in the first session")
				}
			}
		})
	}
}

func TestBotCardGroupUndo(t *testing.T) {
	t.Parallel()
	s := waitingCardServer(t)
	ids := s.BotGroup(t)
	_, form := s.reviewPanel(t, "bot-groups", ids[0])
	form["selected"] = ids[:]
	s.submitPanel(t, "bot-groups", ids[0], "approve", form, 303)
	ts := s.Handler.(*testServer)
	r := httptest.NewRequest("GET", "/api/bots/stream", nil)
	r.AddCookie(ts.cookie)
	v, ok := ts.srv.signedIn(httptest.NewRecorder(), r)
	if !ok {
		t.Fatal("missing session")
	}
	if s.SQL(t, `SELECT count(*)::text FROM audit WHERE client->'bot_group'->'members' ?& $1 AND client->>'session_id'=$2`, ids[:], v.sessionID) != "1" {
		t.Error("expected one record of this group")
	}
	results, err := ts.srv.groupResults(r, v)
	if err != nil || len(results) != 1 || len(results[0].Cards) != 2 {
		t.Fatalf("expected both group results: %v", err)
	}
	live, err := ts.srv.withReviewCards(r, v, needsYou{GroupResults: results})
	if err != nil {
		t.Fatal(err)
	}
	for i, c := range live.GroupResults[0].Cards {
		if results[0].Cards[i].Meta != nil || !strings.Contains(c.Meta["intelligence/review"]["embedURL"], "/workflow-proposals/"+c.ID+"?token=b1.") {
			t.Error("expected individual Undo addresses only on the stream copy")
		}
	}
	v.sessionID = "11111111-1111-4111-8111-111111111111"
	if other, err := ts.srv.groupResults(r, v); err != nil || len(other) != 0 {
		t.Fatalf("results in another session: %v", err)
	}
	_, undo := s.reviewPanel(t, "workflow-proposals", ids[1])
	mcp := httptest.NewRequest("GET", "/mcp", nil)
	actAs(mcp, s.AccountID, audit.Actor{Kind: audit.ActorMCP, ID: "11111111-1111-4111-8111-111111111111"})
	s.submitPanel(t, "workflow-proposals", ids[1], "undo", url.Values{"token": {ts.srv.panelToken(mcp, embedScopeProposal, s.AccountID, ids[1])}, "revision": {undo.Get("revision")}}, 403)
	s.submitPanel(t, "workflow-proposals", ids[1], "undo", undo, 303)
	s.CheckGroupUndo(t, ids)
	groups := s.liveGroups(t)
	if len(groups) != 1 || len(groups[0].Cards) != 2 {
		t.Fatal("expected both members after Undo")
	}
	for _, card := range groups[0].Cards {
		var result struct{ Status string }
		decodeBotBody(t, card.StructuredContent, &result)
		if card.ID == ids[1] && (result.Status != "undone" || card.Meta != nil) {
			t.Error("expected the undone member without an Undo address")
		}
		if card.ID == ids[0] && (result.Status != "applied" || card.Meta == nil) {
			t.Error("expected the applied sibling with Undo")
		}
	}
}

func TestReviewTopicKeepalive(t *testing.T) {
	t.Parallel()
	topic := func(token string) commsThread {
		c := botStreamCard{ID: "garden"}
		c.setReviewAddress("/embed/workflow-proposals/garden?token=" + token)
		return commsThread{Messages: []commsMessage{{Cards: []botStreamCard{c}}}}
	}
	a, b := topic("first"), topic("second")
	if !sameThread(a, b) {
		t.Error("an idle wake would resend the topic")
	}
	if a.Messages[0].Cards[0].Meta == nil {
		t.Error("comparison changed the delivered card")
	}
	b.Messages[0].Cards[0].ID = "other"
	if sameThread(a, b) {
		t.Error("missed a different card")
	}
}

func TestReviewStreamChanges(t *testing.T) {
	t.Parallel()
	c := botStreamCard{ID: "garden"}
	c.setReviewAddress("/embed/bot-groups/garden?token=first&version=one")
	key := cardFingerprint([]botStreamCard{c})
	c.setReviewAddress("/embed/bot-groups/garden?token=second&version=one")
	if cardFingerprint([]botStreamCard{c}) != key {
		t.Error("token rotation alone changed the card")
	}
	s := waitingCardServer(t)
	team := s.Bot(t, "team", "Reviews changes.")
	for _, slug := range []string{"fern", "maple", "clover"} {
		s.Bot(t, slug, "Waters the beds.")
	}
	lead := s.ChangeRole(t, "fern")
	schedule := s.ScheduleOf(t)
	s.Show(t, team, []webtest.WaitingCard{{Kind: "bot_change", ID: lead}, {Kind: "schedule", ID: schedule}})
	ts := s.Handler.(*testServer)
	r := httptest.NewRequest("GET", "/api/bots/team/stream", nil)
	r.AddCookie(ts.cookie)
	v, ok := ts.srv.signedIn(httptest.NewRecorder(), r)
	if !ok {
		t.Fatal("missing session")
	}
	rec := httptest.NewRecorder()
	stream := botPageStreamer{
		a: ts.srv, ctx: t.Context(), r: r, v: v, w: rec, flusher: rec, ref: botRef{Thread: team.DefaultThreadID},
		cursor: &streamCursor{eventID: 1 << 60}, cardKeys: map[int64]string{},
	}
	refresh := func(count int, contains string) {
		t.Helper()
		rec.Body.Reset()
		if err := stream.refreshCards(false); err != nil {
			t.Fatal(err)
		}
		body := rec.Body.String()
		if strings.Count(body, "event: cards") != count || !strings.Contains(body, contains) {
			t.Errorf("want %d card events including %q, got %d", count, contains, strings.Count(body, "event: cards"))
		}
	}
	refresh(2, "/embed/workflow-proposals/")
	second := s.ChangeRole(t, "maple")
	refresh(1, "/embed/bot-groups/")
	s.ChangeRole(t, "clover")
	refresh(1, "/embed/bot-groups/")
	refresh(0, "")
	_, form := s.reviewPanel(t, "bot-groups", lead)
	form.Set("selected", second)
	s.submitPanel(t, "bot-groups", lead, "approve", form, 303)
	refresh(1, "/embed/bot-groups/")
	if s.Decided(t, webtest.WaitingCard{ID: lead}) != "pending" || s.Decided(t, webtest.WaitingCard{ID: second}) != "applied" {
		t.Error("only the checked member should change")
	}
	_, form = s.reviewPanel(t, "workflow-schedules", schedule)
	s.submitPanel(t, "workflow-schedules", schedule, "delete", form, 303)
	refresh(1, `"cards":[]`)
	refresh(0, "")
}

// A read that failed says nothing about the request: the cards sent before stay, and the next refresh
// reads again. Only a request that is confirmed gone takes its card away.
func TestReviewLookupFailure(t *testing.T) {
	t.Parallel()
	s := waitingCardServer(t)
	garden := s.Bot(t, "garden", "Reviews requests.")
	proposal, schedule := s.Card(t, "run", "short", ""), s.ScheduleOf(t)
	s.Show(t, garden, []webtest.WaitingCard{proposal})
	s.Show(t, garden, []webtest.WaitingCard{{Kind: "schedule", ID: schedule}})
	ts := s.Handler.(*testServer)
	r := httptest.NewRequest("GET", "/api/bots/garden/stream", nil)
	r.AddCookie(ts.cookie)
	v, ok := ts.srv.signedIn(httptest.NewRecorder(), r)
	if !ok {
		t.Fatal("missing session")
	}
	rec := httptest.NewRecorder()
	stream := botPageStreamer{
		a: ts.srv, ctx: t.Context(), r: r, v: v, w: rec, flusher: rec, ref: botRef{Thread: garden.DefaultThreadID},
		cursor: &streamCursor{eventID: 1 << 60}, cardKeys: map[int64]string{},
	}
	refresh := func(what string, events, empty int) {
		t.Helper()
		rec.Body.Reset()
		if err := stream.refreshCards(false); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if body := rec.Body.String(); strings.Count(body, "event: cards") != events || strings.Count(body, `"cards":[]`) != empty {
			t.Errorf("%s: %d card events, %d empty; want %d and %d", what, strings.Count(body, "event: cards"), strings.Count(body, `"cards":[]`), events, empty)
		}
	}
	refresh("first", 2, 0)
	sent := maps.Clone(stream.cardKeys)

	// Only the requests' own reads run in the page request's context.
	broken, cancel := context.WithCancel(r.Context())
	cancel()
	stream.r = r.WithContext(broken)
	refresh("failed read", 0, 0)
	if !maps.Equal(stream.cardKeys, sent) {
		t.Error("a failed read changed what the stream knows it sent")
	}
	if _, err := ts.srv.withReviewCards(stream.r, v, needsYou{Items: []needsYouRow{{Kind: "proposal", ID: proposal.ID}}}); err == nil {
		t.Error("Needs you took a failed read for a request without a card")
	}
	if _, err := ts.srv.readBotMessages(t.Context(), stream.r, v, garden.DefaultThreadID, 0, 0, 10); err == nil {
		t.Error("a message was read without the card whose read failed")
	}

	stream.r = r
	refresh("recovery", 0, 0)
	_, form := s.reviewPanel(t, "workflow-schedules", schedule)
	s.submitPanel(t, "workflow-schedules", schedule, "delete", form, 303)
	refresh("confirmed deletion", 1, 1)
	refresh("after it", 0, 0)
}

// refusedPanel posts a decision that is refused with a way back, and returns the panel it goes back to.
func (s *waitingCardSeeder) refusedPanel(t *testing.T, path, id, action, code string, form url.Values) string {
	t.Helper()
	form = maps.Clone(form)
	form.Set("once", s.once[path+"/"+id+"/"+action])
	form.Set("compact", "1")
	rec := call(t, anon(s.Handler), "POST", "/embed/form/"+path+"/"+id+"/"+action, form.Encode(), opaqueForm, s.proofCookie(t))
	to, err := url.Parse(rec.Header().Get("Location"))
	if err != nil || rec.Code != 303 || to.Query().Get("err") != code || to.Query().Has("decided") {
		t.Fatalf("%s/%s: status %d, err %q, want a refusal with %q", path, action, rec.Code, to.Query().Get("err"), code)
	}
	for _, name := range []string{"reason", "note", "scopeValue"} {
		if to.Query().Has(name) {
			t.Errorf("%s/%s: the address has the reader's %s", path, action, name)
		}
	}
	page := call(t, anon(s.Handler), "GET", to.RequestURI(), "", nil, s.proofCookie(t))
	if page.Code != 200 {
		t.Fatalf("the refused panel = %d", page.Code)
	}
	s.keepOnce(path, id, page.Body.String())
	return page.Body.String()
}

// A panel's narrowing that contradicts itself grants nothing: a target with no kind of scope, and one
// workflow, or a run of one, whose own box is off.
func TestBotCardNarrowingConflicts(t *testing.T) {
	t.Parallel()
	s := waitingCardServer(t)
	const path = "agent-tokens"
	seeds, hedges := s.Workflow(t, "Seeds"), s.Workflow(t, "Hedges")
	run := startRun(t, s.Handler, seeds, "Water the seeds")
	ask := func(scope string) string {
		return requestAgentToken(t, s.Handler, s.HostKey, `{`+scope+`,"actions":["input"],"ttl":"1h","reason":"Answer the garden runs"}`).ID
	}
	granted := func(id string) string {
		return s.SQL(t, `SELECT status || ' ' || coalesce(scope, '') || ' ' || coalesce(scope_value, '') FROM agent_approval_tokens WHERE id=$1`, id)
	}
	all, both := `"scope":"all"`, `"scope":"workflows","workflows":["`+seeds+`","`+hedges+`"]`
	for name, tc := range map[string]struct {
		asked string
		form  url.Values
		fix   url.Values
		want  string
	}{
		"a target with no kind": {all, url.Values{"scope": {""}, "scopeValue": {seeds}}, url.Values{"scope": {"workflow"}}, "workflow " + seeds},
		"a workflow that is off": {both, url.Values{"workflowsShown": {"1"}, "workflows": {hedges}, "scope": {"workflow"}, "scopeValue": {seeds}},
			url.Values{"workflows": {seeds, hedges}}, "workflow " + seeds},
		"a run of one that is off": {both, url.Values{"workflowsShown": {"1"}, "workflows": {hedges}, "scope": {"run"}, "scopeValue": {run}},
			url.Values{"workflows": {seeds}}, "run " + run},
		"a workflow with every box off": {both, url.Values{"workflowsShown": {"1"}, "scope": {"workflow"}, "scopeValue": {hedges}},
			url.Values{"workflows": {hedges}}, "workflow " + hedges},
	} {
		t.Run(name, func(t *testing.T) {
			id := ask(tc.asked)
			_, form := s.reviewPanel(t, path, id)
			form.Set("actionsShown", "1")
			form.Set("actions", "input")
			maps.Copy(form, tc.form)
			page := s.refusedPanel(t, path, id, "approve", "narrowing", form)
			if got := granted(id); got != "pending  " {
				t.Fatalf("after the conflict: %q", got)
			}
			for _, want := range []string{"Nothing was approved. Your choices and note were reset", `<details class="compact-more" open>`} {
				if !strings.Contains(page, want) {
					t.Errorf("the refused panel lacks %q", want)
				}
			}
			maps.Copy(form, tc.fix)
			s.submitPanel(t, path, id, "approve", form, 303)
			if got := granted(id); got != "approved "+tc.want {
				t.Errorf("granted %q, want %q", got, tc.want)
			}
		})
	}
	// Turning a request down grants nothing, so it takes no notice of the narrowing.
	id := ask(all)
	_, form := s.reviewPanel(t, path, id)
	form.Set("scopeValue", seeds)
	s.submitPanel(t, path, id, "deny", form, 303)
}

// A decline that is refused says that its reason is gone, with the empty field in sight.
func TestBotCardLongDeclineReason(t *testing.T) {
	t.Parallel()
	s := waitingCardServer(t)
	const path = "workflow-proposals"
	id := s.Card(t, "run", "short", "").ID
	page, form := s.reviewPanel(t, path, id)
	first := call(t, anon(s.Handler), "GET", page+"&compact=1", "", nil, s.proofCookie(t)).Body.String()
	s.keepOnce(path, id, first)
	if !strings.Contains(first, `<details class="compact-more">`) {
		t.Error("the note is open before any refusal")
	}
	form.Set("reason", strings.Repeat("水", 700)) // 2,100 bytes
	refused := s.refusedPanel(t, path, id, "reject", "decide_failed", form)
	for _, want := range []string{"Nothing was recorded. Any note you typed was not kept: enter it again.", `<details class="compact-more" open>`} {
		if !strings.Contains(refused, want) {
			t.Errorf("the refused panel lacks %q", want)
		}
	}
	if strings.Contains(refused, "水") {
		t.Error("the refused panel repeats the reason")
	}
	state := func() string {
		return s.SQL(t, `SELECT status || ' ' || length(coalesce(reject_reason, '')) FROM workflow_proposals WHERE id=$1`, id)
	}
	if got := state(); got != "pending 0" {
		t.Fatalf("after the refusal: %q", got)
	}
	form.Set("reason", strings.Repeat("水", 666))
	s.submitPanel(t, path, id, "reject", form, 303)
	if got := state(); got != "rejected 666" {
		t.Errorf("after the shorter reason: %q", got)
	}
}
