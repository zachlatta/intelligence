package gateway

import (
	"bufio"
	"bytes"
	"cmp"
	"compress/flate"
	"context"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Responses over WebSocket (Codex's built-in ChatGPT provider, or a custom provider with
// supports_websockets = true): GET /backend-api/codex/responses with an Upgrade. The gateway
// makes the upstream handshake itself, with the login's credentials as for an HTTP request, then
// relays every frame both ways byte for byte (pings, pongs and closes included) while a copy of
// each message is read for usage and quota. httputil.ReverseProxy would relay an upgrade, but
// as an opaque byte stream, so the relay parses frames (RFC 6455) itself.

// Frame opcodes (RFC 6455 §5.2).
const (
	wsContinuation byte = 0x0
	wsText         byte = 0x1
	wsBinary       byte = 0x2
	wsClose        byte = 0x8
	wsPing         byte = 0x9
	wsPong         byte = 0xa
)

const (
	wsMaxHeader        = 14 // 2 + 8 bytes of length + 4 of mask
	wsHandshakeTimeout = 30 * time.Second
	wsQueue            = 1024       // messages the accounting reader may be behind by
	wsMaxMessage       = tapPending // a message's payload the relay keeps a copy of for the reader
)

// wsFrameHeader is a frame's header. length is the payload's.
type wsFrameHeader struct {
	fin, rsv1 bool
	op        byte
	masked    bool
	mask      [4]byte
	length    uint64
}

var errWSFrame = errors.New("websocket: malformed frame header")

// readFrameHeader reads one frame header from r into buf (wsMaxHeader bytes) and returns it with
// its raw bytes, a slice of buf. A clean end before the header is io.EOF.
func readFrameHeader(r io.Reader, buf []byte) (wsFrameHeader, []byte, error) {
	var h wsFrameHeader
	if _, err := io.ReadFull(r, buf[:2]); err != nil {
		return h, nil, err
	}
	h.fin, h.rsv1, h.op = buf[0]&0x80 != 0, buf[0]&0x40 != 0, buf[0]&0x0f
	h.masked = buf[1]&0x80 != 0
	n := 2
	switch l := buf[1] & 0x7f; l {
	case 126:
		if _, err := io.ReadFull(r, buf[2:4]); err != nil {
			return h, nil, unexpected(err)
		}
		h.length, n = uint64(binary.BigEndian.Uint16(buf[2:4])), 4
	case 127:
		if _, err := io.ReadFull(r, buf[2:10]); err != nil {
			return h, nil, unexpected(err)
		}
		h.length, n = binary.BigEndian.Uint64(buf[2:10]), 10
		if h.length>>63 != 0 {
			return h, nil, errWSFrame
		}
	default:
		h.length = uint64(l)
	}
	if h.masked {
		if _, err := io.ReadFull(r, buf[n:n+4]); err != nil {
			return h, nil, unexpected(err)
		}
		copy(h.mask[:], buf[n:n+4])
		n += 4
	}
	return h, buf[:n], nil
}

func unexpected(err error) error {
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	return err
}

// wsDeflate is the permessage-deflate (RFC 7692) the upstream accepted, if any. A window is at
// most 32 KiB, which is what the inflater keeps, so the window-bits parameters need no handling.
type wsDeflate struct {
	on                                 bool
	serverNoTakeover, clientNoTakeover bool
}

// splitExtensions reads Sec-WebSocket-Extensions values into extensions, each its name and
// parameters as written.
func splitExtensions(values []string) [][]string {
	var out [][]string
	for _, v := range values {
		for _, ext := range strings.Split(v, ",") {
			var parts []string
			for _, p := range strings.Split(ext, ";") {
				if p = strings.TrimSpace(p); p != "" {
					parts = append(parts, p)
				}
			}
			if len(parts) > 0 {
				out = append(out, parts)
			}
		}
	}
	return out
}

// deflateOffers keeps the client's permessage-deflate offers: the only extension the gateway
// reads, so the only one it lets the upstream accept.
func deflateOffers(values []string) string {
	var keep []string
	for _, ext := range splitExtensions(values) {
		if strings.EqualFold(ext[0], "permessage-deflate") {
			keep = append(keep, strings.Join(ext, "; "))
		}
	}
	return strings.Join(keep, ", ")
}

// acceptedDeflate reads the extensions the upstream accepted: none, or permessage-deflate if it
// was offered. Anything else is not ok, as the gateway could not read the frames.
func acceptedDeflate(values []string, offered bool) (wsDeflate, bool) {
	exts := splitExtensions(values)
	if len(exts) == 0 {
		return wsDeflate{}, true
	}
	if len(exts) > 1 || !offered || !strings.EqualFold(exts[0][0], "permessage-deflate") {
		return wsDeflate{}, false
	}
	d := wsDeflate{on: true}
	for _, p := range exts[0][1:] {
		name, _, _ := strings.Cut(p, "=")
		switch strings.ToLower(strings.TrimSpace(name)) {
		case "server_no_context_takeover":
			d.serverNoTakeover = true
		case "client_no_context_takeover":
			d.clientNoTakeover = true
		case "server_max_window_bits", "client_max_window_bits":
		default:
			return wsDeflate{}, false
		}
	}
	return d, true
}

// wsInflater inflates one direction's compressed messages. With context takeover a message may
// refer back into the ones before it, up to the 32 KiB window, so the last 32 KiB of output is
// kept as the next message's dictionary.
type wsInflater struct {
	noTakeover bool
	window     []byte
}

const wsWindow = 32 << 10

var errWSMessageTooBig = errors.New("websocket message larger than the parse limit")

var deflateTail = []byte{0, 0, 0xff, 0xff}

// inflate inflates a message's payload. Output past limit is not returned (errWSMessageTooBig)
// but still kept in the window, so the next message inflates.
func (in *wsInflater) inflate(payload []byte, limit int) ([]byte, error) {
	src := io.MultiReader(bytes.NewReader(payload), bytes.NewReader(deflateTail))
	var fr io.ReadCloser
	if in.noTakeover || len(in.window) == 0 {
		fr = flate.NewReader(src)
	} else {
		fr = flate.NewReaderDict(src, in.window)
	}
	defer func() { _ = fr.Close() }()
	var out []byte
	tooBig := false
	buf := make([]byte, 32<<10)
	for {
		n, err := fr.Read(buf)
		if n > 0 {
			if !in.noTakeover {
				in.window = append(in.window, buf[:n]...)
				if len(in.window) > 2*wsWindow {
					in.window = append(in.window[:0], in.window[len(in.window)-wsWindow:]...)
				}
			}
			if !tooBig {
				if len(out)+n > limit {
					tooBig, out = true, nil
				} else {
					out = append(out, buf[:n]...)
				}
			}
		}
		// The sync tail ends the input without a final block: the message is all out.
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			break
		}
		if err != nil {
			return nil, err
		}
	}
	if len(in.window) > wsWindow {
		in.window = append(in.window[:0], in.window[len(in.window)-wsWindow:]...)
	}
	if tooBig {
		return nil, errWSMessageTooBig
	}
	return out, nil
}

// codexRateLimitQuota turns Codex's codex.rate_limits frame, which a WebSocket session gets in
// place of the x-codex-* response headers (T0.1), into those headers, so it is kept as the same
// quota (gateway_login_state, usage_readings).
func codexRateLimitQuota(data []byte) map[string]string {
	type window struct {
		UsedPercent       json.Number `json:"used_percent"`
		WindowMinutes     json.Number `json:"window_minutes"`
		ResetAfterSeconds json.Number `json:"reset_after_seconds"`
		ResetAt           json.Number `json:"reset_at"`
	}
	var f struct {
		PlanType   string `json:"plan_type"`
		RateLimits *struct {
			Primary   *window `json:"primary"`
			Secondary *window `json:"secondary"`
		} `json:"rate_limits"`
		Credits *struct {
			HasCredits *bool   `json:"has_credits"`
			Unlimited  *bool   `json:"unlimited"`
			Balance    *string `json:"balance"`
		} `json:"credits"`
	}
	if json.Unmarshal(data, &f) != nil {
		return nil
	}
	q := map[string]string{}
	set := func(k, v string) {
		if v != "" {
			q["x-codex-"+k] = v
		}
	}
	// The headers spell booleans as Python does.
	pyBool := func(b *bool) string {
		switch {
		case b == nil:
			return ""
		case *b:
			return "True"
		default:
			return "False"
		}
	}
	set("plan-type", f.PlanType)
	if rl := f.RateLimits; rl != nil {
		for name, w := range map[string]*window{"primary": rl.Primary, "secondary": rl.Secondary} {
			if w == nil {
				continue
			}
			set(name+"-used-percent", w.UsedPercent.String())
			set(name+"-window-minutes", w.WindowMinutes.String())
			set(name+"-reset-after-seconds", w.ResetAfterSeconds.String())
			set(name+"-reset-at", w.ResetAt.String())
		}
	}
	if c := f.Credits; c != nil {
		set("credits-has-credits", pyBool(c.HasCredits))
		set("credits-unlimited", pyBool(c.Unlimited))
		if c.Balance != nil {
			set("credits-balance", *c.Balance)
		}
	}
	if len(q) == 0 {
		return nil
	}
	return q
}

// isWebSocketUpgrade: the request asks to upgrade to a WebSocket.
func isWebSocketUpgrade(r *http.Request) bool {
	return headerHasToken(r.Header, "Upgrade", "websocket")
}

func headerHasToken(h http.Header, key, token string) bool {
	for _, v := range h.Values(key) {
		for _, t := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(t), token) {
				return true
			}
		}
	}
	return false
}

