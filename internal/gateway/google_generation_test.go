package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/gatewayauth"
	"github.com/zachlatta/intelligence/internal/subbroker"
)

// Synthetic identities only: none of these is a real session, request or agent.
const (
	genNative  = "3f2b1c0d-9e8f-4a7b-8c6d-5e4f3a2b1c0d" // the agent's native session (Paseo's canonical UUID)
	genRequest = "a1b2c3d4-e5f6-4a1b-9c2d-3e4f5a6b7c8d" // one call's own request UUID: never kept
	genOther   = "0c1d2e3f-4a5b-4c6d-8e7f-9a0b1c2d3e4f"
)

// bs is one backslash byte, so the escape fixtures below hold a raw JSON escape (\ then u and
// four hex digits), never a character the Go compiler or an editor decoded.
var bs = string(rune(0x5c))

// manyKeys opens an object with n distinct plain top-level keys.
func manyKeys(n int) string {
	var b strings.Builder
	b.WriteString("{")
	for i := range n {
		fmt.Fprintf(&b, `"k%d":%d,`, i, i)
	}
	return b.String()
}

func agentRequestID(native string) string {
	return "agent/" + native + "/1766300000123/" + genRequest + "/0"
}

// agyBody is a streamGenerateContent body in the shape agy sends: the nested request carries an
// unrelated numeric sessionId, and the prompt is text the gateway must never keep.
func agyBody(requestID, requestType string) string {
	return `{"project":"synthetic-project","model":"gemini-synthetic","requestId":"` + requestID + `","requestType":"` + requestType +
		`","userAgent":"antigravity","request":{"sessionId":-4815162342,"contents":[{"role":"user","parts":[{"text":"PROMPT-SENTINEL do not keep"}]}]}}`
}

