package gateway

import (
	"bufio"
	"bytes"
	"compress/flate"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/gatewayauth"
)

// wsFrameBytes is one WebSocket frame as a peer writes it: a client masks, a server does not.
func wsFrameBytes(fin, rsv1 bool, op byte, payload []byte, mask bool) []byte {
	var b bytes.Buffer
	b0 := op
	if fin {
		b0 |= 0x80
	}
	if rsv1 {
		b0 |= 0x40
	}
	b.WriteByte(b0)
	var m byte
	if mask {
		m = 0x80
	}
	switch n := len(payload); {
	case n < 126:
		b.WriteByte(m | byte(n))
	case n <= 0xffff:
		b.WriteByte(m | 126)
		_ = binary.Write(&b, binary.BigEndian, uint16(n))
	default:
		b.WriteByte(m | 127)
		_ = binary.Write(&b, binary.BigEndian, uint64(n))
	}
	if !mask {
		b.Write(payload)
		return b.Bytes()
	}
	key := [4]byte{0x1f, 0x8b, 0x37, 0xc4}
	b.Write(key[:])
	for i, c := range payload {
		b.WriteByte(c ^ key[i%4])
	}
	return b.Bytes()
}

// wsDeflater compresses one direction's messages with permessage-deflate and context takeover:
// one deflate stream for the whole connection, each message ending on a sync flush whose empty
// block's 00 00 ff ff tail is left off (RFC 7692 §7.2.1).
type wsDeflater struct {
	buf bytes.Buffer
	w   *flate.Writer
}

func newWSDeflater(t *testing.T) *wsDeflater {
	t.Helper()
	d := &wsDeflater{}
	w, err := flate.NewWriter(&d.buf, flate.BestSpeed)
	if err != nil {
		t.Fatal(err)
	}
	d.w = w
	return d
}

func (d *wsDeflater) message(t *testing.T, msg []byte) []byte {
	t.Helper()
	d.buf.Reset()
	if _, err := d.w.Write(msg); err != nil {
		t.Fatal(err)
	}
	if err := d.w.Flush(); err != nil {
		t.Fatal(err)
	}
	out := bytes.Clone(d.buf.Bytes())
	if !bytes.HasSuffix(out, []byte{0, 0, 0xff, 0xff}) {
		t.Fatal("deflate flush without its sync tail")
	}
	return out[:len(out)-4]
}

// wsMessageFrames splits a (compressed) message into frames of at most size payload bytes, the
// first carrying the opcode and RSV1, the rest continuations.
func wsMessageFrames(op byte, compressed bool, payload []byte, size int, mask bool) []byte {
	var out []byte
	first := true
	for {
		n := min(size, len(payload))
		chunk := payload[:n]
		payload = payload[n:]
		o := byte(0)
		if first {
			o = op
		}
		out = append(out, wsFrameBytes(len(payload) == 0, first && compressed, o, chunk, mask)...)
		first = false
		if len(payload) == 0 {
			return out
		}
	}
}

func closePayload(code uint16, reason string) []byte {
	return append(binary.BigEndian.AppendUint16(nil, code), reason...)
}

// wsFixtureMessages is T0.1's recorded Codex WebSocket session: the server's text messages in
// order, and the client's response.create messages.
func wsFixtureMessages(t *testing.T) (server, client [][]byte) {
	t.Helper()
	var f struct {
		Server []json.RawMessage `json:"server_frames"`
		Client []json.RawMessage `json:"client_frames"`
	}
	if err := json.Unmarshal(fixture(t, "openai/responses-websocket.frames.json"), &f); err != nil {
		t.Fatal(err)
	}
	for _, m := range f.Server {
		server = append(server, []byte(m))
	}
	for _, m := range f.Client {
		client = append(client, []byte(m))
	}
	if len(server) == 0 || len(client) != 2 {
		t.Fatalf("fixture: %d server and %d client messages", len(server), len(client))
	}
	return server, client
}

// wsResponseExpect is the manifest's expected usage for each response of the WebSocket fixture.
func wsResponseExpect(t *testing.T) []openaiExpect {
	t.Helper()
	var m struct {
		Fixtures map[string]struct {
			Expect struct {
				Responses []openaiExpect `json:"responses"`
			} `json:"expect"`
		} `json:"fixtures"`
	}
	if err := json.Unmarshal(fixture(t, "manifest.json"), &m); err != nil {
		t.Fatal(err)
	}
	r := m.Fixtures["openai/responses-websocket.frames.json"].Expect.Responses
	if len(r) != 2 {
		t.Fatalf("manifest: %d expected responses", len(r))
	}
	return r
}

