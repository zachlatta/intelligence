package gateway

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/zachlatta/intelligence/internal/gatewayauth"
	"github.com/zachlatta/intelligence/internal/runcreds"
)

// Defaults for a ConnectProxy's zero fields.
const (
	// DefaultTunnelIdleTimeout cuts a tunnel that carries nothing either way for this long.
	DefaultTunnelIdleTimeout = 10 * time.Minute
	// DefaultDrainIdle: while draining, a tunnel idle this long is closed rather than waited for,
	// so kept-alive connections (npm, git) do not hold a deploy for the whole drain timeout.
	DefaultDrainIdle = 5 * time.Second
	// DefaultDialTimeout bounds resolving and connecting to a CONNECT target.
	DefaultDialTimeout = 30 * time.Second

	connectHeaderTimeout = 30 * time.Second
	connectHeaderMax     = 64 << 10
	proxyRealm           = `Basic realm="intelligence gateway"`
)

// Tunnel is one authorized CONNECT: who asked, for where, and (once the client's first bytes
// are seen) the TLS SNI it named.
type Tunnel struct {
	Grant      gatewayauth.Grant
	CallerHost string // the tailnet host the token was presented from
	TargetHost string // as the client sent it, lower-cased, no trailing dot
	Port       string
	Addr       netip.AddrPort // the address the gateway resolved and connected to
	SNI        string         // the ClientHello's server name; empty when the client sent none or no TLS

	token string // the gateway token the CONNECT carried, for answers that hand it back; never printed
}

// String names the tunnel without its token or grant, so a logged or printed Tunnel is safe.
func (t Tunnel) String() string {
	return fmt.Sprintf("tunnel %s:%s sni=%s host=%q", t.TargetHost, t.Port, t.SNI, t.CallerHost)
}
func (t Tunnel) GoString() string { return t.String() }

// TunnelHandler serves an open tunnel once the client has its 200. client reads from the
// client's first byte (any ClientHello included) and upstream is connected to t.Addr; both are
// metered, so whatever the handler moves is accounted. The proxy closes both when it returns.
// A handler from ConnectProxy.Local gets a nil upstream: the gateway connected nowhere.
type TunnelHandler interface {
	ServeTunnel(ctx context.Context, t *Tunnel, client, upstream net.Conn) error
}

// Opaque copies bytes both ways and never looks inside: mode B, the default for every tunnel.
type Opaque struct{}

func (Opaque) ServeTunnel(_ context.Context, _ *Tunnel, client, upstream net.Conn) error {
	errc := make(chan error, 2)
	pipe := func(dst, src net.Conn) {
		_, err := io.Copy(dst, src)
		if cw, ok := dst.(interface{ CloseWrite() error }); ok && err == nil {
			_ = cw.CloseWrite() // pass the half-close on: the other way may still have bytes
		} else {
			_ = dst.Close()
			_ = src.Close()
		}
		errc <- err
	}
	go pipe(upstream, client)
	go pipe(client, upstream)
	return errors.Join(<-errc, <-errc)
}

