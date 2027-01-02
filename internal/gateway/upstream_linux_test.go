package gateway

import (
	"bufio"
	"context"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// blackhole makes the kernel drop every packet that reaches c from now on, before it is
// acknowledged: to the peer, the network is gone, with no reset.
func blackhole(t *testing.T, c syscall.Conn) {
	t.Helper()
	raw, err := c.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	drop := []unix.SockFilter{{Code: unix.BPF_RET | unix.BPF_K, K: 0}}
	var serr error
	if err := raw.Control(func(fd uintptr) {
		serr = unix.SetsockoptSockFprog(int(fd), unix.SOL_SOCKET, unix.SO_ATTACH_FILTER, &unix.SockFprog{Len: 1, Filter: &drop[0]})
	}); err != nil {
		t.Fatal(err)
	}
	if serr != nil {
		t.Fatalf("attaching the filter: %v", serr)
	}
}

// recordingListener keeps the connections it accepted, so a test can blackhole them.
type recordingListener struct {
	net.Listener
	mu    sync.Mutex
	conns []*net.TCPConn
}

func (l *recordingListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if tc, ok := c.(*net.TCPConn); ok {
		l.mu.Lock()
		l.conns = append(l.conns, tc)
		l.mu.Unlock()
	}
	return c, err
}

func (l *recordingListener) blackhole(t *testing.T) {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, c := range l.conns {
		blackhole(t, c)
	}
}

func (l *recordingListener) opened() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.conns)
}

func sockopt(t *testing.T, c syscall.Conn, level, opt int) int {
	t.Helper()
	raw, err := c.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var v int
	var serr error
	if err := raw.Control(func(fd uintptr) { v, serr = unix.GetsockoptInt(int(fd), level, opt) }); err != nil {
		t.Fatal(err)
	}
	if serr != nil {
		t.Fatal(serr)
	}
	return v
}

const ownNetworkEnv = "INTELLIGENCE_TEST_OWN_NETWORK"

// inOwnNetwork runs the test again in a user and network namespace of its own, where it may drop
// packets without root, and reports whether this is that run. A machine that allows no such
// namespace skips it: TestUnacknowledgedLimitCountsAFullPeer and TestUpstreamSocketsHaveTheLimits
// cover the limits there.
func inOwnNetwork(t *testing.T) bool {
	t.Helper()
	if os.Getenv(ownNetworkEnv) != "" {
		if err := loopbackUp(); err != nil {
			t.Skipf("no rights in the new network namespace: %v", err)
		}
		return true
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^"+t.Name()+"$", "-test.v", "-test.timeout=2m")
	cmd.Env = append(os.Environ(), ownNetworkEnv+"=1")
	cmd.SysProcAttr = &syscall.SysProcAttr{Cloneflags: syscall.CLONE_NEWUSER | syscall.CLONE_NEWNET,
		UidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}},
		GidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}}}
	out, err := cmd.CombinedOutput()
	switch {
	case cmd.Process == nil:
		t.Skipf("this machine allows no network namespace: %v", err)
	case err != nil:
		t.Errorf("in its own network: %v\n%s", err, out)
	case strings.Contains(string(out), "--- SKIP: "+t.Name()):
		t.Skipf("in its own network:\n%s", out)
	case !strings.Contains(string(out), "--- PASS: "+t.Name()):
		t.Errorf("did not run in its own network:\n%s", out)
	}
	return false
}

// loopbackUp brings up the loopback interface of a new network namespace.
func loopbackUp() error {
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(fd) }()
	ifr, err := unix.NewIfreq("lo")
	if err != nil {
		return err
	}
	ifr.SetUint16(unix.IFF_UP)
	return unix.IoctlIfreq(fd, unix.SIOCSIFFLAGS, ifr)
}

