package gateway

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/zachlatta/intelligence/internal/gatewayauth"
)

// googleExpect is the manifest's expectation for a Cloud Code SSE fixture: the last chunk's
// usageMetadata, which is cumulative.
type googleExpect struct {
	Model string `json:"model"`
	Usage struct {
		PromptTokenCount        int64 `json:"promptTokenCount"`
		CandidatesTokenCount    int64 `json:"candidatesTokenCount"`
		TotalTokenCount         int64 `json:"totalTokenCount"`
		CachedContentTokenCount int64 `json:"cachedContentTokenCount"`
		ThoughtsTokenCount      int64 `json:"thoughtsTokenCount"`
	} `json:"usage"`
}

func googleManifest(t *testing.T, name string) googleExpect {
	t.Helper()
	var m struct {
		Fixtures map[string]struct {
			Expect googleExpect `json:"expect"`
		} `json:"fixtures"`
	}
	if err := json.Unmarshal(fixture(t, "manifest.json"), &m); err != nil {
		t.Fatal(err)
	}
	e := m.Fixtures[name].Expect
	if e.Model == "" || e.Usage.TotalTokenCount == 0 {
		t.Fatalf("%s: not in the manifest", name)
	}
	return e
}

// checkGoogleUsage: the gateway's classes add up to Google's total. Input is the prompt less its
// cached part, and output is the candidates plus the thoughts (reasoning is the thoughts' share).
func checkGoogleUsage(t *testing.T, what string, u Usage, want googleExpect) {
	t.Helper()
	w := want.Usage
	if u.Model != want.Model || u.InputTokens != w.PromptTokenCount-w.CachedContentTokenCount ||
		u.CacheReadTokens != w.CachedContentTokenCount || u.CacheWriteTokens != 0 ||
		u.OutputTokens != w.CandidatesTokenCount+w.ThoughtsTokenCount || u.ReasoningTokens != w.ThoughtsTokenCount {
		t.Errorf("%s: usage %+v, want %+v", what, u, w)
	}
	if total := u.InputTokens + u.CacheReadTokens + u.OutputTokens; total != w.TotalTokenCount {
		t.Errorf("%s: classes add to %d, want totalTokenCount %d", what, total, w.TotalTokenCount)
	}
}

func TestGoogleUsageMatchesFixtures(t *testing.T) {
	t.Parallel()
	p := Google(nil)
	for _, name := range []string{"google/stream-generate-content-text.sse", "google/stream-generate-content-tool-call.sse"} {
		want := googleManifest(t, name)
		body := fixture(t, name)
		for _, enc := range []string{"", "gzip"} {
			in := body
			if enc == "gzip" {
				in = gzipped(t, body)
			}
			parser := p.newParser()
			if err := parseResponse(parser, "text/event-stream", enc, bytes.NewReader(in)); err != nil {
				t.Fatalf("%s %q: %v", name, enc, err)
			}
			checkGoogleUsage(t, name+" "+enc, parser.usage(), want)
		}
	}
}

// usageMetadata is cumulative: the last chunk that carries it wins, never a sum, and a chunk
// without it (the trailing safety signals) changes nothing.
func TestGoogleUsageTakesTheLastChunkNotTheSum(t *testing.T) {
	t.Parallel()
	sse := `data: {"response":{"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":1,"totalTokenCount":101},"modelVersion":"m1"}}

data: {"response":{"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":9,"totalTokenCount":112,"thoughtsTokenCount":3,"toolUsePromptTokenCount":0},"modelVersion":"m1"}}

data: {"response":{},"metadata":{}}

`
	parser := Google(nil).newParser()
	if err := parseResponse(parser, "text/event-stream", "", strings.NewReader(sse)); err != nil {
		t.Fatal(err)
	}
	if u := parser.usage(); u != (Usage{Model: "m1", InputTokens: 100, OutputTokens: 12, ReasoningTokens: 3}) {
		t.Errorf("usage %+v", u)
	}

	// A JSON body (generateContent, not streamed) carries it the same way.
	parser = Google(nil).newParser()
	body := `{"response":{"usageMetadata":{"promptTokenCount":7,"cachedContentTokenCount":2,"candidatesTokenCount":5,"totalTokenCount":12},"modelVersion":"m2"}}`
	if err := parseResponse(parser, "application/json; charset=UTF-8", "", strings.NewReader(body)); err != nil {
		t.Fatal(err)
	}
	if u := parser.usage(); u != (Usage{Model: "m2", InputTokens: 5, CacheReadTokens: 2, OutputTokens: 5}) {
		t.Errorf("JSON usage %+v", u)
	}
}

// newGoogleHarness is a harness whose gateway serves the Google adapter, its token allowing
// antigravity.
func newGoogleHarness(t *testing.T, upstream http.Handler) *harness {
	t.Helper()
	h := newHarness(t, upstream)
	u, _ := url.Parse(h.upstream.URL)
	h.proxy.Providers = []*Provider{Anthropic(u), OpenAI(u), Google(u)}
	h.verifier.grants[h.token] = gatewayauth.Grant{CredentialID: "00000000-0000-4000-8000-0000000000c1", AccountID: 1, Host: "host-a",
		Providers: []string{"antigravity"}}
	return h
}

