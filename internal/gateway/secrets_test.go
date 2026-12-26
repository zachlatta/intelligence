package gateway

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/gatewayauth"
	"github.com/zachlatta/intelligence/internal/gatewayrelay"
	"github.com/zachlatta/intelligence/internal/secretbroker"
)

// fakeSecrets is the secret broker as the gateway sees it: a value per kind and name, and the
// requests it was asked.
type fakeSecrets struct {
	mu     sync.Mutex
	values map[string]Secret // by kind/name ("pdw", "git/acme/widgets", "git-push/acme/widgets", "secret/<name>")
	err    error
	asked  []SecretRequest
	during func() // runs while the broker answers (a slow answer), before the lock
}

func (f *fakeSecrets) Secret(_ context.Context, req SecretRequest) (Secret, error) {
	f.mu.Lock()
	during := f.during
	f.mu.Unlock()
	if during != nil {
		during()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, req)
	if f.err != nil {
		return Secret{}, f.err
	}
	key := req.Kind
	switch req.Kind {
	case SecretPDW:
		if req.Rejected != "" {
			key = "pdw-renewed"
		}
	case SecretGit:
		if req.Push {
			key = "git-push"
		}
		key += "/" + req.Repo
	case SecretProxy:
		key += "/" + req.Name
	}
	s, ok := f.values[key]
	if !ok {
		return Secret{}, &secretbroker.DeniedError{Reason: key + " is not granted"}
	}
	return s, nil
}

func (f *fakeSecrets) requests() []SecretRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]SecretRequest(nil), f.asked...)
}

type fakeLeases struct {
	mu   sync.Mutex
	held map[string]bool // run + " " + repo
}

func (f *fakeLeases) Holds(_ context.Context, _ int64, run, repo string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.held[run+" "+repo], nil
}

func (f *fakeLeases) hold(run, repo string) {
	f.mu.Lock()
	f.held[run+" "+repo] = true
	f.mu.Unlock()
}

// seenRequest keeps what the fake upstream received, headers cloned, so a test can look for a
// gateway token or a value in it after the response is gone.
type seenRequest struct {
	Method, Host, Path, RawQuery string
	Header                       http.Header
	Body                         string
}

type secretHarness struct {
	gw       *httptest.Server
	upstream *httptest.Server
	routes   *SecretRoutes
	source   *fakeSecrets
	leases   *fakeLeases
	rec      *memRecorder
	logs     *lockedBuffer
	verifier *fakeVerifier
	pdw      string       // the PDW child token
	pdwNew   string       // the one the broker mints when PDW refuses the first
	gitRead  string       // the GitHub read token
	gitPush  string       // the GitHub write token
	stripe   string       // the static key
	next     *atomic.Bool // whether Next served a request

	mu   sync.Mutex
	seen []seenRequest
}

const testRun = "00000000-0000-4000-8000-0000000000f1"

// newSecretHarness serves SecretRoutes against a fake upstream; tokens maps each route list to
// the gateway token made for it (all made before the gateway serves).
func newSecretHarness(t *testing.T, upstream http.HandlerFunc, routes [][]string, configure ...func(*SecretRoutes)) (*secretHarness, []string) {
	t.Helper()
	h := &secretHarness{rec: &memRecorder{}, logs: &lockedBuffer{}, leases: &fakeLeases{held: map[string]bool{}},
		pdw: newAccessToken(t), pdwNew: newAccessToken(t), gitRead: newAccessToken(t), gitPush: newAccessToken(t), stripe: newAccessToken(t), next: new(atomic.Bool)}
	h.upstream = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		h.mu.Lock()
		h.seen = append(h.seen, seenRequest{Method: r.Method, Host: r.Host, Path: r.URL.Path, RawQuery: r.URL.RawQuery, Header: r.Header.Clone(), Body: string(b)})
		h.mu.Unlock()
		if upstream != nil {
			upstream(w, r)
			return
		}
		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(h.upstream.Close)
	up, _ := url.Parse(h.upstream.URL)
	pdwBase, _ := url.Parse(h.upstream.URL + "/pdw-base")
	h.source = &fakeSecrets{values: map[string]Secret{
		"pdw":                    {value: h.pdw, header: "Bearer run-client:" + h.pdw, base: pdwBase, credentialID: "00000000-0000-4000-8000-0000000000d1"},
		"pdw-renewed":            {value: h.pdwNew, header: "Bearer run-client:" + h.pdwNew, base: pdwBase, credentialID: "00000000-0000-4000-8000-0000000000d2"},
		"git/acme/widgets":       {value: h.gitRead},
		"git-push/acme/widgets":  {value: h.gitPush},
		"secret/billing/API_KEY": {value: h.stripe, rule: secretbroker.ProxyRule{Host: "api.example.com", PathPrefix: "/v1", Methods: []string{"GET"}, Header: "X-Api-Key: key={{value}}"}},
		"secret/billing/ANY":     {value: h.stripe, rule: secretbroker.ProxyRule{Host: "api.example.com", Header: "Authorization: Bearer {{value}}"}},
	}}
	h.verifier = &fakeVerifier{grants: map[string]gatewayauth.Grant{}}
	h.routes = &SecretRoutes{
		Verifier:       h.verifier,
		WhoIs:          &fakeWhoIs{host: "host-a"},
		Source:         h.source,
		Leases:         h.leases,
		Recorder:       h.rec,
		GitHubUpstream: up,
		SecretUpstream: func(host string) *url.URL {
			if host != "api.example.com" {
				t.Errorf("secret sent to %q", host)
			}
			return up
		},
		Next: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { h.next.Store(true); w.WriteHeader(299) }),
		Logf: h.logs.logf,
	}
	for _, c := range configure {
		c(h.routes)
	}
	var toks []string
	for i, rs := range routes {
		tok := newGatewayToken(t)
		h.verifier.grants[tok] = gatewayauth.Grant{CredentialID: fmt.Sprintf("00000000-0000-4000-8000-%012d", i+1),
			AccountID: 1, RunID: testRun, Host: "host-a", Routes: rs}
		toks = append(toks, tok)
	}
	h.gw = httptest.NewServer(h.routes)
	t.Cleanup(h.gw.Close)
	return h, toks
}

