package web

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

var embedTokenAttrRe = regexp.MustCompile(`data-token="([^"]*)"`)

func dbServerWithPublicURL(t *testing.T, publicURL string, opts ...func(*Config)) (http.Handler, dbtest.DB) {
	t.Helper()
	d := dbtest.New(t)
	return newServer(t, d, d.Owner, "test", func(cfg *Config) {
		cfg.PublicURL = publicURL
		for _, opt := range opts {
			opt(cfg)
		}
	}), d
}

func extractEmbedToken(t *testing.T, rawURL string) string {
	t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatalf("parse embedURL %q: %v", rawURL, err)
	}
	tok := u.Query().Get("token")
	if tok == "" {
		t.Fatalf("embedURL %q missing token query param", rawURL)
	}
	return tok
}

func TestMCPAppsFrameDomainsFollowsPublicURL(t *testing.T) {
	t.Parallel()
	h, _ := dbServerWithPublicURL(t, "https://intel.example.test/subpath/")
	_, token := mintMCP(t, h)

	var list struct {
		Result struct {
			Resources []struct {
				URI  string `json:"uri"`
				Meta struct {
					UI struct {
						CSP map[string][]string `json:"csp"`
					} `json:"ui"`
				} `json:"_meta"`
			} `json:"resources"`
		} `json:"result"`
	}
	mcpJSON(t, h, token, `{"jsonrpc":"2.0","id":1,"method":"resources/list"}`, &list)
	if len(list.Result.Resources) != 1 {
		t.Fatalf("resources = %+v", list.Result.Resources)
	}
	csp := list.Result.Resources[0].Meta.UI.CSP
	if got := csp["frameDomains"]; len(got) != 1 || got[0] != "https://intel.example.test" {
		t.Errorf("list frameDomains = %v, want [https://intel.example.test]", got)
	}
	for _, key := range []string{"connectDomains", "resourceDomains", "baseUriDomains"} {
		if len(csp[key]) != 0 {
			t.Errorf("list csp.%s = %v, want empty", key, csp[key])
		}
	}

	var read struct {
		Result struct {
			Contents []struct {
				Text string `json:"text"`
				Meta struct {
					UI struct {
						CSP map[string][]string `json:"csp"`
					} `json:"ui"`
				} `json:"_meta"`
			} `json:"contents"`
		} `json:"result"`
	}
	mcpJSON(t, h, token, `{"jsonrpc":"2.0","id":2,"method":"resources/read","params":{"uri":"ui://intelligence/review"}}`, &read)
	if len(read.Result.Contents) != 1 {
		t.Fatalf("contents = %+v", read.Result.Contents)
	}
	c := read.Result.Contents[0]
	if got := c.Meta.UI.CSP["frameDomains"]; len(got) != 1 || got[0] != "https://intel.example.test" {
		t.Errorf("read frameDomains = %v, want [https://intel.example.test]", got)
	}
	if !strings.Contains(c.Text, `data-embed-origin="https://intel.example.test"`) {
		t.Errorf("read HTML missing data-embed-origin")
	}
	checkMCPAppHTML(t, c.Text)
}