// ConnectProxy is the gateway's CONNECT proxy port (mode B, opaque tunnels): general egress for
// everything that is not a provider API, such as git and npm.
//
// Each CONNECT must carry the run's igt_ token in Proxy-Authorization (Basic with the token as the
// password or the user, Basic with the bare token, or Bearer), checked like the provider routes'
// bearer against the tailnet host it came from; without one, 407 with a Basic challenge, on a
// connection kept open for the retry. The gateway resolves the target itself, refuses denied
// names and addresses (Deny, and private ones unless AllowPrivate) before it connects, and
// refuses a ClientHello whose SNI is denied before it reaches the destination. It never
// terminates TLS: Route may hand a tunnel to another TunnelHandler (TLS interception for an
// allowlist), and everything else is Opaque. Bytes each way are summed per run, SNI and minute
// into gateway_egress (Egress). No token is logged.
type ConnectProxy struct {
	Verifier TokenVerifier
	WhoIs    HostResolver
	Egress   *Egress // nil: no accounting
	// Activity marks a run active whenever one of its tunnels moves bytes (a tool polling GitHub
	// is working, not stalled); nil marks none.
	Activity *RunActivity
	Deny     DenyList
	// AllowPrivate lets tunnels reach loopback, private, link-local and tailnet addresses. Off,
	// a run cannot reach the gateway's own machine or the tailnet through it.
	AllowPrivate bool
	// TrustProxyProtocolFromLoopback takes the caller from a PROXY protocol (v1 or v2) header on
	// loopback connections: `tailscale serve --tcp --proxy-protocol` forwards the tailnet port from
	// localhost. A loopback connection with no header is refused, never taken as loopback.
	TrustProxyProtocolFromLoopback bool
	// TrustedForwarders are peers besides loopback read the same way (tailscale serve in a sidecar
	// container), when TrustProxyProtocolFromLoopback is set; one with no header is refused too.
	TrustedForwarders *Forwarders
	// Resolve looks a target name up; nil is the system resolver. The client never resolves.
	Resolve func(ctx context.Context, host string) ([]netip.Addr, error)
	// Route picks the handler for a tunnel once its SNI is known; nil, or a nil answer, is Opaque.
	Route func(t *Tunnel) TunnelHandler
	// Local picks, from the CONNECT target alone, a handler that serves the tunnel itself (TLS
	// interception, Intercept.Local): the gateway then never resolves or connects to the target,
	// and the handler gets no upstream. nil, or a nil answer, dials the target as usual.
	Local       func(t *Tunnel) TunnelHandler
	DialTimeout time.Duration // zero: DefaultDialTimeout
	IdleTimeout time.Duration // zero: DefaultTunnelIdleTimeout
	DrainIdle   time.Duration // zero: DefaultDrainIdle
	Logf        func(format string, args ...any)

	mu       sync.Mutex
	conns    map[*proxyConn]struct{}
	lns      map[net.Listener]struct{}
	draining bool
	wg       sync.WaitGroup
	sweeping bool
	stop     chan struct{}
}

// proxyConn is one client connection, tracked so idle tunnels can be cut and a drain can wait.
type proxyConn struct {
	conn     net.Conn
	last     atomic.Int64 // unix nanos of the last byte either way
	tunnel   atomic.Bool  // its CONNECT is answered: set just before the 200 goes out
	mu       sync.Mutex
	upstream net.Conn
	closed   bool
}

func (c *proxyConn) touch() { c.last.Store(time.Now().UnixNano()) }

func (c *proxyConn) setUpstream(u net.Conn) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return false
	}
	c.upstream = u
	return true
}

func (c *proxyConn) close() {
	c.mu.Lock()
	c.closed = true
	up := c.upstream
	c.mu.Unlock()
	_ = c.conn.Close()
	if up != nil {
		_ = up.Close()
	}
}

func (p *ConnectProxy) logf(format string, args ...any) {
	if p.Logf != nil {
		p.Logf(format, args...)
		return
	}
	log.Printf(format, args...)
}

func orDefault(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}

// Serve accepts on ln until it is closed (Shutdown), and returns nil then.
func (p *ConnectProxy) Serve(ln net.Listener) error {
	p.mu.Lock()
	if p.draining {
		p.mu.Unlock()
		_ = ln.Close()
		return nil
	}
	if p.lns == nil {
		p.lns = map[net.Listener]struct{}{}
		p.conns = map[*proxyConn]struct{}{}
	}
	p.lns[ln] = struct{}{}
	if !p.sweeping {
		p.sweeping = true
		p.stop = make(chan struct{})
		go p.sweepEvery(time.Second, p.stop)
	}
	p.mu.Unlock()
	for {
		conn, err := ln.Accept()
		if err != nil {
			p.mu.Lock()
			draining := p.draining
			p.mu.Unlock()
			if errors.Is(err, net.ErrClosed) || draining {
				return nil
			}
			time.Sleep(50 * time.Millisecond) // a transient failure such as too many open files
			continue
		}
		pc := &proxyConn{conn: conn}
		pc.touch()
		p.mu.Lock()
		if p.draining {
			p.mu.Unlock()
			_ = conn.Close()
			continue
		}
		p.conns[pc] = struct{}{}
		p.wg.Add(1)
		p.mu.Unlock()
		go func() {
			defer p.wg.Done()
			defer func() {
				p.mu.Lock()
				delete(p.conns, pc)
				p.mu.Unlock()
			}()
			defer pc.close()
			p.serveConn(pc)
		}()
	}
}