// hopByHop are the headers that belong to one connection, not the request.
var hopByHop = []string{"Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization",
	"Te", "Trailer", "Transfer-Encoding", "Upgrade"}

func stripHopByHop(h http.Header) {
	for _, v := range h.Values("Connection") {
		for _, t := range strings.Split(v, ",") {
			if t = strings.TrimSpace(t); t != "" {
				h.Del(t)
			}
		}
	}
	for _, k := range hopByHop {
		h.Del(k)
	}
}

// dialUpstream connects to the provider for a WebSocket handshake: TLS for https, speaking
// HTTP/1.1 (the upgrade is HTTP/1.1's).
func dialUpstream(ctx context.Context, u *url.URL) (net.Conn, error) {
	d := &net.Dialer{Timeout: wsHandshakeTimeout, KeepAlive: 30 * time.Second}
	host := u.Host
	switch u.Scheme {
	case "https":
		if u.Port() == "" {
			host = net.JoinHostPort(u.Hostname(), "443")
		}
		td := &tls.Dialer{NetDialer: d, Config: &tls.Config{ServerName: u.Hostname(), NextProtos: []string{"http/1.1"}, MinVersion: tls.VersionTLS12}}
		return td.DialContext(ctx, "tcp", host)
	case "http":
		if u.Port() == "" {
			host = net.JoinHostPort(u.Hostname(), "80")
		}
		return d.DialContext(ctx, "tcp", host)
	default:
		return nil, fmt.Errorf("upstream scheme %q", u.Scheme)
	}
}

