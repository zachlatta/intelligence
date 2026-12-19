package web

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

var (
	embedCSRFRe       = regexp.MustCompile(`data-csrf="([^"]*)"`)
	embedLogoutCSRFRe = regexp.MustCompile(`data-logout-csrf="([^"]*)"`)
)

func dbServerWithPublicURL(t *testing.T, publicURL string) (http.Handler, dbtest.DB) {
	t.Helper()
	d := dbtest.New(t)
	return newServer(t, d, d.Owner, "test", func(cfg *Config) { cfg.PublicURL = publicURL }), d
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

func TestMCPEmbedApprovalSecurityBoundaryAndFlow(t *testing.T) {
	t.Parallel()
	h, d := dbServerWithPublicURL(t, "https://intel.example.test")
	host := sendReport(t, h, wfReport())
	wf := fixedWorkflow(t, h)
	_, mcpToken := mintMCP(t, h)

	// Queue two proposals via MCP.
	propose := func(summary string) string {
		got := mcpOK(t, h, mcpToken, "propose_mutation", map[string]any{
			"operation":  "run",
			"workflowId": wf,
			"input":      "Ship " + summary,
			"summary":    summary,
		})
		var res struct{ ID string }
		if err := json.Unmarshal([]byte(got), &res); err != nil || res.ID == "" {
			t.Fatalf("propose %s: %s %v", summary, got, err)
		}
		return res.ID
	}
	propApprove := propose("First task")
	propReject := propose("Second task")

	// 1. An MCP bearer token is refused on every /embed/ route, even with same-origin headers.
	creds := `{"username":"someone","password":"` + testPassword + `"}`
	for _, tc := range []struct{ method, path, body string }{
		{"GET", "/embed/workflow-proposals/" + propApprove, ""},
		{"POST", "/embed/api/session", creds},
		{"DELETE", "/embed/api/session", ""},
		{"POST", "/embed/api/workflow-proposals/" + propApprove + "/approve", `{}`},
		{"POST", "/embed/api/workflow-proposals/" + propApprove + "/reject", `{}`},
	} {
		r := call(t, anon(h), tc.method, tc.path, tc.body, map[string]string{
			"Authorization":  "Bearer " + mcpToken,
			"Sec-Fetch-Site": "same-origin",
		})
		if r.Code != http.StatusUnauthorized {
			t.Errorf("%s %s with MCP bearer token = %d %s, want 401", tc.method, tc.path, r.Code, r.Body)
		}
	}

	// 2. Unauthenticated GET /embed/workflow-proposals/{id} serves only the signed-out form with no CSRF token.
	unauthPage := call(t, anon(h), "GET", "/embed/workflow-proposals/"+propApprove, "", nil)
	if unauthPage.Code != http.StatusOK {
		t.Fatalf("unauth embed page = %d %s", unauthPage.Code, unauthPage.Body)
	}
	if !strings.Contains(unauthPage.Body.String(), `data-state="signed-out"`) {
		t.Errorf("unauth page not signed-out: %s", unauthPage.Body)
	}
	if m := embedCSRFRe.FindStringSubmatch(unauthPage.Body.String()); len(m) != 2 || m[1] != "" {
		t.Errorf("unauth page leaked CSRF token: %v", m)
	}
	if unauthPage.Header().Get("X-Frame-Options") != "" {
		t.Errorf("embed page sets X-Frame-Options=%q, which blocks framing", unauthPage.Header().Get("X-Frame-Options"))
	}

	// 3. Main browser session cookie (SameSite=Lax) is NOT accepted on /embed/ routes.
	mainCookie := signInAs(t, h)
	withMainCookie := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.AddCookie(mainCookie)
		anon(h).ServeHTTP(w, r)
	})
	if r := call(t, withMainCookie, "POST", "/embed/api/workflow-proposals/"+propApprove+"/approve", `{}`, sameOriginFetch); r.Code != http.StatusUnauthorized {
		t.Errorf("main browser cookie accepted on embed approve: %d %s", r.Code, r.Body)
	}

	// 4. Cross-site sign-in is refused.
	if r := call(t, anon(h), "POST", "/embed/api/session", creds, map[string]string{
		"Origin":         "null",
		"Sec-Fetch-Site": "cross-site",
	}); r.Code != http.StatusForbidden {
		t.Errorf("cross-site embed sign-in = %d, want 403", r.Code)
	}

	// 5. Same-origin human sign-in sets an HttpOnly, Secure, SameSite=None, Partitioned cookie scoped to /embed/.
	signInRes := call(t, anon(h), "POST", "/embed/api/session", creds, sameOriginFetch)
	if signInRes.Code != http.StatusNoContent {
		t.Fatalf("embed sign-in = %d %s", signInRes.Code, signInRes.Body)
	}
	var embedCookie *http.Cookie
	for _, c := range signInRes.Result().Cookies() {
		if c.Name == embedSessionCookie {
			embedCookie = c
		}
	}
	if embedCookie == nil {
		t.Fatalf("embed sign-in did not set %s cookie", embedSessionCookie)
	}
	if !embedCookie.HttpOnly || !embedCookie.Secure || embedCookie.SameSite != http.SameSiteNoneMode || !embedCookie.Partitioned || embedCookie.Path != "/embed/" {
		t.Errorf("embed cookie attributes = %+v", embedCookie)
	}

	// 6. The embed cookie is NOT accepted on main Intelligence API or page routes.
	withEmbedCookie := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.AddCookie(embedCookie)
		anon(h).ServeHTTP(w, r)
	})
	if r := call(t, withEmbedCookie, "POST", "/api/workflow-proposals/"+propApprove+"/approve", `{}`, sameOriginFetch); r.Code != http.StatusUnauthorized {
		t.Errorf("embed cookie accepted on main approve API: %d %s", r.Code, r.Body)
	}
	if r := call(t, withEmbedCookie, "POST", "/api/sql", `{"query":"SELECT 1"}`, sameOriginFetch); r.Code != http.StatusUnauthorized {
		t.Errorf("embed cookie accepted on /api/sql: %d %s", r.Code, r.Body)
	}

	// 7. Signed-in GET /embed/workflow-proposals/{id} renders the proposal's substance,
	// single-click approve and reject forms, and per-proposal CSRF (no two-stage confirmation).
	page1 := call(t, withEmbedCookie, "GET", "/embed/workflow-proposals/"+propApprove+"?theme=dark", "", nil)
	body1 := page1.Body.String()
	if page1.Code != http.StatusOK || !strings.Contains(body1, `data-state="signed-in"`) || !strings.Contains(body1, `data-theme="dark"`) {
		t.Fatalf("signed-in embed page = %d %s", page1.Code, body1)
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
			t.Errorf("signed-in run embed page missing %q", want)
		}
	}
	for _, unwanted := range []string{
		`data-action="toggle-approve"`,
		`data-action="confirm-approve"`,
		`data-action="toggle-reject"`,
		`data-action="confirm-reject"`,
		"Confirm approving",
	} {
		if strings.Contains(body1, unwanted) {
			t.Errorf("signed-in run embed page still has two-stage element %q", unwanted)
		}
	}
	csrf1 := embedCSRFRe.FindStringSubmatch(body1)[1]
	logoutCSRF := embedLogoutCSRFRe.FindStringSubmatch(body1)[1]
	if csrf1 == "" || logoutCSRF == "" || csrf1 == logoutCSRF {
		t.Fatalf("unexpected CSRF tokens: proposal=%q logout=%q", csrf1, logoutCSRF)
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
	var editProp struct{ ID string }
	if err := json.Unmarshal([]byte(editGot), &editProp); err != nil || editProp.ID == "" {
		t.Fatalf("edit propose: %s %v", editGot, err)
	}
	editPage := call(t, withEmbedCookie, "GET", "/embed/workflow-proposals/"+editProp.ID, "", nil)
	editBody := editPage.Body.String()
	for _, want := range []string{"Workflow change proposal", "Fixed workflow renamed", "Rename first step", "Workflow name", "Description"} {
		if !strings.Contains(editBody, want) {
			t.Errorf("signed-in update embed page missing %q", want)
		}
	}

	page2 := call(t, withEmbedCookie, "GET", "/embed/workflow-proposals/"+propReject, "", nil)
	csrf2 := embedCSRFRe.FindStringSubmatch(page2.Body.String())[1]
	if csrf2 == "" || csrf2 == csrf1 {
		t.Fatalf("proposal CSRF tokens not scoped per proposal: %q vs %q", csrf1, csrf2)
	}

	// 8. Missing CSRF, wrong CSRF, another proposal's CSRF, and cross-site requests are all refused (403).
	for name, headers := range map[string]map[string]string{
		"missing csrf":        {"Sec-Fetch-Site": "same-origin"},
		"wrong csrf":          {"Sec-Fetch-Site": "same-origin", "X-CSRF-Token": "wrong"},
		"other proposal csrf": {"Sec-Fetch-Site": "same-origin", "X-CSRF-Token": csrf2},
		"logout csrf":         {"Sec-Fetch-Site": "same-origin", "X-CSRF-Token": logoutCSRF},
		"cross-site":          {"Origin": "null", "Sec-Fetch-Site": "cross-site", "X-CSRF-Token": csrf1},
	} {
		r := call(t, withEmbedCookie, "POST", "/embed/api/workflow-proposals/"+propApprove+"/approve", `{}`, headers)
		if r.Code != http.StatusForbidden {
			t.Errorf("%s: %d %s, want 403", name, r.Code, r.Body)
		}
	}

	// 9. Valid same-origin approve with matching CSRF succeeds and starts the run.
	okHeaders := map[string]string{"Sec-Fetch-Site": "same-origin", "X-CSRF-Token": csrf1}
	appRes := call(t, withEmbedCookie, "POST", "/embed/api/workflow-proposals/"+propApprove+"/approve", `{}`, okHeaders)
	if appRes.Code != http.StatusOK {
		t.Fatalf("embed approve = %d %s", appRes.Code, appRes.Body)
	}
	succeed(t, host, host.command(), `{"workspaceId":"w-embed","agentId":"orch-embed"}`)

	var status string
	if err := d.Owner.QueryRow(t.Context(), "SELECT status FROM workflow_proposals WHERE id=$1", propApprove).Scan(&status); err != nil || status != "applied" {
		t.Fatalf("approved proposal status = %q %v", status, err)
	}

	// 10. Valid same-origin reject with reason succeeds.
	rejHeaders := map[string]string{"Sec-Fetch-Site": "same-origin", "X-CSRF-Token": csrf2}
	rejRes := call(t, withEmbedCookie, "POST", "/embed/api/workflow-proposals/"+propReject+"/reject", `{"reason":"not now"}`, rejHeaders)
	if rejRes.Code != http.StatusOK {
		t.Fatalf("embed reject = %d %s", rejRes.Code, rejRes.Body)
	}
	if err := d.Owner.QueryRow(t.Context(), "SELECT status FROM workflow_proposals WHERE id=$1", propReject).Scan(&status); err != nil || status != "rejected" {
		t.Fatalf("rejected proposal status = %q %v", status, err)
	}

	// 11. Sign-out requires logout CSRF and revokes the embed session.
	if r := call(t, withEmbedCookie, "DELETE", "/embed/api/session", "", map[string]string{"Sec-Fetch-Site": "same-origin"}); r.Code != http.StatusForbidden {
		t.Errorf("sign-out without CSRF = %d, want 403", r.Code)
	}
	if r := call(t, withEmbedCookie, "DELETE", "/embed/api/session", "", map[string]string{"Sec-Fetch-Site": "same-origin", "X-CSRF-Token": logoutCSRF}); r.Code != http.StatusNoContent {
		t.Fatalf("embed sign-out = %d %s", r.Code, r.Body)
	}
	afterOut := call(t, withEmbedCookie, "GET", "/embed/workflow-proposals/"+propApprove, "", nil)
	if !strings.Contains(afterOut.Body.String(), `data-state="signed-out"`) {
		t.Errorf("still signed in after embed sign-out")
	}
}