// wsUpstream is a scripted upstream WebSocket server: it hijacks the handshake, answers 101 and
// hands the raw connection to a script.
type wsUpstream struct {
	mu     sync.Mutex
	header http.Header
	path   string
	host   string
	script func(conn net.Conn, br *bufio.Reader)
	// answer writes the handshake response; nil is a 101 accepting permessage-deflate if offered.
	answer func(w io.Writer, r *http.Request)
}

func (u *wsUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	u.mu.Lock()
	u.header, u.path, u.host = r.Header.Clone(), r.URL.RequestURI(), r.Host
	u.mu.Unlock()
	conn, brw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		panic(err)
	}
	defer func() { _ = conn.Close() }()
	if u.answer != nil {
		u.answer(conn, r)
		return
	}
	resp := "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + wsAccept(r.Header.Get("Sec-Websocket-Key")) + "\r\n" +
		"Set-Cookie: __cf_bm=abc; Domain=.chatgpt.com\r\nX-Codex-Websocket-Max-Message-Bytes: 134217728\r\n"
	if strings.Contains(r.Header.Get("Sec-Websocket-Extensions"), "permessage-deflate") {
		resp += "Sec-WebSocket-Extensions: permessage-deflate\r\n"
	}
	_, _ = io.WriteString(conn, resp+"\r\n")
	u.script(conn, brw.Reader)
}

func (u *wsUpstream) seen() (http.Header, string, string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.header, u.path, u.host
}

// readFrame reads one whole frame from r and returns its raw bytes, opcode and unmasked payload.
func readFrame(t *testing.T, r io.Reader) (raw []byte, op byte, payload []byte) {
	t.Helper()
	h, hraw, err := readFrameHeader(r, make([]byte, wsMaxHeader))
	if err != nil {
		t.Fatalf("read frame: %v", err)
	}
	p := make([]byte, h.length)
	if _, err := io.ReadFull(r, p); err != nil {
		t.Fatalf("read payload: %v", err)
	}
	raw = append(bytes.Clone(hraw), p...)
	if h.masked {
		for i := range p {
			p[i] ^= h.mask[i%4]
		}
	}
	return raw, h.op, p
}

// readN reads exactly n bytes from r, failing after a timeout.
func readN(t *testing.T, conn net.Conn, r io.Reader, n int) []byte {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	b := make([]byte, n)
	if _, err := io.ReadFull(r, b); err != nil {
		t.Fatalf("read %d bytes: %v", n, err)
	}
	return b
}

// newWSHarness is an OpenAI harness with WebSockets on, in front of a scripted upstream.
func newWSHarness(t *testing.T, up *wsUpstream) *harness {
	t.Helper()
	h := newOpenAIHarness(t, up)
	h.proxy.WebSockets = true
	return h
}

// dialWS opens a raw connection to the gateway and sends the handshake Codex's built-in provider
// sends (T0.1), with token as its bearer. It returns the gateway's response and the connection
// positioned after it.
func dialWS(t *testing.T, h *harness, token string, edit func(http.Header)) (net.Conn, *bufio.Reader, *http.Response) {
	t.Helper()
	return dialWSAt(t, h.gw.URL, token, edit)
}