func TestMCPEmbedPresignedApprovalFlowAndSecurityBoundary(t *testing.T) {
	t.Parallel()
	var clockMu sync.Mutex
	now := time.Now().UTC().Add(time.Second)
	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		defer clockMu.Unlock()
		now = now.Add(d)
	}

	h, d := dbServerWithPublicURL(t, "https://intel.example.test", func(cfg *Config) {
		cfg.Now = getNow
		cfg.EmbedTokenTTL = 2 * time.Hour
	})
	// The clock starts once there is an account, however long the test waited for its database: a
	// link signed before the account's password was set has expired.
	advance(time.Since(now) + time.Second)
	host := sendReport(t, h, wfReport())
	wf := fixedWorkflow(t, h)
	_, mcpToken := mintMCP(t, h)

	// Queue proposals via MCP: each returns a presigned embedURL under PUBLIC_URL.
	propose := func(summary string) (string, string) {
		got := mcpOK(t, h, mcpToken, "propose_mutation", map[string]any{
			"operation":  "run",
			"workflowId": wf,
			"input":      "Ship " + summary,
			"summary":    summary,
		})
		var res struct {
			ID       string `json:"id"`
			EmbedURL string `json:"embedURL"`
		}
		if err := json.Unmarshal([]byte(got), &res); err != nil || res.ID == "" {
			t.Fatalf("propose %s: %s %v", summary, got, err)
		}
		wantPrefix := "https://intel.example.test/embed/workflow-proposals/" + res.ID + "?token="
		if !strings.HasPrefix(res.EmbedURL, wantPrefix) {
			t.Fatalf("propose %s embedURL = %q, want prefix %q", summary, res.EmbedURL, wantPrefix)
		}
		return res.ID, extractEmbedToken(t, res.EmbedURL)
	}
	propApprove, tokApprove := propose("First task")
	propReject, tokReject := propose("Second task")
	propExpire, tokExpire := propose("Expiring task")

	// workflow_prefill on a proposal also returns a presigned embedURL.
	prefillGot := mcpOK(t, h, mcpToken, "workflow_prefill", map[string]any{
		"target": propApprove, "recommend": "approve", "note": "Looks good",
	})
	var prefillRes struct {
		Target     string `json:"target"`
		ProposalID string `json:"proposalId"`
		EmbedURL   string `json:"embedURL"`
	}
	if err := json.Unmarshal([]byte(prefillGot), &prefillRes); err != nil || prefillRes.Target != "proposal" {
		t.Fatalf("prefill result: %s %v", prefillGot, err)
	}
	if !strings.HasPrefix(prefillRes.EmbedURL, "https://intel.example.test/embed/workflow-proposals/"+propApprove+"?token=") {
		t.Errorf("prefill embedURL = %q", prefillRes.EmbedURL)
	}

	// Without PUBLIC_URL, propose_mutation omits embedURL.
	hNoPublic, _ := dbServer(t)
	sendReport(t, hNoPublic, wfReport())
	wfNoPublic := fixedWorkflow(t, hNoPublic)
	_, mcpTokenNoPublic := mintMCP(t, hNoPublic)
	noPublicGot := mcpOK(t, hNoPublic, mcpTokenNoPublic, "propose_mutation", map[string]any{
		"operation": "run", "workflowId": wfNoPublic, "input": "No public", "summary": "No public",
	})
	if strings.Contains(noPublicGot, "embedURL") {
		t.Errorf("propose_mutation without PUBLIC_URL returned embedURL: %s", noPublicGot)
	}

	// 1. An MCP bearer token is refused on every /embed/ route, even with same-origin headers.
	for _, tc := range []struct{ method, path, body string }{
		{"GET", "/embed/workflow-proposals/" + propApprove + "?token=" + tokApprove, ""},
		{"POST", "/embed/api/workflow-proposals/" + propApprove + "/approve", `{}`},
		{"POST", "/embed/api/workflow-proposals/" + propApprove + "/reject", `{}`},
	} {
		r := call(t, anon(h), tc.method, tc.path, tc.body, map[string]string{
			"Authorization":  "Bearer " + mcpToken,
			"Sec-Fetch-Site": "same-origin",
			"X-Embed-Token":  tokApprove,
		})
		if r.Code != http.StatusUnauthorized {
			t.Errorf("%s %s with MCP bearer token = %d %s, want 401", tc.method, tc.path, r.Code, r.Body)
		}
	}

	// 2. Missing, malformed, tampered, or cross-proposal token on GET renders invalid state with no data or token.
	tampered := tokApprove[:len(tokApprove)-2] + "A" + tokApprove[len(tokApprove)-1:]
	if tampered == tokApprove {
		tampered = tokApprove[:len(tokApprove)-2] + "B" + tokApprove[len(tokApprove)-1:]
	}
	for name, path := range map[string]string{
		"missing":        "/embed/workflow-proposals/" + propApprove,
		"malformed":      "/embed/workflow-proposals/" + propApprove + "?token=not-a-token",
		"tampered":       "/embed/workflow-proposals/" + propApprove + "?token=" + tampered,
		"other proposal": "/embed/workflow-proposals/" + propApprove + "?token=" + tokReject,
	} {
		page := call(t, anon(h), "GET", path, "", nil)
		body := page.Body.String()
		if page.Code != http.StatusOK {
			t.Fatalf("%s GET = %d %s", name, page.Code, body)
		}
		if !strings.Contains(body, `data-state="invalid"`) {
			t.Errorf("%s GET not invalid: %s", name, body)
		}
		if strings.Contains(body, "First task") || strings.Contains(body, "Ship First task") {
			t.Errorf("%s GET leaked proposal substance", name)
		}
		if m := embedTokenAttrRe.FindStringSubmatch(body); len(m) == 2 && m[1] != "" {
			t.Errorf("%s GET leaked data-token=%q", name, m[1])
		}
		if len(page.Result().Cookies()) != 0 {
			t.Errorf("%s GET set cookies: %+v", name, page.Result().Cookies())
		}
		if page.Header().Get("X-Frame-Options") != "" {
			t.Errorf("embed page sets X-Frame-Options=%q", page.Header().Get("X-Frame-Options"))
		}
	}

	// 3. Main browser session cookie (SameSite=Lax) alone is NOT accepted on /embed/ routes.
	mainCookie := signInAs(t, h)
	withMainCookie := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.AddCookie(mainCookie)
		anon(h).ServeHTTP(w, r)
	})
	if r := call(t, withMainCookie, "POST", "/embed/api/workflow-proposals/"+propApprove+"/approve", `{}`, sameOriginFetch); r.Code != http.StatusUnauthorized {
		t.Errorf("main browser cookie accepted on embed approve: %d %s", r.Code, r.Body)
	}

	// 4. Presigned embed token is NOT accepted on main Intelligence routes.
	if r := call(t, anon(h), "POST", "/api/workflow-proposals/"+propApprove+"/approve", `{}`, map[string]string{
		"Sec-Fetch-Site": "same-origin",
		"X-Embed-Token":  tokApprove,
	}); r.Code != http.StatusUnauthorized {
		t.Errorf("embed token accepted on main approve API: %d %s", r.Code, r.Body)
	}
	if r := call(t, anon(h), "POST", "/api/sql", `{"query":"SELECT 1"}`, map[string]string{
		"Sec-Fetch-Site": "same-origin",
		"X-Embed-Token":  tokApprove,
		"Authorization":  "Bearer " + tokApprove,
	}); r.Code != http.StatusUnauthorized {
		t.Errorf("embed token accepted on /api/sql: %d %s", r.Code, r.Body)
	}

	// 5. Valid presigned GET renders proposal substance and single-click approve/reject with NO login and NO cookies.
	page1 := call(t, anon(h), "GET", "/embed/workflow-proposals/"+propApprove+"?token="+url.QueryEscape(tokApprove)+"&revision=1&theme=dark", "", nil)
	body1 := page1.Body.String()
	if page1.Code != http.StatusOK || !strings.Contains(body1, `data-state="ready"`) || !strings.Contains(body1, `data-theme="dark"`) {
		t.Fatalf("presigned embed page = %d %s", page1.Code, body1)
	}
	if len(page1.Result().Cookies()) != 0 {
		t.Errorf("presigned embed page set cookies: %+v", page1.Result().Cookies())
	}
	for _, want := range []string{
		"Run proposal",
		"First task",
		"Ship First task",
		`id="approve-form"`,
		`data-action="approve"`,
		`id="reject-form"`,
		`data-action="reject"`,
		`id="reject-reason"`,
	} {
		if !strings.Contains(body1, want) {
			t.Errorf("presigned run embed page missing %q", want)
		}
	}
	for _, unwanted := range []string{
		`id="signin-form"`,
		`class="signout-form"`,
		`data-action="signin"`,
		`data-action="signout"`,
	} {
		if strings.Contains(body1, unwanted) {
			t.Errorf("presigned embed page still has login/logout element %q", unwanted)
		}
	}

	// An edit proposal renders what changes inside the trusted embed page too.
	updatedDef := workflow.Starting
	updatedDef.Host = "host-1"
	updatedDef.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	updatedDef.Steps = append([]workflow.Step(nil), workflow.Starting.Steps...)
	updatedDef.Steps[0].Title = "Build and verify"
	editGot := mcpOK(t, h, mcpToken, "propose_mutation", map[string]any{
		"operation":   "update",
		"workflowId":  wf,
		"baseVersion": 1,
		"summary":     "Rename first step",
		"workflow": map[string]any{
			"name":        "Fixed workflow renamed",
			"description": "Updated description",
			"definition":  updatedDef,
		},
	})
	var editProp struct {
		ID       string `json:"id"`
		EmbedURL string `json:"embedURL"`
	}
	if err := json.Unmarshal([]byte(editGot), &editProp); err != nil || editProp.ID == "" || editProp.EmbedURL == "" {
		t.Fatalf("edit propose: %s %v", editGot, err)
	}
	editTok := extractEmbedToken(t, editProp.EmbedURL)
	editPage := call(t, anon(h), "GET", "/embed/workflow-proposals/"+editProp.ID+"?token="+url.QueryEscape(editTok), "", nil)
	editBody := editPage.Body.String()
	for _, want := range []string{"Workflow change proposal", "Fixed workflow renamed", "Rename first step", "Workflow name", "Description"} {
		if !strings.Contains(editBody, want) {
			t.Errorf("presigned update embed page missing %q", want)
		}
	}

	// 6. Missing, wrong, tampered, other-proposal tokens return 401; cross-site returns 403.
	for name, tc := range map[string]struct {
		headers map[string]string
		want    int
	}{
		"missing token":  {map[string]string{"Sec-Fetch-Site": "same-origin"}, http.StatusUnauthorized},
		"wrong token":    {map[string]string{"Sec-Fetch-Site": "same-origin", "X-Embed-Token": "wrong"}, http.StatusUnauthorized},
		"tampered token": {map[string]string{"Sec-Fetch-Site": "same-origin", "X-Embed-Token": tampered}, http.StatusUnauthorized},
		"other proposal": {map[string]string{"Sec-Fetch-Site": "same-origin", "X-Embed-Token": tokReject}, http.StatusUnauthorized},
		"cross-site":     {map[string]string{"Origin": "null", "Sec-Fetch-Site": "cross-site", "X-Embed-Token": tokApprove}, http.StatusForbidden},
	} {
		r := call(t, anon(h), "POST", "/embed/api/workflow-proposals/"+propApprove+"/approve", `{}`, tc.headers)
		if r.Code != tc.want {
			t.Errorf("%s: %d %s, want %d", name, r.Code, r.Body, tc.want)
		}
	}

	// 7. Valid same-origin approve with matching presigned token succeeds without cookies and starts the run.
	appRes := call(t, anon(h), "POST", "/embed/api/workflow-proposals/"+propApprove+"/approve", `{"revision":1}`, map[string]string{
		"Sec-Fetch-Site": "same-origin",
		"X-Embed-Token":  tokApprove,
	})
	if appRes.Code != http.StatusOK {
		t.Fatalf("embed approve = %d %s", appRes.Code, appRes.Body)
	}
	if len(appRes.Result().Cookies()) != 0 {
		t.Errorf("embed approve set cookies: %+v", appRes.Result().Cookies())
	}
	succeed(t, host, host.command(), `{"workspaceId":"w-embed","agentId":"orch-embed"}`)

	var status string
	if err := d.Owner.QueryRow(t.Context(), "SELECT status FROM workflow_proposals WHERE id=$1", propApprove).Scan(&status); err != nil || status != "applied" {
		t.Fatalf("approved proposal status = %q %v", status, err)
	}

	// 8. Valid same-origin reject with reason succeeds without cookies.
	rejRes := call(t, anon(h), "POST", "/embed/api/workflow-proposals/"+propReject+"/reject", `{"revision":1,"reason":"not now"}`, map[string]string{
		"Sec-Fetch-Site": "same-origin",
		"X-Embed-Token":  tokReject,
	})
	if rejRes.Code != http.StatusOK {
		t.Fatalf("embed reject = %d %s", rejRes.Code, rejRes.Body)
	}
	if err := d.Owner.QueryRow(t.Context(), "SELECT status FROM workflow_proposals WHERE id=$1", propReject).Scan(&status); err != nil || status != "rejected" {
		t.Fatalf("rejected proposal status = %q %v", status, err)
	}

	// 9. Expired token renders expired state gracefully on GET and returns 401 on POST.
	advance(3 * time.Hour)
	expPage := call(t, anon(h), "GET", "/embed/workflow-proposals/"+propExpire+"?token="+url.QueryEscape(tokExpire), "", nil)
	if expPage.Code != http.StatusOK || !strings.Contains(expPage.Body.String(), `data-state="expired"`) {
		t.Fatalf("expired embed page = %d %s", expPage.Code, expPage.Body)
	}
	if strings.Contains(expPage.Body.String(), "Expiring task") {
		t.Errorf("expired embed page leaked proposal substance")
	}
	if r := call(t, anon(h), "POST", "/embed/api/workflow-proposals/"+propExpire+"/approve", `{}`, map[string]string{
		"Sec-Fetch-Site": "same-origin",
		"X-Embed-Token":  tokExpire,
	}); r.Code != http.StatusUnauthorized {
		t.Errorf("expired token approve = %d %s, want 401", r.Code, r.Body)
	}

	// 10. Password change invalidates previously minted presigned embed tokens.
	propPw, tokPw := propose("Password rotation task")
	advance(10 * time.Millisecond)
	newPass := testPassword + "-rotated"
	pwRes := call(t, withMainCookie, "PUT", "/api/account/password", `{"current":"`+testPassword+`","password":"`+newPass+`"}`, sameOriginFetch)
	if pwRes.Code != http.StatusNoContent {
		t.Fatalf("change password = %d %s", pwRes.Code, pwRes.Body)
	}
	pwPage := call(t, anon(h), "GET", "/embed/workflow-proposals/"+propPw+"?token="+url.QueryEscape(tokPw), "", nil)
	if pwPage.Code != http.StatusOK || !strings.Contains(pwPage.Body.String(), `data-state="expired"`) {
		t.Fatalf("post-password-change embed page = %d %s", pwPage.Code, pwPage.Body)
	}
	if r := call(t, anon(h), "POST", "/embed/api/workflow-proposals/"+propPw+"/approve", `{}`, map[string]string{
		"Sec-Fetch-Site": "same-origin",
		"X-Embed-Token":  tokPw,
	}); r.Code != http.StatusUnauthorized {
		t.Errorf("post-password-change token approve = %d %s, want 401", r.Code, r.Body)
	}
}

