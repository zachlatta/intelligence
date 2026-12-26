package gateway

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/gatewayauth"
)

// testCA is a throwaway CA and a leaf for names, made at run time, so upstreams can serve TLS
// under the hostnames clients CONNECT to.
type testCA struct {
	pool    *x509.CertPool
	pem     []byte
	leaf    tls.Certificate
	pemPath string
}

func newTestCA(t *testing.T, names ...string) *testCA {
	t.Helper()
	caKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	caTmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "gateway test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour), IsCA: true,
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature, BasicConstraintsValid: true}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	ca, _ := x509.ParseCertificate(caDER)
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	leafTmpl := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: names[0]}, DNSNames: names,
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, ca, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	c := &testCA{pool: x509.NewCertPool(), leaf: tls.Certificate{Certificate: [][]byte{leafDER}, PrivateKey: key}}
	c.pool.AddCert(ca)
	c.pem = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	c.pemPath = filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(c.pemPath, c.pem, 0o600); err != nil {
		t.Fatal(err)
	}
	return c
}

// tlsServer serves h over TLS with the CA's leaf on loopback, and returns its port.
func (c *testCA) tlsServer(t *testing.T, h http.Handler) (*httptest.Server, string) {
	t.Helper()
	srv := httptest.NewUnstartedServer(h)
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{c.leaf}}
	srv.Config.ErrorLog = log.New(io.Discard, "", 0) // clients that hang up mid-handshake are expected
	srv.StartTLS()
	t.Cleanup(srv.Close)
	_, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	return srv, port
}

// fakeDNS answers every name it knows with loopback, and remembers what it was asked: the
// gateway, not the client, resolves CONNECT targets.
type fakeDNS struct {
	mu    sync.Mutex
	names map[string]netip.Addr
	asked []string
}

func newFakeDNS(names ...string) *fakeDNS {
	d := &fakeDNS{names: map[string]netip.Addr{}}
	for _, n := range names {
		d.names[n] = netip.MustParseAddr("127.0.0.1")
	}
	return d
}

func (d *fakeDNS) resolve(_ context.Context, host string) ([]netip.Addr, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.asked = append(d.asked, host)
	a, ok := d.names[host]
	if !ok {
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}
	return []netip.Addr{a}, nil
}

func (d *fakeDNS) wasAsked(host string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, h := range d.asked {
		if h == host {
			return true
		}
	}
	return false
}

// memEgress sums written egress rows by run (or host), SNI and minute.
type memEgress struct {
	mu   sync.Mutex
	rows map[string]EgressRow
}

func (m *memEgress) Write(_ context.Context, rows []EgressRow) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.rows == nil {
		m.rows = map[string]EgressRow{}
	}
	for _, r := range rows {
		k := fmt.Sprint(r.AccountID, r.RunID, r.Host, r.SNI, r.Minute.Unix())
		cur := m.rows[k]
		cur.EgressKey, cur.Minute = r.EgressKey, r.Minute
		cur.BytesUp += r.BytesUp
		cur.BytesDown += r.BytesDown
		cur.Connections += r.Connections
		m.rows[k] = cur
	}
	return 0, nil
}

// bySNI totals every minute's row for sni.
func (m *memEgress) bySNI(sni string) (EgressRow, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out EgressRow
	found := false
	for _, r := range m.rows {
		if r.SNI == sni {
			out.EgressKey = r.EgressKey
			out.BytesUp += r.BytesUp
			out.BytesDown += r.BytesDown
			out.Connections += r.Connections
			found = true
		}
	}
	return out, found
}

type connectHarness struct {
	addr     string
	proxy    *ConnectProxy
	egress   *Egress
	store    *memEgress
	dns      *fakeDNS
	whois    *fakeWhoIs
	verifier *fakeVerifier
	logs     *lockedBuffer
	token    string // valid for host-a, run runID
}