func (h *secretHarness) upstreamSaw() []seenRequest {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]seenRequest(nil), h.seen...)
}

// do sends a request as a container would: to the gateway, or to an alias host name of it.
func (h *secretHarness) do(t *testing.T, method, host, path, tok string, body io.Reader, hdr ...string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(method, h.gw.URL+path, body)
	if err != nil {
		t.Fatal(err)
	}
	if host != "" {
		req.Host = host
	}
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	resp, err := rawClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return resp, string(b)
}

func basicAuth(user, pass string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+pass))
}

func TestPDWRouteInjectsTheChildToken(t *testing.T) {
	t.Parallel()
	h, toks := newSecretHarness(t, nil, [][]string{{"pdw"}})
	tok := toks[0]
	resp, body := h.do(t, "POST", "", "/pdw/api/tools/sql?limit=5", tok, strings.NewReader(`{"sql":"select 1"}`))
	if resp.StatusCode != 200 || body != "ok" {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
	resp, _ = h.do(t, "GET", "pdw.internal:8443", "/api/tools", tok, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("alias: %d", resp.StatusCode)
	}
	saw := h.upstreamSaw()
	if len(saw) != 2 {
		t.Fatalf("upstream saw %d requests", len(saw))
	}
	for _, s := range saw {
		if s.Header.Get("Authorization") != "Bearer run-client:"+h.pdw {
			t.Errorf("upstream auth %q", s.Header.Get("Authorization"))
		}
		for k, v := range s.Header {
			if strings.Contains(strings.Join(v, ","), tok) {
				t.Errorf("the gateway token reached PDW in %s", k)
			}
		}
	}
	// PDW's origin is the broker's: the route goes where the token it hands over belongs.
	if saw[0].Path != "/pdw-base/api/tools/sql" || saw[0].RawQuery != "limit=5" || saw[0].Body != `{"sql":"select 1"}` || saw[1].Path != "/pdw-base/api/tools" {
		t.Fatalf("upstream saw %+v", saw)
	}
	recs := h.rec.wait(t, 2)
	if recs[0].Provider != "secret:pdw" || recs[0].Path != "/api/tools/sql" || recs[0].Status != 200 || recs[0].AccountID != 1 ||
		recs[0].RunID != testRun || recs[0].BytesUp != int64(len(`{"sql":"select 1"}`)) || recs[0].BytesDown != 2 {
		t.Fatalf("record %+v", recs[0])
	}
	// The broker is asked for every request, with its method and path, so it can hold the run's
	// PDW access (read runs reach only the read tools).
	asked := h.source.requests()
	if len(asked) != 2 || asked[0].Method != "POST" || asked[0].Path != "/api/tools/sql" || asked[1].Method != "GET" || asked[1].Path != "/api/tools" {
		t.Fatalf("asked the broker %+v", len(asked))
	}
	if h.next.Load() {
		t.Fatal("a secret route fell through to the provider proxy")
	}
}

// TestPDWRouteTakesThePDWCLIsBearer: the pdw CLI sends its client name with its token
// (Authorization: Bearer <client>:<token>), so a container's pdw, configured with the run's gateway
// token, reaches the /pdw/ route as is. Only a gateway token after the client name counts, and
// neither reaches PDW.
func TestPDWRouteTakesThePDWCLIsBearer(t *testing.T) {
	t.Parallel()
	h, toks := newSecretHarness(t, nil, [][]string{{"pdw"}})
	tok := toks[0]
	// What `pdw call skills__skill_read --output text --data '{"name":"start-here","format":"markdown"}'` sends.
	resp, body := h.do(t, "POST", "", "/pdw/api/tools/skills__skill_read", "intelligence-run:"+tok, strings.NewReader(`{"name":"start-here","format":"markdown"}`))
	if resp.StatusCode != 200 || body != "ok" {
		t.Fatalf("the pdw CLI's bearer: %d %s", resp.StatusCode, body)
	}
	saw := h.upstreamSaw()
	if len(saw) != 1 || saw[0].Header.Get("Authorization") != "Bearer run-client:"+h.pdw || saw[0].Path != "/pdw-base/api/tools/skills__skill_read" || saw[0].Body != `{"name":"start-here","format":"markdown"}` {
		t.Fatalf("upstream saw %+v", saw)
	}
	// The broker judges the tool from the path the CLI sent, less the route.
	if asked := h.source.requests(); len(asked) != 1 || asked[0].Method != "POST" || asked[0].Path != "/api/tools/skills__skill_read" {
		t.Fatalf("asked the broker %+v", asked)
	}
	for _, bad := range []string{"intelligence-run:not-a-token", "intelligence-run:", ":" + tok + "x"} {
		if resp, _ := h.do(t, "POST", "", "/pdw/api/tools/sql", bad, strings.NewReader(`{}`)); resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("bearer %q: %d, want 401", strings.ReplaceAll(bad, tok, "igt_…"), resp.StatusCode)
		}
	}
}