func TestMCPEmbedPresignedFormFlowAndSecurityBoundary(t *testing.T) {
	t.Parallel()
	h, d := dbServerWithPublicURL(t, "https://intel.example.test")
	host := sendReport(t, h, wfReport())
	wf := fixedWorkflow(t, h)
	_, mcpToken := mintMCP(t, h)

	propose := func(summary string) (string, string) {
		got := mcpOK(t, h, mcpToken, "propose_mutation", map[string]any{
			"operation":  "run",
			"workflowId": wf,
			"input":      "Ship " + summary,
			"summary":    summary,
		})
		var res struct {
			ID       string `json:"id"`
			EmbedURL string `json:"embedURL"`
		}
		if err := json.Unmarshal([]byte(got), &res); err != nil || res.ID == "" || res.EmbedURL == "" {
			t.Fatalf("propose %s: %s %v", summary, got, err)
		}
		return res.ID, extractEmbedToken(t, res.EmbedURL)
	}
	propApprove, tokApprove := propose("Opaque approve")
	propReject, tokReject := propose("Opaque reject")

	opaqueFormHeaders := map[string]string{
		"Content-Type":   "application/x-www-form-urlencoded",
		"Origin":         "null",
		"Sec-Fetch-Site": "cross-site",
		"Sec-Fetch-Mode": "navigate",
		"Sec-Fetch-Dest": "iframe",
	}

	// 1. Bearer tokens are refused on every /embed/form/ route.
	for _, path := range []string{
		"/embed/form/workflow-proposals/" + propApprove + "/approve",
		"/embed/form/workflow-proposals/" + propApprove + "/reject",
	} {
		hdrs := map[string]string{
			"Authorization":  "Bearer " + mcpToken,
			"Content-Type":   "application/x-www-form-urlencoded",
			"Origin":         "null",
			"Sec-Fetch-Site": "cross-site",
			"Sec-Fetch-Mode": "navigate",
			"Sec-Fetch-Dest": "iframe",
		}
		if r := call(t, anon(h), "POST", path, "token="+url.QueryEscape(tokApprove), hdrs); r.Code != http.StatusUnauthorized {
			t.Errorf("POST %s with bearer = %d %s, want 401", path, r.Code, r.Body)
		}
	}

	// 2. Named cross-site origin, non-navigate fetch mode, and non-form content type are refused (403).
	for name, hdrs := range map[string]map[string]string{
		"evil origin": {
			"Content-Type":   "application/x-www-form-urlencoded",
			"Origin":         "https://evil.example",
			"Sec-Fetch-Site": "cross-site",
			"Sec-Fetch-Mode": "navigate",
			"Sec-Fetch-Dest": "iframe",
		},
		"cors fetch from null": {
			"Content-Type":   "application/x-www-form-urlencoded",
			"Origin":         "null",
			"Sec-Fetch-Site": "cross-site",
			"Sec-Fetch-Mode": "cors",
			"Sec-Fetch-Dest": "empty",
		},
		"json content type": {
			"Content-Type":   "application/json",
			"Origin":         "null",
			"Sec-Fetch-Site": "cross-site",
			"Sec-Fetch-Mode": "navigate",
			"Sec-Fetch-Dest": "iframe",
		},
	} {
		if r := call(t, anon(h), "POST", "/embed/form/workflow-proposals/"+propApprove+"/approve", "token="+url.QueryEscape(tokApprove), hdrs); r.Code != http.StatusForbidden {
			t.Errorf("form approve (%s) = %d %s, want 403", name, r.Code, r.Body)
		}
	}

	// 3. Main browser cookie without a valid presigned token is NOT accepted on /embed/form/ routes.
	mainCookie := signInAs(t, h)
	withMainCookie := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.AddCookie(mainCookie)
		anon(h).ServeHTTP(w, r)
	})
	if r := call(t, withMainCookie, "POST", "/embed/form/workflow-proposals/"+propApprove+"/approve", "token=bad", opaqueFormHeaders); r.Code != http.StatusUnauthorized {
		t.Errorf("main cookie on embed form approve = %d %s, want 401", r.Code, r.Body)
	}

	// 4. Missing, wrong, and cross-proposal tokens are refused (401) on opaque form decide.
	for name, tok := range map[string]string{
		"missing":        "",
		"wrong":          "bad",
		"other proposal": tokReject,
	} {
		r := call(t, anon(h), "POST", "/embed/form/workflow-proposals/"+propApprove+"/approve", "token="+url.QueryEscape(tok), opaqueFormHeaders)
		if r.Code != http.StatusUnauthorized {
			t.Errorf("opaque form approve (%s token) = %d %s, want 401", name, r.Code, r.Body)
		}
	}

	// 5. Valid opaque-origin form approve with matching presigned token succeeds without cookies and redirects with decided=approve.
	appRes := call(t, anon(h), "POST", "/embed/form/workflow-proposals/"+propApprove+"/approve", "token="+url.QueryEscape(tokApprove)+"&revision=1&theme=dark", opaqueFormHeaders)
	if appRes.Code != http.StatusSeeOther {
		t.Fatalf("opaque form approve = %d %s, want 303", appRes.Code, appRes.Body)
	}
	if len(appRes.Result().Cookies()) != 0 {
		t.Errorf("opaque form approve set cookies: %+v", appRes.Result().Cookies())
	}
	loc := appRes.Header().Get("Location")
	locURL, err := url.Parse(loc)
	if err != nil || locURL.Path != "/embed/workflow-proposals/"+propApprove || locURL.Query().Get("decided") != "approve" || locURL.Query().Get("theme") != "dark" || locURL.Query().Get("token") != tokApprove {
		t.Errorf("approve redirect = %q", loc)
	}
	succeed(t, host, host.command(), `{"workspaceId":"w-opaque","agentId":"orch-opaque"}`)
	var status string
	if err := d.Owner.QueryRow(t.Context(), "SELECT status FROM workflow_proposals WHERE id=$1", propApprove).Scan(&status); err != nil || status != "applied" {
		t.Fatalf("approved proposal status = %q %v", status, err)
	}
	// Redirected page reflects data-decided="approve" only once settled.
	afterApp := call(t, anon(h), "GET", loc, "", nil)
	if !strings.Contains(afterApp.Body.String(), `data-decided="approve"`) {
		t.Errorf("settled page missing data-decided=approve: %s", afterApp.Body)
	}
	// Spoofing ?decided=approve on a still-pending proposal must NOT emit data-decided.
	spoofPending := call(t, anon(h), "GET", "/embed/workflow-proposals/"+propReject+"?token="+url.QueryEscape(tokReject)+"&decided=approve", "", nil)
	if strings.Contains(spoofPending.Body.String(), `data-decided="approve"`) {
		t.Errorf("pending proposal emitted spoofed data-decided")
	}

	// 6. Valid opaque-origin form reject with reason succeeds without cookies and redirects with decided=reject.
	rejRes := call(t, anon(h), "POST", "/embed/form/workflow-proposals/"+propReject+"/reject", "token="+url.QueryEscape(tokReject)+"&revision=1&reason=not+ready", opaqueFormHeaders)
	if rejRes.Code != http.StatusSeeOther {
		t.Fatalf("opaque form reject = %d %s, want 303", rejRes.Code, rejRes.Body)
	}
	if err := d.Owner.QueryRow(t.Context(), "SELECT status FROM workflow_proposals WHERE id=$1", propReject).Scan(&status); err != nil || status != "rejected" {
		t.Fatalf("rejected proposal status = %q %v", status, err)
	}
}