const testRunID = "00000000-0000-4000-8000-0000000000e1"

func newConnectHarness(t *testing.T, mod func(*ConnectProxy)) *connectHarness {
	t.Helper()
	h := &connectHarness{store: &memEgress{}, dns: newFakeDNS("example.com", "git.example.com", "registry.example.com",
		"api.example.com", "banner.example.com"), whois: &fakeWhoIs{host: "host-a"}, logs: &lockedBuffer{}, token: newGatewayToken(t)}
	h.verifier = &fakeVerifier{grants: map[string]gatewayauth.Grant{
		h.token: {CredentialID: "00000000-0000-4000-8000-0000000000c1", AccountID: 1, RunID: testRunID, Host: "host-a"},
	}}
	h.egress = &Egress{Store: h.store, SpoolDir: t.TempDir(), FlushEvery: 10 * time.Millisecond, Logf: h.logs.logf}
	runUntilCleanup(t, func(c context.Context) { h.egress.Run(c) })
	h.proxy = &ConnectProxy{Verifier: h.verifier, WhoIs: h.whois, Egress: h.egress, Resolve: h.dns.resolve,
		AllowPrivate: true, Logf: h.logs.logf}
	if mod != nil {
		mod(h.proxy)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	h.addr = ln.Addr().String()
	served := make(chan error, 1)
	go func() { served <- h.proxy.Serve(ln) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := h.proxy.Shutdown(ctx); err != nil {
			t.Errorf("Shutdown: %v", err)
		}
		if err := <-served; err != nil {
			t.Errorf("Serve: %v", err)
		}
	})
	return h
}

func basic(user, pass string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+pass))
}

// connect sends one CONNECT on a new connection and returns the response and the open conn.
func (h *connectHarness) connect(t *testing.T, target, auth string) (*http.Response, net.Conn, *bufio.Reader) {
	t.Helper()
	conn, err := net.Dial("tcp", h.addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return sendConnect(t, conn, target, auth)
}

func sendConnect(t *testing.T, conn net.Conn, target, auth string) (*http.Response, net.Conn, *bufio.Reader) {
	t.Helper()
	req := "CONNECT " + target + " HTTP/1.1\r\nHost: " + target + "\r\n"
	if auth != "" {
		req += "Proxy-Authorization: " + auth + "\r\n"
	}
	if _, err := io.WriteString(conn, req+"\r\n"); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Time{})
	return resp, conn, br
}

// client is an HTTPS client that goes through the proxy with proxyAuth's credentials.
func (h *connectHarness) client(ca *testCA, user *url.Userinfo) *http.Client {
	return &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{
		Proxy:           http.ProxyURL(&url.URL{Scheme: "http", Host: h.addr, User: user}),
		TLSClientConfig: &tls.Config{RootCAs: ca.pool},
	}}
}

func TestConnectWithoutAValidTokenIs407(t *testing.T) {
	t.Parallel()
	h := newConnectHarness(t, nil)
	elsewhere := newGatewayToken(t)
	h.verifier.grants[elsewhere] = gatewayauth.Grant{AccountID: 1, Host: "host-b"}
	revoked := newGatewayToken(t)
	h.verifier.errs = map[string]error{revoked: gatewayauth.ErrRevoked}
	for name, auth := range map[string]string{
		"none":           "",
		"unknown token":  basic("run", newGatewayToken(t)),
		"another host's": basic("run", elsewhere),
		"revoked":        "Bearer " + revoked,
		"not a token":    basic("run", "hunter2"),
		"digest":         "Digest username=run",
	} {
		resp, _, _ := h.connect(t, "example.com:443", auth)
		if resp.StatusCode != http.StatusProxyAuthRequired {
			t.Errorf("%s: status %d, want 407", name, resp.StatusCode)
		}
		if got := resp.Header.Get("Proxy-Authenticate"); !strings.HasPrefix(got, "Basic ") {
			t.Errorf("%s: Proxy-Authenticate %q, want a Basic challenge", name, got)
		}
	}
	if h.dns.wasAsked("example.com") {
		t.Error("the gateway resolved a target before the caller was authenticated")
	}

	// A caller that is not a tailnet node is refused the same way.
	h2 := newConnectHarness(t, func(p *ConnectProxy) { p.WhoIs = &fakeWhoIs{err: ErrUnknownPeer} })
	if resp, _, _ := h2.connect(t, "example.com:443", basic("run", h2.token)); resp.StatusCode != http.StatusProxyAuthRequired {
		t.Errorf("unknown peer: status %d, want 407", resp.StatusCode)
	}
	if strings.Contains(h.logs.String(), h.token) || strings.Contains(h.logs.String(), elsewhere) {
		t.Error("a token reached the log")
	}
}