// The classifier keeps a generation kind only when agy's requestId and requestType agree exactly,
// and the agent's native session only from an agent requestId. Everything else fails closed as
// unclassified, never guessed, and never keeps any part of the request id but the native UUID.
func TestClassifyGoogleGenerationFailsClosed(t *testing.T) {
	t.Parallel()
	agentID := agentRequestID(genNative)
	ckpt := "checkpoint/" + genRequest
	for _, c := range []struct {
		name, body, encoding string
		wantKind, wantSess   string
	}{
		{"agent", agyBody(agentID, "agent"), "", GenerationAgent, genNative},
		{"agent, a later turn", agyBody("agent/"+genNative+"/1766300009999/"+genOther+"/17", "agent"), "", GenerationAgent, genNative},
		{"checkpoint", agyBody(ckpt, "checkpoint"), "", GenerationCheckpoint, ""},
		{"identity encoding", agyBody(ckpt, "checkpoint"), "identity", GenerationCheckpoint, ""},
		{"type disagrees (agent id)", agyBody(agentID, "checkpoint"), "", GenerationUnclassified, ""},
		{"type disagrees (checkpoint id)", agyBody(ckpt, "agent"), "", GenerationUnclassified, ""},
		{"unknown type", agyBody(agentID, "chat"), "", GenerationUnclassified, ""},
		{"type in another case", agyBody(agentID, "AGENT"), "", GenerationUnclassified, ""},
		{"no type", `{"requestId":"` + agentID + `","request":{}}`, "", GenerationUnclassified, ""},
		{"no request id", `{"requestType":"agent","request":{"sessionId":7}}`, "", GenerationUnclassified, ""},
		{"empty body", ``, "", GenerationUnclassified, ""},
		{"not an object", `["` + agentID + `"]`, "", GenerationUnclassified, ""},
		{"not json", `requestId=` + agentID, "", GenerationUnclassified, ""},
		{"trailing data", agyBody(agentID, "agent") + `{}`, "", GenerationUnclassified, ""},
		{"truncated", agyBody(agentID, "agent")[:60], "", GenerationUnclassified, ""},
		{"duplicate request id", `{"requestId":"` + agentID + `","requestType":"agent","requestId":"` + agentRequestID(genOther) + `"}`, "", GenerationUnclassified, ""},
		{"duplicate type", `{"requestId":"` + agentID + `","requestType":"agent","requestType":"agent"}`, "", GenerationUnclassified, ""},
		{"duplicate by escape", `{"requestId":"` + agentID + `","requestType":"agent","request` + bs + `u0049d":"` + agentID + `"}`, "", GenerationUnclassified, ""},
		{"escaped id key alone", `{"request` + bs + `u0049d":"` + agentID + `","requestType":"agent"}`, "", GenerationUnclassified, ""},
		{"escaped type key alone", `{"requestId":"` + agentID + `","request` + bs + `u0054ype":"agent"}`, "", GenerationUnclassified, ""},
		{"escaped other key", `{"mod` + bs + `u0065l":"m","requestId":"` + agentID + `","requestType":"agent"}`, "", GenerationUnclassified, ""},
		{"duplicate of another key", `{"model":"a","model":"b","requestId":"` + agentID + `","requestType":"agent"}`, "", GenerationUnclassified, ""},
		{"snake_case aliases beside", `{"requestId":"` + agentID + `","requestType":"agent","request_id":"checkpoint/` + genRequest + `","request_type":"checkpoint"}`, "", GenerationUnclassified, ""},
		{"snake_case id alias beside", `{"requestId":"` + agentID + `","requestType":"agent","request_id":"` + agentID + `"}`, "", GenerationUnclassified, ""},
		{"snake_case type alias beside", `{"requestId":"` + agentID + `","requestType":"agent","request_type":"agent"}`, "", GenerationUnclassified, ""},
		{"snake_case labels alone", `{"request_id":"` + agentID + `","request_type":"agent"}`, "", GenerationUnclassified, ""},
		{"snake_case id alone", `{"request_id":"` + agentID + `","requestType":"agent"}`, "", GenerationUnclassified, ""},
		{"snake_case type alone", `{"requestId":"` + agentID + `","request_type":"agent"}`, "", GenerationUnclassified, ""},
		{"snake_case in another case", `{"requestId":"` + agentID + `","requestType":"agent","REQUEST_ID":"` + agentID + `"}`, "", GenerationUnclassified, ""},
		{"escaped snake_case id alias", `{"requestId":"` + agentID + `","requestType":"agent","request` + bs + `u005fid":"` + agentID + `"}`, "", GenerationUnclassified, ""},
		{"escaped snake_case type alias", `{"requestId":"` + agentID + `","requestType":"agent","request` + bs + `u005ftype":"checkpoint"}`, "", GenerationUnclassified, ""},
		{"unrelated snake_case key is fine", `{"requestId":"` + agentID + `","requestType":"agent","user_agent":"x","request_ids":[1]}`, "", GenerationAgent, genNative},
		{"key in another case", `{"requestId":"` + agentID + `","requestType":"agent","RequestId":"` + agentRequestID(genOther) + `"}`, "", GenerationUnclassified, ""},
		{"escaped slash", `{"requestId":"agent` + bs + `/` + genNative + `/1766300000123/` + genRequest + `/0","requestType":"agent"}`, "", GenerationUnclassified, ""},
		{"unicode-escaped id", `{"requestId":"` + bs + `u0061gent/` + genNative + `/1766300000123/` + genRequest + `/0","requestType":"agent"}`, "", GenerationUnclassified, ""},
		{"escaped type", `{"requestId":"` + agentID + `","requestType":"` + bs + `u0061gent"}`, "", GenerationUnclassified, ""},
		{"invalid utf-8 in a value", `{"requestId":"` + agentID + `","requestType":"agent","x":"` + "\xff" + `"}`, "", GenerationUnclassified, ""},
		{"invalid utf-8 in a key", `{"requestId":"` + agentID + `","requestType":"agent","` + "\xc3" + `":1}`, "", GenerationUnclassified, ""},
		{"bad escape in a value", `{"requestId":"` + agentID + `","requestType":"agent","x":"` + bs + `q"}`, "", GenerationUnclassified, ""},
		{"escaped prompt is fine", `{"requestId":"` + agentID + `","requestType":"agent","request":{"t":"a` + bs + `"b` + bs + `u00e9` + bs + `n"}}`, "", GenerationAgent, genNative},
		{"too many keys", manyKeys(maxLabelKeys) + `"requestId":"` + agentID + `","requestType":"agent"}`, "", GenerationUnclassified, ""},
		{"keys at the bound", manyKeys(maxLabelKeys-2) + `"requestId":"` + agentID + `","requestType":"agent"}`, "", GenerationAgent, genNative},
		{"overlong key", `{"` + strings.Repeat("k", maxLabelKey+1) + `":1,"requestId":"` + agentID + `","requestType":"agent"}`, "", GenerationUnclassified, ""},
		{"too deep", `{"requestId":"` + agentID + `","requestType":"agent","x":` + strings.Repeat("[", maxLabelDepth+2) + strings.Repeat("]", maxLabelDepth+2) + `}`, "", GenerationUnclassified, ""},
		{"bad number", `{"requestId":"` + agentID + `","requestType":"agent","x":01}`, "", GenerationUnclassified, ""},
		{"empty key", `{"":1,"requestId":"` + agentID + `","requestType":"agent"}`, "", GenerationUnclassified, ""},
		{"percent-encoded", agyBody(strings.ReplaceAll(agentID, "/", "%2F"), "agent"), "", GenerationUnclassified, ""},
		{"gzip body", agyBody(agentID, "agent"), "gzip", GenerationUnclassified, ""},
		{"upper-case native", agyBody(agentRequestID(strings.ToUpper(genNative)), "agent"), "", GenerationUnclassified, ""},
		{"extra segment", agyBody(agentID+"/1", "agent"), "", GenerationUnclassified, ""},
		{"missing index", agyBody("agent/"+genNative+"/1766300000123/"+genRequest, "agent"), "", GenerationUnclassified, ""},
		{"non-numeric time", agyBody("agent/"+genNative+"/now/"+genRequest+"/0", "agent"), "", GenerationUnclassified, ""},
		{"leading-zero index", agyBody("agent/"+genNative+"/1766300000123/"+genRequest+"/01", "agent"), "", GenerationUnclassified, ""},
		{"native not a uuid", agyBody("agent/plugin:{}/1766300000123/"+genRequest+"/0", "agent"), "", GenerationUnclassified, ""},
		{"checkpoint with a session", agyBody(ckpt+"/"+genNative, "checkpoint"), "", GenerationUnclassified, ""},
		{"checkpoint not a uuid", agyBody("checkpoint/abc", "checkpoint"), "", GenerationUnclassified, ""},
		{"request id not a string", `{"requestId":7,"requestType":"agent"}`, "", GenerationUnclassified, ""},
		{"oversized request id", agyBody(agentID+strings.Repeat("0", 300), "agent"), "", GenerationUnclassified, ""},
		{"padded id", agyBody(" "+agentID, "agent"), "", GenerationUnclassified, ""},
		{"nested session only", `{"requestType":"agent","request":{"sessionId":"` + genNative + `"}}`, "", GenerationUnclassified, ""},
	} {
		h := http.Header{}
		if c.encoding != "" {
			h.Set("Content-Encoding", c.encoding)
		}
		if strings.Contains(c.name, "escape") && !strings.Contains(c.body, bs) {
			t.Errorf("%s: the fixture holds no raw backslash", c.name)
		}
		kind, sess := classifyGoogleGeneration(h, []byte(c.body), true)
		if kind != c.wantKind || sess != c.wantSess {
			t.Errorf("%s: (%q, %q), want (%q, %q)", c.name, kind, sess, c.wantKind, c.wantSess)
		}
	}
	// The escape fixtures hold the raw escape bytes, not decoded characters.
	if raw := `"request` + bs + `u0049d"`; len(raw) != 16 || raw[8] != 0x5c || raw[9] != 'u' {
		t.Fatalf("the escape fixture is not raw: %q", raw)
	}
	// A body past the replay buffer is never read: it is unclassified, whatever it holds.
	if kind, sess := classifyGoogleGeneration(http.Header{}, nil, false); kind != GenerationUnclassified || sess != "" {
		t.Errorf("oversized body: (%q, %q)", kind, sess)
	}
}