// dialWSAt is dialWS to the gateway at base (http://host:port).
func dialWSAt(t *testing.T, base, token string, edit func(http.Header)) (net.Conn, *bufio.Reader, *http.Response) {
	t.Helper()
	conn, err := net.Dial("tcp", strings.TrimPrefix(base, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	ex := readExchange(t, "openai/responses-websocket-handshake.exchange.json")
	hdr := http.Header{}
	for k, v := range ex.RequestHeaders {
		switch strings.ToLower(k) {
		case "authorization", "chatgpt-account-id", "cookie":
		case "sec-websocket-key":
			hdr.Set(k, "dGhlIHNhbXBsZSBub25jZQ==")
		default:
			hdr.Set(k, v)
		}
	}
	hdr.Set("Authorization", "Bearer "+token)
	if edit != nil {
		edit(hdr)
	}
	var req bytes.Buffer
	req.WriteString(ex.Method + " /openai" + ex.Path + " HTTP/1.1\r\nHost: gateway.test\r\n")
	_ = hdr.Write(&req)
	req.WriteString("\r\n")
	if _, err := conn.Write(req.Bytes()); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	return conn, br, resp
}

// The recorded Codex session through the gateway: the handshake carries the login's credentials
// in place of the client's, every frame passes byte for byte both ways (compressed, fragmented,
// pings and pongs between), each response's usage and the rate-limit frame's quota are recorded,
// and the upstream's close code reaches the client and the client's reaches the upstream.
func TestOpenAIWebSocketRelaysTheFixtureSession(t *testing.T) {
	t.Parallel()
	serverMsgs, clientMsgs := wsFixtureMessages(t)
	want := wsResponseExpect(t)

	// What the client sends, and what the upstream sends back for each of its messages.
	cdef, sdef := newWSDeflater(t), newWSDeflater(t)
	var clientWire [][]byte
	for _, m := range clientMsgs {
		clientWire = append(clientWire, wsMessageFrames(wsText, true, cdef.message(t, m), 300, true))
	}
	ping := wsFrameBytes(true, false, wsPing, []byte("keepalive"), true)
	var turns [2][]byte // the server's frames for each response: up to and including its completion
	turn := 0
	for i, m := range serverMsgs {
		frames := wsMessageFrames(wsText, true, sdef.message(t, m), 97+i*13, false)
		if i == 3 {
			frames = append(frames, wsFrameBytes(true, false, wsPing, []byte("srv"), false)...)
		}
		turns[turn] = append(turns[turn], frames...)
		if bytes.Contains(m, []byte(`"type": "response.completed"`)) || bytes.Contains(m, []byte(`"type":"response.completed"`)) {
			turn++
		}
	}
	if turn != 2 {
		t.Fatalf("fixture has %d completed responses, want 2", turn)
	}
	serverClose := wsFrameBytes(true, false, wsClose, closePayload(4001, "session over"), false)
	clientClose := wsFrameBytes(true, false, wsClose, closePayload(4001, "session over"), true)
	pong := wsFrameBytes(true, false, wsPong, []byte("keepalive"), false)
	clientPong := wsFrameBytes(true, false, wsPong, []byte("srv"), true)

	upstreamGot := make(chan []byte, 1)
	upDone := make(chan struct{})
	up := &wsUpstream{}
	up.script = func(conn net.Conn, br *bufio.Reader) {
		defer close(upDone)
		var got bytes.Buffer
		defer func() { upstreamGot <- got.Bytes() }()
		_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
		// Each response.create (fragmented), answered with that response's frames. A ping
		// between them is answered with a pong.
		for i := range clientWire {
			for n := 0; n < len(clientWire[i]); {
				raw, _, _ := readFrame(t, br)
				got.Write(raw)
				n += len(raw)
			}
			if i == 1 {
				raw, op, p := readFrame(t, br)
				got.Write(raw)
				if op != wsPing || string(p) != "keepalive" {
					t.Errorf("upstream got op %d %q, want the client's ping", op, p)
				}
				_, _ = conn.Write(pong)
			}
			_, _ = conn.Write(turns[i])
			if i == 0 {
				raw, op, _ := readFrame(t, br) // the client's pong to the server's ping
				got.Write(raw)
				if op != wsPong {
					t.Errorf("upstream got op %d, want the client's pong", op)
				}
			}
		}
		_, _ = conn.Write(serverClose)
		raw, op, p := readFrame(t, br)
		got.Write(raw)
		if op != wsClose || binary.BigEndian.Uint16(p) != 4001 {
			t.Errorf("upstream got op %d %q, want the client's close 4001", op, p)
		}
	}
	h := newWSHarness(t, up)
	conn, br, resp := dialWS(t, h, h.token, func(hd http.Header) {
		hd.Set("Chatgpt-Account-Id", "client-chosen-account")
		hd.Set("Cookie", "__cf_bm=old")
		hd.Set("X-Forwarded-For", "192.0.2.9")
		hd.Set("Sec-Websocket-Extensions", "permessage-deflate; client_max_window_bits, x-webkit-deflate-frame")
	})
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("handshake: %d", resp.StatusCode)
	}
	if resp.Header.Get("Sec-Websocket-Accept") != wsAccept("dGhlIHNhbXBsZSBub25jZQ==") ||
		!strings.EqualFold(resp.Header.Get("Upgrade"), "websocket") || resp.Header.Get("Sec-Websocket-Extensions") != "permessage-deflate" {
		t.Errorf("101 headers %v", resp.Header)
	}
	if resp.Header.Get("Set-Cookie") != "" {
		t.Error("the upstream's Set-Cookie reached the client")
	}
	if resp.Header.Get("X-Codex-Websocket-Max-Message-Bytes") != "134217728" {
		t.Error("the upstream's own 101 headers did not pass through")
	}

	// The handshake upstream: the login's bearer and the broker's account, nothing of the
	// client's credentials or forwarding, Codex's headers as sent.
	hd, path, host := up.seen()
	if path != "/backend-api/codex/responses" || host != strings.TrimPrefix(h.upstream.URL, "http://") {
		t.Errorf("upstream handshake %s on host %s", path, host)
	}
	if a := hd.Values("Authorization"); len(a) != 1 || a[0] != "Bearer "+h.access {
		t.Errorf("upstream Authorization is not the login's bearer alone (%d values)", len(a))
	}
	if a := hd.Values("Chatgpt-Account-Id"); len(a) != 1 || a[0] != codexAccountID {
		t.Errorf("upstream chatgpt-account-id %q, want the broker credential's", a)
	}
	for _, k := range []string{"Cookie", "X-Forwarded-For"} {
		if v := hd.Get(k); v != "" {
			t.Errorf("upstream got %s %q", k, v)
		}
	}
	for k, v := range map[string]string{
		"Openai-Beta": "responses_websockets=2026-02-06", "Originator": "codex_exec", "Session-Id": "00000000-0000-4000-8000-000000000023",
		"X-Codex-Routing-Hint": "model=gpt-6.2-sol", "Sec-Websocket-Key": "dGhlIHNhbXBsZSBub25jZQ==", "Sec-Websocket-Version": "13",
		"Upgrade": "websocket", "Connection": "Upgrade",
		// Only permessage-deflate is offered: the tap inflates it, and reads nothing else.
		"Sec-Websocket-Extensions": "permessage-deflate; client_max_window_bits",
	} {
		if got := hd.Get(k); got != v {
			t.Errorf("upstream %s %q, want %q", k, got, v)
		}
	}

	// The session, from the client's side: every frame arrives as the upstream wrote it.
	var sent bytes.Buffer
	for i, w := range clientWire {
		_, _ = conn.Write(w)
		sent.Write(w)
		if i == 1 {
			_, _ = conn.Write(ping)
			sent.Write(ping)
			if got := readN(t, conn, br, len(pong)); !bytes.Equal(got, pong) {
				t.Fatalf("pong %x, want %x", got, pong)
			}
		}
		if got := readN(t, conn, br, len(turns[i])); !bytes.Equal(got, turns[i]) {
			t.Fatalf("response %d: client got different bytes than the upstream sent", i)
		}
		if i == 0 {
			_, _ = conn.Write(clientPong)
			sent.Write(clientPong)
		}
	}
	if got := readN(t, conn, br, len(serverClose)); !bytes.Equal(got, serverClose) {
		t.Fatalf("close %x, want the upstream's %x", got, serverClose)
	}
	_, _ = conn.Write(clientClose)
	sent.Write(clientClose)
	<-upDone
	if got := <-upstreamGot; !bytes.Equal(got, sent.Bytes()) {
		t.Errorf("upstream got %d bytes, want the client's %d unchanged", len(got), sent.Len())
	}
	// The upstream hung up after the close handshake: so does the gateway.
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	if n, err := br.Read(make([]byte, 1)); n != 0 || !errors.Is(err, io.EOF) {
		t.Errorf("after the close: %d bytes, %v; want EOF", n, err)
	}

	recs := h.rec.wait(t, 2)
	if len(recs) != 2 {
		t.Fatalf("%d records, want one per response", len(recs))
	}
	var up64, down int64
	for i, r := range recs {
		checkOpenAIUsage(t, "response "+string(rune('0'+i)), r.Usage, want[i])
		if r.Provider != "codex" || r.Path != "/backend-api/codex/responses" || r.Status != 101 || r.ErrorType != "" ||
			r.LoginID != "00000000-0000-4000-8000-0000000000a1" || r.AccountID != 1 || r.TTFB == nil || r.Duration == nil {
			t.Errorf("record %d: %+v", i, r)
		}
		if r.Quota["x-codex-primary-used-percent"] != "14" || r.Quota["x-codex-primary-window-minutes"] != "10080" ||
			r.Quota["x-codex-primary-reset-at"] != "1796888245" || r.Quota["x-codex-plan-type"] != "pro" ||
			r.Quota["x-codex-credits-has-credits"] != "True" || r.Quota["x-codex-credits-balance"] != "62500.0000000000" {
			t.Errorf("record %d quota %v", i, r.Quota)
		}
		if _, ok := r.Quota["x-codex-secondary-used-percent"]; ok {
			t.Errorf("record %d: a null secondary window became quota", i)
		}
		if i > 0 && r.StartedAt.Before(recs[i-1].StartedAt) {
			t.Errorf("records out of order")
		}
		up64 += r.BytesUp
		down += r.BytesDown
	}
	if ws := quotaWindows("codex", recs[1].Quota); len(ws) != 1 || ws[0].ID != "7d" || ws[0].UsedPct != 14 {
		t.Errorf("quota windows from the frame: %+v", ws)
	}
	wantDown := int64(len(turns[0]) + len(turns[1]) + len(pong) + len(serverClose))
	if up64 != int64(sent.Len()) || down != wantDown {
		t.Errorf("bytes up %d down %d, want %d and %d", up64, down, sent.Len(), wantDown)
	}
	logs := h.logs.String()
	for _, secret := range []string{h.token, h.access, codexAccountID} {
		if strings.Contains(logs, secret) {
			t.Errorf("logs hold a token or the account id:\n%s", logs)
		}
	}
}

// The client closes: its close code reaches the upstream unchanged, and the upstream's reply
// reaches the client. An uncompressed session (no extension offered) is read too.
func TestOpenAIWebSocketClientCloseAndUncompressedUsage(t *testing.T) {
	t.Parallel()
	completed := []byte(`{"type":"response.completed","response":{"model":"gpt-6.2-sol","usage":{"input_tokens":100,"input_tokens_details":{"cached_tokens":40},"output_tokens":7,"output_tokens_details":{"reasoning_tokens":3},"total_tokens":107}}}`)
	clientClose := wsFrameBytes(true, false, wsClose, closePayload(1000, "bye"), true)
	serverClose := wsFrameBytes(true, false, wsClose, closePayload(1000, "bye"), false)
	gotClose := make(chan []byte, 1)
	up := &wsUpstream{}
	up.script = func(conn net.Conn, br *bufio.Reader) {
		_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
		_, _, _ = readFrame(t, br) // response.create
		_, _ = conn.Write(wsFrameBytes(true, false, wsText, completed, false))
		raw, _, _ := readFrame(t, br)
		gotClose <- raw
		_, _ = conn.Write(serverClose)
	}
	h := newWSHarness(t, up)
	conn, br, resp := dialWS(t, h, h.token, func(hd http.Header) { hd.Del("Sec-Websocket-Extensions") })
	if resp.StatusCode != 101 {
		t.Fatalf("handshake %d", resp.StatusCode)
	}
	if hd, _, _ := up.seen(); hd.Get("Sec-Websocket-Extensions") != "" {
		t.Errorf("an extension offered upstream the client never offered: %q", hd.Get("Sec-Websocket-Extensions"))
	}
	_, _ = conn.Write(wsFrameBytes(true, false, wsText, []byte(`{"type":"response.create","model":"gpt-6.2-sol"}`), true))
	if _, op, _ := readFrame(t, br); op != wsText {
		t.Fatalf("op %d", op)
	}
	_, _ = conn.Write(clientClose)
	select {
	case raw := <-gotClose:
		if !bytes.Equal(raw, clientClose) {
			t.Errorf("upstream got close %x, want the client's %x", raw, clientClose)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the client's close never reached the upstream")
	}
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	if raw, _, p := readFrame(t, br); !bytes.Equal(raw, serverClose) || binary.BigEndian.Uint16(p) != 1000 {
		t.Errorf("client got close %x, want the upstream's %x", raw, serverClose)
	}
	recs := h.rec.wait(t, 1)
	if want := (Usage{Model: "gpt-6.2-sol", InputTokens: 60, CacheReadTokens: 40, OutputTokens: 7, ReasoningTokens: 3}); recs[0].Usage != want || recs[0].ErrorType != "" {
		t.Errorf("record %+v, want usage %+v", recs[0], want)
	}
}

// An upstream that hangs up mid-response: the client's connection ends, and the response is
// recorded as cut.
func TestOpenAIWebSocketUpstreamDropMidResponse(t *testing.T) {
	t.Parallel()
	up := &wsUpstream{}
	up.script = func(conn net.Conn, br *bufio.Reader) {
		_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
		_, _, _ = readFrame(t, br)
		_, _ = conn.Write(wsFrameBytes(true, false, wsText, []byte(`{"type":"response.created","response":{"model":"gpt-6.2-sol"}}`), false))
		// and the TCP connection closes, no close frame
	}
	h := newWSHarness(t, up)
	conn, br, resp := dialWS(t, h, h.token, func(hd http.Header) { hd.Del("Sec-Websocket-Extensions") })
	if resp.StatusCode != 101 {
		t.Fatalf("handshake %d", resp.StatusCode)
	}
	_, _ = conn.Write(wsFrameBytes(true, false, wsText, []byte(`{"type":"response.create"}`), true))
	_, _, _ = readFrame(t, br)
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	if _, err := br.ReadByte(); !errors.Is(err, io.EOF) {
		t.Errorf("client connection after the upstream dropped: %v, want EOF", err)
	}
	recs := h.rec.wait(t, 1)
	if r := recs[0]; r.ErrorType != "upstream_closed" || r.Model != "gpt-6.2-sol" || r.Status != 101 {
		t.Errorf("record %+v, want a cut response", r)
	}
}

// A refused handshake (here 429 with a quota header) passes to the client as the upstream sent
// it, and is recorded with its status and quota.
func TestOpenAIWebSocketHandshakeRefusedUpstream(t *testing.T) {
	t.Parallel()
	up := &wsUpstream{answer: func(w io.Writer, _ *http.Request) {
		body := `{"error":{"type":"rate_limit_error","code":"turn_rate_limit_exceeded"}}`
		_, _ = io.WriteString(w, "HTTP/1.1 429 Too Many Requests\r\nContent-Type: application/json\r\nRetry-After: 75\r\n"+
			"Set-Cookie: a=b\r\nX-Codex-Primary-Used-Percent: 14\r\nContent-Length: "+strconv.Itoa(len(body))+"\r\n\r\n"+body)
	}}
	h := newWSHarness(t, up)
	_, _, resp := dialWS(t, h, h.token, nil)
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<10))
	if resp.StatusCode != 429 || resp.Header.Get("Retry-After") != "75" || !strings.Contains(string(b), "turn_rate_limit_exceeded") {
		t.Errorf("client got %d %v %s", resp.StatusCode, resp.Header, b)
	}
	if resp.Header.Get("Set-Cookie") != "" {
		t.Error("Set-Cookie reached the client")
	}
	recs := h.rec.wait(t, 1)
	if r := recs[0]; r.Status != 429 || r.Quota["x-codex-primary-used-percent"] != "14" {
		t.Errorf("record %+v", r)
	}
}