// The 407 keeps the connection open, so a client that answers the challenge (curl's anyauth, as
// git uses) retries on the same connection.
func TestConnectAnswersTheChallengeOnTheSameConnection(t *testing.T) {
	t.Parallel()
	h := newConnectHarness(t, nil)
	up, port := newTestCA(t, "example.com").tlsServer(t, http.NotFoundHandler())
	_ = up
	resp, conn, _ := h.connect(t, "example.com:"+port, "")
	if resp.StatusCode != http.StatusProxyAuthRequired {
		t.Fatalf("status %d, want 407", resp.StatusCode)
	}
	resp, _, _ = sendConnect(t, conn, "example.com:"+port, basic("run", h.token))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("retry on the same connection: status %d, want 200", resp.StatusCode)
	}
}

func TestConnectAcceptsTheTokenInEachForm(t *testing.T) {
	t.Parallel()
	h := newConnectHarness(t, nil)
	_, port := newTestCA(t, "example.com").tlsServer(t, http.NotFoundHandler())
	for name, auth := range map[string]string{
		"basic password":          basic("run", h.token),
		"basic user":              basic(h.token, ""),
		"basic user and password": basic(h.token, "x"),
		"basic raw":               "Basic " + h.token,
		"bearer":                  "Bearer " + h.token,
	} {
		if resp, _, _ := h.connect(t, "example.com:"+port, auth); resp.StatusCode != http.StatusOK {
			t.Errorf("%s: status %d, want 200", name, resp.StatusCode)
		}
	}
}

func TestConnectRefusesOtherMethodsAndBadTargets(t *testing.T) {
	t.Parallel()
	h := newConnectHarness(t, nil)
	conn, err := net.Dial("tcp", h.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_, _ = io.WriteString(conn, "GET http://example.com/ HTTP/1.1\r\nHost: example.com\r\nProxy-Authorization: "+basic("run", h.token)+"\r\n\r\n")
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("GET through the proxy: status %d, want 405", resp.StatusCode)
	}
	for _, target := range []string{"example.com", "example.com:0", "example.com:99999", ":443"} {
		if resp, _, _ := h.connect(t, target, basic("run", h.token)); resp.StatusCode != http.StatusBadRequest {
			t.Errorf("CONNECT %q: status %d, want 400", target, resp.StatusCode)
		}
	}
	if resp, _, _ := h.connect(t, "nowhere.example.com:443", basic("run", h.token)); resp.StatusCode != http.StatusBadGateway {
		t.Errorf("an unresolvable target: status %d, want 502", resp.StatusCode)
	}
}