// handshake is the upgrade request the gateway sends upstream: the client's headers but its
// credentials, forwarding and connection headers, the login's credentials injected as for an
// HTTP request, and only the extension offers the gateway reads.
func handshake(r *http.Request, prov *Provider, rest string, up Upstream) ([]byte, bool) {
	h := r.Header.Clone()
	stripHopByHop(h)
	stripClientHeaders(h)
	prov.inject(h, up)
	h.Set("Connection", "Upgrade")
	h.Set("Upgrade", "websocket")
	offer := deflateOffers(r.Header.Values("Sec-Websocket-Extensions"))
	if offer != "" {
		h.Set("Sec-Websocket-Extensions", offer)
	} else {
		h.Del("Sec-Websocket-Extensions")
	}
	target := strings.TrimSuffix(prov.Upstream.Path, "/") + rest
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	var b bytes.Buffer
	b.WriteString("GET " + target + " HTTP/1.1\r\nHost: " + prov.Upstream.Host + "\r\n")
	_ = h.Write(&b) // never fails on a buffer; it also strips CR and LF from values
	b.WriteString("\r\n")
	return b.Bytes(), offer != ""
}

// webSocket serves an upgrade on prov's WebSocket route: the upstream handshake, then, once it
// answers 101, the session (wsSession), which records each response. It reports whether it ran a
// session; if not, rec is the request's one record, as for HTTP. cool, if not nil (the Router's),
// is told of a rate-limited answer: a refused handshake, or a rate-limit error frame in the session.
func (p *Proxy) webSocket(w http.ResponseWriter, r *http.Request, prov *Provider, rest string, up Upstream, rec *Record, start time.Time,
	cool func(status int, h http.Header, reason string)) bool {
	if r.Method != http.MethodGet || r.Header.Get("Sec-Websocket-Key") == "" || r.Header.Get("Sec-Websocket-Version") != "13" ||
		!headerHasToken(r.Header, "Connection", "upgrade") {
		rec.Status, rec.ErrorType = http.StatusBadRequest, errBadRequest
		writeError(w, prov, http.StatusBadRequest, errBadRequest, "not a WebSocket handshake (RFC 6455, version 13)")
		return false
	}
	ctx, cancel := context.WithTimeout(r.Context(), wsHandshakeTimeout)
	defer cancel()
	unreachable := func(err error) bool {
		p.logf("gateway: %s websocket upstream: %v", prov.Name, err)
		rec.Status, rec.ErrorType = http.StatusBadGateway, "upstream_unreachable"
		writeError(w, prov, http.StatusBadGateway, errUpstreamUnreachable, "the gateway could not reach "+prov.Name)
		return false
	}
	conn, err := dialUpstream(ctx, prov.Upstream)
	if err != nil {
		if r.Context().Err() != nil {
			rec.ErrorType = "client_closed"
			return false
		}
		return unreachable(err)
	}
	// The handshake is bounded; so is its wait on a client that goes away.
	deadline, _ := ctx.Deadline()
	_ = conn.SetDeadline(deadline)
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Now()) })
	req, offered := handshake(r, prov, rest, up)
	var resp *http.Response
	br := bufio.NewReader(conn)
	if _, err = conn.Write(req); err == nil {
		resp, err = http.ReadResponse(br, nil)
	}
	stop()
	if err != nil {
		_ = conn.Close()
		if r.Context().Err() != nil {
			rec.ErrorType = "client_closed"
			return false
		}
		return unreachable(err)
	}
	rec.QuotaAt = p.now()
	ttfb := int(rec.QuotaAt.Sub(start).Milliseconds())
	rec.TTFB = &ttfb
	rec.Status = resp.StatusCode
	resp.Header.Del("Set-Cookie")
	rec.Quota = prov.quota(resp.Header)

	if resp.StatusCode != http.StatusSwitchingProtocols {
		// Refused (auth, rate limit, ...): the client gets the answer as sent. Nothing is
		// retried: the client's own reconnect is routed afresh, after a rate-limited login cools.
		defer func() { _ = conn.Close() }()
		if cool != nil && rateLimited(resp.StatusCode, resp.Header) {
			cool(resp.StatusCode, resp.Header, "websocket handshake "+strconv.Itoa(resp.StatusCode))
		}
		stripHopByHop(resp.Header)
		for k, v := range resp.Header {
			w.Header()[k] = v
		}
		w.WriteHeader(resp.StatusCode)
		n, _ := io.Copy(w, resp.Body)
		rec.BytesDown = n
		return false
	}
	deflate, ok := acceptedDeflate(resp.Header.Values("Sec-Websocket-Extensions"), offered)
	if !ok || !headerHasToken(resp.Header, "Upgrade", "websocket") {
		_ = conn.Close()
		return unreachable(errors.New("the upgrade answer has extensions the gateway cannot read, or is not a WebSocket"))
	}
	client, cbuf, err := http.NewResponseController(w).Hijack()
	if err != nil {
		_ = conn.Close()
		p.logf("gateway: %s websocket: hijack: %v", prov.Name, err)
		rec.Status, rec.ErrorType = http.StatusInternalServerError, "hijack_failed"
		writeError(w, prov, http.StatusInternalServerError, errUnavailable, "the gateway cannot relay a WebSocket on this connection")
		return false
	}
	// The server's deadlines (headers' read timeout) were for the request, not the session.
	_ = client.SetDeadline(time.Time{})
	_ = conn.SetDeadline(time.Time{})
	s := &wsSession{p: p, client: client, upstream: conn, done: make(chan struct{})}
	s.acct = &wsAccount{p: p, prov: prov, base: *rec, sessionStart: start, up: &s.up, down: &s.down,
		ch: make(chan wsMsg, wsQueue), done: make(chan struct{}), deflate: deflate.on, cool: cool}
	s.acct.inflaters[0] = &wsInflater{noTakeover: deflate.clientNoTakeover}
	s.acct.inflaters[1] = &wsInflater{noTakeover: deflate.serverNoTakeover}
	s.acct.base.TTFB, s.acct.base.Duration, s.acct.base.Quota = nil, nil, nil
	// Tracked before the client hears 101, so a drain from then on waits for it.
	if !p.track(s) {
		// The gateway is draining: no new sessions.
		_, _ = client.Close(), conn.Close()
		close(s.done)
		rec.ErrorType = "draining"
		return false
	}
	var b bytes.Buffer
	b.WriteString("HTTP/1.1 " + resp.Status + "\r\n")
	_ = resp.Header.Write(&b)
	b.WriteString("\r\n")
	if _, err := client.Write(b.Bytes()); err != nil {
		_, _ = client.Close(), conn.Close()
		p.untrack(s)
		close(s.done)
		rec.ErrorType = "client_closed"
		return false
	}
	// A hard revoke of the token (Proxy.Cut cancels the request's context with errCut) ends the
	// session as it ends an HTTP stream: the hijacked connections are not the context's, so the
	// session watches it.
	revoked := context.AfterFunc(r.Context(), func() {
		if errors.Is(context.Cause(r.Context()), errCut) {
			s.cut("revoked")
		}
	})
	defer revoked()
	go s.acct.run()
	s.run(cbuf.Reader, br)
	return true
}