// Only Codex's /responses GET may upgrade, and only with the flag on; everything else stays 403
// and never reaches the upstream.
func TestWebSocketRoutesStayNarrow(t *testing.T) {
	t.Parallel()
	hits := make(chan string, 8)
	up := &wsUpstream{answer: func(w io.Writer, r *http.Request) {
		hits <- r.Method + " " + r.URL.Path
		_, _ = io.WriteString(w, "HTTP/1.1 500 Internal Server Error\r\nContent-Length: 0\r\n\r\n")
	}}
	h := newWSHarness(t, up)
	h.verifier.grants[h.token] = gatewayauth.Grant{AccountID: 1, Host: "host-a", Providers: []string{"codex", "claude"}}
	for _, c := range []struct{ method, path string }{
		{"POST", "/openai/backend-api/codex/responses"},
		{"GET", "/openai/backend-api/codex/responses/compact"},
		{"GET", "/openai/backend-api/codex/models"},
		{"GET", "/openai/backend-api/wham/usage"},
		{"GET", "/anthropic/v1/messages"},
		{"POST", "/anthropic/v1/messages"},
	} {
		conn, err := net.Dial("tcp", strings.TrimPrefix(h.gw.URL, "http://"))
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(conn, c.method+" "+c.path+" HTTP/1.1\r\nHost: g\r\nAuthorization: Bearer "+h.token+
			"\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n\r\n")
		r, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			t.Fatal(err)
		}
		if r.StatusCode != 403 {
			t.Errorf("upgrade %s %s: %d, want 403", c.method, c.path, r.StatusCode)
		}
		_ = conn.Close()
	}
	// The real route does reach the upstream (whose 500 the client gets).
	if _, _, resp := dialWS(t, h, h.token, nil); resp.StatusCode != 500 {
		t.Errorf("the WebSocket route: %d, want the upstream's 500", resp.StatusCode)
	}
	close(hits)
	var got []string
	for hit := range hits {
		got = append(got, hit)
	}
	if len(got) != 1 || got[0] != "GET /backend-api/codex/responses" {
		t.Errorf("upstream saw %v, want only the WebSocket route", got)
	}
}