func TestConnectTunnelsTLSAndAccountsBytesByRunAndSNI(t *testing.T) {
	t.Parallel()
	h := newConnectHarness(t, nil)
	ca := newTestCA(t, "example.com")
	download := bytes.Repeat([]byte("d"), 300<<10)
	upload := bytes.Repeat([]byte("u"), 200<<10)
	_, port := ca.tlsServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if !bytes.Equal(b, upload) {
			w.WriteHeader(400)
			return
		}
		_, _ = w.Write(download)
	}))
	c := h.client(ca, url.UserPassword("run", h.token))
	resp, err := c.Post("https://example.com:"+port+"/x", "application/octet-stream", bytes.NewReader(upload))
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || !bytes.Equal(got, download) {
		t.Fatalf("status %d, %d bytes: want 200 and the download", resp.StatusCode, len(got))
	}
	c.CloseIdleConnections()
	if !h.dns.wasAsked("example.com") {
		t.Error("the gateway did not resolve the target itself")
	}
	var row EgressRow
	eventually(t, "the egress row", func() bool {
		r, ok := h.store.bySNI("example.com")
		row = r
		return ok && r.BytesUp >= int64(len(upload)) && r.BytesDown >= int64(len(download))
	})
	if row.AccountID != 1 || row.RunID != testRunID || row.Host != "host-a" || row.Connections != 1 {
		t.Errorf("row %+v: want account 1, the run, host-a and one connection", row)
	}
	// The TLS overhead is small: bytes are counted once, not once per wrapper.
	if row.BytesUp > int64(len(upload))+64<<10 || row.BytesDown > int64(len(download))+64<<10 {
		t.Errorf("row %+v counts far more than was sent", row)
	}
}

// The SNI names the row, even when the CONNECT target is an address.
func TestConnectAccountsTheSNINotTheTarget(t *testing.T) {
	t.Parallel()
	h := newConnectHarness(t, nil)
	ca := newTestCA(t, "api.example.com")
	_, port := ca.tlsServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") }))
	resp, conn, br := h.connect(t, "127.0.0.1:"+port, basic("run", h.token))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	tc := tls.Client(&bufConn{Conn: conn, r: br}, &tls.Config{ServerName: "api.example.com", RootCAs: ca.pool})
	if err := tc.Handshake(); err != nil {
		t.Fatal(err)
	}
	_ = tc.Close()
	eventually(t, "the SNI's row", func() bool { _, ok := h.store.bySNI("api.example.com"); return ok })
	if _, ok := h.store.bySNI("127.0.0.1"); ok {
		t.Error("a row was named for the CONNECT address although the client sent an SNI")
	}
}

// bufConn reads what a bufio.Reader already holds before the conn.
type bufConn struct {
	net.Conn
	r *bufio.Reader
}

func (b *bufConn) Read(p []byte) (int, error) { return b.r.Read(p) }

// writeOnlyConn writes to the conn and reads nothing: a Read waits for quit, then ends.
type writeOnlyConn struct {
	net.Conn
	quit <-chan struct{}
}

func (w writeOnlyConn) Read([]byte) (int, error) { <-w.quit; return 0, io.EOF }

// A protocol where the server speaks first (an SSH or SMTP banner) still passes: the gateway does
// not wait for a TLS ClientHello that never comes, and names the row by the CONNECT host.
func TestConnectServerFirstProtocolPasses(t *testing.T) {
	t.Parallel()
	h := newConnectHarness(t, nil)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = c.Close() }()
		_, _ = io.WriteString(c, "SSH-2.0-test\r\n")
		line, _ := bufio.NewReader(c).ReadString('\n')
		_, _ = io.WriteString(c, "echo "+line)
	}()
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	resp, conn, br := h.connect(t, "banner.example.com:"+port, basic("run", h.token))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	banner, err := br.ReadString('\n')
	if err != nil || banner != "SSH-2.0-test\r\n" {
		t.Fatalf("banner %q, %v: the server's first bytes did not pass", banner, err)
	}
	_, _ = io.WriteString(conn, "hello\n")
	echo, err := br.ReadString('\n')
	if err != nil || echo != "echo hello\n" {
		t.Fatalf("echo %q, %v", echo, err)
	}
	_ = conn.Close()
	eventually(t, "the row by CONNECT host", func() bool {
		r, ok := h.store.bySNI("banner.example.com")
		return ok && r.BytesDown == int64(len(banner)+len(echo)) && r.BytesUp == int64(len("hello\n"))
	})
}