// Classifying reads the replay buffer in place: a long prompt and long unknown fields (here over
// 1 MiB, with nested objects, arrays and escapes) cost a pass, not a copy, so the work per call is
// a few small allocations whatever the body's size.
//
// Not parallel: it measures the process's allocations, which tests running beside it would add to.
func TestClassifyingALargeBodyDoesNotCopyIt(t *testing.T) {
	big := strings.Repeat("lorem ipsum "+bs+"u00e9 "+bs+"n ", 1<<16)
	body := []byte(`{"project":"p","unknown":"` + big + `","nested":{"a":[1,2.5e3,{"b":"` + big[:4096] + `"},true,null]},` +
		`"requestId":"` + agentRequestID(genNative) + `","requestType":"agent","request":{"sessionId":-1,"contents":[{"parts":[{"text":"` + big + `"}]}]}}`)
	if len(body) < 1<<20 {
		t.Fatalf("body %d bytes", len(body))
	}
	if kind, sess := classifyGoogleGeneration(http.Header{}, body, true); kind != GenerationAgent || sess != genNative {
		t.Fatalf("(%q, %q)", kind, sess)
	}
	allocs := testing.AllocsPerRun(5, func() { classifyGoogleGeneration(http.Header{}, body, true) })
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	classifyGoogleGeneration(http.Header{}, body, true)
	runtime.ReadMemStats(&after)
	if allocs > 8 || after.TotalAlloc-before.TotalAlloc > 64<<10 {
		t.Fatalf("classifying a %d-byte body took %.0f allocations, %d bytes", len(body), allocs, after.TotalAlloc-before.TotalAlloc)
	}
}

// Only a run's streamGenerateContent through the Cloud Code route is a generation request; the
// other RPCs, the intercepted hosts and every other provider are never classified.
func TestOnlyCloudCodeGenerationIsClassified(t *testing.T) {
	t.Parallel()
	g := Google(nil)
	if !g.classifiesGeneration("POST", "/v1internal:streamGenerateContent") {
		t.Error("streamGenerateContent is not classified")
	}
	for _, c := range []struct {
		p            *Provider
		method, rest string
	}{
		{g, "POST", "/v1internal:loadCodeAssist"},
		{g, "POST", "/v1internal:generateContent"},
		{g, "GET", "/v1internal:streamGenerateContent"},
		{Anthropic(nil), "POST", "/v1/messages"},
		{OpenAI(nil), "POST", "/backend-api/codex/responses"},
	} {
		if c.p.classifiesGeneration(c.method, c.rest) {
			t.Errorf("%s %s %s is classified", c.p.Name, c.method, c.rest)
		}
	}
	for host, ih := range googleInterceptHosts() {
		if ih.prov != nil && ih.prov.classifiesGeneration("POST", "/v1internal:streamGenerateContent") {
			t.Errorf("intercepted host %s classifies generations", host)
		}
	}
}

// geminiFixture is a gateway serving the Cloud Code route with a Router and two antigravity
// logins, a run with a token that allows antigravity, and an upstream that records each body.
type geminiFixture struct {
	dbFixture
	rec    *memRecorder
	logs   *lockedBuffer
	proxy  *Proxy
	gw     *httptest.Server
	runID  string
	token  string
	logins map[string]subbroker.Login

	mu      sync.Mutex
	bodies  [][]byte
	limited string // an access token the upstream answers 429 to, once
	tokens  map[string]string
}

