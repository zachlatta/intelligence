package gateway

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// quickLimits are providerLimits cut down for tests. Each test turns off the ones it is not about.
var quickLimits = upstreamLimits{sendPing: 200 * time.Millisecond, pingWait: 300 * time.Millisecond, unacked: time.Second,
	keepAlive: net.KeepAliveConfig{Enable: true, Idle: time.Second, Interval: time.Second, Count: 1}}

// recovery is how long a test waits for a dead connection to be given up, far below the kernel's
// own retransmission limit (about 15 minutes).
const recovery = 10 * time.Second

// deadEndRelay passes TCP connections to an upstream until they are frozen: from then on it
// swallows what they send and passes nothing back, closing neither side. The kernel still
// acknowledges every byte, so only an HTTP/2 PING can tell. Later connections pass.
type deadEndRelay struct {
	addr  string
	mu    sync.Mutex
	conns []*atomic.Bool
}

func newDeadEndRelay(t *testing.T, upstream string) *deadEndRelay {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r := &deadEndRelay{addr: ln.Addr().String()}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			in, err := ln.Accept()
			if err != nil {
				return
			}
			out, err := net.Dial("tcp", upstream)
			if err != nil {
				_ = in.Close()
				continue
			}
			t.Cleanup(func() { _, _ = in.Close(), out.Close() })
			frozen := &atomic.Bool{}
			r.mu.Lock()
			r.conns = append(r.conns, frozen)
			r.mu.Unlock()
			pass := func(dst, src net.Conn) {
				b := make([]byte, 32<<10)
				for {
					n, err := src.Read(b)
					if err != nil {
						if !frozen.Load() {
							_ = dst.Close()
						}
						return
					}
					if !frozen.Load() {
						_, _ = dst.Write(b[:n])
					}
				}
			}
			go pass(out, in)
			go pass(in, out)
		}
	}()
	return r
}

func (r *deadEndRelay) freeze() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range r.conns {
		c.Store(true)
	}
}

func (r *deadEndRelay) opened() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.conns)
}

// tlsUpstream serves h over TLS, with HTTP/2 if h2, and returns its address and the roots that
// trust it.
func tlsUpstream(t *testing.T, h2 bool, h http.Handler) (string, *x509.CertPool) {
	t.Helper()
	return tlsUpstreamOn(t, h2, h, func(ln net.Listener) net.Listener { return ln })
}

func tlsUpstreamOn(t *testing.T, h2 bool, h http.Handler, wrap func(net.Listener) net.Listener) (string, *x509.CertPool) {
	t.Helper()
	srv := httptest.NewUnstartedServer(h)
	srv.Listener = wrap(srv.Listener)
	srv.EnableHTTP2 = h2
	srv.StartTLS()
	t.Cleanup(srv.Close)
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	return srv.Listener.Addr().String(), roots
}

// throughLimits points h's proxy at the provider at addr with a transport of limits l.
func throughLimits(t *testing.T, h *harness, l upstreamLimits, addr string, roots *x509.CertPool) {
	t.Helper()
	tr := l.transport()
	tr.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	t.Cleanup(tr.CloseIdleConnections)
	h.proxy.Transport = tr
	h.proxy.IdleTimeout = recovery + time.Second // so that a failure ends the test
	h.proxy.Providers = []*Provider{Anthropic(&url.URL{Scheme: "https", Host: addr})}
}

// ownConnection is a client that shares no connection to the gateway with another request. The
// gateway's server closes the connection of an upload it answered before its end, and a request
// put on that one meanwhile would fail on the near side, whatever became of the upstream.
func ownConnection(t *testing.T) *http.Client {
	t.Helper()
	tr := &http.Transport{DisableCompression: true}
	t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr}
}

// post sends body through the gateway and returns the whole answer.
func (h *harness) post(t *testing.T, body io.Reader) (status int, answer string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), recovery)
	defer cancel()
	client := ownConnection(t)
	defer client.CloseIdleConnections()
	resp, err := client.Do(h.request(t, http.MethodPost, "/anthropic/v1/messages", h.token, body).WithContext(ctx))
	if err != nil {
		t.Errorf("the request got no answer (limit %s): %v", recovery, err)
		return 0, ""
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Errorf("reading the answer: %v", err)
	}
	return resp.StatusCode, string(b)
}

// protoUpstream reads the request and answers with the protocol it came over.
func protoUpstream(w http.ResponseWriter, r *http.Request) {
	_, _ = io.Copy(io.Discard, r.Body)
	_, _ = io.WriteString(w, r.Proto)
}

// Requests multiplexed on an HTTP/2 connection that went dead without a reset end soon, and the
// next one goes out on a new connection.
func TestDeadHTTP2ConnectionIsReplaced(t *testing.T) {
	t.Parallel()
	addr, roots := tlsUpstream(t, true, http.HandlerFunc(protoUpstream))
	relay := newDeadEndRelay(t, addr)
	h := newHarness(t, http.NotFoundHandler())
	l := quickLimits
	l.unacked = 0
	throughLimits(t, h, l, relay.addr, roots)

	if status, got := h.post(t, strings.NewReader("{}")); status != 200 || got != "HTTP/2.0" {
		t.Fatalf("first request: %d %q, want 200 over HTTP/2", status, got)
	}
	// Frozen at once: the connection is still fresh enough for the requests to be put on it.
	relay.freeze()
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			if status, _ := h.post(t, strings.NewReader("{}")); status != http.StatusBadGateway {
				t.Errorf("request on the dead connection: %d, want 502", status)
			}
		})
	}
	wg.Wait()
	if n := relay.opened(); n != 1 {
		t.Fatalf("%d connections opened, want the 5 requests on the first", n)
	}
	if status, got := h.post(t, strings.NewReader("{}")); status != 200 || got != "HTTP/2.0" {
		t.Errorf("after the dead connection: %d %q, want 200 over HTTP/2", status, got)
	}
	if n := relay.opened(); n != 2 {
		t.Errorf("%d connections opened, want a second one", n)
	}
	for _, rec := range h.rec.wait(t, 7)[1:6] {
		if rec.ErrorType != "upstream_unreachable" {
			t.Errorf("a request on the dead connection is recorded %q, want upstream_unreachable", rec.ErrorType)
		}
	}
}