// TestPDWRouteRetriesARefusedToken: PDW answers 401 for a child it no longer knows; the gateway
// names it to the broker, which mints another, and sends the same request again. The container
// sees only the second answer.
func TestPDWRouteRetriesARefusedToken(t *testing.T) {
	t.Parallel()
	var fresh atomic.Value
	h, toks := newSecretHarness(t, func(w http.ResponseWriter, r *http.Request) {
		want, _ := fresh.Load().(string)
		if r.Header.Get("Authorization") != "Bearer run-client:"+want {
			w.WriteHeader(401)
			_, _ = io.WriteString(w, `{"error":"unknown token"}`)
			return
		}
		_, _ = io.WriteString(w, "fresh")
	}, [][]string{{"pdw"}})
	fresh.Store(h.pdwNew)
	resp, body := h.do(t, "POST", "", "/pdw/api/tools/sql", toks[0], strings.NewReader(`{"sql":"select 2"}`))
	if resp.StatusCode != 200 || body != "fresh" {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
	saw := h.upstreamSaw()
	if len(saw) != 2 || saw[0].Body != `{"sql":"select 2"}` || saw[1].Body != `{"sql":"select 2"}` {
		t.Fatalf("PDW saw %d requests, or not the same body twice", len(saw))
	}
	asked := h.source.requests()
	if len(asked) != 2 || asked[0].Rejected != "" || asked[1].Rejected != "00000000-0000-4000-8000-0000000000d1" {
		t.Fatalf("asked the broker %+v", len(asked))
	}
	// Once only: a second 401 goes back to the container.
	fresh.Store("neither")
	resp, _ = h.do(t, "POST", "", "/pdw/api/tools/sql", toks[0], strings.NewReader(`{}`))
	if resp.StatusCode != 401 {
		t.Fatalf("a second refusal: %d", resp.StatusCode)
	}
	recs := h.rec.wait(t, 2)
	if recs[0].Status != 200 || recs[0].BytesUp != int64(len(`{"sql":"select 2"}`)) || recs[1].Status != 401 {
		t.Fatalf("records %+v", recs)
	}
}

func TestSecretRoutesNeedTheirRoute(t *testing.T) {
	t.Parallel()
	h, toks := newSecretHarness(t, nil, [][]string{{}, {"secrets/billing/OTHER", "git/acme/widgets", "land"}})
	none, claudeOnly := toks[0], toks[1]
	for _, tc := range []struct{ method, host, path, tok, provider string }{
		{"GET", "", "/pdw/api/tools", none, "secret:pdw"},
		{"GET", "pdw.internal", "/api/tools", claudeOnly, "secret:pdw"},
		{"GET", "", "/git/acme/widgets/info/refs?service=git-upload-pack", claudeOnly, "secret:git"},
		{"GET", "git.internal", "/acme/widgets.git/info/refs?service=git-upload-pack", none, "secret:git"},
		{"GET", "", "/secrets/billing%2FAPI_KEY/v1/charges", claudeOnly, "secret:billing/API_KEY"},
		{"GET", "secrets.internal", "/billing%2FAPI_KEY/v1/charges", none, "secret:billing/API_KEY"},
	} {
		resp, body := h.do(t, tc.method, tc.host, tc.path, tc.tok, nil)
		if resp.StatusCode != 403 || !strings.Contains(body, "intelligence_forbidden") {
			t.Errorf("%s%s: %d %s", tc.host, tc.path, resp.StatusCode, body)
		}
	}
	if len(h.source.requests()) != 0 || len(h.upstreamSaw()) != 0 {
		t.Fatal("a refused route reached the broker or the upstream")
	}
	recs := h.rec.wait(t, 6)
	for _, r := range recs {
		if r.Status != 403 || r.ErrorType != errForbidden || !strings.HasPrefix(r.Provider, "secret:") {
			t.Errorf("record %+v", r)
		}
	}
	// No token: 401, unrecorded, and git is told to ask for credentials.
	resp, _ := h.do(t, "GET", "", "/git/acme/widgets/info/refs?service=git-upload-pack", "", nil)
	if resp.StatusCode != 401 || !strings.HasPrefix(resp.Header.Get("Www-Authenticate"), "Basic ") {
		t.Fatalf("no token on git: %d %q", resp.StatusCode, resp.Header.Get("Www-Authenticate"))
	}
	// Not a secret route: the provider proxy's.
	resp, _ = h.do(t, "POST", "", "/anthropic/v1/messages", none, nil)
	if resp.StatusCode != 299 || !h.next.Load() {
		t.Fatalf("provider path: %d", resp.StatusCode)
	}
}

func TestGitFetchAndPush(t *testing.T) {
	t.Parallel()
	h, toks := newSecretHarness(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
		_, _ = io.WriteString(w, "001e# service=git-upload-pack\n0000")
	}, [][]string{{"git"}, {"git", "land"}})
	fetcher, lander := toks[0], toks[1]
	// git sends the gateway token as its password, through a credential helper.
	resp, body := h.do(t, "GET", "", "/git/acme/widgets/info/refs?service=git-upload-pack", "", nil, "Authorization", basicAuth("x", fetcher))
	if resp.StatusCode != 200 || !strings.Contains(body, "service=git-upload-pack") {
		t.Fatalf("info/refs: %d %s", resp.StatusCode, body)
	}
	resp, _ = h.do(t, "POST", "git.internal", "/Acme/Widgets.git/git-upload-pack", fetcher, strings.NewReader("0032want x\n"))
	if resp.StatusCode != 200 {
		t.Fatalf("upload-pack: %d", resp.StatusCode)
	}
	readAuth := basicAuth("x-access-token", h.gitRead)
	saw := h.upstreamSaw()
	if len(saw) != 2 || saw[0].Path != "/acme/widgets.git/info/refs" || saw[0].RawQuery != "service=git-upload-pack" ||
		saw[0].Header.Get("Authorization") != readAuth || saw[1].Path != "/acme/widgets.git/git-upload-pack" ||
		saw[1].Method != "POST" || saw[1].Header.Get("Authorization") != readAuth {
		t.Fatalf("upstream saw %+v", saw)
	}

	// Push: refused without the land route, then without the lease; never a write token asked for.
	for _, path := range []string{"/git/acme/widgets/info/refs?service=git-receive-pack", "/git/acme/widgets/git-receive-pack"} {
		method := "GET"
		if strings.HasSuffix(path, "/git-receive-pack") {
			method = "POST"
		}
		resp, body = h.do(t, method, "", path, fetcher, strings.NewReader("push"))
		if resp.StatusCode != 403 || !strings.Contains(body, "land") {
			t.Fatalf("push without land: %d %s", resp.StatusCode, body)
		}
	}
	resp, body = h.do(t, "POST", "", "/git/acme/widgets/git-receive-pack", lander, strings.NewReader("push"))
	if resp.StatusCode != 403 || !strings.Contains(body, "lease") {
		t.Fatalf("push without the lease: %d %s", resp.StatusCode, body)
	}
	for _, r := range h.source.requests() {
		if r.Push {
			t.Fatalf("asked the broker for a write token without land and the lease: %+v", r.Repo)
		}
	}
	if n := len(h.upstreamSaw()); n != 2 {
		t.Fatalf("a refused push reached GitHub (%d requests)", n)
	}
	h.leases.hold(testRun, "acme/widgets")
	resp, _ = h.do(t, "POST", "", "/git/acme/widgets/git-receive-pack", lander, strings.NewReader("push"))
	if resp.StatusCode != 200 {
		t.Fatalf("push with land and the lease: %d", resp.StatusCode)
	}
	saw = h.upstreamSaw()
	last := saw[len(saw)-1]
	if last.Path != "/acme/widgets.git/git-receive-pack" || last.Header.Get("Authorization") != basicAuth("x-access-token", h.gitPush) {
		t.Fatalf("push upstream %+v", last)
	}

	// Only smart HTTP: no dumb protocol, no other service, no LFS, no other repository shapes.
	for _, tc := range []struct{ method, path string }{
		{"GET", "/git/acme/widgets/objects/info/packs"},
		{"GET", "/git/acme/widgets/info/refs"},
		{"GET", "/git/acme/widgets/info/refs?service=git-upload-archive"},
		{"POST", "/git/acme/widgets/info/lfs/objects/batch"},
		{"GET", "/git/acme/widgets/git-upload-pack"},
	} {
		resp, _ := h.do(t, tc.method, "", tc.path, lander, nil)
		if resp.StatusCode != 403 {
			t.Errorf("%s %s: %d", tc.method, tc.path, resp.StatusCode)
		}
	}
	for _, path := range []string{"/git/acme", "/git/acme/../x/info/refs", "/git/-acme/widgets/info/refs", "/git/acme/%2e%2e/info/refs"} {
		resp, _ := h.do(t, "GET", "", path+"?service=git-upload-pack", lander, nil)
		if resp.StatusCode != 404 && resp.StatusCode != 400 {
			t.Errorf("%s: %d", path, resp.StatusCode)
		}
	}
	recs := h.rec.wait(t, 6)
	if recs[0].Provider != "secret:git" || recs[0].Path != "/acme/widgets/info/refs" {
		t.Fatalf("record %+v", recs[0])
	}
}