func newGeminiFixture(t *testing.T) *geminiFixture {
	t.Helper()
	f := &geminiFixture{dbFixture: newDBFixture(t), rec: &memRecorder{}, logs: &lockedBuffer{},
		logins: map[string]subbroker.Login{}, tokens: map[string]string{}}
	exp := time.Now().Add(2 * time.Hour)
	for _, name := range []string{"a", "b"} {
		access := newAccessToken(t)
		f.logins[name] = f.enrollAntigravity(t, name+"@example.com", access, exp)
		f.tokens[access] = name
	}
	sse := fixture(t, "google/stream-generate-content-text.sse")
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		access := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		f.mu.Lock()
		f.bodies = append(f.bodies, b)
		limit := f.limited != "" && f.limited == access
		if limit {
			f.limited = ""
		}
		f.mu.Unlock()
		if limit {
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write(sse)
	}))
	t.Cleanup(upstream.Close)
	u, _ := url.Parse(upstream.URL)
	verifier := &fakeVerifier{grants: map[string]gatewayauth.Grant{}}
	f.proxy = &Proxy{Providers: []*Provider{Google(u)}, Verifier: verifier, WhoIs: &fakeWhoIs{host: "host-a"},
		Router: &Router{DB: f.pool(t), Box: f.box, Logf: f.logs.logf}, Recorder: f.rec, Logf: f.logs.logf}
	f.gw = httptest.NewServer(f.proxy)
	t.Cleanup(f.gw.Close)

	ctx := context.Background()
	var wf string
	if err := f.d.Owner.QueryRow(ctx, `INSERT INTO workflows (account_id, name, version, created_at, updated_at)
		VALUES (1, 'gemini ' || gen_random_uuid(), 1, now(), now()) RETURNING id::text`).Scan(&wf); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.Owner.Exec(ctx, `INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at)
		VALUES ($1, 1, 1, '{"steps":[]}'::jsonb, now())`, wf); err != nil {
		t.Fatal(err)
	}
	if err := f.d.Owner.QueryRow(ctx, `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at)
		VALUES (1, $1, 1, 'host-a', 'Run', 'in', 'running', now(), now()) RETURNING id::text`, wf).Scan(&f.runID); err != nil {
		t.Fatal(err)
	}
	f.token = newGatewayToken(t)
	verifier.add(f.token, gatewayauth.Grant{AccountID: 1, RunID: f.runID, Host: "host-a", Providers: []string{"antigravity"},
		ExpiresAt: time.Now().Add(24 * time.Hour)})
	return f
}