// A stream under way when its connection goes dead is cut, and recorded so, instead of waiting for
// the idle limit.
func TestStreamOnADeadConnectionIsCut(t *testing.T) {
	t.Parallel()
	addr, roots := tlsUpstream(t, true, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: ping\ndata: {\"type\":\"ping\"}\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	relay := newDeadEndRelay(t, addr)
	h := newHarness(t, http.NotFoundHandler())
	l := quickLimits
	l.unacked = 0
	throughLimits(t, h, l, relay.addr, roots)
	ctx, cancel := context.WithTimeout(t.Context(), recovery)
	defer cancel()
	resp, err := ownConnection(t).Do(h.request(t, http.MethodPost, "/anthropic/v1/messages", h.token, strings.NewReader("{}")).WithContext(ctx))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if _, err := bufio.NewReader(resp.Body).ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	relay.freeze()
	if _, err := io.Copy(io.Discard, resp.Body); err == nil || ctx.Err() != nil {
		t.Errorf("the stream ended with %v, want it cut", err)
	}
	if rec := h.rec.wait(t, 1)[0]; rec.ErrorType != "stream_cut" {
		t.Errorf("recorded %q, want stream_cut", rec.ErrorType)
	}
}

// A model that thinks for a long time sends nothing meanwhile. Its stream outlives every limit,
// over either protocol, before the first byte and between events.
func TestQuietHealthyStreamIsKept(t *testing.T) {
	t.Parallel()
	for _, h2 := range []bool{true, false} {
		name := map[bool]string{true: "HTTP/2", false: "HTTP/1.1"}[h2]
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			quiet := 3 * time.Second // several pings, keepalive probes and the unacknowledged limit
			var protos sync.Map
			addr, roots := tlsUpstream(t, h2, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				protos.Store(r.ProtoMajor, true)
				time.Sleep(quiet)
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "event: ping\ndata: {\"type\":\"ping\"}\n\n")
				w.(http.Flusher).Flush()
				time.Sleep(quiet)
				_, _ = io.WriteString(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
			}))
			h := newHarness(t, http.NotFoundHandler())
			throughLimits(t, h, quickLimits, addr, roots)
			status, got := h.post(t, strings.NewReader("{}"))
			if status != 200 || !strings.Contains(got, "message_stop") {
				t.Errorf("the quiet stream ended %d %q, want it whole", status, got)
			}
			if _, ok := protos.Load(map[bool]int{true: 2, false: 1}[h2]); !ok {
				t.Errorf("the upstream was not asked over %s", name)
			}
			if rec := h.rec.wait(t, 1)[0]; rec.ErrorType != "" {
				t.Errorf("recorded %q, want no error", rec.ErrorType)
			}
		})
	}
}

// Every transport the gateway makes for itself has the limits, each its own copy, and leaves the
// process's default transport alone.
func TestEveryUpstreamTransportHasTheLimits(t *testing.T) {
	t.Parallel()
	seen := map[*http.HTTP2Config]string{}
	for name, rt := range map[string]http.RoundTripper{
		"proxy":   (&Proxy{}).upstreamTransport(),
		"secrets": (&SecretRoutes{}).upstreamTransport(),
		"hub":     (&Hub{}).upstream(),
		"meter":   (&ClaudeMeter{}).client().Transport,
		"refresh": loginRefresher(nil, nil, func(string) string { return "" }).HTTP.Transport,
	} {
		tr, ok := rt.(*http.Transport)
		if !ok {
			t.Errorf("%s: transport is %T", name, rt)
			continue
		}
		if tr.Proxy != nil || !tr.ForceAttemptHTTP2 {
			t.Errorf("%s: through a proxy or without HTTP/2", name)
		}
		if tr.HTTP2 == nil {
			t.Errorf("%s: no HTTP/2 health check", name)
			continue
		}
		if other, dup := seen[tr.HTTP2]; dup {
			t.Errorf("%s and %s share one HTTP2Config", name, other)
		}
		seen[tr.HTTP2] = name
		if p, w := tr.HTTP2.SendPingTimeout, tr.HTTP2.PingTimeout; p <= 0 || w <= 0 || p+w > 30*time.Second {
			t.Errorf("%s: pings after %s and waits %s, want a dead connection found within 30s", name, p, w)
		}
		if tr.TLSHandshakeTimeout <= 0 || tr.IdleConnTimeout <= 0 {
			t.Errorf("%s: lost the default transport's timeouts", name)
		}
	}
	if d := http.DefaultTransport.(*http.Transport); d.HTTP2 != nil && d.HTTP2.SendPingTimeout != 0 {
		t.Error("http.DefaultTransport was changed")
	}
}

// A refresh token goes only to the endpoint named, as with the broker's own client.
func TestLoginRefresherFollowsNoRedirect(t *testing.T) {
	t.Parallel()
	c := loginRefresher(nil, nil, func(string) string { return "" }).HTTP
	if c.Timeout <= 0 || c.CheckRedirect == nil || c.CheckRedirect(nil, nil) != http.ErrUseLastResponse {
		t.Error("the refresh client follows redirects or has no timeout")
	}
}