// holedUpstream is protoUpstream behind a listener whose connections can be blackholed.
func holedUpstream(t *testing.T, h2 bool) (*recordingListener, string, *x509.CertPool) {
	t.Helper()
	ln := &recordingListener{}
	addr, roots := tlsUpstreamOn(t, h2, http.HandlerFunc(protoUpstream), func(l net.Listener) net.Listener {
		ln.Listener = l
		return ln
	})
	// A blackholed connection never hears that its client left, and the server waits for it.
	t.Cleanup(func() {
		ln.mu.Lock()
		defer ln.mu.Unlock()
		for _, c := range ln.conns {
			_ = c.Close()
		}
	})
	return ln, addr, roots
}

// A request whose bytes are never acknowledged fails at the unacknowledged limit over HTTP/1.1,
// which has no PING, and over HTTP/2 with its health check out of the way. The next request goes
// out on a new connection.
func TestUnacknowledgedWritesEndTheConnection(t *testing.T) {
	t.Parallel()
	if !inOwnNetwork(t) {
		return
	}
	for _, h2 := range []bool{true, false} {
		name := map[bool]string{true: "HTTP/2", false: "HTTP/1.1"}[h2]
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ln, addr, roots := holedUpstream(t, h2)
			h := newHarness(t, http.NotFoundHandler())
			l := quickLimits
			l.sendPing = time.Hour
			throughLimits(t, h, l, addr, roots)
			if status, _ := h.post(t, strings.NewReader("{}")); status != 200 {
				t.Fatalf("first request: %d", status)
			}
			ln.blackhole(t)
			// More than the send buffer holds, so the writer itself is blocked too.
			if status, _ := h.post(t, strings.NewReader(strings.Repeat("x", 8<<20))); status != http.StatusBadGateway {
				t.Errorf("request on the dead connection: %d, want 502", status)
			}
			if n := ln.opened(); n != 1 {
				t.Errorf("%d connections opened, want the request on the first", n)
			}
			if status, got := h.post(t, strings.NewReader("{}")); status != 200 {
				t.Errorf("after the dead connection: %d %q, want 200", status, got)
			}
		})
	}
}

// With every limit on, as in production, an upload in flight on HTTP/2 when the network goes
// ends too, though the blocked write holds back the PING.
func TestBlockedHTTP2UploadEnds(t *testing.T) {
	t.Parallel()
	if !inOwnNetwork(t) {
		return
	}
	ln, addr, roots := holedUpstream(t, true)
	h := newHarness(t, http.NotFoundHandler())
	throughLimits(t, h, quickLimits, addr, roots)
	if status, _ := h.post(t, strings.NewReader("{}")); status != 200 {
		t.Fatalf("first request: %d", status)
	}
	ln.blackhole(t)
	var wg sync.WaitGroup
	for range 3 {
		wg.Go(func() {
			if status, _ := h.post(t, strings.NewReader(strings.Repeat("x", 4<<20))); status != http.StatusBadGateway {
				t.Errorf("request on the dead connection: %d, want 502", status)
			}
		})
	}
	wg.Wait()
	if status, _ := h.post(t, strings.NewReader("{}")); status != 200 {
		t.Errorf("after the dead connection: %d, want 200", status)
	}
}

// An HTTP/1.1 request that arrived, with the network gone before its answer: nothing is left to
// acknowledge, so keepalive has to find it.
func TestLostAnswerEndsTheHTTP1Connection(t *testing.T) {
	t.Parallel()
	if !inOwnNetwork(t) {
		return
	}
	ln, accept := heldListener(t)
	h := newHarness(t, http.NotFoundHandler())
	h.proxy.Transport = quickLimits.transport()
	h.proxy.Providers = []*Provider{Anthropic(&url.URL{Scheme: "http", Host: ln.Addr().String()})}
	done := make(chan int, 1)
	go func() {
		status, _ := h.post(t, http.NoBody)
		done <- status
	}()
	c := accept()
	requestHead(t, c)
	time.Sleep(200 * time.Millisecond) // the head's acknowledgement is out
	blackhole(t, c)
	if status := <-done; status != http.StatusBadGateway {
		t.Errorf("status %d, want 502", status)
	}
}

