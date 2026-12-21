package gateway

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/gatewayauth"
	"github.com/zachlatta/intelligence/internal/runcreds"
)

// The synthetic Codex turn the untyped-stream tests send: an invented model, and usage with every
// class non-zero, so a class read wrong, dropped or counted twice shows.
const (
	untypedModel     = "gpt-synthetic-untyped"
	untypedInput     = 1200 // input_tokens, cached and cache-written included
	untypedCached    = 400
	untypedWritten   = 100
	untypedOutput    = 90
	untypedReasoning = 30
)

// untypedTurn is a whole Responses stream: created, a delta, completed (with usage).
func untypedTurn() string {
	return "event: response.created\n" +
		`data: {"type":"response.created","response":{"id":"resp_synthetic","model":"` + untypedModel + `","status":"in_progress","usage":null}}` + "\n\n" +
		"event: response.output_text.delta\n" +
		`data: {"type":"response.output_text.delta","delta":"ok"}` + "\n\n" +
		"event: response.completed\n" +
		`data: {"type":"response.completed","response":{"id":"resp_synthetic","model":"` + untypedModel + `","status":"completed",` +
		`"usage":{"input_tokens":1200,"input_tokens_details":{"cached_tokens":400,"cache_write_tokens":100},` +
		`"output_tokens":90,"output_tokens_details":{"reasoning_tokens":30},"total_tokens":1290}}}` + "\n\n"
}

// untypedRig is the gateway as deployed (verifier, router, recorder and budgets on Postgres) in
// front of an httptest upstream that answers Codex and Claude as the X-Test-Mode header asks.
type untypedRig struct {
	f      dbFixture
	store  *runcreds.Store
	gw     *httptest.Server
	logs   *lockedBuffer
	access []string // the logins' access tokens

	mu       sync.Mutex
	upAuth   []string // each upstream request's Authorization
	released chan struct{}
}