func (p *ConnectProxy) sweepEvery(d time.Duration, stop <-chan struct{}) {
	t := time.NewTicker(d)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			p.sweep()
		}
	}
}

// sweep cuts tunnels idle past their limit; while draining, also connections still waiting
// for their CONNECT.
func (p *ConnectProxy) sweep() {
	now := time.Now().UnixNano()
	p.mu.Lock()
	limit := orDefault(p.IdleTimeout, DefaultTunnelIdleTimeout)
	if p.draining {
		limit = min(limit, orDefault(p.DrainIdle, DefaultDrainIdle))
	}
	var cut []*proxyConn
	for c := range p.conns {
		if (p.draining && !c.tunnel.Load()) || time.Duration(now-c.last.Load()) >= limit {
			cut = append(cut, c)
		}
	}
	p.mu.Unlock()
	for _, c := range cut {
		c.close()
	}
}

// Shutdown stops accepting, closes idle tunnels as they go idle (DrainIdle) and waits for the
// rest. When ctx ends first it cuts them all and returns ctx's error.
func (p *ConnectProxy) Shutdown(ctx context.Context) error {
	p.mu.Lock()
	p.draining = true
	for ln := range p.lns {
		_ = ln.Close()
	}
	stop := p.stop
	p.stop = nil
	p.mu.Unlock()
	if stop != nil {
		close(stop)
	}
	done := make(chan struct{})
	go func() { p.wg.Wait(); close(done) }()
	t := time.NewTicker(50 * time.Millisecond)
	defer t.Stop()
	for {
		p.sweep()
		select {
		case <-done:
			return nil
		case <-ctx.Done():
			p.mu.Lock()
			all := make([]*proxyConn, 0, len(p.conns))
			for c := range p.conns {
				all = append(all, c)
			}
			p.mu.Unlock()
			for _, c := range all {
				c.close()
			}
			<-done
			return ctx.Err()
		case <-t.C:
		}
	}
}

// refusal is an answer to a CONNECT that opens no tunnel.
type refusal struct {
	status int
	msg    string
}

func (r *refusal) Error() string { return strconv.Itoa(r.status) + " " + r.msg }

// asRefusal is err's answer to the client: a refusal as it is, anything else a 502.
func asRefusal(err error) *refusal {
	if r, ok := errors.AsType[*refusal](err); ok {
		return r
	}
	return &refusal{http.StatusBadGateway, "the gateway could not open the tunnel"}
}

func (p *ConnectProxy) serveConn(pc *proxyConn) {
	conn := pc.conn
	lr := &io.LimitedReader{R: conn, N: connectHeaderMax}
	br := bufio.NewReader(lr)
	_ = conn.SetReadDeadline(time.Now().Add(connectHeaderTimeout))
	ip, ok := p.callerIP(conn, br)
	if !ok {
		p.logf("gateway: CONNECT from %v refused: no PROXY protocol header from a trusted forwarder", conn.RemoteAddr())
		return
	}
	for {
		lr.N = connectHeaderMax
		req, err := http.ReadRequest(br)
		if err != nil {
			return
		}
		pc.touch()
		t, err := p.authorize(req, ip)
		if err != nil {
			if !p.answer(conn, req, asRefusal(err)) {
				return
			}
			_ = conn.SetReadDeadline(time.Now().Add(connectHeaderTimeout))
			continue
		}
		_ = conn.SetReadDeadline(time.Time{})
		lr.N = math.MaxInt64
		p.open(req.Context(), pc, t, br)
		return
	}
}