// track adds a session to the ones Drain waits for, unless a drain has cut them.
func (p *Proxy) track(s *wsSession) bool {
	p.wsMu.Lock()
	defer p.wsMu.Unlock()
	if p.wsCut {
		return false
	}
	if p.wsSessions == nil {
		p.wsSessions = map[*wsSession]struct{}{}
	}
	p.wsSessions[s] = struct{}{}
	return true
}

func (p *Proxy) untrack(s *wsSession) {
	p.wsMu.Lock()
	delete(p.wsSessions, s)
	p.wsMu.Unlock()
}

// Drain waits for the WebSocket sessions in progress, which http.Server.Shutdown does not (they
// are hijacked connections). When ctx ends first it cuts them, waits for them to finish
// recording, and returns ctx's error.
func (p *Proxy) Drain(ctx context.Context) error {
	for {
		p.wsMu.Lock()
		var s *wsSession
		for x := range p.wsSessions {
			s = x
			break
		}
		p.wsMu.Unlock()
		if s == nil {
			return nil
		}
		select {
		case <-s.done:
		case <-ctx.Done():
			p.wsMu.Lock()
			p.wsCut = true
			left := make([]*wsSession, 0, len(p.wsSessions))
			for x := range p.wsSessions {
				left = append(left, x)
			}
			p.wsMu.Unlock()
			for _, x := range left {
				x.cut("drained")
			}
			for _, x := range left {
				<-x.done
			}
			p.wsMu.Lock()
			p.wsCut = false
			p.wsMu.Unlock()
			return ctx.Err()
		}
	}
}