func newUntypedRig(t *testing.T) *untypedRig {
	t.Helper()
	f := newDBFixture(t)
	now := f.clk.now()
	_, codexAccess := f.enrollCodex(t, "c@example.com", "00000000-0000-4000-8000-00000000abcd", now.Add(8*time.Hour))
	claudeAccess := newAccessToken(t)
	f.enrollClaude(t, "a@example.com", claudeAccess, now.Add(8*time.Hour))
	rig := &untypedRig{f: f, store: &runcreds.Store{DB: f.d.Owner, Now: f.clk.now}, logs: &lockedBuffer{},
		access: []string{codexAccess, claudeAccess}, released: make(chan struct{})}
	turn := untypedTurn()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rig.mu.Lock()
		rig.upAuth = append(rig.upAuth, r.Header.Get("Authorization"))
		rig.mu.Unlock()
		_, _ = io.Copy(io.Discard, r.Body)
		h := w.Header()
		switch r.Header.Get("X-Test-Mode") {
		case "plain":
			h.Set("Content-Type", "text/plain")
			_, _ = io.WriteString(w, turn)
		case "plain-charset":
			h.Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = io.WriteString(w, turn)
		case "plain-gzip":
			h.Set("Content-Type", "text/plain")
			h.Set("Content-Encoding", "gzip")
			var b bytes.Buffer
			zw := gzip.NewWriter(&b)
			_, _ = io.WriteString(zw, turn)
			_ = zw.Close()
			_, _ = w.Write(b.Bytes())
		case "none":
			h["Content-Type"] = nil // no Content-Type at all: no sniffing either
			_, _ = io.WriteString(w, turn)
		case "sse":
			h.Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, turn)
		case "json":
			h.Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"resp_synthetic","model":"`+untypedModel+`","usage":{"input_tokens":1200,`+
				`"input_tokens_details":{"cached_tokens":400,"cache_write_tokens":100},"output_tokens":90,`+
				`"output_tokens_details":{"reasoning_tokens":30}}}`)
		case "stream":
			// Event by event, then held open after response.completed, as Codex streams were seen.
			h.Set("Content-Type", "text/plain")
			for _, ev := range strings.SplitAfter(turn, "\n\n") {
				_, _ = io.WriteString(w, ev)
				w.(http.Flusher).Flush()
			}
			select {
			case <-r.Context().Done():
			case <-rig.released:
			}
		case "text":
			h.Set("Content-Type", "text/plain")
			_, _ = io.WriteString(w, "plain words, no events\nresponse.completed input_tokens 1200\n")
		case "invalid":
			h.Set("Content-Type", "text/plain")
			_, _ = io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":\n\n"+
				"data: not json at all\n\n\x00\xff\xfe garbage")
		case "error":
			h.Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, turn)
		case "claude":
			h.Set("Content-Type", "text/plain")
			_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"claude-synthetic\","+
				"\"usage\":{\"input_tokens\":70,\"output_tokens\":1}}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		default:
			// Metadata routes (compaction, the model list) answering in the stream's shape.
			h.Set("Content-Type", "text/plain")
			_, _ = io.WriteString(w, turn)
		}
	}))
	t.Cleanup(upstream.Close)
	t.Cleanup(func() {
		select {
		case <-rig.released:
		default:
			close(rig.released)
		}
	})
	u, _ := url.Parse(upstream.URL)

	pool := f.pool(t)
	verifier := &gatewayauth.Verifier{DB: pool, Now: f.clk.now}
	logins := &Logins{DB: pool, Box: f.box, Now: f.clk.now}
	recorder := &Recorder{Store: &DBStore{DB: pool}, SpoolDir: t.TempDir(), FlushEvery: 20 * time.Millisecond, Logf: rig.logs.logf}
	proxy := &Proxy{Providers: []*Provider{Anthropic(u), OpenAI(u)}, Verifier: verifier, WhoIs: &fakeWhoIs{host: "host-a"},
		Logins: logins, Router: &Router{DB: pool, Box: f.box, Now: f.clk.now, Logf: rig.logs.logf}, Recorder: recorder,
		Budgets: &Budgets{DB: pool, Now: f.clk.now, Logf: rig.logs.logf}, Logf: rig.logs.logf, Now: f.clk.now}
	verifier.OnCut = func(id string) { proxy.Cut(id) }
	runUntilCleanup(t, func(c context.Context) { _ = verifier.Run(c) })
	runUntilCleanup(t, func(c context.Context) { _ = logins.Run(c) })
	runUntilCleanup(t, func(c context.Context) { recorder.Run(c) })
	eventually(t, "listening", func() bool { return verifier.Listening() && logins.Listening() })
	rig.gw = httptest.NewServer(proxy)
	t.Cleanup(rig.gw.Close)
	return rig
}

type untypedResponse struct {
	status int
	header http.Header
	body   []byte
}

// send makes one request through the gateway with a run's or a host's token, as a client would.
func (rig *untypedRig) send(t *testing.T, method, path, tok, mode string) untypedResponse {
	t.Helper()
	// A held-open stream that the gateway does not end at response.completed fails here, not hangs.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, method, rig.gw.URL+path, strings.NewReader(`{"stream":true}`))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Accept-Encoding", "gzip")
	req.Header.Set("X-Test-Mode", mode)
	resp, err := rawClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("%s: reading the body: %v", mode, err)
	}
	return untypedResponse{status: resp.StatusCode, header: resp.Header, body: b}
}

// untypedRow is the one gateway_requests row a request makes.
type untypedRow struct {
	status                                          int
	model                                           string
	input, cacheWrite, cacheRead, output, reasoning int64
	errorType                                       string
	bytesDown                                       int64
}

func (rig *untypedRig) rows(t *testing.T, credID string) []untypedRow {
	t.Helper()
	rs, err := rig.f.d.Owner.Query(context.Background(), `SELECT status, model, input_tokens, cache_write_tokens, cache_read_tokens,
		output_tokens, reasoning_tokens, error_type, bytes_down FROM gateway_requests WHERE credential_id = $1::uuid ORDER BY started_at, id`, credID)
	if err != nil {
		t.Fatal(err)
	}
	defer rs.Close()
	var out []untypedRow
	for rs.Next() {
		var r untypedRow
		if err := rs.Scan(&r.status, &r.model, &r.input, &r.cacheWrite, &r.cacheRead, &r.output, &r.reasoning, &r.errorType, &r.bytesDown); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	if err := rs.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// waitRows waits for n rows of the token, then a moment more, so a row too many would show.
func (rig *untypedRig) waitRows(t *testing.T, credID string, n int) []untypedRow {
	t.Helper()
	eventually(t, "the recorded rows", func() bool { return len(rig.rows(t, credID)) >= n })
	time.Sleep(100 * time.Millisecond)
	rows := rig.rows(t, credID)
	if len(rows) != n {
		t.Fatalf("%d rows, want %d (one per request)", len(rows), n)
	}
	return rows
}

// counted is the row of a Codex turn read whole: the model, and each class once.
func counted(r untypedRow) bool {
	return r.status == 200 && r.model == untypedModel && r.input == untypedInput-untypedCached-untypedWritten &&
		r.cacheRead == untypedCached && r.cacheWrite == untypedWritten && r.output == untypedOutput && r.reasoning == untypedReasoning
}

func uncounted(r untypedRow) bool {
	return r.model == "" && r.input == 0 && r.cacheRead == 0 && r.cacheWrite == 0 && r.output == 0 && r.reasoning == 0
}

// v1 mints a host-scoped token (a V1 host in gateway mode); v2 makes a V2 container run and its
// token.
func (rig *untypedRig) v1(t *testing.T, providers ...string) (tok, credID string) {
	t.Helper()
	sec, g, err := rig.store.MintHostGateway(context.Background(), 1, "host-a", runcreds.GatewaySpec{Providers: providers, TTL: 2 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	return sec.Reveal(), g.ID
}

func (rig *untypedRig) v2(t *testing.T, providers ...string) (runID, tok, credID string) {
	t.Helper()
	return (&budgetRig{f: rig.f, store: rig.store}).run(t, runcreds.GatewaySpec{Providers: providers})
}

// Codex's Responses stream, when the media type that reaches the gateway is text/plain (gzip or
// not) or absent, is a stream all the same: the gateway reads its usage, for a V1 host's token and
// a V2 run's, and changes nothing the client gets.
func TestCodexUntypedStreamIsCounted(t *testing.T) {
	t.Parallel()
	rig := newUntypedRig(t)
	ctx := context.Background()
	if _, err := rig.f.d.Owner.Exec(ctx, `INSERT INTO model_prices (provider, model, effective_from, input_usd_per_mtok,
		cache_write_usd_per_mtok, cache_read_usd_per_mtok, output_usd_per_mtok) VALUES ('codex', $1, now() - interval '1 day', 1, 2, 0.5, 8)`,
		untypedModel); err != nil {
		t.Fatal(err)
	}
	// What the synthetic turn costs at those prices: each class once, reasoning inside output.
	wantCost := (float64(untypedInput-untypedCached-untypedWritten)*1 + untypedWritten*2 + untypedCached*0.5 + untypedOutput*8) / 1e6
	wantUsed := int64(untypedInput + untypedOutput)
	turn := untypedTurn()
	modes := []string{"plain", "plain-charset", "plain-gzip", "none", "stream", "sse", "json"}

	for _, scope := range []string{"v1", "v2"} {
		var tok, credID, runID string
		if scope == "v1" {
			tok, credID = rig.v1(t, "codex")
		} else {
			runID, tok, credID = rig.v2(t, "codex")
		}
		for _, mode := range modes {
			start := time.Now()
			resp := rig.send(t, "POST", "/openai/backend-api/codex/responses", tok, mode)
			if resp.status != 200 {
				t.Fatalf("%s %s: status %d %s", scope, mode, resp.status, resp.body)
			}
			body := resp.body
			if mode == "plain-gzip" {
				if resp.header.Get("Content-Encoding") != "gzip" {
					t.Fatalf("%s %s: Content-Encoding %q reached the client, want gzip", scope, mode, resp.header.Get("Content-Encoding"))
				}
				zr, err := gzip.NewReader(bytes.NewReader(body))
				if err != nil {
					t.Fatal(err)
				}
				if body, err = io.ReadAll(zr); err != nil {
					t.Fatal(err)
				}
			}
			if mode != "json" && string(body) != turn {
				t.Errorf("%s %s: the client got %q, want the upstream's bytes", scope, mode, body)
			}
			// The gateway never relabels the response: the client sees the upstream's media type.
			switch ct := resp.header.Get("Content-Type"); mode {
			case "plain", "plain-gzip", "stream":
				if ct != "text/plain" {
					t.Errorf("%s %s: Content-Type %q, want text/plain as sent", scope, mode, ct)
				}
			case "none":
				if strings.Contains(ct, "event-stream") {
					t.Errorf("%s %s: Content-Type %q, the gateway relabelled it", scope, mode, ct)
				}
			}
			if mode == "stream" && time.Since(start) > 5*time.Second {
				t.Errorf("%s stream: the held-open stream took %s; it should end at response.completed", scope, time.Since(start))
			}
		}
		rows := rig.waitRows(t, credID, len(modes))
		for i, r := range rows {
			if !counted(r) || r.errorType != "" {
				t.Errorf("%s %s: row %+v, want the synthetic turn's model and usage, each class once", scope, modes[i], r)
			}
		}

		// The budget, and the per-run and per-login views, see each turn once.
		n := int64(len(modes))
		used, err := (&Budgets{DB: rig.f.d.Owner}).Used(ctx, gatewayauth.Grant{CredentialID: credID, RunID: runID})
		if err != nil {
			t.Fatal(err)
		}
		if used != n*wantUsed {
			t.Errorf("%s: budget use %d, want %d", scope, used, n*wantUsed)
		}
		if scope == "v2" {
			var model string
			var in, cw, cr, out, reasoning int64
			var cost float64
			if err := rig.f.d.Owner.QueryRow(ctx, `SELECT model, input_tokens, cache_write_tokens, cache_read_tokens, output_tokens,
				reasoning_tokens, est_cost_usd::float8 FROM run_llm_usage WHERE run_id = $1::uuid`, runID).Scan(&model, &in, &cw, &cr, &out,
				&reasoning, &cost); err != nil {
				t.Fatal(err)
			}
			if model != untypedModel || in != n*(untypedInput-untypedCached-untypedWritten) || cw != n*untypedWritten ||
				cr != n*untypedCached || out != n*untypedOutput || reasoning != n*untypedReasoning {
				t.Errorf("run_llm_usage: %s in=%d cw=%d cr=%d out=%d reasoning=%d", model, in, cw, cr, out, reasoning)
			}
			if d := cost - float64(n)*wantCost; d > 1e-6 || d < -1e-6 {
				t.Errorf("run_llm_usage cost %f, want %f", cost, float64(n)*wantCost)
			}
		}
	}
	var loginIn, loginOut, loginReasoning, loginCR, loginCW int64
	if err := rig.f.d.Owner.QueryRow(ctx, `SELECT sum(input_tokens)::bigint, sum(output_tokens)::bigint, sum(reasoning_tokens)::bigint,
		sum(cache_read_tokens)::bigint, sum(cache_write_tokens)::bigint FROM login_llm_usage_hourly WHERE provider = 'codex'`).Scan(&loginIn,
		&loginOut, &loginReasoning, &loginCR, &loginCW); err != nil {
		t.Fatal(err)
	}
	n := int64(2 * len(modes))
	if loginIn != n*(untypedInput-untypedCached-untypedWritten) || loginOut != n*untypedOutput || loginReasoning != n*untypedReasoning ||
		loginCR != n*untypedCached || loginCW != n*untypedWritten {
		t.Errorf("login_llm_usage_hourly: in=%d out=%d reasoning=%d cr=%d cw=%d", loginIn, loginOut, loginReasoning, loginCR, loginCW)
	}
	rig.noSecrets(t)
}

// The fallback is for Codex's generation route only, and only for a stream it answered with
// success: ordinary text, invalid data, an error, the metadata routes, another provider and a
// refused WebSocket count nothing, and the client gets every byte as sent.
func TestCodexUntypedFallbackCountsNothingElse(t *testing.T) {
	t.Parallel()
	rig := newUntypedRig(t)
	turn := untypedTurn()
	cases := []struct {
		name, method, path, mode string
		status                   int
	}{
		{"ordinary text", "POST", "/openai/backend-api/codex/responses", "text", 200},
		{"invalid data", "POST", "/openai/backend-api/codex/responses", "invalid", 200},
		{"an error", "POST", "/openai/backend-api/codex/responses", "error", 500},
		{"compaction", "POST", "/openai/backend-api/codex/responses/compact", "", 200},
		{"the model list", "GET", "/openai/backend-api/codex/models", "", 200},
		{"another provider", "POST", "/anthropic/v1/messages", "claude", 200},
	}
	for _, scope := range []string{"v1", "v2"} {
		var tok, credID string
		if scope == "v1" {
			tok, credID = rig.v1(t, "codex", "claude")
		} else {
			_, tok, credID = rig.v2(t, "codex", "claude")
		}
		for _, c := range cases {
			resp := rig.send(t, c.method, c.path, tok, c.mode)
			if resp.status != c.status {
				t.Fatalf("%s %s: status %d %s, want %d", scope, c.name, resp.status, resp.body, c.status)
			}
			if c.mode == "" || c.mode == "error" {
				if string(resp.body) != turn {
					t.Errorf("%s %s: the client got %q, want the upstream's bytes", scope, c.name, resp.body)
				}
			}
		}
		// A WebSocket upgrade, with WebSockets off, is refused and counts nothing.
		req, _ := http.NewRequest("GET", rig.gw.URL+"/openai/backend-api/codex/responses", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Connection", "Upgrade")
		req.Header.Set("Upgrade", "websocket")
		req.Header.Set("Sec-WebSocket-Version", "13")
		req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
		resp, err := rawClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s: WebSocket upgrade %d, want 403", scope, resp.StatusCode)
		}
		rows := rig.waitRows(t, credID, len(cases)+1)
		for i, r := range rows {
			name := "the WebSocket upgrade"
			if i < len(cases) {
				name = cases[i].name
			}
			if !uncounted(r) {
				t.Errorf("%s %s: row %+v counted usage, want none", scope, name, r)
			}
		}
	}
	rig.noSecrets(t)
}

// noSecrets: no run token or login access token reaches a row the gateway writes or its log, and
// the upstream only ever saw a login's access token, never a run's.
func (rig *untypedRig) noSecrets(t *testing.T) {
	t.Helper()
	var dump string
	if err := rig.f.d.Owner.QueryRow(context.Background(), `SELECT coalesce((SELECT string_agg(row_to_json(g)::text, ' ') FROM gateway_requests g), '') ||
		coalesce((SELECT string_agg(row_to_json(s)::text, ' ') FROM gateway_login_state s), '')`).Scan(&dump); err != nil {
		t.Fatal(err)
	}
	for _, s := range rig.access {
		if strings.Contains(dump, s) || strings.Contains(rig.logs.String(), s) {
			t.Error("a login's access token reached a row or a log")
		}
	}
	if strings.Contains(dump, "igt_") || strings.Contains(rig.logs.String(), "igt_") {
		t.Error("a gateway token reached a row or a log")
	}
	rig.mu.Lock()
	defer rig.mu.Unlock()
	for _, a := range rig.upAuth {
		if strings.Contains(a, "igt_") || (a != "Bearer "+rig.access[0] && a != "Bearer "+rig.access[1]) {
			t.Error("the upstream got a credential other than a login's access token")
		}
	}
}