// answer writes a refusal, and says whether the connection stays open for another request:
// only after a 407 to a CONNECT, so the client can answer the challenge.
func (p *ConnectProxy) answer(conn net.Conn, req *http.Request, r *refusal) bool {
	keep := r.status == http.StatusProxyAuthRequired && req.Method == http.MethodConnect && !req.Close
	var b strings.Builder
	fmt.Fprintf(&b, "HTTP/1.1 %d %s\r\n", r.status, http.StatusText(r.status))
	if r.status == http.StatusProxyAuthRequired {
		b.WriteString("Proxy-Authenticate: " + proxyRealm + "\r\n")
	}
	if r.status == http.StatusServiceUnavailable {
		b.WriteString("Retry-After: 60\r\n")
	}
	if !keep {
		b.WriteString("Connection: close\r\n")
	}
	body := r.msg + "\n"
	fmt.Fprintf(&b, "Content-Type: text/plain; charset=utf-8\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
	_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	_, err := io.WriteString(conn, b.String())
	_ = conn.SetWriteDeadline(time.Time{})
	return keep && err == nil
}

// callerIP is the tailnet address the connection came from.
func (p *ConnectProxy) callerIP(conn net.Conn, br *bufio.Reader) (netip.Addr, bool) {
	ap, err := netip.ParseAddrPort(conn.RemoteAddr().String())
	if err != nil {
		return netip.Addr{}, false
	}
	ip := ap.Addr().Unmap()
	if !forwardedBy(context.Background(), ip, p.TrustProxyProtocolFromLoopback, p.TrustedForwarders) {
		return ip, true
	}
	src, err := readProxyHeader(br)
	if err != nil {
		return netip.Addr{}, false
	}
	return src.Unmap(), true
}

var proxyV2Sig = []byte("\r\n\r\n\x00\r\nQUIT\n")

// readProxyHeader reads a PROXY protocol v1 or v2 header and returns the source address.
func readProxyHeader(br *bufio.Reader) (netip.Addr, error) {
	errBad := errors.New("no usable PROXY protocol header")
	if sig, err := br.Peek(len(proxyV2Sig)); err == nil && bytes.Equal(sig, proxyV2Sig) {
		hdr := make([]byte, 16)
		if _, err := io.ReadFull(br, hdr); err != nil {
			return netip.Addr{}, err
		}
		n := int(hdr[14])<<8 | int(hdr[15])
		body := make([]byte, n)
		if _, err := io.ReadFull(br, body); err != nil {
			return netip.Addr{}, err
		}
		if hdr[12]&0xF0 != 0x20 || hdr[12]&0x0F != 0x1 { // version 2, PROXY (not LOCAL)
			return netip.Addr{}, errBad
		}
		switch hdr[13] {
		case 0x11: // TCP over IPv4
			if n >= 12 {
				return netip.AddrFrom4([4]byte(body[:4])), nil
			}
		case 0x21: // TCP over IPv6
			if n >= 36 {
				return netip.AddrFrom16([16]byte(body[:16])), nil
			}
		}
		return netip.Addr{}, errBad
	}
	line, err := br.ReadSlice('\n')
	if err != nil || len(line) > 107 {
		return netip.Addr{}, errBad
	}
	f := strings.Fields(string(line))
	if len(f) != 6 || f[0] != "PROXY" || (f[1] != "TCP4" && f[1] != "TCP6") {
		return netip.Addr{}, errBad
	}
	return netip.ParseAddr(f[2])
}

// proxyToken is the igt_ token a CONNECT carries in Proxy-Authorization.
func proxyToken(h string) string {
	scheme, cred, ok := strings.Cut(strings.TrimSpace(h), " ")
	if !ok {
		return ""
	}
	cred = strings.TrimSpace(cred)
	switch {
	case strings.EqualFold(scheme, "Bearer"):
		return cred
	case !strings.EqualFold(scheme, "Basic"):
		return ""
	case strings.HasPrefix(cred, runcreds.GatewayPrefix):
		return cred // the bare token, as some clients are configured to send it
	}
	raw, err := base64.StdEncoding.DecodeString(cred)
	if err != nil {
		return ""
	}
	user, pass, _ := strings.Cut(string(raw), ":")
	if strings.HasPrefix(pass, runcreds.GatewayPrefix) {
		return pass
	}
	return user
}

// authorize checks the request up to the point of resolving its target.
func (p *ConnectProxy) authorize(req *http.Request, ip netip.Addr) (*Tunnel, error) {
	if req.Method != http.MethodConnect {
		return nil, &refusal{http.StatusMethodNotAllowed, "this port only tunnels: send CONNECT host:port"}
	}
	host, port, err := net.SplitHostPort(req.RequestURI)
	if n, perr := strconv.Atoi(port); err != nil || perr != nil || n < 1 || n > 65535 || host == "" {
		return nil, &refusal{http.StatusBadRequest, "CONNECT needs host:port"}
	}
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	tok := proxyToken(req.Header.Get("Proxy-Authorization"))
	if tok == "" {
		return nil, &refusal{http.StatusProxyAuthRequired, "no gateway token: send the run's igt_ token in Proxy-Authorization"}
	}
	ctx := req.Context()
	caller, err := p.WhoIs.WhoIs(ctx, ip)
	switch {
	case errors.Is(err, ErrUnknownPeer):
		p.logf("gateway: CONNECT %s refused 407: caller %v is not a tailnet node", host, ip)
		return nil, &refusal{http.StatusProxyAuthRequired, "the request did not come from a known tailnet host"}
	case err != nil:
		p.logf("gateway: whois %v: %v", ip, err)
		return nil, &refusal{http.StatusServiceUnavailable, "the gateway cannot identify the calling host right now"}
	}
	grant, err := p.Verifier.Verify(ctx, tok, caller)
	if err != nil {
		for known, msg := range refusals {
			if errors.Is(err, known) {
				p.logf("gateway: CONNECT %s host=%q refused 407: %s", host, caller, msg)
				return nil, &refusal{http.StatusProxyAuthRequired, msg}
			}
		}
		p.logf("gateway: verify: %v", err)
		return nil, &refusal{http.StatusServiceUnavailable, "the gateway cannot check tokens right now"}
	}
	t := &Tunnel{Grant: grant, CallerHost: caller, TargetHost: host, Port: port, token: tok}
	if p.Deny.DeniesHost(host) || (!p.AllowPrivate && localName(host)) {
		p.logf("gateway: CONNECT %s host=%q refused 403: denied", host, caller)
		return nil, &refusal{http.StatusForbidden, "the gateway does not tunnel to " + host}
	}
	return t, nil
}

// open resolves and connects to the target, answers 200, and serves the tunnel.
func (p *ConnectProxy) open(ctx context.Context, pc *proxyConn, t *Tunnel, client *bufio.Reader) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var local TunnelHandler
	if p.Local != nil {
		local = p.Local(t)
	}
	var up net.Conn
	if local == nil {
		var err error
		if up, err = p.dial(ctx, t); err != nil {
			p.answer(pc.conn, &http.Request{Method: http.MethodConnect, Close: true}, asRefusal(err))
			return
		}
		if !pc.setUpstream(up) {
			_ = up.Close()
			return
		}
	}
	// A tunnel from before its 200 goes out: a drain may begin the moment the client reads it,
	// and must wait for the tunnel, not cut it as a connection still waiting for its CONNECT.
	pc.tunnel.Store(true)
	pc.touch()
	if _, err := io.WriteString(pc.conn, "HTTP/1.1 200 Connection established\r\n\r\n"); err != nil {
		return
	}

	clientPrefix, upPrefix := p.peek(pc, t, client, up)
	if t.SNI != "" && p.Deny.DeniesHost(t.SNI) {
		p.logf("gateway: CONNECT %s host=%q cut: its SNI %s is denied", t.TargetHost, t.CallerHost, t.SNI)
		return
	}
	key := EgressKey{AccountID: t.Grant.AccountID, RunID: t.Grant.RunID, Host: t.CallerHost, SNI: t.SNI}
	if key.SNI == "" {
		key.SNI = t.TargetHost
	}
	// An intercepted tunnel's bytes are requests, which count themselves (Proxy.serveGranted and their
	// records): one refused over the run's token cap must not count.
	touch := func() {
		if local == nil {
			p.Activity.Touch(key.AccountID, key.RunID)
		}
	}
	var sentUp, sentDown atomic.Int64
	count := func(n *atomic.Int64, up bool) func(int) {
		return func(b int) {
			n.Add(int64(b))
			touch()
			if p.Egress != nil {
				if up {
					p.Egress.Add(key, int64(b), 0, 0)
				} else {
					p.Egress.Add(key, 0, int64(b), 0)
				}
			}
		}
	}
	if p.Egress != nil {
		p.Egress.Add(key, 0, 0, 1)
	}
	touch()
	clientConn := &meteredConn{conn: pc.conn, r: io.MultiReader(bytes.NewReader(clientPrefix), client), pc: pc, onRead: count(&sentUp, true)}
	start := time.Now()
	if local != nil {
		// Nothing upstream: what the gateway answers is what goes down.
		clientConn.onWrite = count(&sentDown, false)
		_ = local.ServeTunnel(ctx, t, clientConn, nil)
	} else {
		upConn := &meteredConn{conn: up, r: io.MultiReader(bytes.NewReader(upPrefix), up), pc: pc, onRead: count(&sentDown, false)}
		var h TunnelHandler = Opaque{}
		if p.Route != nil {
			if r := p.Route(t); r != nil {
				h = r
			}
		}
		_ = h.ServeTunnel(ctx, t, clientConn, upConn)
	}
	p.logf("gateway: CONNECT %s:%s sni=%s host=%q up=%d down=%d %dms", t.TargetHost, t.Port, key.SNI, t.CallerHost,
		sentUp.Load(), sentDown.Load(), time.Since(start).Milliseconds())
}