// wsSession relays one upgraded connection's frames between the client and the upstream.
type wsSession struct {
	p                *Proxy
	client, upstream net.Conn
	acct             *wsAccount
	up, down         atomic.Int64 // frame bytes from the client, and to it
	last             atomic.Int64 // unix nanoseconds of the last frame either way
	cause            atomic.Value // string: why the session was cut from outside (idle, drained, revoked)
	done             chan struct{}
}

func (s *wsSession) touch() { s.last.Store(time.Now().UnixNano()) }

// cut ends the session from outside: both connections close, which ends both relays.
func (s *wsSession) cut(cause string) {
	s.cause.CompareAndSwap(nil, cause)
	_, _ = s.client.Close(), s.upstream.Close()
}

func (s *wsSession) run(clientR, upstreamR io.Reader) {
	defer close(s.done)
	defer s.p.untrack(s)
	s.touch()
	idle := s.p.idleTimeout()
	var timerMu sync.Mutex
	var timer *time.Timer
	check := func() {
		since := time.Since(time.Unix(0, s.last.Load()))
		if since >= idle {
			s.cut("idle")
			return
		}
		timerMu.Lock()
		timer.Reset(idle - since)
		timerMu.Unlock()
	}
	timerMu.Lock()
	timer = time.AfterFunc(idle, check)
	timerMu.Unlock()

	ends := make(chan string, 2)
	go func() { ends <- s.pump(clientR, s.upstream, true) }()
	go func() { ends <- s.pump(upstreamR, s.client, false) }()
	// Either side ending ends the session: after a close handshake the server hangs up, and
	// either side hanging up without one is all the other can be told (1006 to it).
	first := <-ends
	_, _ = s.client.Close(), s.upstream.Close()
	<-ends
	timerMu.Lock()
	timer.Stop()
	timerMu.Unlock()
	cause := first
	if c, ok := s.cause.Load().(string); ok {
		cause = c
	}
	s.acct.end(cause, s.p.now())
}