// With the flag off (the default), the WebSocket route is refused as before.
func TestWebSocketsOffByDefault(t *testing.T) {
	t.Parallel()
	up := &wsUpstream{answer: func(w io.Writer, _ *http.Request) {
		t.Error("the upstream was reached with WebSockets off")
		_, _ = io.WriteString(w, "HTTP/1.1 500 Internal Server Error\r\nContent-Length: 0\r\n\r\n")
	}}
	h := newOpenAIHarness(t, up)
	if _, _, resp := dialWS(t, h, h.token, nil); resp.StatusCode != 403 {
		t.Errorf("upgrade with WebSockets off: %d, want 403", resp.StatusCode)
	}
}

// wsAccept is the Sec-WebSocket-Accept a server answers key with (RFC 6455 §4.2.2).
func wsAccept(key string) string {
	sum := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	return base64.StdEncoding.EncodeToString(sum[:])
}

func TestInflaterKeepsContextAcrossMessages(t *testing.T) {
	t.Parallel()
	d := newWSDeflater(t)
	in := &wsInflater{}
	msgs := []string{`{"type":"response.created","response":{"model":"gpt-6.2-sol"}}`, `{"type":"response.created","response":{"model":"gpt-6.2-sol"}}`,
		strings.Repeat(`{"type":"response.output_text.delta","delta":"x"}`, 2000), `{"type":"response.created","response":{"model":"gpt-6.2-sol"}}`}
	for i, m := range msgs {
		got, err := in.inflate(d.message(t, []byte(m)), 1<<20)
		if err != nil || string(got) != m {
			t.Fatalf("message %d: %v, %d bytes, want %d", i, err, len(got), len(m))
		}
	}
	// A message bigger than the parse limit still keeps the context for the next one.
	big := strings.Repeat("abcdefgh", 10000)
	if _, err := in.inflate(d.message(t, []byte(big)), 100); !errors.Is(err, errWSMessageTooBig) {
		t.Fatalf("big message: %v, want errWSMessageTooBig", err)
	}
	if got, err := in.inflate(d.message(t, []byte(msgs[0])), 1<<20); err != nil || string(got) != msgs[0] {
		t.Fatalf("after the big message: %v %q", err, got)
	}
}