// dial resolves the target at the gateway, checks every address, and connects to the first that
// answers. It dials the address it checked, so a name cannot resolve one way for the check and
// another for the connection.
func (p *ConnectProxy) dial(ctx context.Context, t *Tunnel) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, orDefault(p.DialTimeout, DefaultDialTimeout))
	defer cancel()
	var addrs []netip.Addr
	if a, err := netip.ParseAddr(strings.Trim(t.TargetHost, "[]")); err == nil {
		addrs = []netip.Addr{a}
	} else {
		resolve := p.Resolve
		if resolve == nil {
			resolve = func(ctx context.Context, host string) ([]netip.Addr, error) {
				return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
			}
		}
		addrs, err = resolve(ctx, t.TargetHost)
		if err != nil || len(addrs) == 0 {
			p.logf("gateway: CONNECT %s host=%q: resolve: %v", t.TargetHost, t.CallerHost, err)
			return nil, &refusal{http.StatusBadGateway, "the gateway could not resolve " + t.TargetHost}
		}
	}
	// One denied address refuses the name: a name that mixes public and private answers is
	// trying to reach somewhere it should not.
	for _, a := range addrs {
		a = a.Unmap()
		if p.Deny.DeniesAddr(a) || (!p.AllowPrivate && privateAddr(a)) {
			p.logf("gateway: CONNECT %s host=%q refused 403: address denied", t.TargetHost, t.CallerHost)
			return nil, &refusal{http.StatusForbidden, "the gateway does not tunnel to " + t.TargetHost}
		}
	}
	port, _ := strconv.ParseUint(t.Port, 10, 16)
	d := tunnelLimits.dialer(0) // ctx bounds it
	var last error
	for _, a := range addrs {
		ap := netip.AddrPortFrom(a.Unmap(), uint16(port))
		c, err := d.DialContext(ctx, "tcp", ap.String())
		if err == nil {
			t.Addr = ap
			return c, nil
		}
		last = err
	}
	p.logf("gateway: CONNECT %s host=%q: %v", t.TargetHost, t.CallerHost, last)
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return nil, &refusal{http.StatusGatewayTimeout, "the gateway timed out connecting to " + t.TargetHost}
	}
	return nil, &refusal{http.StatusBadGateway, "the gateway could not connect to " + t.TargetHost}
}