func TestMCPEmbedFormFlowAndSecurityBoundary(t *testing.T) {
	t.Parallel()
	h, d := dbServerWithPublicURL(t, "https://intel.example.test")
	host := sendReport(t, h, wfReport())
	wf := fixedWorkflow(t, h)
	_, mcpToken := mintMCP(t, h)

	propose := func(summary string) string {
		got := mcpOK(t, h, mcpToken, "propose_mutation", map[string]any{
			"operation":  "run",
			"workflowId": wf,
			"input":      "Ship " + summary,
			"summary":    summary,
		})
		var res struct{ ID string }
		if err := json.Unmarshal([]byte(got), &res); err != nil || res.ID == "" {
			t.Fatalf("propose %s: %s %v", summary, got, err)
		}
		return res.ID
	}
	propApprove := propose("Opaque approve")
	propReject := propose("Opaque reject")

	opaqueFormHeaders := map[string]string{
		"Content-Type":   "application/x-www-form-urlencoded",
		"Origin":         "null",
		"Sec-Fetch-Site": "cross-site",
		"Sec-Fetch-Mode": "navigate",
		"Sec-Fetch-Dest": "iframe",
	}

	// 1. Bearer tokens are refused on every /embed/form/ route.
	formCreds := "proposal_id=" + propApprove + "&username=someone&password=" + testPassword
	for _, tc := range []struct{ path, body string }{
		{"/embed/form/session", formCreds},
		{"/embed/form/signout", "proposal_id=" + propApprove},
		{"/embed/form/workflow-proposals/" + propApprove + "/approve", ""},
		{"/embed/form/workflow-proposals/" + propApprove + "/reject", ""},
	} {
		hdrs := map[string]string{
			"Authorization":  "Bearer " + mcpToken,
			"Content-Type":   "application/x-www-form-urlencoded",
			"Origin":         "null",
			"Sec-Fetch-Site": "cross-site",
			"Sec-Fetch-Mode": "navigate",
			"Sec-Fetch-Dest": "iframe",
		}
		if r := call(t, anon(h), "POST", tc.path, tc.body, hdrs); r.Code != http.StatusUnauthorized {
			t.Errorf("POST %s with bearer = %d %s, want 401", tc.path, r.Code, r.Body)
		}
	}

	// 2. Named cross-site origin and non-navigate fetch mode are refused (403).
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
		if r := call(t, anon(h), "POST", "/embed/form/session", formCreds, hdrs); r.Code != http.StatusForbidden {
			t.Errorf("sign-in (%s) = %d %s, want 403", name, r.Code, r.Body)
		}
	}

	// 3. Opaque-origin form sign-in sets the partitioned embed cookie and redirects back with signed_in=1.
	signInRes := call(t, anon(h), "POST", "/embed/form/session", formCreds+"&theme=dark", opaqueFormHeaders)
	if signInRes.Code != http.StatusSeeOther {
		t.Fatalf("opaque form sign-in = %d %s, want 303", signInRes.Code, signInRes.Body)
	}
	if loc := signInRes.Header().Get("Location"); loc != "/embed/workflow-proposals/"+propApprove+"?signed_in=1&theme=dark" {
		t.Errorf("sign-in redirect = %q", loc)
	}
	var embedCookie *http.Cookie
	for _, c := range signInRes.Result().Cookies() {
		if c.Name == embedSessionCookie {
			embedCookie = c
		}
	}
	if embedCookie == nil || !embedCookie.HttpOnly || !embedCookie.Secure || embedCookie.SameSite != http.SameSiteNoneMode || !embedCookie.Partitioned || embedCookie.Path != "/embed/" {
		t.Fatalf("unexpected embed cookie: %+v", embedCookie)
	}
	withEmbedCookie := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.AddCookie(embedCookie)
		anon(h).ServeHTTP(w, r)
	})

	// 4. Main browser cookie is NOT accepted on /embed/form/ routes.
	mainCookie := signInAs(t, h)
	withMainCookie := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.AddCookie(mainCookie)
		anon(h).ServeHTTP(w, r)
	})
	if r := call(t, withMainCookie, "POST", "/embed/form/workflow-proposals/"+propApprove+"/approve", "csrf_token=x", opaqueFormHeaders); r.Code != http.StatusUnauthorized {
		t.Errorf("main cookie on embed form approve = %d %s, want 401", r.Code, r.Body)
	}

	// 5. Read per-proposal CSRF tokens from the rendered embed pages.
	page1 := call(t, withEmbedCookie, "GET", "/embed/workflow-proposals/"+propApprove, "", nil)
	csrf1 := embedCSRFRe.FindStringSubmatch(page1.Body.String())[1]
	logoutCSRF := embedLogoutCSRFRe.FindStringSubmatch(page1.Body.String())[1]
	page2 := call(t, withEmbedCookie, "GET", "/embed/workflow-proposals/"+propReject, "", nil)
	csrf2 := embedCSRFRe.FindStringSubmatch(page2.Body.String())[1]

	// 6. Missing, wrong, cross-proposal, and logout CSRF tokens are refused (403) on opaque form decide.
	for name, tok := range map[string]string{
		"missing":        "",
		"wrong":          "bad",
		"other proposal": csrf2,
		"logout csrf":    logoutCSRF,
	} {
		r := call(t, withEmbedCookie, "POST", "/embed/form/workflow-proposals/"+propApprove+"/approve", "csrf_token="+tok, opaqueFormHeaders)
		if r.Code != http.StatusForbidden {
			t.Errorf("opaque form approve (%s csrf) = %d %s, want 403", name, r.Code, r.Body)
		}
	}

	// 7. Valid opaque-origin form approve with matching CSRF succeeds and redirects with decided=approve.
	appRes := call(t, withEmbedCookie, "POST", "/embed/form/workflow-proposals/"+propApprove+"/approve", "csrf_token="+csrf1+"&theme=dark", opaqueFormHeaders)
	if appRes.Code != http.StatusSeeOther {
		t.Fatalf("opaque form approve = %d %s, want 303", appRes.Code, appRes.Body)
	}
	if loc := appRes.Header().Get("Location"); loc != "/embed/workflow-proposals/"+propApprove+"?decided=approve&theme=dark" {
		t.Errorf("approve redirect = %q", loc)
	}
	succeed(t, host, host.command(), `{"workspaceId":"w-opaque","agentId":"orch-opaque"}`)
	var status string
	if err := d.Owner.QueryRow(t.Context(), "SELECT status FROM workflow_proposals WHERE id=$1", propApprove).Scan(&status); err != nil || status != "applied" {
		t.Fatalf("approved proposal status = %q %v", status, err)
	}
	// Redirected page reflects data-decided="approve" only once settled.
	afterApp := call(t, withEmbedCookie, "GET", "/embed/workflow-proposals/"+propApprove+"?decided=approve", "", nil)
	if !strings.Contains(afterApp.Body.String(), `data-decided="approve"`) {
		t.Errorf("settled page missing data-decided=approve: %s", afterApp.Body)
	}
	// Spoofing ?decided=approve on a still-pending proposal must NOT emit data-decided.
	spoofPending := call(t, withEmbedCookie, "GET", "/embed/workflow-proposals/"+propReject+"?decided=approve", "", nil)
	if strings.Contains(spoofPending.Body.String(), `data-decided="approve"`) {
		t.Errorf("pending proposal emitted spoofed data-decided")
	}

	// 8. Valid opaque-origin form reject with reason succeeds and redirects with decided=reject.
	rejRes := call(t, withEmbedCookie, "POST", "/embed/form/workflow-proposals/"+propReject+"/reject", "csrf_token="+csrf2+"&reason=not+ready", opaqueFormHeaders)
	if rejRes.Code != http.StatusSeeOther {
		t.Fatalf("opaque form reject = %d %s, want 303", rejRes.Code, rejRes.Body)
	}
	if err := d.Owner.QueryRow(t.Context(), "SELECT status FROM workflow_proposals WHERE id=$1", propReject).Scan(&status); err != nil || status != "rejected" {
		t.Fatalf("rejected proposal status = %q %v", status, err)
	}

	// 9. Opaque-origin form sign-out requires logout CSRF and revokes the embed session.
	if r := call(t, withEmbedCookie, "POST", "/embed/form/signout", "proposal_id="+propApprove, opaqueFormHeaders); r.Code != http.StatusForbidden {
		t.Errorf("form signout without csrf = %d, want 403", r.Code)
	}
	outRes := call(t, withEmbedCookie, "POST", "/embed/form/signout", "proposal_id="+propApprove+"&csrf_token="+logoutCSRF, opaqueFormHeaders)
	if outRes.Code != http.StatusSeeOther {
		t.Fatalf("form signout = %d %s, want 303", outRes.Code, outRes.Body)
	}
	afterOut := call(t, withEmbedCookie, "GET", "/embed/workflow-proposals/"+propApprove, "", nil)
	if !strings.Contains(afterOut.Body.String(), `data-state="signed-out"`) {
		t.Errorf("still signed in after opaque form signout")
	}
}