func TestConnectDenyList(t *testing.T) {
	t.Parallel()
	deny, err := ParseDenyList("blocked.example.com, *.evil.example.com ,198.51.100.0/24")
	if err != nil {
		t.Fatal(err)
	}
	h := newConnectHarness(t, func(p *ConnectProxy) { p.Deny = deny })
	h.dns.names["fronted.example.com"] = netip.MustParseAddr("198.51.100.7")
	for _, target := range []string{"blocked.example.com:443", "BLOCKED.example.com.:443", "a.blocked.example.com:443",
		"x.evil.example.com:443", "evil.example.com:443", "198.51.100.9:443", "fronted.example.com:443"} {
		if resp, _, _ := h.connect(t, target, basic("run", h.token)); resp.StatusCode != http.StatusForbidden {
			t.Errorf("CONNECT %s: status %d, want 403", target, resp.StatusCode)
		}
	}
	for _, host := range []string{"blocked.example.com", "a.blocked.example.com", "x.evil.example.com"} {
		if h.dns.wasAsked(host) {
			t.Errorf("the gateway resolved %s although its name is denied", host)
		}
	}

	// An allowed CONNECT whose ClientHello names a denied host is cut before a byte goes upstream.
	got := make(chan int, 1)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		b, _ := io.ReadAll(c)
		got <- len(b)
	}()
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	resp, conn, br := h.connect(t, "example.com:"+port, basic("run", h.token))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	tc := tls.Client(&bufConn{Conn: conn, r: br}, &tls.Config{ServerName: "blocked.example.com", InsecureSkipVerify: true})
	_ = tc.SetDeadline(time.Now().Add(5 * time.Second))
	if err := tc.Handshake(); err == nil {
		t.Fatal("handshake with a denied SNI succeeded")
	}
	if n := <-got; n != 0 {
		t.Errorf("the upstream got %d bytes of a denied SNI's ClientHello", n)
	}
}

func TestConnectRefusesPrivateDestinationsByDefault(t *testing.T) {
	t.Parallel()
	h := newConnectHarness(t, func(p *ConnectProxy) { p.AllowPrivate = false })
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	for _, target := range []string{"127.0.0.1:" + port, "example.com:" + port, "[::1]:" + port, "localhost:" + port} {
		if resp, _, _ := h.connect(t, target, basic("run", h.token)); resp.StatusCode != http.StatusForbidden {
			t.Errorf("CONNECT %s: status %d, want 403", target, resp.StatusCode)
		}
	}
	// Built from bytes: the repository's hygiene check keeps private addresses out of its text.
	private := []netip.Addr{netip.AddrFrom4([4]byte{10, 0, 0, 1}), netip.AddrFrom4([4]byte{172, 16, 0, 1}),
		netip.AddrFrom4([4]byte{192, 168, 0, 1}), netip.AddrFrom4([4]byte{100, 64, 0, 1}), netip.AddrFrom4([4]byte{100, 127, 255, 254}),
		netip.AddrFrom4([4]byte{169, 254, 169, 254})}
	for _, a := range []string{"0.0.0.0", "fe80::1", "fd7a::1", "::ffff:127.0.0.1"} {
		private = append(private, netip.MustParseAddr(a))
	}
	for _, a := range private {
		if !privateAddr(a) {
			t.Errorf("%s is not treated as private", a)
		}
	}
	for _, a := range []string{"192.0.2.1", "2001:db8::1", "8.8.8.8"} {
		if privateAddr(netip.MustParseAddr(a)) {
			t.Errorf("%s is treated as private", a)
		}
	}
}