// TestMCPEmbedApprovalBrowser runs testdata/mcp_embed_browser.py in headless Chromium:
// an MCP Apps host (like T3 Code v0.1.14+) renders ui://intelligence/review with frame-src
// from _meta.ui.csp.frameDomains, loads the presigned framed Intelligence panel without any
// login or cookies, approves a proposal inline, and watches the card turn Approved.
// Skipped unless MCP_APP_BROWSER_OUT is set.
func TestMCPEmbedApprovalBrowser(t *testing.T) {
	t.Parallel()
	out := os.Getenv("MCP_APP_BROWSER_OUT")
	if out == "" {
		t.Skip("MCP_APP_BROWSER_OUT not set")
	}
	if _, err := exec.LookPath("uv"); err != nil {
		t.Skip("uv not available")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	baseURL := "http://" + ln.Addr().String()
	h, d := dbServerWithPublicURL(t, baseURL, func(c *Config) { c.SecretBox = testSecretBox(t) })
	srv := &httptest.Server{Listener: ln, Config: &http.Server{Handler: anon(h)}}
	srv.Start()
	t.Cleanup(srv.Close)

	sendReport(t, h, wfReport())
	def := workflow.Starting
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	rec := call(t, h, http.MethodPost, "/api/workflows", wfBody(t, "Reports app task", def), sameOriginFetch)
	var wf struct{ ID string }
	if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &wf) != nil {
		t.Fatalf("workflow: %d %s", rec.Code, rec.Body)
	}
	_, token := mintMCP(t, h)
	propose := func(summary, input string, slots ...map[string]string) (string, string) {
		var p struct {
			ID       string `json:"id"`
			EmbedURL string `json:"embedURL"`
		}
		body := map[string]any{
			"operation": "run", "workflowId": wf.ID, "summary": summary, "input": input,
		}
		if len(slots) > 0 {
			body["secretSlots"] = slots
		}
		if err := json.Unmarshal([]byte(mcpOK(t, h, token, "propose_mutation", body)), &p); err != nil {
			t.Fatal(err)
		}
		return p.ID, p.EmbedURL
	}
	propSameOrigin, embedSameOrigin := propose(
		"Ship the release notes for 4.2",
		"Write the 4.2 release notes from the merged changes since 4.1.\n\nKeep each entry to one line and group them by area.",
	)
	propNestedApprove, embedNestedApprove := propose(
		"Nested sandbox inline approve",
		"Verify opaque-origin nested sandbox approval works without allow-same-origin or cookies.",
	)
	propDirectReject, embedDirectReject := propose(
		"Direct html_render inline reject",
		"Verify direct presigned /embed/workflow-proposals/{id} panel works in T3 html_render without MCP.",
		map[string]string{"name": "Garden", "purpose": "Read the forecast"},
	)
	mcpOK(t, h, token, "workflow_prefill", map[string]any{
		"target": propSameOrigin, "recommend": "approve",
		"note": "Small and self-contained; ready to approve inline.",
	})

	var actions []map[string]string
	for _, action := range scheduleActions {
		decisions := []string{"approve", "reject"}
		if action == "run" {
			decisions = append(decisions, "overlap")
		}
		for _, decision := range decisions {
			spec := map[string]any{"workflowId": wf.ID, "name": "Orchard " + action + " " + decision, "input": "Water the trees.\nCheck the last tree.", "every": "3h", "paused": action == "resume"}
			code, _, id := createSchedule(t, h, sameOriginFetch, proposalJSON(t, spec))
			if code != 201 {
				t.Fatal(code)
			}
			if decision == "overlap" {
				if r := call(t, h, "POST", "/api/workflow-schedules/"+id+"/run", "{}", sameOriginFetch); r.Code != 201 {
					t.Fatal(r.Body)
				}
			}
			var p proposedAnswer
			decodeBotBody(t, []byte(mcpOK(t, h, token, "propose_mutation", map[string]any{"operation": "schedule_" + action, "summary": "Adjust watering", "scheduleId": id, "proposedBy": "Garden helper", "reason": "New forecast"})), &p)
			actions = append(actions, map[string]string{"action": action, "decision": decision, "id": p.ID})
		}
	}
	cases, _ := json.Marshal(actions)
	cmd := exec.CommandContext(t.Context(), "uv", "run", "--with", "playwright", "python",
		filepath.Join("testdata", "mcp_embed_browser.py"),
		baseURL, token, propSameOrigin, embedSameOrigin, propNestedApprove, embedNestedApprove, propDirectReject, embedDirectReject, out, string(cases), testPassword)
	cmd.Env = os.Environ()
	b, err := cmd.CombinedOutput()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 77 {
			t.Skipf("playwright/chromium unavailable: %s", strings.TrimSpace(string(b)))
		}
		t.Fatalf("MCP embed browser check failed: %v\n%s", err, b)
	}
	for _, c := range actions {
		if c["decision"] == "overlap" {
			if got := needsValue[string](t, d, `SELECT count(*)::text FROM workflow_runs r JOIN workflow_proposals p ON p.object_id=r.schedule_id::text WHERE p.id=$1 AND p.started_run_id IS NULL`, c["id"]); got != "1" {
				t.Errorf("overlap run count %s", got)
			}
		}

		if got := needsValue[string](t, d, "SELECT status FROM workflow_proposals WHERE id=$1", c["id"]); got != map[string]string{"approve": "applied", "reject": "rejected", "overlap": "pending"}[c["decision"]] {
			t.Errorf("%s %s: %s", c["action"], c["decision"], got)
		}
	}
	for _, want := range []struct{ id, status string }{
		{propSameOrigin, "applied"},
		{propNestedApprove, "applied"},
		{propDirectReject, "rejected"},
	} {
		var status string
		if err := d.Owner.QueryRow(t.Context(), "SELECT status FROM workflow_proposals WHERE id=$1", want.id).Scan(&status); err != nil || status != want.status {
			t.Fatalf("proposal %s status = %q %v, want %q", want.id, status, err, want.status)
		}
	}
}