// TestMCPEmbedApprovalBrowser runs testdata/mcp_embed_browser.py in headless Chromium:
// an MCP Apps host (like T3 Code v0.1.14+) renders ui://intelligence/review with frame-src
// from _meta.ui.csp.frameDomains, signs into the framed Intelligence page, approves a
// proposal inline, and watches the card turn Approved. Skipped unless MCP_APP_BROWSER_OUT is set.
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
	h, d := dbServerWithPublicURL(t, baseURL)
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
	propose := func(summary, input string) string {
		var p struct{ ID string }
		if err := json.Unmarshal([]byte(mcpOK(t, h, token, "propose_mutation", map[string]any{
			"operation": "run", "workflowId": wf.ID, "summary": summary, "input": input,
		})), &p); err != nil {
			t.Fatal(err)
		}
		return p.ID
	}
	propSameOrigin := propose(
		"Ship the release notes for 4.2",
		"Write the 4.2 release notes from the merged changes since 4.1.\n\nKeep each entry to one line and group them by area.",
	)
	propNestedApprove := propose(
		"Nested sandbox inline approve",
		"Verify opaque-origin nested sandbox approval works without allow-same-origin.",
	)
	propDirectReject := propose(
		"Direct html_render inline reject",
		"Verify direct /embed/workflow-proposals/{id} panel works in T3 html_render without MCP.",
	)
	mcpOK(t, h, token, "workflow_prefill", map[string]any{
		"target": propSameOrigin, "recommend": "approve",
		"note": "Small and self-contained; ready to approve inline.",
	})

	cmd := exec.CommandContext(t.Context(), "uv", "run", "--with", "playwright", "python",
		filepath.Join("testdata", "mcp_embed_browser.py"),
		baseURL, token, propSameOrigin, propNestedApprove, propDirectReject, "someone", testPassword, out)
	cmd.Env = os.Environ()
	b, err := cmd.CombinedOutput()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 77 {
			t.Skipf("playwright/chromium unavailable: %s", strings.TrimSpace(string(b)))
		}
		t.Fatalf("MCP embed browser check failed: %v\n%s", err, b)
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
