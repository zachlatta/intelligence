package gateway

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// wsRouteFixture is a gateway built as Run builds it (SecretRoutes in front of a Proxy with a
// Router and WebSockets on) over one Codex login, in front of a scripted WebSocket upstream.
type wsRouteFixture struct {
	*routeFixture
	login  string // the Codex login's id
	access string
	tok    string
	gwURL  string
	proxy  *Proxy
	routes *SecretRoutes
}

func newWSRouteFixture(t *testing.T, up *wsUpstream) *wsRouteFixture {
	t.Helper()
	rf := newRouteFixture(t)
	l, access := rf.enrollCodex(t, "codex@example.com", codexAccountID, rf.clk.now().Add(10*24*time.Hour))
	upstream := httptest.NewServer(up)
	t.Cleanup(upstream.Close)
	u, _ := url.Parse(upstream.URL)
	f := &wsRouteFixture{routeFixture: rf, login: l.ID, access: access}
	f.tok = rf.newRun(t)
	rf.verifier.mu.Lock()
	g := rf.verifier.grants[f.tok]
	rf.verifier.mu.Unlock()
	g.Providers = []string{"codex"}
	rf.verifier.add(f.tok, g)
	f.proxy = &Proxy{Providers: []*Provider{OpenAI(u)}, Verifier: rf.verifier, WhoIs: &fakeWhoIs{host: "host-a"},
		Router: rf.router, Recorder: rf.rec, Logf: rf.logs.logf, Now: rf.clk.now, WebSockets: true}
	f.routes = &SecretRoutes{Verifier: rf.verifier, WhoIs: &fakeWhoIs{host: "host-a"}, Recorder: rf.rec, Logf: rf.logs.logf, Next: f.proxy}
	gw := httptest.NewServer(f.routes)
	t.Cleanup(gw.Close)
	f.gwURL = gw.URL
	return f
}

func (f *wsRouteFixture) slotsHeld() int {
	f.router.mu.Lock()
	defer f.router.mu.Unlock()
	return len(f.router.runs)
}

// With a Router (as Run builds the gateway), a WebSocket session is served on the login the
// router picks for its session, holds a run slot while it lasts, and its rows name that login.
func TestRoutedWebSocketPicksTheSessionsLogin(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	up := &wsUpstream{}
	up.script = func(conn net.Conn, br *bufio.Reader) {
		_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
		_, _, _ = readFrame(t, br) // response.create
		_, _ = conn.Write(wsFrameBytes(true, false, wsText, []byte(`{"type":"response.completed","response":{"model":"gpt-6.2-sol","usage":{"input_tokens":10,"output_tokens":2}}}`), false))
		<-release
	}
	f := newWSRouteFixture(t, up)
	conn, br, resp := dialWSAt(t, f.gwURL, f.tok, nil)
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("handshake through the router: %d", resp.StatusCode)
	}
	hd, _, _ := up.seen()
	if hd.Get("Authorization") != "Bearer "+f.access {
		t.Errorf("upstream bearer is not the picked Codex login's")
	}
	if hd.Get("Chatgpt-Account-Id") != codexAccountID {
		t.Errorf("upstream account %q, want the login's", hd.Get("Chatgpt-Account-Id"))
	}
	// The session is bound to its login by Codex's session id.
	if got := f.boundTo(t, "00000000-0000-4000-8000-000000000023"); got != f.login {
		t.Errorf("session bound to %s, want the Codex login %s", got, f.login)
	}
	_, _ = conn.Write(wsFrameBytes(true, false, wsText, []byte(`{"type":"response.create"}`), true))
	if _, op, _ := readFrame(t, br); op != wsText {
		t.Fatalf("op %d", op)
	}
	if n := f.slotsHeld(); n != 1 {
		t.Errorf("%d runs holding slots during the session, want 1", n)
	}
	close(release)
	recs := f.rec.wait(t, 1)
	if r := recs[0]; r.LoginID != f.login || r.Status != 101 || r.OutputTokens != 2 || r.Provider != "codex" {
		t.Errorf("record %+v, want the session's response on the picked login", r)
	}
	eventually(t, "the session's run slot given back", func() bool { return f.slotsHeld() == 0 })
}

// A handshake the provider refuses with 429 cools the login it was made on, as an HTTP request's
// 429 does; the client gets the 429 as sent (no retry once a session is the client's).
func TestRoutedWebSocketHandshake429CoolsTheLogin(t *testing.T) {
	t.Parallel()
	up := &wsUpstream{answer: func(w io.Writer, _ *http.Request) {
		body := `{"error":{"type":"usage_limit_reached"}}`
		_, _ = io.WriteString(w, "HTTP/1.1 429 Too Many Requests\r\nContent-Type: application/json\r\nRetry-After: 600\r\n"+
			"Content-Length: "+strconv.Itoa(len(body))+"\r\n\r\n"+body)
	}}
	f := newWSRouteFixture(t, up)
	_, _, resp := dialWSAt(t, f.gwURL, f.tok, nil)
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("client got %d, want the upstream's 429", resp.StatusCode)
	}
	until := f.coolingUntilID(t, f.login)
	if want := f.clk.now().Add(600 * time.Second); until.Before(want.Add(-time.Second)) || until.After(want.Add(time.Second)) {
		t.Errorf("login cooling until %v, want about %v (its retry-after)", until, want)
	}
	recs := f.rec.wait(t, 1)
	if r := recs[0]; r.Status != 429 || r.LoginID != f.login {
		t.Errorf("record %+v", r)
	}
}