// TestMCPCreationCardsBrowser renders the card of a new routine and of a new model group in headless Chromium, each
// from what propose_mutation and show_proposal answer, against this server's own MCP and database, and approves in it.
func TestMCPCreationCardsBrowser(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("uv"); err != nil {
		t.Skip("uv not available")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	baseURL := "http://" + ln.Addr().String()
	h, _ := dbServerWithPublicURL(t, baseURL)
	srv := &httptest.Server{Listener: ln, Config: &http.Server{Handler: anon(h)}}
	srv.Start()
	t.Cleanup(srv.Close)
	ts := h.(*testServer)
	botWithRoutine(t, h, "scout")
	_, token := mintMCP(t, h)
	cmd := exec.CommandContext(t.Context(), "uv", "run", "--with", "playwright", "python", filepath.Join("testdata", "mcp_creation_cards_browser.py"), baseURL, token)
	cmd.Env = os.Environ()
	b, err := cmd.CombinedOutput()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 77 {
			t.Skipf("playwright/chromium unavailable: %s", strings.TrimSpace(string(b)))
		}
		t.Fatalf("creation cards: %v\n%s", err, b)
	}
	if got := ts.oneText(t, `SELECT string_agg(operation || ':' || status, ' ' ORDER BY operation, status) FROM workflow_proposals`); got != "bot_routine_create:applied bot_routine_create:applied model_group_create:applied model_group_create:applied" {
		t.Errorf("the proposals are %s", got)
	}
}