// Every way the gateway connects to an upstream sets the limits on the socket.
func TestUpstreamSocketsHaveTheLimits(t *testing.T) {
	t.Parallel()
	ln, _ := heldListener(t)
	addr := ln.Addr().String()
	dial := func(rt http.RoundTripper) (net.Conn, error) {
		return rt.(*http.Transport).DialContext(t.Context(), "tcp", addr)
	}
	for name, tc := range map[string]struct {
		dial func() (net.Conn, error)
		want time.Duration
	}{
		"proxy":   {func() (net.Conn, error) { return dial((&Proxy{}).upstreamTransport()) }, 30 * time.Second},
		"secrets": {func() (net.Conn, error) { return dial((&SecretRoutes{}).upstreamTransport()) }, 30 * time.Second},
		"hub":     {func() (net.Conn, error) { return dial((&Hub{}).upstream()) }, 30 * time.Second},
		"meter":   {func() (net.Conn, error) { return dial((&ClaudeMeter{}).client().Transport) }, 30 * time.Second},
		"refresh": {func() (net.Conn, error) {
			return dial(loginRefresher(nil, nil, func(string) string { return "" }).HTTP.Transport)
		}, 30 * time.Second},
		"websocket": {func() (net.Conn, error) {
			return dialUpstream(t.Context(), &url.URL{Scheme: "http", Host: addr})
		}, 30 * time.Second},
		"connect": {func() (net.Conn, error) {
			host, port, _ := net.SplitHostPort(addr)
			return (&ConnectProxy{AllowPrivate: true, Logf: t.Logf}).dial(t.Context(), &Tunnel{TargetHost: host, Port: port})
		}, 2 * time.Minute},
	} {
		c, err := tc.dial()
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		t.Cleanup(func() { _ = c.Close() })
		sc := c.(*net.TCPConn)
		if got := sockopt(t, sc, unix.IPPROTO_TCP, unix.TCP_USER_TIMEOUT); got != int(tc.want.Milliseconds()) {
			t.Errorf("%s: TCP_USER_TIMEOUT %dms, want %s", name, got, tc.want)
		}
		on, idle := sockopt(t, sc, unix.SOL_SOCKET, unix.SO_KEEPALIVE), sockopt(t, sc, unix.IPPROTO_TCP, unix.TCP_KEEPIDLE)
		every, count := sockopt(t, sc, unix.IPPROTO_TCP, unix.TCP_KEEPINTVL), sockopt(t, sc, unix.IPPROTO_TCP, unix.TCP_KEEPCNT)
		if on != 1 || idle+every*count > 30 {
			t.Errorf("%s: keepalive %d after %ds, every %ds, %d times: want a silent peer found within 30s", name, on, idle, every, count)
		}
	}
}

// Linux ends a connection at the unacknowledged limit even when its peer is there but takes no
// more bytes. So a tunnel, whose far end may pause as it likes, has a longer limit than a provider.
func TestUnacknowledgedLimitCountsAFullPeer(t *testing.T) {
	t.Parallel()
	ln, accept := heldListener(t)
	ctx, cancel := context.WithTimeout(t.Context(), recovery)
	defer cancel()
	c, err := quickLimits.dialer(time.Second).DialContext(ctx, "tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	accept()
	_ = c.SetDeadline(time.Now().Add(recovery))
	if _, err = io.Copy(c, neverEnding{}); !errors.Is(err, unix.ETIMEDOUT) {
		t.Errorf("writing to a full peer: %v, want ETIMEDOUT", err)
	}
}

type neverEnding struct{}

func (neverEnding) Read(b []byte) (int, error) { return len(b), nil }

// heldListener accepts connections and keeps them open, reading nothing.
func heldListener(t *testing.T) (*net.TCPListener, func() *net.TCPConn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	return ln.(*net.TCPListener), func() *net.TCPConn {
		c, err := ln.Accept()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		return c.(*net.TCPConn)
	}
}

func requestHead(t *testing.T, c net.Conn) {
	t.Helper()
	if _, err := http.ReadRequest(bufio.NewReader(c)); err != nil {
		t.Fatal(err)
	}
}