func TestParseDenyListRejectsJunk(t *testing.T) {
	t.Parallel()
	for _, s := range []string{"a b", "http://x.example.com", "x.example.com:443", "198.51.100.0/99", "*", "*.", "x/y"} {
		if _, err := ParseDenyList(s); err == nil {
			t.Errorf("ParseDenyList(%q) accepted it", s)
		}
	}
	d, err := ParseDenyList("")
	if err != nil || !d.Empty() {
		t.Errorf("empty list: %v, %v", d, err)
	}
}

// interceptor stands in for T1.3's TLS interception: it answers the client itself.
type interceptor struct {
	mu   sync.Mutex
	seen []Tunnel
}

func (i *interceptor) ServeTunnel(_ context.Context, t *Tunnel, client, upstream net.Conn) error {
	i.mu.Lock()
	i.seen = append(i.seen, *t)
	i.mu.Unlock()
	_ = upstream.Close()
	_, err := io.WriteString(client, "intercepted\n")
	return err
}

func TestConnectRouteIsPluggable(t *testing.T) {
	t.Parallel()
	ic := &interceptor{}
	h := newConnectHarness(t, func(p *ConnectProxy) {
		p.Route = func(t *Tunnel) TunnelHandler {
			if t.SNI == "api.example.com" {
				return ic
			}
			return nil
		}
	})
	ca := newTestCA(t, "api.example.com", "example.com")
	_, port := ca.tlsServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "upstream") }))

	resp, conn, br := h.connect(t, "api.example.com:"+port, basic("run", h.token))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	// Only the ClientHello is sent: the interceptor answers in plain text. The handshake never
	// reads (writeOnlyConn): br, which the test reads below, is not safe to share.
	quit := make(chan struct{})
	defer close(quit)
	go func() {
		tc := tls.Client(writeOnlyConn{Conn: conn, quit: quit}, &tls.Config{ServerName: "api.example.com"})
		_ = tc.Handshake()
	}()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	line, err := br.ReadString('\n')
	if err != nil || line != "intercepted\n" {
		t.Fatalf("read %q, %v: want the interceptor's answer", line, err)
	}
	ic.mu.Lock()
	seen := ic.seen
	ic.mu.Unlock()
	if len(seen) != 1 || seen[0].Grant.RunID != testRunID || seen[0].CallerHost != "host-a" || seen[0].TargetHost != "api.example.com" ||
		seen[0].Port != port || seen[0].SNI != "api.example.com" {
		t.Errorf("the interceptor saw %+v", seen)
	}

	// Any other SNI stays opaque.
	c := h.client(ca, url.UserPassword("run", h.token))
	r, err := c.Get("https://example.com:" + port + "/")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(r.Body)
	_ = r.Body.Close()
	if string(b) != "upstream" {
		t.Errorf("opaque tunnel answered %q", b)
	}
}

func proxyV1(src string) string {
	return "PROXY TCP4 " + src + " 192.0.2.1 40000 3128\r\n"
}

func proxyV2(src netip.Addr) []byte {
	b := []byte("\r\n\r\n\x00\r\nQUIT\n")
	b = append(b, 0x21, 0x11)
	b = binary.BigEndian.AppendUint16(b, 12)
	s := src.As4()
	b = append(b, s[:]...)
	b = append(b, 192, 0, 2, 1)
	b = binary.BigEndian.AppendUint16(b, 40000)
	b = binary.BigEndian.AppendUint16(b, 3128)
	return b
}