func TestEmbedTruncationKeepsUTF8Whole(t *testing.T) {
	t.Parallel()
	got, truncated := truncateLines(strings.Repeat("ü", 900), 10, 800)
	if !truncated || !utf8.ValidString(got) || got != strings.Repeat("ü", 800) {
		t.Errorf("truncateLines cut a rune: %d runes, valid %v, truncated %v", utf8.RuneCountInString(got), utf8.ValidString(got), truncated)
	}
	if got, truncated := truncateLines("short", 10, 800); got != "short" || truncated {
		t.Errorf("truncateLines(short) = %q %v", got, truncated)
	}
}

func TestMCPDocsStatePresignedEmbedCapabilityPlainly(t *testing.T) {
	t.Parallel()
	for name, text := range map[string]string{
		"mcpInstructions": mcpInstructions,
		"proposalHelp":    proposalHelp,
		"mcpReadme":       mcpReadme,
	} {
		for _, want := range []string{"PUBLIC_URL", "embedURL", "24 hours", "whoever holds the MCP token"} {
			if !strings.Contains(text, want) {
				t.Errorf("%s missing %q", name, want)
			}
		}
		for _, stale := range []string{
			"No change runs until the account owner opens approvalURL and approves.",
			"There is no agent approval or undo tool.",
			"The card cannot approve, reject, undo, sign off or answer",
		} {
			if strings.Contains(text, stale) {
				t.Errorf("%s still contains stale claim %q", name, stale)
			}
		}
	}
	var proposeDesc string
	for _, tool := range proposalMCPTools() {
		if tool.Name == "propose_mutation" {
			proposeDesc = tool.Description
		}
	}
	if !strings.Contains(proposeDesc, "embedURL") || !strings.Contains(proposeDesc, "PUBLIC_URL") {
		t.Errorf("propose_mutation description does not document presigned embedURL: %q", proposeDesc)
	}
	if strings.Contains(proposeDesc, "No workflow edits or runs until a browser-session review approves it") {
		t.Errorf("propose_mutation description still contains stale claim: %q", proposeDesc)
	}
}

