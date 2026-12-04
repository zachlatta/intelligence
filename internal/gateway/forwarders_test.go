package gateway

import (
	"bufio"
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestParseForwarders(t *testing.T) {
	t.Parallel()
	if f, err := ParseForwarders("  "); err != nil || f != nil {
		t.Fatalf("empty: %v, %v; want nil, nil", f, err)
	}
	f, err := ParseForwarders(" gw-sidecar , 198.51.100.0/24,192.0.2.9 ,fd00::1")
	if err != nil {
		t.Fatal(err)
	}
	if got := f.String(); got != "gw-sidecar,198.51.100.0/24,192.0.2.9/32,fd00::1/128" {
		t.Errorf("String() = %q", got)
	}
	for _, bad := range []string{"198.51.100.0/33", "http://gw", "gw sidecar", "-gw", "gw_side", "198.51.100.0/24/1"} {
		if _, err := ParseForwarders(bad); err == nil {
			t.Errorf("ParseForwarders(%q): no error", bad)
		}
	}
}

func TestForwardersTrustAddressesRangesAndNames(t *testing.T) {
	t.Parallel()
	f, err := ParseForwarders("gw-sidecar,198.51.100.0/24,192.0.2.9")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	lookups := 0
	answer := []netip.Addr{netip.MustParseAddr("203.0.113.7")}
	var lookupErr error
	f.Lookup = func(_ context.Context, host string) ([]netip.Addr, error) {
		mu.Lock()
		defer mu.Unlock()
		if host != "gw-sidecar" {
			t.Errorf("looked up %q", host)
		}
		lookups++
		return answer, lookupErr
	}
	now := time.Unix(1_700_000_000, 0)
	f.Now = func() time.Time { return now }
	ctx := context.Background()
	for ip, want := range map[string]bool{
		"198.51.100.5": true, "198.18.0.5": false, "192.0.2.9": true, "192.0.2.10": false,
		"203.0.113.7": true, "203.0.113.8": false, "::ffff:198.51.100.5": true,
	} {
		if got := f.Trusts(ctx, netip.MustParseAddr(ip)); got != want {
			t.Errorf("Trusts(%s) = %v, want %v", ip, got, want)
		}
	}
	// a name is looked up once per TTL, not per request
	mu.Lock()
	n := lookups
	mu.Unlock()
	if n != 1 {
		t.Errorf("%d lookups for one TTL, want one", n)
	}
	before := n
	_ = f.Trusts(ctx, netip.MustParseAddr("203.0.113.7"))
	mu.Lock()
	if lookups != before {
		t.Errorf("a cached name was looked up again within its TTL")
	}
	// the sidecar is recreated with a new address: after the TTL the new one is trusted, the old not
	answer = []netip.Addr{netip.MustParseAddr("203.0.113.9")}
	mu.Unlock()
	now = now.Add(forwarderTTL + time.Second)
	if !f.Trusts(ctx, netip.MustParseAddr("203.0.113.9")) || f.Trusts(ctx, netip.MustParseAddr("203.0.113.7")) {
		t.Error("the name's new address was not trusted (or its old one still was) after the TTL")
	}
	// a failed lookup trusts nothing by name: the caller is then the peer itself, never a guess
	mu.Lock()
	lookupErr = errors.New("no such host")
	answer = nil
	mu.Unlock()
	now = now.Add(forwarderTTL + time.Second)
	if f.Trusts(ctx, netip.MustParseAddr("203.0.113.9")) {
		t.Error("a name whose lookup failed was trusted")
	}
	if !f.Trusts(ctx, netip.MustParseAddr("198.51.100.5")) {
		t.Error("a failed name lookup stopped the ranges being trusted")
	}
	var none *Forwarders
	if none.Trusts(ctx, netip.MustParseAddr("198.51.100.5")) {
		t.Error("nil Forwarders trusted an address")
	}
}

// With tailscale serve in its own container (a sidecar on a Docker network), forwarded requests
// come from the sidecar's address, not loopback: a trusted forwarder's X-Forwarded-For names the
// caller, anyone else's is ignored.
func TestCallerIPFromATrustedForwarder(t *testing.T) {
	t.Parallel()
	fw, err := ParseForwarders("198.51.100.0/24")
	if err != nil {
		t.Fatal(err)
	}
	req := func(remote, xff string) *http.Request {
		r := &http.Request{RemoteAddr: remote, Header: http.Header{}}
		r = r.WithContext(context.Background())
		if xff != "" {
			r.Header.Set("X-Forwarded-For", xff)
		}
		return r
	}
	for _, c := range []struct {
		remote, xff string
		trust       bool
		fw          *Forwarders
		want        string // "" = no caller
	}{
		{"198.51.100.5:4000", "1.2.3.4, 192.0.2.99", true, fw, "192.0.2.99"},
		{"198.51.100.5:4000", "", true, fw, ""},                              // a trusted forwarder must name the caller
		{"198.18.0.5:4000", "192.0.2.99", true, fw, "198.18.0.5"},            // not a forwarder: the peer itself
		{"198.51.100.5:4000", "192.0.2.99", false, fw, "198.51.100.5"},       // trust off: the peer itself
		{"198.51.100.5:4000", "192.0.2.99", true, nil, "198.51.100.5"},       // no forwarders: loopback only
		{"127.0.0.1:4000", "192.0.2.99", true, nil, "192.0.2.99"},            // loopback, as before
		{"127.0.0.1:4000", "192.0.2.99", false, fw, "127.0.0.1"},             // loopback, trust off
		{"[::ffff:198.51.100.5]:4000", "192.0.2.99", true, fw, "192.0.2.99"}, // mapped v4
	} {
		ip, ok := callerIP(req(c.remote, c.xff), c.trust, c.fw)
		got := ""
		if ok {
			got = ip.String()
		}
		if got != c.want {
			t.Errorf("callerIP(%s, XFF %q, trust %v, fw %v) = %q, want %q", c.remote, c.xff, c.trust, c.fw != nil, got, c.want)
		}
	}
}

type addrConn struct {
	net.Conn
	remote net.Addr
}

func (c addrConn) RemoteAddr() net.Addr { return c.remote }

// The CONNECT port's TCP forward from a sidecar names the caller in a PROXY protocol header too.
func TestConnectCallerFromATrustedForwardersProxyHeader(t *testing.T) {
	t.Parallel()
	fw, err := ParseForwarders("198.51.100.0/24")
	if err != nil {
		t.Fatal(err)
	}
	conn := func(remote string) net.Conn {
		a, b := net.Pipe()
		t.Cleanup(func() { _, _ = a.Close(), b.Close() })
		return addrConn{Conn: a, remote: net.TCPAddrFromAddrPort(netip.MustParseAddrPort(remote))}
	}
	p := &ConnectProxy{TrustProxyProtocolFromLoopback: true, TrustedForwarders: fw}
	ip, ok := p.callerIP(conn("198.51.100.5:4000"), bufio.NewReader(strings.NewReader(proxyV1("192.0.2.99")+"CONNECT x:443 HTTP/1.1\r\n\r\n")))
	if !ok || ip != netip.MustParseAddr("192.0.2.99") {
		t.Errorf("trusted forwarder: %v %v, want the PROXY header's source", ip, ok)
	}
	if _, ok := p.callerIP(conn("198.51.100.5:4000"), bufio.NewReader(strings.NewReader("CONNECT x:443 HTTP/1.1\r\n\r\n"))); ok {
		t.Error("a trusted forwarder's connection with no PROXY header was taken as its own")
	}
	ip, ok = p.callerIP(conn("198.18.0.5:4000"), bufio.NewReader(strings.NewReader(proxyV1("192.0.2.99")+"CONNECT x:443 HTTP/1.1\r\n\r\n")))
	if !ok || ip != netip.MustParseAddr("198.18.0.5") {
		t.Errorf("untrusted peer: %v %v, want the peer itself", ip, ok)
	}
}