// Behind `tailscale serve --tcp --proxy-protocol`, connections come from loopback and carry the
// tailnet caller in a PROXY protocol header.
func TestConnectTakesTheCallerFromTheProxyProtocolOnLoopback(t *testing.T) {
	t.Parallel()
	h := newConnectHarness(t, func(p *ConnectProxy) { p.TrustProxyProtocolFromLoopback = true })
	_, port := newTestCA(t, "example.com").tlsServer(t, http.NotFoundHandler())
	for name, header := range map[string][]byte{
		"v1": []byte(proxyV1("192.0.2.7")),
		"v2": proxyV2(netip.MustParseAddr("192.0.2.8")),
	} {
		conn, err := net.Dial("tcp", h.addr)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = conn.Write(header)
		if resp, _, _ := sendConnect(t, conn, "example.com:"+port, basic("run", h.token)); resp.StatusCode != http.StatusOK {
			t.Errorf("%s: status %d", name, resp.StatusCode)
		}
		_ = conn.Close()
	}
	h.whois.mu.Lock()
	seen := append([]netip.Addr(nil), h.whois.seen...)
	h.whois.mu.Unlock()
	want := map[netip.Addr]bool{netip.MustParseAddr("192.0.2.7"): true, netip.MustParseAddr("192.0.2.8"): true}
	for _, ip := range seen {
		if !want[ip] {
			t.Errorf("WhoIs asked about %v, want only the PROXY header's sources", ip)
		}
	}
	if len(seen) != 2 {
		t.Errorf("WhoIs asked %d times, want 2", len(seen))
	}

	// From loopback with no header, the caller is unknown: refused, never taken as loopback.
	conn, err := net.Dial("tcp", h.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_, _ = io.WriteString(conn, "CONNECT example.com:"+port+" HTTP/1.1\r\nProxy-Authorization: "+basic("run", h.token)+"\r\n\r\n")
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if resp, err := http.ReadResponse(bufio.NewReader(conn), nil); err == nil && resp.StatusCode == http.StatusOK {
		t.Error("a loopback connection with no PROXY header was let through")
	}
}

// A drain that starts the moment the client has its 200 treats the tunnel as a tunnel, not as a
// connection still waiting for its CONNECT: it is not cut. The 200 went out before the conn was
// marked a tunnel, so a drain right after it cut the tunnel now and then
// (TestServeRunsTheConnectProxyAndDrainsIt in CI).
func TestConnectDrainRightAfterThe200KeepsTheTunnel(t *testing.T) {
	t.Parallel()
	up, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = up.Close() }()
	go func() {
		c, err := up.Accept()
		if err != nil {
			return
		}
		defer func() { _ = c.Close() }()
		_, _ = io.Copy(c, c) // echo
	}()
	var p *ConnectProxy
	h := newConnectHarness(t, func(cp *ConnectProxy) { p = cp })
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	// The drain's first sweep runs as the 200 is written, before the client can read it.
	hooked := &writeHookListener{Listener: ln, after: func(b []byte) {
		if bytes.Contains(b, []byte(" 200 ")) {
			p.mu.Lock()
			p.draining = true
			p.mu.Unlock()
			p.sweep()
		}
	}}
	go func() { _ = p.Serve(hooked) }()
	h.addr = ln.Addr().String()

	_, port, _ := net.SplitHostPort(up.Addr().String())
	resp, conn, br := h.connect(t, "example.com:"+port, basic("run", h.token))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT: %d", resp.StatusCode)
	}
	if _, err := io.WriteString(conn, "ping\n"); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if line, err := br.ReadString('\n'); line != "ping\n" {
		t.Fatalf("through the tunnel after a drain began: %q, %v: the drain cut it", line, err)
	}
	_ = conn.Close()
}

// writeHookListener's conns call after with what each Write wrote, once it is written.
type writeHookListener struct {
	net.Listener
	after func([]byte)
}

func (l *writeHookListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &writeHookConn{Conn: c, after: l.after}, nil
}

type writeHookConn struct {
	net.Conn
	after func([]byte)
}

func (c *writeHookConn) Write(b []byte) (int, error) {
	n, err := c.Conn.Write(b)
	c.after(b[:n])
	return n, err
}