// peek waits for whichever side speaks first. If the client does, with a TLS ClientHello, it
// sets t.SNI. If the server does (an SSH banner), it is not TLS and nothing is held back. It
// returns the bytes it read from each side, to be passed on first. With no upstream (a Local
// tunnel) it waits for the client alone.
func (p *ConnectProxy) peek(pc *proxyConn, t *Tunnel, client *bufio.Reader, up net.Conn) (clientPrefix, upPrefix []byte) {
	rec := &recordingReader{r: client}
	if up == nil {
		t.SNI = strings.TrimSuffix(strings.ToLower(clientHelloSNI(rec)), ".")
		pc.touch()
		return rec.buf.Bytes(), nil
	}
	hello := make(chan string, 1)
	go func() { hello <- clientHelloSNI(rec) }()
	type read struct {
		b   []byte
		err error
	}
	first := make(chan read, 1)
	go func() {
		b := make([]byte, 32<<10)
		n, err := up.Read(b)
		first <- read{b[:n], err}
	}()
	var sni string
	var r read
	select {
	case sni = <-hello:
		_ = up.SetReadDeadline(time.Unix(1, 0))
		r = <-first
		_ = up.SetReadDeadline(time.Time{})
	case r = <-first:
		_ = pc.conn.SetReadDeadline(time.Unix(1, 0))
		sni = <-hello
		_ = pc.conn.SetReadDeadline(time.Time{})
	}
	t.SNI = strings.TrimSuffix(strings.ToLower(sni), ".")
	pc.touch()
	return rec.buf.Bytes(), r.b
}