// agyRequest is a Cloud Code request as agy sends it with CLOUD_CODE_URL=<gateway>/google (T0.1's
// recorded headers), with token as its bearer: the placeholder credential's access token.
func agyRequest(t *testing.T, h *harness, exchangeName, token string, body io.Reader) *http.Request {
	t.Helper()
	ex := readExchange(t, exchangeName)
	req := h.request(t, ex.Method, "/google"+ex.Path, token, body)
	for k, v := range ex.RequestHeaders {
		switch strings.ToLower(k) {
		case "authorization", "content-length":
		default:
			req.Header.Set(k, v)
		}
	}
	return req
}

func TestGoogleSwapsTheBearerAndRecordsUsageFromAReplayedFixture(t *testing.T) {
	t.Parallel()
	const name = "google/stream-generate-content-text.sse"
	want := googleManifest(t, name)
	sse := fixture(t, name)
	ex := readExchange(t, "google/stream-generate-content.exchange.json")
	type seen struct {
		method, uri string
		header      http.Header
		body        []byte
	}
	got := make(chan seen, 1)
	h := newGoogleHarness(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got <- seen{r.Method, r.URL.RequestURI(), r.Header.Clone(), b}
		for k, v := range ex.ResponseHeaders {
			w.Header().Set(k, v)
		}
		w.Header().Set("Set-Cookie", "NID=1; Domain=.googleapis.com")
		w.WriteHeader(ex.Status)
		for b := sse; len(b) > 0; {
			n := min(173, len(b))
			_, _ = w.Write(b[:n])
			w.(http.Flusher).Flush()
			b = b[n:]
		}
	}))
	reqBody := `{"project":"p","model":"gemini-4-neon","request":{"sessionId":"s"}}`
	req := agyRequest(t, h, "google/stream-generate-content.exchange.json", h.token, strings.NewReader(reqBody))
	req.Header.Set("Cookie", "NID=0")
	resp, err := rawClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	respBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || !bytes.Equal(respBody, sse) {
		t.Fatalf("status %d, body %d bytes: want 200 and the stream byte for byte", resp.StatusCode, len(respBody))
	}
	s := <-got
	if s.method != "POST" || s.uri != "/v1internal:streamGenerateContent?alt=sse" || string(s.body) != reqBody {
		t.Errorf("upstream got %s %s %q", s.method, s.uri, s.body)
	}
	if a := s.header.Values("Authorization"); len(a) != 1 || a[0] != "Bearer "+h.access {
		t.Errorf("upstream Authorization is not the login's bearer alone (%d values)", len(a))
	}
	if s.header.Get("Cookie") != "" {
		t.Error("the client's cookie reached Google")
	}
	if ua := s.header.Get("User-Agent"); !strings.HasPrefix(ua, "antigravity/cli/") {
		t.Errorf("upstream User-Agent %q, want agy's passed through", ua)
	}
	if resp.Header.Get("Set-Cookie") != "" {
		t.Error("Google's Set-Cookie reached the client")
	}
	recs := h.rec.wait(t, 1)
	r := recs[0]
	if r.Provider != "antigravity" || r.Path != "/v1internal:streamGenerateContent" || r.Status != 200 || r.LoginID == "" {
		t.Errorf("record %+v", r)
	}
	checkGoogleUsage(t, "recorded", r.Usage, want)
	if strings.Contains(h.logs.String(), h.token) || strings.Contains(h.logs.String(), h.access) {
		t.Error("a token reached the log")
	}
}