func TestConnectShutdownClosesIdleTunnelsAndWaitsForBusyOnes(t *testing.T) {
	t.Parallel()
	h := &connectHarness{dns: newFakeDNS("example.com"), whois: &fakeWhoIs{host: "host-a"}, logs: &lockedBuffer{}, token: newGatewayToken(t)}
	h.verifier = &fakeVerifier{grants: map[string]gatewayauth.Grant{h.token: {AccountID: 1, Host: "host-a"}}}
	p := &ConnectProxy{Verifier: h.verifier, WhoIs: h.whois, Resolve: h.dns.resolve, AllowPrivate: true, DrainIdle: time.Minute,
		Logf: h.logs.logf}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	h.addr = ln.Addr().String()
	served := make(chan error, 1)
	go func() { served <- p.Serve(ln) }()

	up, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = up.Close() }()
	accepted := make(chan net.Conn, 1)
	go func() {
		if c, err := up.Accept(); err == nil {
			accepted <- c
		}
	}()
	_, port, _ := net.SplitHostPort(up.Addr().String())
	_, busy, busyR := h.connect(t, "example.com:"+port, basic("run", h.token))
	_, idle, _ := h.connect(t, "example.com:"+strconv.Itoa(mustListenIdle(t)), basic("run", h.token))
	busyUp := <-accepted
	defer func() { _ = busyUp.Close() }()

	// Both tunnels have been quiet for an hour, well past DrainIdle; then one carries a byte. No pause
	// of the machine, short of DrainIdle's minute, makes the busy one look idle.
	quiet := func(client net.Conn) {
		p.mu.Lock()
		defer p.mu.Unlock()
		for c := range p.conns {
			if c.conn.RemoteAddr().String() == client.LocalAddr().String() {
				c.last.Store(time.Now().Add(-time.Hour).UnixNano())
			}
		}
	}
	send := func() {
		t.Helper()
		if _, err := busyUp.Write([]byte("x")); err != nil {
			t.Fatalf("the busy tunnel's upstream: %v", err)
		}
		if _, err := busyR.ReadByte(); err != nil {
			t.Fatalf("the busy tunnel was cut: %v", err)
		}
	}
	_ = busy.SetReadDeadline(time.Now().Add(30 * time.Second))
	quiet(busy)
	send()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	stopped := make(chan error, 1)
	go func() { stopped <- p.Shutdown(ctx) }()
	for {
		quiet(idle) // again each time: the proxy may still be noting the CONNECT it answered
		_ = idle.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
		_, err := idle.Read(make([]byte, 1))
		if errors.Is(err, io.EOF) {
			break // closed by the drain
		}
		if !errors.Is(err, os.ErrDeadlineExceeded) || ctx.Err() != nil {
			t.Fatalf("idle tunnel read: %v, want EOF: closed by the drain", err)
		}
	}
	for range 9 {
		send()
	}
	select {
	case err := <-stopped:
		t.Fatalf("Shutdown returned (%v) while the busy tunnel was still sending", err)
	default:
	}
	_ = busyUp.Close()
	if rest, err := io.ReadAll(busyR); err != nil || len(rest) != 0 {
		t.Errorf("the busy tunnel ended with %q, %v, want a clean end", rest, err)
	}
	_ = busy.Close()
	if err := <-stopped; err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if err := <-served; err != nil {
		t.Errorf("Serve: %v", err)
	}
	if _, err := net.DialTimeout("tcp", h.addr, time.Second); err == nil {
		t.Error("the proxy still accepts after Shutdown")
	}
}

// mustListenIdle is a TCP server that accepts and then says nothing.
func mustListenIdle(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { _ = c.Close() })
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port
}

func TestConnectCutsATunnelIdlePastTheIdleTimeout(t *testing.T) {
	t.Parallel()
	h := newConnectHarness(t, func(p *ConnectProxy) { p.IdleTimeout = 300 * time.Millisecond })
	resp, conn, _ := h.connect(t, "example.com:"+strconv.Itoa(mustListenIdle(t)), basic("run", h.token))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Errorf("read: %v, want EOF once the tunnel idles past the timeout", err)
	}
}