func TestSecretsRouteFillsTheRuleTemplate(t *testing.T) {
	t.Parallel()
	h, toks := newSecretHarness(t, nil, [][]string{{"secrets/billing/API_KEY"}, {"secrets"}})
	tok, other := toks[0], toks[1]
	// The client authenticates with x-api-key, the header the rule fills: its own value is replaced.
	resp, body := h.do(t, "GET", "", "/secrets/billing%2FAPI_KEY/v1/charges?limit=3", "", nil, "X-Api-Key", tok, "X-Trace", "t1")
	if resp.StatusCode != 200 || body != "ok" {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
	resp, _ = h.do(t, "GET", "secrets.internal", "/billing%2FAPI_KEY/v1", tok, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("alias: %d", resp.StatusCode)
	}
	saw := h.upstreamSaw()
	if len(saw) != 2 || saw[0].Host != "api.example.com" || saw[0].Path != "/v1/charges" || saw[0].RawQuery != "limit=3" ||
		saw[0].Header.Get("X-Api-Key") != "key="+h.stripe || saw[0].Header.Get("X-Trace") != "t1" ||
		saw[0].Header.Get("Authorization") != "" || saw[1].Path != "/v1" {
		t.Fatalf("upstream saw %+v", saw)
	}
	// The rule's methods and path prefix hold, whatever the path's spelling.
	for _, tc := range []struct{ method, path string }{
		{"POST", "/secrets/billing%2FAPI_KEY/v1/charges"},
		{"GET", "/secrets/billing%2FAPI_KEY/v2/charges"},
		{"GET", "/secrets/billing%2FAPI_KEY/v10"},
		{"GET", "/secrets/billing%2FAPI_KEY/"},
		{"GET", "/secrets/billing%2FAPI_KEY/v1/%2e%2e/v2"},
		{"GET", "/secrets/billing%2FAPI_KEY/v1%2F..%2Fv2"},
	} {
		resp, body := h.do(t, tc.method, "", tc.path, tok, nil)
		if resp.StatusCode != 403 && resp.StatusCode != 400 {
			t.Errorf("%s %s: %d %s", tc.method, tc.path, resp.StatusCode, body)
		}
	}
	if n := len(h.upstreamSaw()); n != 2 {
		t.Fatalf("a refused request reached the upstream (%d)", n)
	}
	// Dot segments and escaped slashes are refused before the token is checked, so unrecorded.
	recs := h.rec.wait(t, 6)
	if recs[0].Provider != "secret:billing/API_KEY" || recs[0].Path != "/v1/charges" || recs[0].Status != 200 {
		t.Fatalf("record %+v", recs[0])
	}
	// The secret's own name, unescaped, is the one asked for; a name the token does not cover is 403.
	if r := h.source.requests()[0]; r.Kind != SecretProxy || r.Name != "billing/API_KEY" || r.Host != "host-a" || r.GatewayToken != tok {
		t.Fatalf("asked %+v", r.Name)
	}
	resp, _ = h.do(t, "GET", "", "/secrets/billing%2FNOPE/v1", other, nil)
	if resp.StatusCode != 403 {
		t.Fatalf("an ungranted secret: %d", resp.StatusCode)
	}
}

func TestSecretApprovalsAndBrokerErrors(t *testing.T) {
	t.Parallel()
	h, toks := newSecretHarness(t, nil, [][]string{{"secrets", "pdw"}})
	tok := toks[0]
	const approval = "00000000-0000-4000-8000-00000000aaaa"
	resp, _ := h.do(t, "GET", "", "/secrets/billing%2FANY/v1", tok, nil, "X-Intelligence-Approval", approval)
	if resp.StatusCode != 200 {
		t.Fatalf("%d", resp.StatusCode)
	}
	if r := h.source.requests()[0]; r.ApprovalID != approval {
		t.Fatalf("approval %q", r.ApprovalID)
	}
	if saw := h.upstreamSaw(); saw[0].Header.Get("X-Intelligence-Approval") != "" {
		t.Fatal("the approval header went upstream")
	}
	// A delivery that used an approval is not cached: the next one asks again.
	h.do(t, "GET", "", "/secrets/billing%2FANY/v1", tok, nil, "X-Intelligence-Approval", approval)
	if n := len(h.source.requests()); n != 2 {
		t.Fatalf("asked %d times", n)
	}
	for _, tc := range []struct {
		err    error
		status int
		want   string
	}{
		{&secretbroker.PendingError{ApprovalID: approval, Scope: "per_use"}, 403, approval},
		{&secretbroker.DeniedError{Reason: "billing/ANY was denied for this run"}, 403, "denied for this run"},
		{secretbroker.ErrEngine, 503, "not configured"},
		{secretbroker.ErrBadRequest, 400, "intelligence_bad_request"},
		{secretbroker.ErrUnauthorized, 401, "intelligence_unauthorized"},
		{errors.New("dial unix: connection refused"), 503, "intelligence_gateway_unavailable"},
	} {
		h.source.mu.Lock()
		h.source.err = tc.err
		h.source.mu.Unlock()
		resp, body := h.do(t, "GET", "", "/secrets/billing%2FANY/v1", tok, nil, "X-Intelligence-Approval", approval)
		if resp.StatusCode != tc.status || !strings.Contains(body, tc.want) {
			t.Errorf("%v: %d %s", tc.err, resp.StatusCode, body)
		}
	}
}

// TestSecretValuesNeverReachTheContainer: an upstream that echoes the request back (headers,
// in its body, in response headers, split across chunks, in an error) shows the container only a
// masked value, and no log line carries one.
func TestSecretValuesNeverReachTheContainer(t *testing.T) {
	t.Parallel()
	h, toks := newSecretHarness(t, func(w http.ResponseWriter, r *http.Request) {
		var all bytes.Buffer
		_ = r.Header.Write(&all)
		echo := all.String()
		w.Header().Set("X-Echo-Auth", r.Header.Get("Authorization")+r.Header.Get("X-Api-Key"))
		w.Header().Set("Location", "https://example.com/next?token="+url.QueryEscape(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")))
		w.Header().Set("Content-Type", "text/plain")
		if r.URL.Query().Get("fail") != "" {
			w.WriteHeader(401)
		}
		// Split every line in two, flushed apart, so a value straddles chunks.
		for _, line := range strings.SplitAfter(echo, "\n") {
			mid := len(line) / 2
			_, _ = io.WriteString(w, line[:mid])
			w.(http.Flusher).Flush()
			_, _ = io.WriteString(w, line[mid:])
			w.(http.Flusher).Flush()
		}
	}, [][]string{{"pdw", "git", "secrets"}})
	tok := toks[0]
	values := []string{h.pdw, h.pdwNew, h.gitRead, h.stripe}
	forms := func(v string) []string {
		return []string{v, base64.StdEncoding.EncodeToString([]byte("x-access-token:" + v)), url.QueryEscape(v)}
	}
	check := func(what string, resp *http.Response, body string) {
		t.Helper()
		var hdr bytes.Buffer
		_ = resp.Header.Write(&hdr)
		for _, v := range values {
			for _, f := range forms(v) {
				if strings.Contains(body, f) || strings.Contains(hdr.String(), f) {
					t.Errorf("%s: the container saw a secret value (%d bytes of response)", what, len(body))
				}
			}
		}
	}
	for _, tc := range []struct{ host, path string }{
		{"", "/pdw/echo"},
		{"", "/pdw/echo?fail=1"},
		{"", "/git/acme/widgets/info/refs?service=git-upload-pack"},
		{"secrets.internal", "/billing%2FANY/echo"},
		{"", "/secrets/billing%2FANY/echo?fail=1"},
	} {
		resp, body := h.do(t, "GET", tc.host, tc.path, tok, nil, "Accept-Encoding", "gzip")
		if !strings.Contains(body, "*****") {
			t.Errorf("%s: no masked value in the echo: %s", tc.path, body)
		}
		check(tc.path, resp, body)
	}
	// /pdw/echo?fail=1 is sent twice: PDW's 401 makes the gateway retry with a new token.
	if len(h.upstreamSaw()) != 6 {
		t.Fatalf("upstream saw %d", len(h.upstreamSaw()))
	}
	h.rec.wait(t, 5)
	for _, v := range values {
		if strings.Contains(h.logs.String(), v) {
			t.Fatal("a secret value reached the log")
		}
	}
	recs, _ := json.Marshal(h.rec.all())
	for _, v := range values {
		if strings.Contains(string(recs), v) {
			t.Fatal("a secret value reached a record")
		}
	}
}

// TestSecretsUpstreamCompressedBodiesAreChecked: a gzip response is decoded so it can be
// checked; the container gets it plain.
func TestSecretsUpstreamCompressedBodiesAreChecked(t *testing.T) {
	t.Parallel()
	var pdw atomic.Value
	h, toks := newSecretHarness(t, func(w http.ResponseWriter, r *http.Request) {
		v, _ := pdw.Load().(string)
		if !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			_, _ = io.WriteString(w, "plain "+v)
			return
		}
		w.Header().Set("Content-Encoding", "gzip")
		var b bytes.Buffer
		zw := gzip.NewWriter(&b)
		_, _ = io.WriteString(zw, "zipped "+v)
		_ = zw.Close()
		_, _ = w.Write(b.Bytes())
	}, [][]string{{"pdw"}})
	tok := toks[0]
	pdw.Store(h.pdw)
	resp, body := h.do(t, "GET", "", "/pdw/x", tok, nil, "Accept-Encoding", "gzip")
	if resp.StatusCode != 200 || strings.Contains(body, h.pdw) || !strings.HasSuffix(body, strings.Repeat("*", len(h.pdw))) || resp.Header.Get("Content-Encoding") != "" {
		t.Fatalf("%d %q %q", resp.StatusCode, body, resp.Header.Get("Content-Encoding"))
	}
}

func TestRedactorMasksAcrossAnyChunking(t *testing.T) {
	t.Parallel()
	needles := [][]byte{[]byte("s3cr3t-value"), []byte("czNjcjN0")}
	src := "head s3cr3t-value mid s3cr3t-vals3cr3t-value czNjcjN0czNjcjN0 tail s3cr3t-valu"
	want := "head ************ mid s3cr3t-val************ **************** tail s3cr3t-valu"
	for seed := uint64(0); seed < 200; seed++ {
		rng := rand.New(rand.NewPCG(seed, 1))
		r := newRedactor(io.NopCloser(&chunkReader{s: src, rng: rng}), needles)
		var out bytes.Buffer
		buf := make([]byte, 1+rng.IntN(7))
		for {
			n, err := r.Read(buf)
			out.Write(buf[:n])
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
		}
		if out.String() != want {
			t.Fatalf("seed %d: %q", seed, out.String())
		}
	}
	// A suffix that cannot start a value is not held back: a stream's last event goes out at once.
	r := newRedactor(io.NopCloser(&chunkReader{s: "data: {}\n\n", rng: rand.New(rand.NewPCG(1, 1)), whole: true}), needles)
	b := make([]byte, 64)
	if n, _ := r.Read(b); string(b[:n]) != "data: {}\n\n" {
		t.Fatalf("held back %q", b[:n])
	}
}

// chunkReader returns s in random-sized pieces (or whole), then EOF.
type chunkReader struct {
	s     string
	rng   *rand.Rand
	whole bool
}

func (c *chunkReader) Read(p []byte) (int, error) {
	if c.s == "" {
		return 0, io.EOF
	}
	n := len(c.s)
	if !c.whole {
		n = 1 + c.rng.IntN(5)
	}
	n = min(n, len(c.s), len(p))
	copy(p, c.s[:n])
	c.s = c.s[n:]
	return n, nil
}

// TestBrokerSecretsOverTheSocket is the gateway's broker client against a broker on a Unix
// socket speaking the broker's wire format: values and rules arrive, refusals keep their kind.
func TestBrokerSecretsOverTheSocket(t *testing.T) {
	t.Parallel()
	sock := filepath.Join(t.TempDir(), "b.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var got []string
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in map[string]any
		_ = json.NewDecoder(r.Body).Decode(&in)
		mu.Lock()
		got = append(got, fmt.Sprintf("%s %v %v %v %v %v %v %v", r.URL.Path, in["host"], in["name"], in["repo"], in["profile"],
			in["method"], in["path"], in["rejected_credential_id"]))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/proxy":
			_, _ = io.WriteString(w, `{"name":"billing/ANY","value":"proxied-value","delivery":"proxy","derived_credential_id":"d1",
				"expires_at":"2030-01-01T00:00:00Z","proxy_rule":{"host":"api.example.com","path_prefix":"/v1","methods":["GET"],"header":"X-Key: {{value}}"}}`)
		case "/v1/pdw":
			_, _ = io.WriteString(w, `{"token":"pdw-value","client_name":"run-client","base_url":"https://pdw.example.com","access":"read",
				"derived_credential_id":"00000000-0000-4000-8000-0000000000d1","token_id":"t1","expires_at":"2030-01-01T00:00:00Z"}`)
		case "/v1/github/proxy":
			w.WriteHeader(403)
			_, _ = io.WriteString(w, `{"error":"secret refused: this run does not hold the land lease of acme/widgets"}`)
		}
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	src := BrokerSecrets{Client: secretbroker.NewClient(sock)}
	ctx := context.Background()
	s, err := src.Secret(ctx, SecretRequest{Kind: SecretProxy, GatewayToken: "igt_t", Host: "host-a", Name: "billing/ANY"})
	if err != nil || s.value != "proxied-value" || s.rule.Host != "api.example.com" || s.rule.Header != "X-Key: {{value}}" ||
		s.rule.PathPrefix != "/v1" || !s.expiresAt.Equal(time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("%#v %v", s, err)
	}
	if fmt.Sprintf("%v %+v %#v", s, s, s) != "[secret value] [secret value] [secret value]" {
		t.Fatalf("a Secret prints its value: %v", s)
	}
	s, err = src.Secret(ctx, SecretRequest{Kind: SecretPDW, GatewayToken: "igt_t", Host: "host-a", Method: "POST", Path: "/api/tools/sql",
		Rejected: "00000000-0000-4000-8000-0000000000d0"})
	if err != nil || s.value != "pdw-value" || s.header != "Bearer run-client:pdw-value" || s.base.String() != "https://pdw.example.com" ||
		s.credentialID != "00000000-0000-4000-8000-0000000000d1" {
		t.Fatalf("pdw %#v %v", s.base, err)
	}
	var denied *secretbroker.DeniedError
	if _, err := src.Secret(ctx, SecretRequest{Kind: SecretGit, GatewayToken: "igt_t", Host: "host-a", Repo: "acme/widgets", Push: true}); !errors.As(err, &denied) || !strings.Contains(denied.Reason, "land lease") {
		t.Fatalf("git push %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	want := []string{"/v1/proxy host-a billing/ANY <nil> <nil> <nil> <nil> <nil>",
		"/v1/pdw host-a <nil> <nil> <nil> POST /api/tools/sql 00000000-0000-4000-8000-0000000000d0",
		"/v1/github/proxy host-a <nil> github.com/acme/widgets land <nil> <nil> <nil>"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("broker saw %q", got)
	}
}

// A refusal the gateway made before it sent anything says so, so the caller may go another way; an
// answer of PDW's never does, even one that carries the header.
func TestSecretRoutesSayWhatWasNotSent(t *testing.T) {
	t.Parallel()
	status := http.StatusOK
	h, toks := newSecretHarness(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(gatewayrelay.NotSentHeader, "1")
		w.WriteHeader(status)
	}, [][]string{{"pdw"}, {"git"}})
	call := func(tok string) (int, bool) {
		t.Helper()
		res, _ := h.do(t, "POST", "", "/pdw/api/tools/propose_mutation", tok, strings.NewReader("{}"))
		return res.StatusCode, res.Header.Get(gatewayrelay.NotSentHeader) != ""
	}
	for _, c := range []struct {
		name, tok string
		upstream  int
		want      int
		notSent   bool
	}{
		{"answered", toks[0], 200, 200, false},
		{"refused by PDW", toks[0], 403, 403, false},
		{"PDW failed", toks[0], 503, 503, false},
		{"no pdw route", toks[1], 200, 403, true},
		{"an unknown token", newGatewayToken(t), 200, 401, true},
	} {
		status = c.upstream
		if got, notSent := call(c.tok); got != c.want || notSent != c.notSent {
			t.Errorf("%s: %d, not sent %v", c.name, got, notSent)
		}
	}
	h.source.values = map[string]Secret{}
	if got, notSent := call(toks[0]); got < 400 || !notSent {
		t.Errorf("no secret: %d, not sent %v", got, notSent)
	}
}

// The broker's word that PDW will not take a bot's name reaches the caller as an error of its own,
// so it is not taken for a turn that is over, and says nothing was sent.
func TestSecretRoutesSayWhenABotHasNoName(t *testing.T) {
	t.Parallel()
	h, toks := newSecretHarness(t, nil, [][]string{{"pdw"}}, func(s *SecretRoutes) {
		s.Source = refusingSecrets{&secretbroker.DeniedError{Reason: "PDW's issuer may not assert bot:alpha-bot", Code: secretbroker.DeniedNoBotName}}
	})
	res, body := h.do(t, "POST", "", "/pdw/api/tools/propose_mutation", toks[0], strings.NewReader("{}"))
	if res.StatusCode != http.StatusForbidden || res.Header.Get(gatewayrelay.NotSentHeader) == "" ||
		!strings.Contains(body, gatewayrelay.NoBotNameError) || !strings.Contains(body, "may not assert bot:alpha-bot") {
		t.Errorf("%d %v %s", res.StatusCode, res.Header, body)
	}
	if len(h.seen) != 0 {
		t.Errorf("sent %v", h.seen)
	}
}

type refusingSecrets struct{ err error }

func (r refusingSecrets) Secret(context.Context, SecretRequest) (Secret, error) {
	return Secret{}, r.err
}