func TestGoogleGenerateContentJSON(t *testing.T) {
	t.Parallel()
	const path = "/v1internal:generateContent"
	const media = "application/json; charset=utf-8"
	// Even an agent-shaped label is session evidence only on the streaming RPC.
	body := agyBody(agentRequestID(genNative), "agent")
	for _, tc := range []struct {
		name   string
		status int
		reply  string
		usage  Usage
	}{
		{"success", http.StatusOK, `{"response":{"modelVersion":"example-revision","candidates":[{"content":{"parts":[{"text":"sample answer"}]}}],
			"usageMetadata":{"promptTokenCount":31,"cachedContentTokenCount":9,"toolUsePromptTokenCount":4,
			"candidatesTokenCount":13,"thoughtsTokenCount":5,"totalTokenCount":53}}}`,
			Usage{Model: "example-revision", InputTokens: 26, CacheReadTokens: 9, OutputTokens: 18, ReasoningTokens: 5}},
		{"upstream error", http.StatusBadRequest, `{"error":{"status":"INVALID_ARGUMENT","message":"sample error"}}`, Usage{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			auth := make(chan []string, 2)
			h := newGoogleHarness(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				auth <- r.Header.Values("Authorization")
				b, err := io.ReadAll(r.Body)
				if err != nil || r.Method != "POST" || r.URL.RequestURI() != path || string(b) != body {
					t.Errorf("unexpected upstream request: %s %s, read error %v", r.Method, r.URL, err)
				}
				w.Header().Set("Content-Type", media)
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.reply)
			}))
			grant := h.verifier.grants[h.token]
			grant.RunID = genOther
			h.verifier.add(h.token, grant)
			req := h.request(t, "POST", "/google"+path, h.token, strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			resp, err := rawClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = resp.Body.Close() }()
			b, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != tc.status || string(b) != tc.reply || resp.Header.Get("Content-Type") != media || len(auth) != 1 {
				t.Fatalf("status %d, body %s, upstream hits %d, content type %q", resp.StatusCode, b, len(auth), resp.Header.Get("Content-Type"))
			}
			if a := <-auth; len(a) != 1 || a[0] != "Bearer "+h.access {
				t.Error("expected only the login's bearer")
			}
			r := h.rec.wait(t, 1)[0]
			if r.Provider != antigravity || r.Path != path || r.Status != tc.status || r.LoginID == "" ||
				r.RunID != grant.RunID || r.Host != grant.Host || r.AccountID != grant.AccountID || r.CredentialID != grant.CredentialID ||
				r.BytesUp != int64(len(body)) || r.BytesDown != int64(len(tc.reply)) || r.Usage != tc.usage {
				t.Errorf("unexpected record: %+v", r)
			}
			if r.Generation != "" || r.ClientSession != "" || r.ClientSessionState != SessionAbsent {
				t.Errorf("unexpected generation or session: %+v", r)
			}
		})
	}
}

func TestGoogleGenerateContentDenied(t *testing.T) {
	t.Parallel()
	const path = "/google/v1internal:generateContent"
	var hits atomic.Int32
	h := newGoogleHarness(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	other := newGatewayToken(t)
	grant := h.verifier.grants[h.token]
	grant.Providers = []string{"claude"}
	h.verifier.add(other, grant)
	for _, tc := range []struct {
		name, method, path, token string
		status                    int
	}{
		{"wrong method", "GET", path, h.token, http.StatusForbidden},
		{"other RPC", "POST", "/google/v1internal:otherMethod", h.token, http.StatusForbidden},
		{"suffix", "POST", path + "/", h.token, http.StatusForbidden},
		{"escaped", "POST", "/google/v1internal%3AgenerateContent", h.token, http.StatusForbidden},
		{"missing", "POST", path, "", http.StatusUnauthorized},
		{"invalid", "POST", path, newGatewayToken(t), http.StatusUnauthorized},
		{"wrong provider", "POST", path, other, http.StatusForbidden},
	} {
		resp, err := rawClient.Do(h.request(t, tc.method, tc.path, tc.token, nil))
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != tc.status || hits.Load() != 0 {
			t.Errorf("%s: status %d, want %d, upstream hits %d, want 0", tc.name, resp.StatusCode, tc.status, hits.Load())
		}
	}
}

func TestGoogleAllowsOnlyCloudCodeRPCs(t *testing.T) {
	t.Parallel()
	hits := make(chan string, 16)
	h := newGoogleHarness(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits <- r.Method + " " + r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, "{}")
	}))
	for _, rpc := range []string{"loadCodeAssist", "fetchAdminControls", "fetchUserInfo", "fetchAvailableModels",
		"listExperiments", "retrieveUserQuotaSummary", "writeTrajectoryAcls", "generateContent", "streamGenerateContent"} {
		resp, err := rawClient.Do(h.request(t, "POST", "/google/v1internal:"+rpc, h.token, strings.NewReader("{}")))
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Errorf("POST %s: status %d, want 200", rpc, resp.StatusCode)
		}
		if got := <-hits; got != "POST /v1internal:"+rpc {
			t.Errorf("upstream got %q", got)
		}
	}
	for _, path := range []string{"/google/v1internal:setCodeAssistGlobalUserSetting", "/google/v1/projects", "/google/v1internal%3AloadCodeAssist"} {
		resp, err := rawClient.Do(h.request(t, "POST", path, h.token, strings.NewReader("{}")))
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden || !strings.Contains(string(b), errForbidden) {
			t.Errorf("POST %s: status %d %q, want 403 in Google's error shape", path, resp.StatusCode, b)
		}
		var e struct {
			Error struct {
				Message string `json:"message"`
				Status  string `json:"status"`
			} `json:"error"`
		}
		if json.Unmarshal(b, &e) != nil || e.Error.Status != errForbidden || e.Error.Message == "" {
			t.Errorf("POST %s: error body %q is not Google's shape", path, b)
		}
	}
	// A token for another provider is refused.
	h.verifier.grants[h.token] = gatewayauth.Grant{AccountID: 1, Host: "host-a", Providers: []string{"claude"}}
	resp, err := rawClient.Do(h.request(t, "POST", "/google/v1internal:loadCodeAssist", h.token, strings.NewReader("{}")))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("a claude-only token: status %d, want 403", resp.StatusCode)
	}
	select {
	case got := <-hits:
		t.Errorf("a refused request reached Google: %s", got)
	default:
	}
}
