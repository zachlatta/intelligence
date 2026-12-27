package gateway

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/gatewayauth"
	"github.com/zachlatta/intelligence/internal/subbroker"
)

// groupFixture is the gateway's Cloud Code route with a Router over antigravity logins, in front of
// a fake Google that refuses the models it is told to on the logins it is told to. The logins'
// names sort a first, so with nothing else to choose by a session starts on a.
type groupFixture struct {
	dbFixture
	router *Router
	rec    *memRecorder
	gw     *httptest.Server
	token  string
	logins map[string]subbroker.Login

	mu      sync.Mutex
	names   map[string]string       // access token → login name
	refuse  map[string]http.Handler // "login word": how a generation whose body has the word is refused
	reached []string                // "login rpc model" of each request that came upstream
}

func newGroupFixture(t *testing.T, logins ...string) *groupFixture {
	t.Helper()
	f := &groupFixture{dbFixture: newDBFixture(t), rec: &memRecorder{}, logins: map[string]subbroker.Login{},
		names: map[string]string{}, refuse: map[string]http.Handler{}}
	for _, name := range logins {
		access := newAccessToken(t)
		f.logins[name] = f.enrollAntigravity(t, name+"@example.com", access, f.clk.now().Add(30*24*time.Hour))
		f.names[access] = name
	}
	sse := fixture(t, "google/stream-generate-content-text.sse")
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var sent struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(b, &sent)
		_, rpc, _ := strings.Cut(r.URL.Path, ":")
		f.mu.Lock()
		login := f.names[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
		f.reached = append(f.reached, strings.TrimSpace(login+" "+rpc+" "+sent.Model))
		var refusal http.Handler
		for k, h := range f.refuse {
			on, word, _ := strings.Cut(k, " ")
			if on == login && strings.Contains(sent.Model, word) && strings.Contains(strings.ToLower(rpc), "generatecontent") {
				refusal = h
			}
		}
		f.mu.Unlock()
		switch {
		case refusal != nil:
			refusal.ServeHTTP(w, r)
		case rpc == "streamGenerateContent":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write(sse)
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{}`)
		}
	}))
	t.Cleanup(upstream.Close)
	u, _ := url.Parse(upstream.URL)
	verifier := &fakeVerifier{grants: map[string]gatewayauth.Grant{}}
	f.router = &Router{DB: f.pool(t), Box: f.box, Now: f.clk.now, Logf: t.Logf, QuotaWait: slowHost}
	proxy := &Proxy{Providers: []*Provider{Google(u)}, Verifier: verifier, WhoIs: &fakeWhoIs{host: "host-a"},
		Router: f.router, Recorder: f.rec, Logf: t.Logf, Now: f.clk.now}
	f.gw = httptest.NewServer(proxy)
	t.Cleanup(f.gw.Close)
	f.token = newGatewayToken(t)
	verifier.add(f.token, gatewayauth.Grant{AccountID: 1, Host: "host-a", Providers: []string{"antigravity"},
		ExpiresAt: f.clk.now().Add(20 * 24 * time.Hour)})
	return f
}

// refuses makes Google answer login's generations on models with word in their name with 429 and
// body; an empty body ends the refusal.
func (f *groupFixture) refuses(login, word, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if body == "" {
		delete(f.refuse, login+" "+word)
		return
	}
	f.refuse[login+" "+word] = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, body)
	})
}

// upstream is what reached Google since the last call.
func (f *groupFixture) upstream() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := strings.Join(f.reached, ", ")
	f.reached = nil
	return out
}

func (f *groupFixture) call(t *testing.T, rpc, body string) routedResponse {
	t.Helper()
	req, _ := http.NewRequest("POST", f.gw.URL+"/google/v1internal:"+rpc, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+f.token)
	resp, err := rawClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return routedResponse{resp.StatusCode, resp.Header, string(b)}
}

func (f *groupFixture) generate(t *testing.T, model string) routedResponse {
	t.Helper()
	return f.call(t, "streamGenerateContent", `{"project":"p","model":"`+model+`","request":{"contents":[]}}`)
}

// want calls and checks the status and what reached Google.
func (f *groupFixture) want(t *testing.T, r routedResponse, status int, upstream string) {
	t.Helper()
	if got := f.upstream(); r.status != status || got != upstream {
		t.Fatalf("status %d, upstream saw %q: want %d and %q\n%s", r.status, got, status, upstream, r.body)
	}
}

// meter stores a reading of login a's window, observed age ago and resetting in left.
func (f *groupFixture) meter(t *testing.T, window string, used float64, age, left time.Duration) {
	t.Helper()
	seconds := map[string]int{"5h": 5 * 3600, "7d": 7 * 86400}[window[strings.LastIndexByte(window, '/')+1:]]
	at := f.clk.now().Add(-age)
	if _, err := f.d.Owner.Exec(t.Context(), `INSERT INTO usage_accounts (provider, account, label, first_seen, last_seen)
		VALUES ('antigravity', 'a@example.com', 'a', $1, $1) ON CONFLICT DO NOTHING`, at); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.Owner.Exec(t.Context(), `INSERT INTO usage_readings (provider, account, window_id, window_seconds, used_pct, resets_at, first_observed, last_observed)
		VALUES ('antigravity', 'a@example.com', $1, $2, $3, $4, $5, $5)`, window, seconds, used, f.clk.now().Add(left), at); err != nil {
		t.Fatal(err)
	}
}

const (
	claudeModel = "claude-opus-5-5-medium"
	geminiModel = "gemini-4-neon-medium"
	bareRefusal = `{"error":{"code":429,"message":"Resource has been exhausted (e.g. check quota).","status":"RESOURCE_EXHAUSTED"}}`
)

// One used-up model group refuses only its own generations: with one login, Google's 429 to a
// Claude model leaves Gemini generations and every other call working, and the group's next
// generation is refused here, saying which group is used up and until when.
func TestAUsedUpModelGroupLeavesTheRestOfTheLoginWorking(t *testing.T) {
	t.Parallel()
	f := newGroupFixture(t, "a")
	f.meter(t, "claude-gpt/5h", 100, time.Minute, 2*time.Hour)
	f.meter(t, "gemini/5h", 11, time.Minute, 2*time.Hour)
	f.refuses("a", "claude", bareRefusal)
	if r := f.generate(t, claudeModel); r.status != 429 {
		t.Fatalf("the used-up model: %d %s", r.status, r.body)
	}
	f.upstream()
	f.want(t, f.generate(t, geminiModel), 200, "a streamGenerateContent "+geminiModel)
	for _, rpc := range []string{"fetchAvailableModels", "loadCodeAssist", "listExperiments", "retrieveUserQuotaSummary"} {
		f.want(t, f.call(t, rpc, `{}`), 200, "a "+rpc)
	}
	r := f.generate(t, claudeModel)
	f.want(t, r, 429, "")
	until := f.clk.now().Add(2 * time.Hour).UTC().Format(time.RFC3339)
	var e struct {
		Error struct{ Message, Status string }
	}
	if err := json.Unmarshal([]byte(r.body), &e); err != nil || e.Error.Status != "intelligence_no_login" ||
		!strings.Contains(e.Error.Message, "claude-gpt model group") || !strings.Contains(e.Error.Message, "used up") ||
		!strings.Contains(e.Error.Message, until) || r.header.Get("Retry-After") != "7200" {
		t.Fatalf("the refusal (%v): retry-after %q, %s", err, r.header.Get("Retry-After"), r.body)
	}
	f.want(t, f.call(t, "generateContent", `{"model":"gpt-oss-120b-medium"}`), 429, "") // the group's other models too

	// The hold ends by itself.
	f.refuses("a", "claude", "")
	f.clk.add(2*time.Hour + time.Second)
	f.want(t, f.generate(t, claudeModel), 200, "a streamGenerateContent "+claudeModel)
}