// pump relays frames from src to dst as they come, byte for byte, and hands a copy of each data
// message to the accounting reader. It returns which side ended the relay.
func (s *wsSession) pump(src io.Reader, dst io.Writer, fromClient bool) string {
	srcGone, dstGone := "upstream_closed", "client_closed"
	count := &s.down
	if fromClient {
		srcGone, dstGone, count = "client_closed", "upstream_closed", &s.up
	}
	hdr := make([]byte, wsMaxHeader)
	buf := make([]byte, 32<<10)
	var (
		msg        []byte
		msgOp      byte
		compressed bool
		keep       bool // this message is copied for the reader
		tooBig     bool
		mark       int64
	)
	for {
		h, raw, err := readFrameHeader(src, hdr)
		if err != nil {
			return srcGone
		}
		s.touch()
		control := h.op&0x8 != 0
		if !control && h.op != wsContinuation {
			msg, msgOp, compressed, tooBig = nil, h.op, h.rsv1, false
			mark = count.Load()
			// A compressed message of any type moves its direction's window, so the reader needs
			// it to inflate the next; otherwise only text (JSON) is read.
			keep = compressed || msgOp == wsText
		}
		payloadOf := func(b []byte, off uint64) {
			if control || !keep || tooBig {
				return
			}
			if len(msg)+len(b) > wsMaxMessage {
				tooBig, msg = true, nil
				return
			}
			start := len(msg)
			msg = append(msg, b...)
			if h.masked {
				for i := range msg[start:] {
					msg[start+i] ^= h.mask[(off+uint64(i))%4]
				}
			}
		}
		// A message is queued for the reader, and its bytes counted, before its last byte goes
		// out: the other side may answer it at once (the client's next response.create after
		// the server's response.completed), and the reader must see the two in that order.
		send := func(b []byte, last bool) bool {
			if last && !control && h.fin && keep {
				s.acct.submit(wsMsg{at: s.p.now(), fromClient: fromClient, op: msgOp, compressed: compressed, payload: msg, tooBig: tooBig, mark: mark})
				msg = nil
			}
			count.Add(int64(len(b)))
			_, err := dst.Write(b)
			return err == nil
		}
		// A small frame goes in one write, header and payload together.
		if n := uint64(len(raw)); h.length <= uint64(len(buf))-n {
			copy(buf, raw)
			if _, err := io.ReadFull(src, buf[n:n+h.length]); err != nil {
				return srcGone
			}
			payloadOf(buf[n:n+h.length], 0)
			if !send(buf[:n+h.length], true) {
				return dstGone
			}
			continue
		}
		if !send(raw, false) {
			return dstGone
		}
		for off := uint64(0); off < h.length; {
			n := min(h.length-off, uint64(len(buf)))
			if _, err := io.ReadFull(src, buf[:n]); err != nil {
				return srcGone
			}
			s.touch()
			payloadOf(buf[:n], off)
			off += n
			if !send(buf[:n], off == h.length) {
				return dstGone
			}
		}
	}
}

