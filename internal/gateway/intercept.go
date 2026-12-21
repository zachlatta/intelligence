package gateway

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/zachlatta/intelligence/internal/gatewayauth"
)

// Leaf certificates the CA mints last leafLifetime (never past the CA's own end), and are minted
// again once less than leafRenew of it is left.
const (
	leafLifetime = 24 * time.Hour
	leafRenew    = time.Hour
)

// CA is the gateway's interception CA (INTELLIGENCE_GATEWAY_CA): it mints a leaf certificate for
// each intercepted host, cached in memory. Only V2 containers trust it. Its key is read from its
// file and kept in memory: nothing here writes it, or a leaf's key, anywhere.
type CA struct {
	cert *x509.Certificate
	key  crypto.Signer
	// Now is the clock leaves are minted by; nil is time.Now.
	Now func() time.Time

	leafKey *ecdsa.PrivateKey // one key for every leaf, made when the CA is loaded
	mu      sync.Mutex
	leaves  map[string]*tls.Certificate
}

// String never shows the key, so a logged or printed CA is safe.
func (c *CA) String() string   { return "gateway CA " + c.cert.Subject.CommonName }
func (c *CA) GoString() string { return c.String() }

// LoadCA reads the CA's certificate and private key (PEM: a CERTIFICATE block, and a PRIVATE
// KEY, EC PRIVATE KEY or RSA PRIVATE KEY block) from one file. The certificate must be a CA's and
// the key must be its own. Errors name the path, never the file's contents.
func LoadCA(path string) (*CA, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("gateway CA %s: %w", path, errors.Unwrap(err))
	}
	var cert *x509.Certificate
	var key crypto.Signer
	for rest := raw; ; {
		var b *pem.Block
		b, rest = pem.Decode(rest)
		if b == nil {
			break
		}
		switch b.Type {
		case "CERTIFICATE":
			if cert != nil {
				continue // the CA's own certificate comes first; any after it is a chain
			}
			if cert, err = x509.ParseCertificate(b.Bytes); err != nil {
				return nil, fmt.Errorf("gateway CA %s: its certificate does not parse", path)
			}
		case "PRIVATE KEY", "EC PRIVATE KEY", "RSA PRIVATE KEY":
			if key != nil {
				return nil, fmt.Errorf("gateway CA %s: more than one private key", path)
			}
			if key = parseKey(b); key == nil {
				return nil, fmt.Errorf("gateway CA %s: its private key does not parse", path)
			}
		}
	}
	switch {
	case cert == nil:
		return nil, fmt.Errorf("gateway CA %s: no CERTIFICATE block", path)
	case key == nil:
		return nil, fmt.Errorf("gateway CA %s: no private key block", path)
	case !cert.IsCA || !cert.BasicConstraintsValid || (cert.KeyUsage != 0 && cert.KeyUsage&x509.KeyUsageCertSign == 0):
		return nil, fmt.Errorf("gateway CA %s: the certificate is not a CA's", path)
	}
	if pub, ok := key.Public().(interface{ Equal(crypto.PublicKey) bool }); !ok || !pub.Equal(cert.PublicKey) {
		return nil, fmt.Errorf("gateway CA %s: the private key is not the certificate's", path)
	}
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	return &CA{cert: cert, key: key, leafKey: leafKey, leaves: map[string]*tls.Certificate{}}, nil
}

func parseKey(b *pem.Block) crypto.Signer {
	var k any
	var err error
	switch b.Type {
	case "PRIVATE KEY":
		k, err = x509.ParsePKCS8PrivateKey(b.Bytes)
	case "EC PRIVATE KEY":
		k, err = x509.ParseECPrivateKey(b.Bytes)
	case "RSA PRIVATE KEY":
		k, err = x509.ParsePKCS1PrivateKey(b.Bytes)
	}
	if err != nil {
		return nil
	}
	s, _ := k.(crypto.Signer)
	return s
}