func TestParseConfigWebSocketsDefaultOff(t *testing.T) {
	t.Parallel()
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	c, err := ParseConfig(nil, env(nil), io.Discard)
	if err != nil || c.WebSockets {
		t.Fatalf("default: %v, websockets %v; want off", err, c.WebSockets)
	}
	c, err = ParseConfig(nil, env(map[string]string{"INTELLIGENCE_GATEWAY_WEBSOCKETS": "true"}), io.Discard)
	if err != nil || !c.WebSockets {
		t.Fatalf("env: %v, websockets %v; want on", err, c.WebSockets)
	}
	c, err = ParseConfig([]string{"-websockets"}, env(nil), io.Discard)
	if err != nil || !c.WebSockets {
		t.Fatalf("flag: %v, websockets %v; want on", err, c.WebSockets)
	}
	if _, err := ParseConfig(nil, env(map[string]string{"INTELLIGENCE_GATEWAY_WEBSOCKETS": "maybe"}), io.Discard); err == nil {
		t.Fatal("a bad INTELLIGENCE_GATEWAY_WEBSOCKETS was accepted")
	}
}

// A WebSocket session is a hijacked connection http.Server.Shutdown does not wait for: the
// proxy's Drain does, and cuts what is left when its context ends.
func TestDrainWaitsForWebSocketSessions(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	up := &wsUpstream{}
	up.script = func(net.Conn, *bufio.Reader) { <-release }
	h := newWSHarness(t, up)
	_, _, resp := dialWS(t, h, h.token, nil)
	if resp.StatusCode != 101 {
		t.Fatalf("handshake %d", resp.StatusCode)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := h.proxy.Drain(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("drain with a session open: %v, want the deadline", err)
	}
	close(release)
	recs := h.rec.wait(t, 1)
	if recs[0].Status != 101 {
		t.Errorf("record %+v", recs[0])
	}
	if err := h.proxy.Drain(context.Background()); err != nil {
		t.Fatalf("drain with no sessions: %v", err)
	}
}

// The reader's responses: frames outside a response (rate limits, metadata) make no row, an
// error frame ends its response, and a response the session cuts is recorded with the cause.
func TestWebSocketAccountingBoundaries(t *testing.T) {
	t.Parallel()
	rec := &memRecorder{}
	p := &Proxy{Recorder: rec, Logf: func(string, ...any) {}}
	var up, down atomic.Int64
	t0 := time.Unix(1796351494, 0)
	a := &wsAccount{p: p, prov: OpenAI(nil), base: Record{AccountID: 1, Provider: "codex", Status: 101, Path: "/backend-api/codex/responses"},
		sessionStart: t0, up: &up, down: &down, ch: make(chan wsMsg, 16), done: make(chan struct{})}
	a.inflaters[0], a.inflaters[1] = &wsInflater{}, &wsInflater{}
	go a.run()
	at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }
	send := func(s int, fromClient bool, msg string) {
		a.submit(wsMsg{at: at(s), fromClient: fromClient, op: wsText, payload: []byte(msg), mark: up.Load()})
	}
	send(0, false, `{"type":"codex.rate_limits","plan_type":"pro","rate_limits":{"primary":{"used_percent":20,"window_minutes":300}}}`)
	send(0, false, `{"type":"codex.response.metadata","headers":{}}`)
	send(1, true, `{"type":"response.create"}`)
	send(2, false, `{"type":"error","status":429,"error":{"type":"usage_limit_reached"}}`)
	send(3, true, `{"type":"response.create"}`)
	send(4, false, `{"type":"response.created","response":{"model":"gpt-6.2-sol"}}`)
	a.end("client_closed", at(9))
	recs := rec.all()
	if len(recs) != 2 {
		t.Fatalf("%d records %+v, want two responses", len(recs), recs)
	}
	for _, r := range recs {
		if got := observedAt(r); !got.Equal(t0) {
			t.Errorf("cached quota frame observed at %v, want %v", got, t0)
		}
	}
	if r := recs[0]; r.ErrorType != "rate_limited" || !r.StartedAt.Equal(at(1)) || *r.Duration != 1000 || r.Quota["x-codex-primary-used-percent"] != "20" {
		t.Errorf("first %+v, want the rate-limited response with the quota sent before it", r)
	}
	if r := recs[1]; r.ErrorType != "client_closed" || r.Model != "gpt-6.2-sol" || *r.Duration != 6000 || *r.TTFB != 1000 {
		t.Errorf("second %+v, want the cut response", r)
	}
}

