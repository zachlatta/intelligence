package web

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/devbox"
	"github.com/zachlatta/intelligence/internal/web/webtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

func rentalServer(t *testing.T, origin string) *testServer {
	d := dbtest.New(t)
	fake := devbox.NewFakeProvider("sample")
	rec := &devbox.Reconciler{DB: d.Owner, Providers: map[string]devbox.Provider{"sample": fake}}
	det := &devbox.Detector{DB: d.Owner, Reconciler: rec, ProviderName: "sample"}
	h := newServer(t, d, d.Owner, "test", func(c *Config) { c.PublicURL = origin; c.DevboxReconciler = rec; c.DevboxDetector = det })
	t.Cleanup(det.Wait)
	return h
}

func rental(t *testing.T, h *testServer) string {
	var id string
	err := h.d.Owner.QueryRow(t.Context(), `INSERT INTO devbox_proposals(account_id,provider,spec_json,hourly_usd,trigger_reason,repos,expires_at)
VALUES ($1,'sample','{"provider":"sample","location":"North","productId":"River","cpus":8,"ramGiB":32,"diskGB":600,"hourlyUsd":0.18}',0.18,'Build the index','[{"repo":"demo/library"}]',now()+interval '2 hours') RETURNING id::text`, h.acct.ID).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

type requestPanel struct {
	path   string
	fields url.Values
	html   string
}

func openRequest(t *testing.T, h *testServer, tool, id string, bots bool) requestPanel {
	t.Helper()
	_, key := mintMCP(t, h)
	var msg struct {
		Result struct {
			Meta                       map[string]map[string]string `json:"_meta"`
			Content, StructuredContent json.RawMessage
		}
	}
	mcpJSON(t, h, key, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+tool+`","arguments":{"id":"`+id+`"}}}`, &msg)
	res := msg.Result
	address := res.Meta["intelligence/review"]["embedURL"]
	var cookies []*http.Cookie
	if bots {
		r := httptest.NewRequest("GET", "/api/bots/stream", nil)
		r.AddCookie(h.cookie)
		w := httptest.NewRecorder()
		if _, ok := h.srv.signedIn(w, r); !ok {
			t.Fatal("no browser session")
		}
		card, ok, err := h.srv.hydrateOneMCPApp(r, h.acct, id, bot.MCPServerIntelligence, mcpReviewAppURI, tool, res.StructuredContent)
		if err != nil || !ok {
			t.Fatal("no chat card")
		}
		address = card.Meta["intelligence/review"]["embedURL"]
		res.StructuredContent = card.StructuredContent
		cookies = []*http.Cookie{proofCookieOf(w)}
	}
	u, err := url.Parse(address)
	if err != nil || u.Query().Get("token") == "" {
		t.Fatal("missing panel metadata")
	}
	visible := string(res.Content) + string(res.StructuredContent)
	for _, s := range []string{"embedURL", "/embed/", u.Query().Get("token"), "private-fixture-value"} {
		if strings.Contains(visible, s) {
			t.Fatal("private result exposed")
		}
	}
	page := call(t, anon(h), "GET", u.RequestURI(), "", nil, cookies...)
	body := page.Body.String()
	if page.Code != 200 || !strings.Contains(body, "<form") || strings.Contains(body, "private-fixture-value") || strings.Contains(body, "name=\"password\"") {
		t.Fatalf("expected decision form (%d)", page.Code)
	}
	return requestPanel{strings.Replace(u.Path, "/embed/", "/embed/form/", 1) + "/", url.Values{"token": {u.Query().Get("token")}, "version": {u.Query().Get("version")}}, body}
}

func (p requestPanel) post(t *testing.T, h *testServer, action string, want int) {
	t.Helper()
	var cookies []*http.Cookie
	for _, m := range onceRe.FindAllStringSubmatch(p.html, -1) {
		if m[1] == action {
			p.fields.Set("once", m[2])
			cookies = []*http.Cookie{proofCookieOf(call(t, anon(h), "GET", "/bots", "", nil, h.cookie))}
		}
	}
	w := call(t, anon(h), "POST", p.path+action, p.fields.Encode(), framedForm, cookies...)
	if w.Code >= 400 && (strings.Contains(w.Body.String(), p.fields.Get("token")) || strings.Contains(w.Body.String(), "private-fixture-value") || strings.Contains(w.Body.String(), "embedURL")) {
		t.Fatal("private data in refusal")
	}
	if w.Code == http.StatusSeeOther {
		// Refusals record the POST route. No event may include the
		// panel's GET address, the signature, or a catalog reference.
		panelPath := strings.TrimSuffix(strings.Replace(p.path, "/embed/form/", "/embed/", 1), "/")
		var leaked bool
		err := h.d.Owner.QueryRow(t.Context(), `SELECT EXISTS(SELECT 1 FROM audit_events e WHERE strpos(to_jsonb(e)::text,$1)>0 OR strpos(to_jsonb(e)::text,'private-fixture-value')>0 OR strpos(to_jsonb(e)::text,$2)>0 OR strpos(to_jsonb(e)::text,'?token=')>0 OR strpos(to_jsonb(e)::text,'embedURL')>0)`, p.fields.Get("token"), panelPath).Scan(&leaked)
		if err != nil || leaked {
			t.Fatal("private data in audit")
		}
	}
	if w.Code != want {
		t.Fatalf("%s got %d want %d", action, w.Code, want)
	}
}

func (p requestPanel) refuseForeign(t *testing.T, h *testServer, id, action string) {
	t.Helper()
	for _, header := range []string{"Authorization", workflow.AgentTokenHeader, workflow.BotTurnHeader, workflow.BotTurnKeyHeader, workflow.HostKeyHeader, runTokenHeader} {
		hdr := maps.Clone(framedForm)
		hdr[header] = "Bearer test-only"
		w := call(t, anon(h), "POST", p.path+action, p.fields.Encode(), hdr)
		if w.Code != 401 {
			t.Errorf("%s accepted (%d)", header, w.Code)
		}
	}
	var leaked bool
	if err := h.d.Owner.QueryRow(t.Context(), `SELECT EXISTS(SELECT 1 FROM audit_events WHERE strpos(summary::text,$1)>0 OR strpos(object_id,$1)>0)`, p.fields.Get("token")).Scan(&leaked); err != nil || leaked {
		t.Fatal("panel data in audit")
	}
	other := p
	other.path = strings.Replace(p.path, id, "11111111-2222-4333-8444-555555555555", 1)
	other.post(t, h, action, 401)
	other.path = "/embed/form/agent-tokens/" + id + "/"
	other.fields = url.Values{"token": {p.fields.Get("token")}, "version": {p.fields.Get("version")}}
	other.post(t, h, "approve", 401)
	other = p
	other.fields = maps.Clone(p.fields)
	other.fields.Set("version", "1")
	other.post(t, h, action, 401)
}

func TestOwnerReviewBrowser(t *testing.T) {
	t.Parallel()
	srv := httptest.NewUnstartedServer(nil)
	base := "http://" + srv.Listener.Addr().String()
	h := rentalServer(t, base)
	srv.Config.Handler = anon(h)
	srv.Start()
	t.Cleanup(srv.Close)
	_, key := mintMCP(t, h)
	access := webtest.SeedRunAccess(t, h, h.d)
	var wf string
	if err := h.d.Owner.QueryRow(t.Context(), "SELECT workflow_id::text FROM workflow_runs WHERE id=$1", access.Live).Scan(&wf); err != nil {
		t.Fatal(err)
	}
	combined := func(name string) string {
		id := hostReview(t, h, wf, name)
		f := machineFixture{h, h.d, wf, map[string]string{"Authorization": "Bearer " + keyOf(t, h, "host-1")}}
		f.ask(t, id, `{"provider":"claude","model":"claude-opus-5-5"}`)
		return id
	}
	cases := []string{
		h.cookie.Name, h.cookie.Value, rental(t, h), pendingInput(t, h), hostReview(t, h, wf, "Lunch"), access.PDWApproval,
		"standing_input", pendingInput(t, h), pendingInput(t, h),
		"run_access", access.ProxyApproval, access.PDWApproval,
		"schedule", combined("News"), combined("Summary"),
		"devbox", rental(t, h), rental(t, h),
	}
	runner := webtest.PlaywrightRunner{Require: webtest.BrowserRequired(os.Getenv(webtest.BrowserEnv))}
	skipped, out, err := runner.Run(t.Context(), "testdata/owner_review.py", append([]string{base, key}, cases...)...)
	if skipped {
		t.Skip(out)
	}
	if err != nil {
		t.Fatalf("review browser failed: %s", out)
	}
}

func TestRentalCard(t *testing.T) {
	t.Parallel()
	h := rentalServer(t, "https://example.test")
	id := rental(t, h)
	p := openRequest(t, h, "show_devbox", id, false)
	before, _, found := strings.Cut(p.html, `data-action="approve"`)
	if !found || !strings.Contains(before, "If the provider will not sell it now, it is ordered again by itself for 3 hours, within the same limits.") {
		t.Fatal("missing automatic reorder notice before Approve")
	}
	for _, want := range []string{"sample", "River", "North", "0.18", "demo/library", "Build the index", "Expires", "max=\"60\"", "max=\"480\"", "max=\"2.5\""} {
		if !strings.Contains(p.html, want) {
			t.Errorf("missing %s", want)
		}
	}
	p.refuseForeign(t, h, id, "deny")
	for k, v := range map[string]string{"idle": "61", "lifetime": "481", "cap": "2.51"} {
		p.fields.Set(k, v)
		p.post(t, h, "approve", 409)
		p.fields.Del(k)
	}
	if _, err := h.d.Owner.Exec(t.Context(), "UPDATE devbox_proposals SET trigger_reason='Other work' WHERE id=$1", id); err != nil {
		t.Fatal(err)
	}
	p.post(t, h, "deny", 409)
	p.post(t, h, "approve", 409)
	p = openRequest(t, h, "show_devbox", id, false)
	p.fields.Set("idle", "25")
	p.fields.Set("lifetime", "90")
	p.fields.Set("cap", "1.5")
	p.post(t, h, "approve", 303)
	p.post(t, h, "approve", 409)
	var ok bool
	if err := h.d.Owner.QueryRow(t.Context(), `SELECT status='approved' AND idle_timeout_min=25 AND hard_lifetime_min=90 AND spend_cap_usd=1.5 FROM devbox_proposals WHERE id=$1`, id).Scan(&ok); err != nil || !ok {
		t.Fatal("limits not applied")
	}
	h.srv.devboxDet.Wait()
	id = rental(t, h)
	p = openRequest(t, h, "show_devbox", id, true)
	p.post(t, h, "deny", 303)
	p.post(t, h, "deny", 403)
	id = rental(t, h)
	p = openRequest(t, h, "show_devbox", id, false)
	if _, err := h.d.Owner.Exec(t.Context(), "UPDATE devbox_proposals SET expires_at=now() WHERE id=$1", id); err != nil {
		t.Fatal(err)
	}
	p.post(t, h, "deny", 409)
	p.post(t, h, "approve", 409)
	assertSurfaces(t, h, "devbox")
	code, res := sqlPost(t, h, q(`SELECT summary->>'via' FROM audit_events WHERE action IN ('devbox_proposal.approve','devbox_proposal.deny') AND result='done' ORDER BY action`))
	if code != 200 || len(res.Rows) != 2 || res.Rows[0][0] != "mcp_card" || res.Rows[1][0] != "bots_chat" {
		t.Fatal("missing rental surfaces")
	}
}