// wsMsg is one whole data message, as the relay saw it.
type wsMsg struct {
	at         time.Time
	fromClient bool
	op         byte
	compressed bool
	payload    []byte // unmasked; still compressed if compressed
	tooBig     bool   // the payload was too big to copy: it is gone
	mark       int64  // its direction's byte count when it began
}

// wsAccount reads a session's messages, in its own goroutine, and records each response:
//
//   - a response starts at the client's response.create (or at the server's response.created if
//     the client's messages could not be read);
//   - its usage is the server's response.completed (or .incomplete or .failed), read as the SSE
//     stream's is; its quota is the last codex.rate_limits frame;
//   - its record is written when the next response starts or the session ends, so the bytes in
//     between (pings, the close) are counted in it and the records add up to the session.
//
// A session with no response is one record. A response still running when the session ends is
// recorded with what ended it (client_closed, upstream_closed, idle, drained, revoked). Like the
// SSE tap, it never holds the relay: if it falls behind by more than tapPending bytes or wsQueue
// messages, or a compressed message cannot be inflated, it stops reading that direction.
type wsAccount struct {
	p            *Proxy
	prov         *Provider
	base         Record
	sessionStart time.Time
	up, down     *atomic.Int64
	deflate      bool
	ch           chan wsMsg
	pending      atomic.Int64
	lost         [2]atomic.Bool // 0: from the client, 1: from the upstream
	done         chan struct{}
	logOnce      sync.Once
	cool         func(status int, h http.Header, reason string) // nil: no Router

	// the reader's own state
	inflaters      [2]*wsInflater
	cur            *Record
	parser         usageParser
	curDone        bool
	quota          map[string]string
	quotaAt        time.Time
	markUp, markDn int64
	endCause       string
	endAt          time.Time
}

func dirIndex(fromClient bool) int {
	if fromClient {
		return 0
	}
	return 1
}

// submit queues m for the reader without blocking.
func (a *wsAccount) submit(m wsMsg) {
	d := dirIndex(m.fromClient)
	if a.lost[d].Load() {
		return
	}
	if m.tooBig {
		if m.compressed {
			a.lose(d) // its output is gone from the window
		}
		return
	}
	n := int64(len(m.payload))
	if a.pending.Add(n) > tapPending {
		a.pending.Add(-n)
		a.lose(d)
		return
	}
	select {
	case a.ch <- m:
	default:
		a.pending.Add(-n)
		a.lose(d)
	}
}

func (a *wsAccount) lose(d int) {
	a.lost[d].Store(true)
	a.logOnce.Do(func() {
		a.p.logf("gateway: %s websocket host=%q: the usage reader fell behind or met an unreadable message; it stops reading", a.prov.Name, a.base.Host)
	})
}

func (a *wsAccount) run() {
	defer close(a.done)
	for m := range a.ch {
		a.pending.Add(-int64(len(m.payload)))
		a.handle(m)
	}
	a.finishSession()
}

// end is called once both relays have returned: no more messages come.
func (a *wsAccount) end(cause string, at time.Time) {
	a.endCause, a.endAt = cause, at
	close(a.ch)
	<-a.done
}