func TestEmbedFormOriginAllowedNestedAndCrossSiteRefused(t *testing.T) {
	t.Parallel()
	h, d := dbServerWithPublicURL(t, "https://intel.example.test", func(c *Config) {
		c.EmbedSigningKey = []byte("test-embed-signing-key-32-bytes!!")
	})
	ts := h.(*testServer)
	_, _, _, tokID := seedCardTestTargets(t, ts, ts.acct.ID)
	_, mcpToken := mintMCP(t, h)
	shownRaw := mcpOK(t, h, mcpToken, "show_agent_token", map[string]any{"id": tokID})
	var shown struct {
		EmbedURL string `json:"embedURL"`
	}
	if err := json.Unmarshal([]byte(shownRaw), &shown); err != nil || shown.EmbedURL == "" {
		t.Fatalf("show_agent_token = %s %v", shownRaw, err)
	}
	embedTok := extractEmbedToken(t, shown.EmbedURL)
	pageRec := call(t, anon(h), http.MethodGet, "/embed/agent-tokens/"+tokID+"?token="+url.QueryEscape(embedTok), "", nil)
	if pageRec.Code != http.StatusOK {
		t.Fatalf("GET embed agent token page = %d %s", pageRec.Code, pageRec.Body)
	}
	verMatch := regexp.MustCompile(`data-version="([0-9a-f]{32})"`).FindStringSubmatch(pageRec.Body.String())
	if len(verMatch) != 2 {
		t.Fatalf("missing data-version in embed page")
	}
	version := verMatch[1]

	formBody := url.Values{
		"token":        {embedTok},
		"version":      {version},
		"actionsShown": {"1"},
		"actions":      {"approve"},
	}.Encode()

	// Named third-party origin MUST still be refused (403).
	for name, hdrs := range map[string]map[string]string{
		"evil origin cross-site": {
			"Content-Type":   "application/x-www-form-urlencoded",
			"Origin":         "https://evil.example",
			"Sec-Fetch-Site": "cross-site",
			"Sec-Fetch-Mode": "navigate",
			"Sec-Fetch-Dest": "iframe",
		},
		"sibling subdomain same-site": {
			"Content-Type":   "application/x-www-form-urlencoded",
			"Origin":         "https://other.example.test",
			"Sec-Fetch-Site": "same-site",
			"Sec-Fetch-Mode": "navigate",
			"Sec-Fetch-Dest": "iframe",
		},
		"empty origin cross-site": {
			"Content-Type":   "application/x-www-form-urlencoded",
			"Sec-Fetch-Site": "cross-site",
			"Sec-Fetch-Mode": "navigate",
			"Sec-Fetch-Dest": "iframe",
		},
		"cors fetch with public origin": {
			"Content-Type":   "application/x-www-form-urlencoded",
			"Origin":         "https://intel.example.test",
			"Sec-Fetch-Site": "cross-site",
			"Sec-Fetch-Mode": "cors",
			"Sec-Fetch-Dest": "empty",
		},
	} {
		rec := call(t, anon(h), http.MethodPost, "/embed/form/agent-tokens/"+tokID+"/approve", formBody, hdrs)
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s: status = %d, want 403", name, rec.Code)
		}
	}

	// Native form POST from nested /embed/* iframe sends Origin: <PUBLIC_URL> with
	// Sec-Fetch-Site: cross-site (ancestor frame on another origin) and either Sec-Fetch-Dest:
	// iframe or Sec-Fetch-Dest: empty (Chromium nested iframe form POST), with Sec-Fetch-Mode:
	// navigate. Both MUST succeed (303 redirect with decided=approve).
	_, _, _, tokID2 := seedCardTestTargets(t, ts, ts.acct.ID)
	shownRaw2 := mcpOK(t, h, mcpToken, "show_agent_token", map[string]any{"id": tokID2})
	var shown2 struct {
		EmbedURL string `json:"embedURL"`
	}
	if err := json.Unmarshal([]byte(shownRaw2), &shown2); err != nil || shown2.EmbedURL == "" {
		t.Fatalf("show_agent_token(2) = %s %v", shownRaw2, err)
	}
	embedTok2 := extractEmbedToken(t, shown2.EmbedURL)
	pageRec2 := call(t, anon(h), http.MethodGet, "/embed/agent-tokens/"+tokID2+"?token="+url.QueryEscape(embedTok2), "", nil)
	verMatch2 := regexp.MustCompile(`data-version="([0-9a-f]{32})"`).FindStringSubmatch(pageRec2.Body.String())
	if len(verMatch2) != 2 {
		t.Fatalf("missing data-version in embed page 2")
	}
	formBody2 := url.Values{
		"token":        {embedTok2},
		"version":      {verMatch2[1]},
		"actionsShown": {"1"},
		"actions":      {"approve"},
	}.Encode()

	for _, tc := range []struct {
		name, id, body, dest string
	}{
		{"nested dest=empty", tokID, formBody, "empty"},
		{"nested dest=iframe", tokID2, formBody2, "iframe"},
	} {
		hdrs := map[string]string{
			"Content-Type":   "application/x-www-form-urlencoded",
			"Origin":         "https://intel.example.test",
			"Sec-Fetch-Site": "cross-site",
			"Sec-Fetch-Mode": "navigate",
			"Sec-Fetch-Dest": tc.dest,
		}
		rec := call(t, anon(h), http.MethodPost, "/embed/form/agent-tokens/"+tc.id+"/approve", tc.body, hdrs)
		if rec.Code != http.StatusSeeOther || !strings.Contains(rec.Header().Get("Location"), "decided=approve") {
			t.Fatalf("%s: approve = %d loc=%q body=%q, want 303 decided=approve", tc.name, rec.Code, rec.Header().Get("Location"), rec.Body.String())
		}
		var status string
		if err := d.Owner.QueryRow(t.Context(), `SELECT status FROM agent_approval_tokens WHERE id = $1`, tc.id).Scan(&status); err != nil || status != "approved" {
			t.Fatalf("%s: agent token status = %q %v, want approved", tc.name, status, err)
		}
	}
}

func TestEmbedSigningKeySetting(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	base := Config{DB: d.Owner, Readonly: d.Readonly}
	a, b := base, base
	a.EmbedSigningKey, b.EmbedSigningKey = []byte(strings.Repeat("a", 32)), []byte(strings.Repeat("b", 32))
	keys := map[string]bool{}
	for _, cfg := range []Config{base, a, b} {
		key := string(deriveEmbedSignKey(cfg))
		if key != string(deriveEmbedSignKey(cfg)) {
			t.Error("the same settings gave two keys: links would end at each restart")
		}
		keys[key] = true
	}
	if len(keys) != 3 {
		t.Errorf("%d different keys, want 3: unset, and one for each setting", len(keys))
	}
}