type recordingReader struct {
	r   io.Reader
	buf bytes.Buffer
}

func (r *recordingReader) Read(b []byte) (int, error) {
	n, err := r.r.Read(b)
	r.buf.Write(b[:n])
	return n, err
}

var errHelloSeen = errors.New("client hello seen")

// clientHelloSNI reads a TLS ClientHello from r and returns its server name, or "" when the
// bytes are not one. crypto/tls parses it; the handshake stops right after, writing nothing.
func clientHelloSNI(r io.Reader) string {
	var sni string
	srv := tls.Server(&helloConn{r: r}, &tls.Config{GetConfigForClient: func(h *tls.ClientHelloInfo) (*tls.Config, error) {
		sni = h.ServerName
		return nil, errHelloSeen
	}})
	_ = srv.Handshake()
	return sni
}

// helloConn feeds a TLS server handshake from a reader and discards what it would send.
type helloConn struct {
	r io.Reader
}

func (h *helloConn) Read(b []byte) (int, error)       { return h.r.Read(b) }
func (h *helloConn) Write(b []byte) (int, error)      { return len(b), nil }
func (h *helloConn) Close() error                     { return nil }
func (h *helloConn) SetDeadline(time.Time) error      { return nil }
func (h *helloConn) SetReadDeadline(time.Time) error  { return nil }
func (h *helloConn) SetWriteDeadline(time.Time) error { return nil }
func (h *helloConn) LocalAddr() net.Addr              { return &net.TCPAddr{} }
func (h *helloConn) RemoteAddr() net.Addr             { return &net.TCPAddr{} }

// meteredConn counts what is read from one side of a tunnel and keeps the tunnel from idling
// out while bytes move either way. It hides the TCP conn's ReadFrom and WriteTo, so io.Copy
// cannot splice around the count or the bytes already peeked.
type meteredConn struct {
	conn    net.Conn
	r       io.Reader
	pc      *proxyConn
	onRead  func(int)
	onWrite func(int) // nil: writes are counted as the other side's reads
}

func (m *meteredConn) Read(b []byte) (int, error) {
	n, err := m.r.Read(b)
	if n > 0 {
		m.pc.touch()
		m.onRead(n)
	}
	return n, err
}

func (m *meteredConn) Write(b []byte) (int, error) {
	n, err := m.conn.Write(b)
	if n > 0 {
		m.pc.touch()
		if m.onWrite != nil {
			m.onWrite(n)
		}
	}
	return n, err
}