func (c *CA) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// Leaf is host's certificate, signed by the CA: from the cache, or minted when there is none or
// it ends within leafRenew.
func (c *CA) Leaf(host string) (*tls.Certificate, error) {
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if l, ok := c.leaves[host]; ok && now.Before(l.Leaf.NotAfter.Add(-leafRenew)) {
		return l, nil
	}
	notAfter := now.Add(leafLifetime)
	if notAfter.After(c.cert.NotAfter) {
		notAfter = c.cert.NotAfter
	}
	if !now.Before(notAfter) {
		return nil, errors.New("gateway CA has expired")
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: host},
		DNSNames:     []string{host},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, c.cert, &c.leafKey.PublicKey, c.key)
	if err != nil {
		return nil, err
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	l := &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: c.leafKey, Leaf: leaf}
	c.leaves[host] = l
	return l, nil
}

// Intercept is the CONNECT proxy's TLS interception (mode C), for antigravity's hard-coded hosts
// only (googleInterceptHosts): set ConnectProxy.Local to its Local. agy's Cloud Code traffic takes
// the /google route (mode A); this serves what does not follow CLOUD_CODE_URL.
//
// A CONNECT is intercepted only when its target is one of those hosts by name, on port 443, and
// the run's token allows antigravity; everything else is untouched (dialed and tunnelled, so the
// client sees the real certificate). An intercepted tunnel never dials its target: the gateway
// answers the client's TLS with a leaf from CA for the host (a ClientHello naming another server
// is cut), then serves each request: the host's allowed paths go to the host over a new verified
// TLS connection with the login's bearer (Proxy's policy, injection, streaming and records), the
// gateway's own answers (agy's token refresh) are made here, and everything else is 403.
type Intercept struct {
	CA *CA
	// Proxy serves intercepted requests: its Verifier checks the run token again on every one (nil
	// refuses them all), and its Router (else Logins), Budgets, Recorder, Transport and Logf serve
	// them: the gateway gives it the provider routes' own (interceptedProxy).
	Proxy *Proxy

	hostsOnce sync.Once
	hosts     map[string]*interceptHost
}

// Local is ConnectProxy.Local: the handler for an intercepted tunnel, or nil.
func (i *Intercept) Local(t *Tunnel) TunnelHandler {
	i.hostsOnce.Do(func() { i.hosts = googleInterceptHosts() })
	h, ok := i.hosts[t.TargetHost]
	if !ok || t.Port != "443" || !t.Grant.AllowsProvider(antigravity) {
		return nil
	}
	return &interceptTunnel{i: i, host: h}
}

type interceptTunnel struct {
	i    *Intercept
	host *interceptHost
}

var errSNIMismatch = errors.New("the ClientHello names another server")

func (it *interceptTunnel) ServeTunnel(ctx context.Context, t *Tunnel, client, _ net.Conn) error {
	p := it.i.Proxy
	if t.SNI != t.TargetHost {
		p.logf("gateway: CONNECT %s host=%q cut: its ClientHello names %q", t.TargetHost, t.CallerHost, t.SNI)
		return errSNIMismatch
	}
	tc := tls.Server(client, &tls.Config{
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return it.i.CA.Leaf(t.TargetHost) },
		NextProtos:     []string{"http/1.1"},
		MinVersion:     tls.VersionTLS12,
	})
	ln := &oneConnListener{conn: tc, closed: make(chan struct{}), done: make(chan struct{})}
	srv := &http.Server{
		Handler:           http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { it.serve(w, r, t) }),
		ReadHeaderTimeout: connectHeaderTimeout,
		ErrorLog:          log.New(io.Discard, "", 0), // a client that hangs up mid-handshake is not news
		BaseContext:       func(net.Listener) context.Context { return ctx },
		ConnState: func(_ net.Conn, s http.ConnState) {
			if s == http.StateClosed || s == http.StateHijacked {
				ln.finish()
			}
		},
	}
	go func() { _ = srv.Serve(ln) }()
	select {
	case <-ln.done:
	case <-ctx.Done():
	}
	return srv.Close()
}