func (a *wsAccount) handle(m wsMsg) {
	d := dirIndex(m.fromClient)
	if a.lost[d].Load() {
		return
	}
	data := m.payload
	if m.compressed {
		out, err := a.inflaters[d].inflate(data, maxJSONBody)
		if errors.Is(err, errWSMessageTooBig) {
			return
		}
		if err != nil {
			a.lose(d)
			return
		}
		data = out
	}
	if m.op != wsText {
		return
	}
	var head struct {
		Type   string `json:"type"`
		Status int    `json:"status"`
		Error  struct {
			Type string `json:"type"`
			Code string `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(data, &head) != nil {
		return
	}
	if m.fromClient {
		if head.Type == "response.create" {
			a.emit(m.mark)
			a.begin(m.at)
		}
		return
	}
	if head.Type == "codex.rate_limits" {
		// Sent before each response: the login's quota, kept for this response and the next.
		if q := codexRateLimitQuota(data); q != nil {
			a.quota, a.quotaAt = q, m.at
			if a.cur != nil && !a.curDone {
				a.cur.Quota, a.cur.QuotaAt = q, m.at
			}
		}
		if a.cur == nil || a.curDone {
			return
		}
	}
	if a.cur == nil || a.curDone {
		if !strings.HasPrefix(head.Type, "response.") && head.Type != "error" {
			return // not part of a response (codex.response.metadata, ...)
		}
		// The server started a response the reader did not see asked for (its client side
		// could not be read), or speaks of one after it ended.
		if a.curDone && head.Type != "response.created" {
			return
		}
		a.emit(a.up.Load())
		a.begin(m.at)
	}
	if a.cur.TTFB == nil {
		ttfb := int(m.at.Sub(a.cur.StartedAt).Milliseconds())
		a.cur.TTFB = &ttfb
	}
	switch head.Type {
	case "codex.rate_limits":
	case "error":
		// The server refused or ended the response (a WebSocket's error status): it is over.
		a.cur.ErrorType = "upstream_error"
		if rateLimited(head.Status, nil) || rateLimitedStream(head.Error.Type) || rateLimitedStream(head.Error.Code) {
			a.cur.ErrorType = "rate_limited"
			if a.cool != nil {
				status := head.Status
				if status != 529 {
					status = http.StatusTooManyRequests
				}
				a.cool(status, nil, "websocket error "+cmp.Or(head.Error.Code, head.Error.Type, strconv.Itoa(head.Status)))
			}
		}
		a.complete(m.at)
	default:
		a.parser.event(head.Type, data)
		if c, ok := a.parser.(completer); ok && c.complete() {
			a.complete(m.at)
		}
	}
}

func (a *wsAccount) begin(at time.Time) {
	rec := a.base
	rec.StartedAt = at
	rec.Quota, rec.QuotaAt = a.quota, a.quotaAt
	a.cur, a.parser, a.curDone = &rec, a.prov.newParser(), false
}

func (a *wsAccount) complete(at time.Time) {
	a.cur.Usage = a.parser.usage()
	dur := int(at.Sub(a.cur.StartedAt).Milliseconds())
	a.cur.Duration = &dur
	a.curDone = true
}

// emit records the current response, if any, with the client's bytes up to upTo and the
// upstream's so far.
func (a *wsAccount) emit(upTo int64) {
	if a.cur == nil {
		return
	}
	rec := a.cur
	if !a.curDone {
		// A new response before this one finished: the client gave up on it.
		rec.Usage = a.parser.usage()
		if rec.ErrorType == "" {
			rec.ErrorType = "abandoned"
		}
	}
	dn := a.down.Load()
	rec.BytesUp, rec.BytesDown = max(upTo-a.markUp, 0), dn-a.markDn
	a.markUp, a.markDn = max(upTo, a.markUp), dn
	a.p.finish(rec, rec.StartedAt)
	a.cur = nil
}

// finishSession records the last response, or the session itself if it had none, with the rest
// of the session's bytes.
func (a *wsAccount) finishSession() {
	if a.cur == nil {
		a.begin(a.sessionStart)
		a.curDone = true
		a.cur.Usage = Usage{}
	} else if !a.curDone {
		a.cur.Usage = a.parser.usage()
		if a.cur.ErrorType == "" {
			a.cur.ErrorType = a.endCause
		}
		a.curDone = true
	}
	if a.cur.Duration == nil {
		dur := int(a.endAt.Sub(a.cur.StartedAt).Milliseconds())
		a.cur.Duration = &dur
	}
	a.emit(a.up.Load())
}