// queueWatcher is a relay's destination that notes, at each write, how many messages the
// accounting reader has queued and how many bytes the session has counted.
type queueWatcher struct {
	s      *wsSession
	writes []int
	counts []int64
	n      int64
}

func (q *queueWatcher) Write(b []byte) (int, error) {
	q.n += int64(len(b))
	q.writes = append(q.writes, len(q.s.acct.ch))
	q.counts = append(q.counts, q.s.down.Load())
	return len(b), nil
}

// A message reaches the reader before its last byte reaches the other side, and its bytes are
// counted by then: the client, once it has the server's response.completed, may send its next
// response.create at once, and the reader must see the completion first or it records the
// response as abandoned and gives its usage to the next one.
func TestWebSocketRelayQueuesAMessageBeforeItsLastByteIsSent(t *testing.T) {
	t.Parallel()
	p := &Proxy{Logf: func(string, ...any) {}}
	s := &wsSession{p: p}
	s.acct = &wsAccount{p: p, prov: OpenAI(nil), up: &s.up, down: &s.down, ch: make(chan wsMsg, 8), done: make(chan struct{})}
	small := []byte(`{"type":"response.completed","response":{"usage":{"input_tokens":1}}}`)
	big := []byte(`{"type":"response.completed","pad":"` + strings.Repeat("x", 100<<10) + `"}`)
	for _, c := range []struct {
		name string
		wire []byte
	}{
		{"one small frame", wsFrameBytes(true, false, wsText, small, false)},
		{"one frame bigger than the relay's buffer", wsFrameBytes(true, false, wsText, big, false)},
		{"fragmented", wsMessageFrames(wsText, false, big, 40<<10, false)},
	} {
		s.down.Store(0)
		for len(s.acct.ch) > 0 {
			<-s.acct.ch
		}
		q := &queueWatcher{s: s}
		if end := s.pump(bytes.NewReader(c.wire), q, false); end != "upstream_closed" {
			t.Fatalf("%s: relay ended %q", c.name, end)
		}
		if q.n != int64(len(c.wire)) || len(q.writes) == 0 {
			t.Fatalf("%s: relayed %d bytes of %d", c.name, q.n, len(c.wire))
		}
		if last := q.writes[len(q.writes)-1]; last != 1 {
			t.Errorf("%s: %d messages queued when the last byte went out, want the message", c.name, last)
		}
		if last := q.counts[len(q.counts)-1]; last != int64(len(c.wire)) {
			t.Errorf("%s: %d bytes counted when the last byte went out, want %d", c.name, last, len(c.wire))
		}
		if len(s.acct.ch) != 1 {
			t.Errorf("%s: %d messages queued, want 1", c.name, len(s.acct.ch))
		}
	}
}