// serve answers one request on an intercepted tunnel. A tunnel is kept alive across requests, so
// each one checks the run token again, as the provider routes do: once it is revoked or expires
// (or no longer allows antigravity), the tunnel gets refusals, never the login's bearer or a
// synthetic token. Without a Verifier it fails closed.
func (it *interceptTunnel) serve(w http.ResponseWriter, r *http.Request, t *Tunnel) {
	p := it.i.Proxy
	start := p.now()
	rest := r.URL.EscapedPath()
	recPath := t.TargetHost + rest
	rec := Record{AccountID: t.Grant.AccountID, RunID: t.Grant.RunID, BotID: t.Grant.BotID, BotTurnID: t.Grant.BotTurnID,
		RoutineID: t.Grant.RoutineID, CredentialID: t.Grant.CredentialID, Host: t.CallerHost,
		Provider: antigravity, Path: recPath, StartedAt: start}
	refuse := func(status int, typ, msg string) {
		w.Header().Set("Content-Type", "application/json")
		if status == http.StatusServiceUnavailable {
			w.Header().Set("Retry-After", "60")
		}
		w.WriteHeader(status)
		_, _ = w.Write(googleError(typ, msg))
		rec.Status, rec.ErrorType = status, typ
		p.finish(&rec, start)
	}
	grant, status, typ, msg := it.verify(r, t)
	if status != 0 {
		refuse(status, typ, msg)
		return
	}
	rec.AccountID, rec.RunID, rec.BotID, rec.BotTurnID, rec.RoutineID, rec.CredentialID =
		grant.AccountID, grant.RunID, grant.BotID, grant.BotTurnID, grant.RoutineID, grant.CredentialID
	if answer := it.host.answers[r.Method+" "+rest]; answer != nil {
		fresh := *t
		fresh.Grant = grant
		sw := &statusWriter{ResponseWriter: w}
		answer(sw, r, &fresh, start)
		rec.Status = sw.status
		p.finish(&rec, start)
		return
	}
	if it.host.prov == nil || !it.host.prov.allows(r.Method, rest) {
		refuse(http.StatusForbidden, errForbidden, "the gateway does not forward "+r.Method+" "+rest+" to "+t.TargetHost)
		return
	}
	p.serveGranted(w, r, it.host.prov, rest, recPath, grant, t.CallerHost, start)
}

// verify checks the tunnel's run token again, from the host that opened it. A refusal comes back
// as its status, error type and message; the grant only when status is 0.
func (it *interceptTunnel) verify(r *http.Request, t *Tunnel) (grant gatewayauth.Grant, status int, typ, msg string) {
	p := it.i.Proxy
	if p.Verifier == nil {
		return grant, http.StatusServiceUnavailable, errUnavailable, "the gateway cannot check tokens right now"
	}
	grant, err := p.Verifier.Verify(r.Context(), t.token, t.CallerHost)
	if err != nil {
		for known, m := range refusals {
			if errors.Is(err, known) {
				p.logf("gateway: CONNECT %s host=%q refused 401: %s", t.TargetHost, t.CallerHost, m)
				return grant, http.StatusUnauthorized, errUnauthorized, m
			}
		}
		p.logf("gateway: verify: %v", err)
		return grant, http.StatusServiceUnavailable, errUnavailable, "the gateway cannot check tokens right now"
	}
	if !grant.AllowsProvider(antigravity) {
		return grant, http.StatusForbidden, errForbidden, "this gateway token does not allow " + antigravity
	}
	return grant, 0, "", ""
}

// statusWriter remembers the status a handler wrote.
type statusWriter struct {
	http.ResponseWriter
	status int
}

func (s *statusWriter) WriteHeader(code int) {
	if s.status == 0 {
		s.status = code
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusWriter) Write(b []byte) (int, error) {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	return s.ResponseWriter.Write(b)
}

// oneConnListener hands an http.Server one connection, then waits until it is closed.
type oneConnListener struct {
	mu       sync.Mutex
	conn     net.Conn
	closed   chan struct{} // Close was called
	done     chan struct{} // the connection is over
	once     sync.Once
	doneOnce sync.Once
}

func (l *oneConnListener) Accept() (net.Conn, error) {
	l.mu.Lock()
	c := l.conn
	l.conn = nil
	l.mu.Unlock()
	if c != nil {
		return c, nil
	}
	<-l.closed
	return nil, net.ErrClosed
}

func (l *oneConnListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *oneConnListener) finish() { l.doneOnce.Do(func() { close(l.done) }) }

func (l *oneConnListener) Addr() net.Addr { return &net.TCPAddr{} }