func (f *geminiFixture) post(t *testing.T, tok, path, body string, hdr ...string) (int, []byte) {
	t.Helper()
	req, _ := http.NewRequest("POST", f.gw.URL+"/google"+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	resp, err := rawClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

func (f *geminiFixture) generate(t *testing.T, body string, hdr ...string) {
	t.Helper()
	if status, b := f.post(t, f.token, "/v1internal:streamGenerateContent?alt=sse", body, hdr...); status != 200 {
		t.Fatalf("streamGenerateContent: %d %s", status, b)
	}
}

func (f *geminiFixture) sentBodies() [][]byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([][]byte(nil), f.bodies...)
}

// A run's agy calls through the gateway are forwarded byte for byte and metered whatever they
// carry; each record keeps only its generation kind and, for an agent call, the native session
// the requestId names. No request UUID, prompt or the nested numeric sessionId reaches a record,
// the log, the spool or a row, and the classification never moves the run's login binding.
func TestRunGeminiCallsRecordOnlyTheirKindAndNativeSession(t *testing.T) {
	t.Parallel()
	f := newGeminiFixture(t)
	agent := agyBody(agentRequestID(genNative), "agent")
	ckpt := agyBody("checkpoint/"+genRequest, "checkpoint")
	mismatched := agyBody(agentRequestID(genNative), "checkpoint")
	f.generate(t, agent)
	f.generate(t, ckpt)
	f.generate(t, mismatched)
	f.generate(t, agent, "Content-Encoding", "gzip")
	if status, _ := f.post(t, f.token, "/v1internal:loadCodeAssist", `{"metadata":{}}`); status != 200 {
		t.Fatalf("loadCodeAssist: %d", status)
	}
	recs := f.rec.wait(t, 5)
	want := []struct{ kind, sess, state string }{
		{GenerationAgent, genNative, SessionUUID},
		{GenerationCheckpoint, "", SessionAbsent},
		{GenerationUnclassified, "", SessionMalformed},
		{GenerationUnclassified, "", SessionMalformed},
		{"", "", SessionAbsent},
	}
	for i, w := range want {
		r := recs[i]
		if r.Generation != w.kind || r.ClientSession != w.sess || r.ClientSessionState != w.state {
			t.Errorf("record %d: (%q, %q, %q), want (%q, %q, %q)", i, r.Generation, r.ClientSession, r.ClientSessionState, w.kind, w.sess, w.state)
		}
		if i < 4 && (r.Status != 200 || r.OutputTokens == 0 || r.LoginID == "") {
			t.Errorf("record %d was not served and metered: %+v", i, r)
		}
	}
	// Forwarding is unchanged: upstream got each body exactly as sent.
	sent := f.sentBodies()
	for i, b := range []string{agent, ckpt, mismatched, agent} {
		if !bytes.Equal(sent[i], []byte(b)) {
			t.Errorf("upstream body %d changed: %q", i, sent[i])
		}
	}
	// Routing is unchanged: the run's one binding, whatever kind each call was.
	var bindings int
	if err := f.d.Owner.QueryRow(context.Background(), `SELECT count(*) FROM gateway_affinity WHERE run_id = $1`, f.runID).Scan(&bindings); err != nil || bindings != 1 {
		t.Fatalf("run bindings %d (%v), want 1", bindings, err)
	}

	// Spool and replay keep the classification, and the spool holds nothing it must not.
	dir := t.TempDir()
	r := &Recorder{Store: &DBStore{DB: f.pool(t), Logf: f.logs.logf}, SpoolDir: dir, Logf: f.logs.logf}
	r.spool(recs)
	spooled, err := os.ReadFile(filepath.Join(dir, spoolFile))
	if err != nil {
		t.Fatal(err)
	}
	if err := r.replay(context.Background()); err != nil {
		t.Fatal(err)
	}
	for what, text := range map[string]string{"spool": string(spooled), "log": f.logs.String()} {
		for _, secret := range []string{genRequest, "PROMPT-SENTINEL", "4815162342", "checkpoint/", "agent/", f.token} {
			if strings.Contains(text, secret) {
				t.Errorf("the %s holds %q", what, secret)
			}
		}
	}
	rows, err := f.d.Owner.Query(context.Background(), `SELECT generation_kind, client_session, client_session_state, agent_id,
		output_tokens > 0, path FROM gateway_requests ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for rows.Next() {
		var kind, sess, state, agentID, path string
		var metered bool
		if err := rows.Scan(&kind, &sess, &state, &agentID, &metered, &path); err != nil {
			t.Fatal(err)
		}
		if agentID != "" || strings.Contains(path, genRequest) {
			t.Fatalf("row carries %q %q", agentID, path)
		}
		got = append(got, kind+"/"+sess+"/"+state)
	}
	wantRows := []string{"agent/" + genNative + "/uuid", "checkpoint//absent", "unclassified//malformed", "unclassified//malformed", "unrecorded//absent"}
	if strings.Join(got, " ") != strings.Join(wantRows, " ") {
		t.Fatalf("rows %v, want %v", got, wantRows)
	}
}

// A request retried on another login after a rate limit keeps its classification on both
// attempts, so each charged attempt is counted once and reconciled like the call it was.
func TestRetriedGeminiCallsKeepTheirKindOnEveryAttempt(t *testing.T) {
	t.Parallel()
	f := newGeminiFixture(t)
	f.generate(t, agyBody("checkpoint/"+genRequest, "checkpoint")) // binds the run to a login
	var bound string
	if err := f.d.Owner.QueryRow(context.Background(), `SELECT login_id::text FROM gateway_affinity WHERE run_id = $1`, f.runID).Scan(&bound); err != nil {
		t.Fatal(err)
	}
	for access, name := range f.tokens {
		if f.logins[name].ID == bound {
			f.mu.Lock()
			f.limited = access
			f.mu.Unlock()
		}
	}
	f.generate(t, agyBody(agentRequestID(genNative), "agent"))
	recs := f.rec.wait(t, 2)
	r := recs[1]
	if r.FailoverFrom == nil {
		t.Fatalf("no failover: %+v", r)
	}
	for _, a := range []Record{*r.FailoverFrom, r} {
		if a.Generation != GenerationAgent || a.ClientSession != genNative || a.ClientSessionState != SessionUUID {
			t.Errorf("attempt lost its kind: (%q, %q, %q)", a.Generation, a.ClientSession, a.ClientSessionState)
		}
	}
	if _, err := (&DBStore{DB: f.pool(t)}).Write(context.Background(), recs); err != nil {
		t.Fatal(err)
	}
	var agents, ckpts, linked int
	if err := f.d.Owner.QueryRow(context.Background(), `SELECT count(*) FILTER (WHERE generation_kind = 'agent'),
		count(*) FILTER (WHERE generation_kind = 'checkpoint'), count(failover_from) FROM gateway_requests`).Scan(&agents, &ckpts, &linked); err != nil ||
		agents != 2 || ckpts != 1 || linked != 1 {
		t.Fatalf("agent rows %d, checkpoint rows %d, linked %d (%v)", agents, ckpts, linked, err)
	}
}

// A run-less token (a client gateway token, the V1 canary's host token) is never classified:
// its calls keep the gateway's earlier behaviour exactly.
func TestRunlessGeminiCallsAreNotClassified(t *testing.T) {
	t.Parallel()
	f := newGeminiFixture(t)
	tok := newGatewayToken(t)
	f.proxy.Verifier.(*fakeVerifier).add(tok, gatewayauth.Grant{CredentialID: "00000000-0000-4000-8000-0000000000c3", AccountID: 1,
		Host: "host-a", Providers: []string{"antigravity"}, ExpiresAt: time.Now().Add(time.Hour)})
	if status, b := f.post(t, tok, "/v1internal:streamGenerateContent?alt=sse", agyBody(agentRequestID(genNative), "agent")); status != 200 {
		t.Fatalf("%d %s", status, b)
	}
	r := f.rec.wait(t, 1)[0]
	if r.Generation != "" || r.ClientSession != "" || r.ClientSessionState != SessionAbsent {
		t.Fatalf("run-less call classified: (%q, %q, %q)", r.Generation, r.ClientSession, r.ClientSessionState)
	}
}

// The recorder stores only an allowlisted kind consistent with its session, and only on a run's
// Cloud Code generation call: a record built by hand or a spool line someone edited fails closed
// as unclassified, never stores a session beside a checkpoint or an agent kind without one, and a
// kind on any other record (run-less, another provider, another path) is ignored as unrecorded.
func TestRecorderStoresOnlyConsistentGenerationEvidence(t *testing.T) {
	t.Parallel()
	const run = "00000000-0000-4000-8000-0000000000aa"
	scoped := func(r Record) Record {
		r.RunID, r.Provider, r.Path = run, antigravity, googleGenerationPath
		return r
	}
	agent := Record{Generation: GenerationAgent, ClientSession: genNative, ClientSessionState: SessionUUID}
	ckpt := Record{Generation: GenerationCheckpoint, ClientSessionState: SessionAbsent}
	outOfScope := func(r Record, f func(*Record)) Record { r = scoped(r); f(&r); return r }
	for _, c := range []struct {
		name                 string
		rec                  Record
		sess, state, wantGen string
	}{
		{"none", Record{}, "", "unrecorded", "unrecorded"},
		{"header session", Record{ClientSession: genNative, ClientSessionState: SessionUUID}, genNative, SessionUUID, "unrecorded"},
		{"agent", scoped(agent), genNative, SessionUUID, GenerationAgent},
		{"agent without a session", scoped(Record{Generation: GenerationAgent, ClientSessionState: SessionAbsent}), "", SessionMalformed, GenerationUnclassified},
		{"agent with a bad session", scoped(Record{Generation: GenerationAgent, ClientSession: "plugin:{}", ClientSessionState: SessionUUID}), "", SessionMalformed, GenerationUnclassified},
		{"checkpoint", scoped(ckpt), "", SessionAbsent, GenerationCheckpoint},
		{"checkpoint with a session", scoped(Record{Generation: GenerationCheckpoint, ClientSession: genNative, ClientSessionState: SessionUUID}), "", SessionMalformed, GenerationUnclassified},
		{"unclassified", scoped(Record{Generation: GenerationUnclassified, ClientSessionState: SessionMalformed}), "", SessionMalformed, GenerationUnclassified},
		{"unknown kind", scoped(Record{Generation: "agent/" + genRequest, ClientSession: genNative, ClientSessionState: SessionUUID}), "", SessionMalformed, GenerationUnclassified},
		{"agent, run-less", outOfScope(agent, func(r *Record) { r.RunID = "" }), genNative, SessionUUID, "unrecorded"},
		{"checkpoint, run-less", outOfScope(ckpt, func(r *Record) { r.RunID = "" }), "", SessionAbsent, "unrecorded"},
		{"agent, another provider", outOfScope(agent, func(r *Record) { r.Provider = "claude" }), genNative, SessionUUID, "unrecorded"},
		{"checkpoint, another path", outOfScope(ckpt, func(r *Record) { r.Path = "/v1internal:loadCodeAssist" }), "", SessionAbsent, "unrecorded"},
		{"agent, intercepted host path", outOfScope(agent, func(r *Record) { r.Path = "aicode.googleapis.com" + googleGenerationPath }), genNative, SessionUUID, "unrecorded"},
	} {
		args := requestArgs(c.rec)
		sess, state, gen := args[20], args[21], args[22]
		if sess != c.sess || state != c.state || gen != c.wantGen {
			t.Errorf("%s: (%v, %v, %v), want (%q, %q, %q)", c.name, sess, state, gen, c.sess, c.state, c.wantGen)
		}
	}
}

// writeGeminiRecords writes one agent call (bound to genNative), one checkpoint and one
// unclassified call of the fixture's run, and reports genNative as the session of agent-1.
func (f *geminiFixture) seedAttribution(t *testing.T) {
	t.Helper()
	now := time.Now().UTC()
	base := Record{AccountID: 1, RunID: f.runID, Host: "host-a", Provider: antigravity, Path: "/v1internal:streamGenerateContent",
		Status: 200, StartedAt: now, LoginID: f.logins["a"].ID}
	agent, ckpt, uncl := base, base, base
	agent.Generation, agent.ClientSession, agent.ClientSessionState, agent.Usage = GenerationAgent, genNative, SessionUUID, Usage{InputTokens: 10, OutputTokens: 5}
	ckpt.Generation, ckpt.ClientSessionState, ckpt.Usage = GenerationCheckpoint, SessionAbsent, Usage{InputTokens: 100, OutputTokens: 7}
	uncl.Generation, uncl.ClientSessionState, uncl.Usage = GenerationUnclassified, SessionMalformed, Usage{InputTokens: 1000, OutputTokens: 9}
	if dropped, err := (&DBStore{DB: f.pool(t)}).Write(context.Background(), []Record{agent, ckpt, uncl}); err != nil || dropped != 0 {
		t.Fatalf("write: %d %v", dropped, err)
	}
	if _, err := f.d.Owner.Exec(context.Background(), `INSERT INTO run_agent_sessions (run_id, account_id, provider, session_id, agent_id, host,
		container_id, generation, first_seen_at, last_seen_at) VALUES ($1, 1, 'antigravity', $2, 'agent-1', 'host-a', 'c1', 0, now(), now())`,
		f.runID, genNative); err != nil {
		t.Fatal(err)
	}
}

// The views reconcile an agent call with the run agent that reported its native session (guest
// reported, never trusted), keep a checkpoint's own charge with no agent, and keep every row,
// so the run's and the login's totals stay whole.
func TestGeminiAttributionKeepsCheckpointChargesUnassigned(t *testing.T) {
	t.Parallel()
	f := newGeminiFixture(t)
	f.seedAttribution(t)
	ctx := context.Background()
	rows, err := f.d.Owner.Query(ctx, `SELECT generation_kind, agent_evidence, coalesce(agent_id, ''), unknown_reason, total_tokens
		FROM gateway_request_agents ORDER BY request_id`)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for rows.Next() {
		var kind, ev, agent, reason string
		var tokens int64
		if err := rows.Scan(&kind, &ev, &agent, &reason, &tokens); err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal([]any{kind, ev, agent, reason, tokens})
		got = append(got, string(b))
	}
	want := []string{`["agent","guest_reported","agent-1","",15]`, `["checkpoint","unknown","","checkpoint",107]`,
		`["unclassified","unknown","","unclassified_generation",1009]`}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("gateway_request_agents\n got %v\nwant %v", got, want)
	}
	var requests, guest, unknown, ckptReq, total, guestTok, unknownTok, ckptTok, raw int64
	if err := f.d.Owner.QueryRow(ctx, `SELECT requests, requests_guest_reported, requests_unknown, requests_checkpoint,
		total_tokens, tokens_guest_reported, tokens_unknown, tokens_checkpoint,
		(SELECT sum(input_tokens + cache_write_tokens + cache_read_tokens + output_tokens) FROM gateway_requests)
		FROM gateway_attribution_totals WHERE run_id = $1`, f.runID).Scan(&requests, &guest, &unknown, &ckptReq, &total, &guestTok, &unknownTok, &ckptTok, &raw); err != nil {
		t.Fatal(err)
	}
	if requests != 3 || guest != 1 || unknown != 2 || ckptReq != 1 || total != raw || total != 15+107+1009 ||
		guestTok != 15 || unknownTok != 1116 || ckptTok != 107 {
		t.Fatalf("totals: %d %d %d %d tokens %d %d %d %d (raw %d)", requests, guest, unknown, ckptReq, total, guestTok, unknownTok, ckptTok, raw)
	}
	var usage int64
	if err := f.d.Owner.QueryRow(ctx, `SELECT sum(total_tokens) FROM run_gateway_agent_usage WHERE run_id = $1`, f.runID).Scan(&usage); err != nil || usage != raw {
		t.Fatalf("run_gateway_agent_usage sums to %d, want %d (%v)", usage, raw, err)
	}
}

// The database refuses a kind outside the allowlist, an agent kind without a native session, a
// checkpoint with one, and any kind but unrecorded on a row that is not a run's Cloud Code
// generation call, whoever writes it.
func TestGenerationKindConstraint(t *testing.T) {
	t.Parallel()
	f := newGeminiFixture(t)
	ctx := context.Background()
	ins := `INSERT INTO gateway_requests (account_id, run_id, host, provider, path, status, started_at, client_session, client_session_state, generation_kind)
		VALUES (1, nullif($1, '')::uuid, 'host-a', $2, $3, 200, now(), $4, $5, $6)`
	run, gen := f.runID, googleGenerationPath
	for _, c := range []struct {
		run, provider, path, sess, state, kind string
		ok                                     bool
	}{
		{run, antigravity, gen, genNative, "uuid", "agent", true},
		{run, antigravity, gen, "", "absent", "checkpoint", true},
		{run, antigravity, gen, "", "malformed", "unclassified", true},
		{run, antigravity, gen, "", "unrecorded", "unrecorded", true},
		{run, antigravity, gen, genNative, "uuid", "unrecorded", true},
		{"", "claude", "/v1/messages", genNative, "uuid", "unrecorded", true},
		{run, antigravity, gen, "", "absent", "agent", false},
		{run, antigravity, gen, genNative, "uuid", "checkpoint", false},
		{run, antigravity, gen, "", "malformed", "checkpoint", false},
		{run, antigravity, gen, genNative, "uuid", "unclassified", false},
		{run, antigravity, gen, "", "absent", "print", false},
		{run, antigravity, gen, "", "absent", "", false},
		{"", antigravity, gen, genNative, "uuid", "agent", false},
		{"", antigravity, gen, "", "absent", "checkpoint", false},
		{run, "claude", gen, genNative, "uuid", "agent", false},
		{run, antigravity, "/v1internal:loadCodeAssist", "", "absent", "checkpoint", false},
		{run, antigravity, "aicode.googleapis.com" + gen, genNative, "uuid", "agent", false},
		{"", "claude", "/v1/messages", "", "malformed", "unclassified", false},
	} {
		_, err := f.d.Owner.Exec(ctx, ins, c.run, c.provider, c.path, c.sess, c.state, c.kind)
		if (err == nil) != c.ok {
			t.Errorf("(run %v %q %q %q %q %q): err %v, want ok=%v", c.run != "", c.provider, c.path, c.sess, c.state, c.kind, err, c.ok)
		}
	}
}

// releasedSessionInsert is the insert the gateway released with client sessions (before
// generation kinds) writes, kept verbatim: a migrated server must keep taking it.
const releasedSessionInsert = `INSERT INTO gateway_requests (account_id, run_id, credential_id, host, provider, login_id, model, path,
	status, error_type, input_tokens, cache_write_tokens, cache_read_tokens, output_tokens, reasoning_tokens, bytes_up, bytes_down,
	started_at, ttfb_ms, duration_ms, client_session, client_session_state) VALUES ($1, nullif($2, '')::uuid, nullif($3, '')::uuid, $4, $5, nullif($6, '')::uuid, $7, $8, $9, $10, $11, $12,
	$13, $14, $15, $16, $17, $18, $19, $20, $21, $22)`

// Mixed versions, the deployed gateway: its insert (sessions, no kinds) still works on the
// migrated schema, its Gemini rows read unrecorded (never a checkpoint or an agent), and the
// fallback this gateway uses on the previous schema is the same SQL.
func TestTheDeployedGatewayKeepsWritingAfterTheGenerationMigration(t *testing.T) {
	t.Parallel()
	if squash(sessionInserts.request) != squash(releasedSessionInsert) {
		t.Fatalf("the session insert drifted from the released one:\n%s\n%s", squash(sessionInserts.request), squash(releasedSessionInsert))
	}
	f := newGeminiFixture(t)
	ctx := context.Background()
	rec := Record{AccountID: 1, RunID: f.runID, Host: "host-a", Provider: antigravity, Path: "/v1internal:streamGenerateContent",
		Status: 200, StartedAt: time.Now().UTC(), ClientSessionState: SessionAbsent, Usage: Usage{InputTokens: 11, OutputTokens: 13}}
	if _, err := f.d.Owner.Exec(ctx, releasedSessionInsert, requestArgs(rec)[:sessionArgCount]...); err != nil {
		t.Fatal(err)
	}
	var kind, reason string
	var tokens int64
	if err := f.d.Owner.QueryRow(ctx, `SELECT generation_kind, unknown_reason, total_tokens FROM gateway_request_agents`).Scan(&kind, &reason, &tokens); err != nil ||
		kind != "unrecorded" || reason != "no_session" || tokens != 24 {
		t.Fatalf("deployed gateway row: %q %q %d (%v)", kind, reason, tokens, err)
	}
}

// Mixed versions, this gateway on the previous schema (sessions, no kinds) and on one predating
// session evidence: every request is written, failovers linked, with what the schema can hold,
// each fallback logged once, and nothing dropped.
func TestThisGatewayKeepsAccountingOnOlderSchemas(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, drop, logged string
		sessions           bool
	}{
		{"previous schema", `ALTER TABLE gateway_requests DROP COLUMN generation_kind CASCADE`, "no generation_kind column", true},
		{"schema predating sessions", `ALTER TABLE gateway_requests DROP COLUMN generation_kind CASCADE,
			DROP COLUMN client_session CASCADE, DROP COLUMN client_session_state CASCADE`, "no client session columns", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newGeminiFixture(t)
			ctx := context.Background()
			if _, err := f.d.Owner.Exec(ctx, c.drop); err != nil {
				t.Fatal(err)
			}
			now := time.Now().UTC()
			base := Record{AccountID: 1, RunID: f.runID, Host: "host-a", Provider: antigravity, Path: "/v1internal:streamGenerateContent",
				Status: 200, StartedAt: now}
			attempt := base
			attempt.Status, attempt.ErrorType = 429, "rate_limited"
			attempt.Generation, attempt.ClientSession, attempt.ClientSessionState = GenerationAgent, genNative, SessionUUID
			agent := attempt
			agent.Status, agent.ErrorType, agent.Usage, agent.FailoverFrom = 200, "", Usage{InputTokens: 5, OutputTokens: 7}, &attempt
			ckpt := base
			ckpt.Generation, ckpt.ClientSessionState, ckpt.Usage = GenerationCheckpoint, SessionAbsent, Usage{InputTokens: 100, OutputTokens: 1}
			logs := &lockedBuffer{}
			store := &DBStore{DB: f.pool(t), Logf: logs.logf}
			for range 2 {
				if dropped, err := store.Write(ctx, []Record{agent, ckpt}); err != nil || dropped != 0 {
					t.Fatalf("write: dropped %d, %v", dropped, err)
				}
			}
			var n, linked, tokens int64
			if err := f.d.Owner.QueryRow(ctx, `SELECT count(*), count(failover_from), sum(input_tokens + output_tokens) FROM gateway_requests`).Scan(&n, &linked, &tokens); err != nil ||
				n != 6 || linked != 2 || tokens != 2*(12+101) {
				t.Fatalf("rows %d linked %d tokens %d (%v)", n, linked, tokens, err)
			}
			if c.sessions {
				var kept int64
				if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM gateway_requests WHERE client_session = $1`, genNative).Scan(&kept); err != nil || kept != 4 {
					t.Fatalf("sessions kept %d (%v)", kept, err)
				}
			}
			if got := strings.Count(logs.String(), c.logged); got != 1 {
				t.Fatalf("logged %q %d times:\n%s", c.logged, got, logs.String())
			}
		})
	}
}