// A token over its budget cannot open a WebSocket: the upgrade is refused with the budget error
// before any upstream handshake.
func TestOverCapTokenCannotOpenAWebSocket(t *testing.T) {
	t.Parallel()
	up := &wsUpstream{answer: func(w io.Writer, _ *http.Request) {
		t.Error("an over-cap token's handshake reached the upstream")
		_, _ = io.WriteString(w, "HTTP/1.1 500 Internal Server Error\r\nContent-Length: 0\r\n\r\n")
	}}
	h := newWSHarness(t, up)
	budgets := &fakeBudgets{used: map[string]int64{}}
	h.proxy.Budgets = budgets
	g := h.verifier.grants[h.token]
	g.CapTokens = 1000
	h.verifier.add(h.token, g)
	budgets.set(g.CredentialID, 1000)
	_, _, resp := dialWS(t, h, h.token, nil)
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<10))
	var e struct {
		Error struct {
			Type string `json:"type"`
		} `json:"error"`
	}
	_ = json.Unmarshal(b, &e)
	if resp.StatusCode != http.StatusForbidden || e.Error.Type != "intelligence_budget_exceeded" {
		t.Fatalf("over-cap upgrade: %d %s, want 403 intelligence_budget_exceeded", resp.StatusCode, b)
	}
	if recs := h.rec.wait(t, 1); recs[0].ErrorType != "intelligence_budget_exceeded" {
		t.Errorf("record %+v", recs[0])
	}
}