// A rate-limit error frame inside a session ends its response and cools the login, so the CLI's
// next session is picked elsewhere.
func TestRoutedWebSocketRateLimitFrameCoolsTheLogin(t *testing.T) {
	t.Parallel()
	up := &wsUpstream{}
	up.script = func(conn net.Conn, br *bufio.Reader) {
		_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
		_, _, _ = readFrame(t, br)
		_, _ = conn.Write(wsFrameBytes(true, false, wsText, []byte(`{"type":"error","status":429,"error":{"type":"usage_limit_reached"}}`), false))
		_, _ = conn.Write(wsFrameBytes(true, false, wsClose, closePayload(1000, ""), false))
	}
	f := newWSRouteFixture(t, up)
	conn, _, resp := dialWSAt(t, f.gwURL, f.tok, nil)
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("handshake %d", resp.StatusCode)
	}
	_, _ = conn.Write(wsFrameBytes(true, false, wsText, []byte(`{"type":"response.create"}`), true))
	recs := f.rec.wait(t, 1)
	if r := recs[0]; r.ErrorType != "rate_limited" || r.LoginID != f.login {
		t.Errorf("record %+v", r)
	}
	eventually(t, "the login cooled", func() bool { return f.coolingUntilID(t, f.login).After(f.clk.now()) })
}

// Serve's drain waits for a WebSocket session when the routes are SecretRoutes in front of the
// Proxy, as Run builds them, and cuts it at the drain timeout.
func TestServeDrainWaitsForAWebSocketBehindSecretRoutes(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	up := &wsUpstream{}
	up.script = func(net.Conn, *bufio.Reader) { <-release }
	h := newWSHarness(t, up)
	routes := &SecretRoutes{Verifier: h.verifier, WhoIs: h.whois, Next: h.proxy}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	httpAddr, _, done := start(t, ctx, Config{DrainTimeout: 300 * time.Millisecond, Routes: routes})
	_, _, resp := dialWSAt(t, "http://"+httpAddr, h.token, nil)
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("handshake %d", resp.StatusCode)
	}
	began := time.Now()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, ErrDrainTimeout) {
			t.Fatalf("Serve: %v, want ErrDrainTimeout with a session open", err)
		}
		if waited := time.Since(began); waited < 300*time.Millisecond {
			t.Fatalf("Serve returned after %v, without waiting for the session", waited)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Serve did not return")
	}
	if recs := h.rec.wait(t, 1); recs[0].Status != 101 {
		t.Errorf("record %+v", recs[0])
	}
}

// coolingUntilID is the login's cooling_until (zero if none).
func (f *wsRouteFixture) coolingUntilID(t *testing.T, loginID string) time.Time {
	t.Helper()
	var until *time.Time
	err := f.d.Owner.QueryRow(context.Background(), `SELECT cooling_until FROM gateway_login_state WHERE login_id = $1`, loginID).Scan(&until)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("cooling of %s: %v", loginID, err)
	}
	if until == nil {
		return time.Time{}
	}
	return *until
}

// A hard revoke (Proxy.Cut, as verifier.OnCut calls it) closes an open WebSocket session on the
// token at once, as it cuts an HTTP stream, and the response it cut is recorded as "revoked".
func TestCutClosesAnOpenRoutedWebSocket(t *testing.T) {
	t.Parallel()
	const credID = "00000000-0000-4000-8000-0000000000d7"
	release := make(chan struct{})
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	up := &wsUpstream{}
	up.script = func(conn net.Conn, br *bufio.Reader) {
		_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
		_, _, _ = readFrame(t, br)
		_, _ = conn.Write(wsFrameBytes(true, false, wsText, []byte(`{"type":"response.created","response":{"model":"gpt-6.2-sol"}}`), false))
		<-release // the upstream keeps the session open
	}
	f := newWSRouteFixture(t, up)
	f.verifier.mu.Lock()
	g := f.verifier.grants[f.tok]
	f.verifier.mu.Unlock()
	g.CredentialID = credID
	f.verifier.add(f.tok, g)
	conn, br, resp := dialWSAt(t, f.gwURL, f.tok, nil)
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("handshake %d", resp.StatusCode)
	}
	_, _ = conn.Write(wsFrameBytes(true, false, wsText, []byte(`{"type":"response.create"}`), true))
	if _, op, _ := readFrame(t, br); op != wsText {
		t.Fatalf("op %d", op)
	}
	if n := f.proxy.Cut(credID); n != 1 {
		t.Fatalf("Cut cut %d requests, want the session", n)
	}
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	if _, err := br.ReadByte(); !errors.Is(err, io.EOF) {
		t.Fatalf("client connection after the revoke: %v, want it closed", err)
	}
	recs := f.rec.wait(t, 1)
	if r := recs[0]; r.ErrorType != "revoked" || r.Model != "gpt-6.2-sol" || r.LoginID != f.login {
		t.Errorf("record %+v, want the cut response as revoked", r)
	}
	eventually(t, "the session's run slot given back", func() bool { return f.slotsHeld() == 0 })
}