// Rolling back: a record this gateway spooled decodes in the deployed gateway, which ignores the
// generation field, and a line the deployed gateway spooled replays here as unrecorded.
func TestSpoolCompatibilityAcrossTheGenerationRelease(t *testing.T) {
	t.Parallel()
	b, _ := json.Marshal(Record{AccountID: 1, Host: "host-a", Provider: antigravity, Status: 200, Generation: GenerationCheckpoint,
		ClientSessionState: SessionAbsent, Usage: Usage{InputTokens: 3}})
	if !strings.Contains(string(b), `"generation_kind":"checkpoint"`) {
		t.Fatalf("spooled record %s", b)
	}
	var old struct {
		AccountID          int64  `json:"account_id"`
		ClientSessionState string `json:"client_session_state"`
		Usage
	}
	if err := json.Unmarshal(b, &old); err != nil || old.AccountID != 1 || old.InputTokens != 3 || old.ClientSessionState != SessionAbsent {
		t.Fatalf("old decode: %+v %v", old, err)
	}
	f := newDBFixture(t)
	dir := t.TempDir()
	line := `{"account_id":1,"host":"host-a","provider":"antigravity","path":"/v1internal:streamGenerateContent","status":200,"client_session_state":"absent","input_tokens":4,"started_at":"` +
		time.Now().UTC().Format(time.RFC3339Nano) + `"}` + "\n"
	if err := os.WriteFile(filepath.Join(dir, spoolFile), []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	r := &Recorder{Store: &DBStore{DB: f.pool(t)}, SpoolDir: dir, Logf: t.Logf}
	if err := r.replay(context.Background()); err != nil {
		t.Fatal(err)
	}
	var kind string
	var in int64
	if err := f.d.Owner.QueryRow(context.Background(), `SELECT generation_kind, input_tokens FROM gateway_requests`).Scan(&kind, &in); err != nil || kind != "unrecorded" || in != 4 {
		t.Fatalf("replayed: %q %d (%v)", kind, in, err)
	}
}