func (m *meteredConn) CloseWrite() error {
	if cw, ok := m.conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return m.conn.Close()
}

func (m *meteredConn) Close() error                       { return m.conn.Close() }
func (m *meteredConn) LocalAddr() net.Addr                { return m.conn.LocalAddr() }
func (m *meteredConn) RemoteAddr() net.Addr               { return m.conn.RemoteAddr() }
func (m *meteredConn) SetDeadline(t time.Time) error      { return m.conn.SetDeadline(t) }
func (m *meteredConn) SetReadDeadline(t time.Time) error  { return m.conn.SetReadDeadline(t) }
func (m *meteredConn) SetWriteDeadline(t time.Time) error { return m.conn.SetWriteDeadline(t) }

// DenyList is the destinations the CONNECT proxy refuses: names, each with its subdomains, and
// address prefixes, matched against the CONNECT host, the SNI and every resolved address.
type DenyList struct {
	hosts    []string
	prefixes []netip.Prefix
}

// ParseDenyList reads a comma-separated list: host names ("example.com" denies it and every
// subdomain; a leading "*." or "." means the same), IP addresses and CIDR prefixes.
func ParseDenyList(s string) (DenyList, error) {
	var d DenyList
	for _, raw := range strings.Split(s, ",") {
		e := strings.ToLower(strings.TrimSpace(raw))
		if e == "" {
			continue
		}
		if strings.Contains(e, "/") {
			pfx, err := netip.ParsePrefix(e)
			if err != nil {
				return DenyList{}, fmt.Errorf("deny list entry %q: %w", raw, err)
			}
			d.prefixes = append(d.prefixes, pfx.Masked())
			continue
		}
		if a, err := netip.ParseAddr(e); err == nil {
			d.prefixes = append(d.prefixes, netip.PrefixFrom(a.Unmap(), a.Unmap().BitLen()))
			continue
		}
		e = strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(e, "*"), "."), ".")
		if e == "" || strings.ContainsAny(e, " :/*@?#[]") {
			return DenyList{}, fmt.Errorf("deny list entry %q: want a host name, an IP address or a CIDR prefix", raw)
		}
		d.hosts = append(d.hosts, e)
	}
	return d, nil
}

func (d DenyList) Empty() bool { return len(d.hosts) == 0 && len(d.prefixes) == 0 }

func (d DenyList) String() string {
	parts := append([]string(nil), d.hosts...)
	for _, p := range d.prefixes {
		parts = append(parts, p.String())
	}
	return strings.Join(parts, ",")
}

// DeniesHost: host (lower-cased, no trailing dot) is a denied name or under one, or an address
// literal in a denied prefix.
func (d DenyList) DeniesHost(host string) bool {
	if a, err := netip.ParseAddr(strings.Trim(host, "[]")); err == nil {
		return d.DeniesAddr(a)
	}
	for _, h := range d.hosts {
		if host == h || strings.HasSuffix(host, "."+h) {
			return true
		}
	}
	return false
}

func (d DenyList) DeniesAddr(a netip.Addr) bool {
	a = a.Unmap()
	for _, p := range d.prefixes {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// cgnat is the RFC 6598 shared address space (a /10), which the tailnet's addresses come from.
var cgnat = netip.PrefixFrom(netip.AddrFrom4([4]byte{100, 64, 0, 0}), 10)

// privateAddr: a is not on the public internet, so a tunnel there would reach the gateway's own
// machine, its network or the tailnet.
func privateAddr(a netip.Addr) bool {
	a = a.Unmap()
	return !a.IsValid() || a.IsLoopback() || a.IsPrivate() || a.IsLinkLocalUnicast() || a.IsLinkLocalMulticast() ||
		a.IsInterfaceLocalMulticast() || a.IsMulticast() || a.IsUnspecified() || cgnat.Contains(a) ||
		(a.Is4() && a.As4()[0] == 0)
}

// localName: host names the gateway's own machine whatever DNS says.
func localName(host string) bool {
	return host == "localhost" || strings.HasSuffix(host, ".localhost")
}
