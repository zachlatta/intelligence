package agylease

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/zachlatta/intelligence/internal/devboxsecrets"
)

const (
	dialTimeout = 30 * time.Second
	// tokenWait is how long a refresh waits for the host's next sync (every minute) when the token
	// it holds is about to end, and minLeft what counts as that.
	tokenWait = 30 * time.Second
	minLeft   = 30 * time.Second
)

// tokenSource is the access token leased now and its end; errNoLease once there is none.
type tokenSource func() (token string, expires time.Time, err error)

// relay is one agy's HTTPS proxy, on loopback and behind a password of its own. It tunnels every
// CONNECT as it is but the one to oauthHost, whose TLS it ends itself to answer agy's refresh. Its
// CA is made for this one agy, may vouch for that host alone, and its key never leaves memory.
type relay struct {
	token    tokenSource
	upstream *url.URL
	password string
	ln       net.Listener
	ca, leaf tls.Certificate

	mu     sync.Mutex
	conns  map[net.Conn]bool
	closed bool
}

func startRelay(token tokenSource, upstream *url.URL) (*relay, error) {
	r := &relay{token: token, upstream: upstream, conns: map[net.Conn]bool{}}
	var pw [16]byte
	if _, err := rand.Read(pw[:]); err != nil {
		return nil, err
	}
	r.password = hex.EncodeToString(pw[:])
	var err error
	if r.ca, r.leaf, err = mintCA(time.Now()); err != nil {
		return nil, err
	}
	if r.ln, err = net.Listen("tcp", "127.0.0.1:0"); err != nil {
		return nil, err
	}
	go func() {
		for {
			c, err := r.ln.Accept()
			if err != nil {
				return
			}
			go r.serve(c)
		}
	}()
	return r, nil
}

// URL is the relay as a proxy variable holds it, password included.
func (r *relay) URL() string {
	return (&url.URL{Scheme: "http", User: url.UserPassword("agy", r.password), Host: r.ln.Addr().String()}).String()
}

func (r *relay) CAPEM() []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: r.ca.Certificate[0]})
}

func (r *relay) Close() {
	_ = r.ln.Close()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	for c := range r.conns {
		_ = c.Close()
	}
}

// track has Close end c too; it is false, with c closed, if Close has already run.
func (r *relay) track(c net.Conn) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		_ = c.Close()
		return false
	}
	r.conns[c] = true
	return true
}

func (r *relay) drop(c net.Conn) {
	_ = c.Close()
	r.mu.Lock()
	delete(r.conns, c)
	r.mu.Unlock()
}

func (r *relay) serve(c net.Conn) {
	if !r.track(c) {
		return
	}
	defer r.drop(c)
	_ = c.SetReadDeadline(time.Now().Add(dialTimeout))
	br := bufio.NewReader(c)
	req, err := http.ReadRequest(br)
	if err != nil {
		return
	}
	_ = c.SetReadDeadline(time.Time{})
	refuse := func(status int) {
		h := http.Header{"Connection": {"close"}}
		if status == http.StatusProxyAuthRequired {
			h.Set("Proxy-Authenticate", `Basic realm="intelligence"`)
		}
		_ = (&http.Response{StatusCode: status, ProtoMajor: 1, ProtoMinor: 1, Header: h, ContentLength: 0}).Write(c)
	}
	if !same(req.Header.Get("Proxy-Authorization"), "Basic "+base64.StdEncoding.EncodeToString([]byte("agy:"+r.password))) {
		refuse(http.StatusProxyAuthRequired)
		return
	}
	if req.Method != http.MethodConnect {
		refuse(http.StatusMethodNotAllowed) // plain http:// goes to HTTP_PROXY, not here
		return
	}
	if strings.EqualFold(req.Host, oauthHost+":443") {
		if _, err := io.WriteString(c, "HTTP/1.1 200 OK\r\n\r\n"); err == nil {
			r.answer(buffered{c, br})
		}
		return
	}
	out, status := r.dial(req.Host)
	if out == nil {
		refuse(status)
		return
	}
	if !r.track(out) {
		return
	}
	defer r.drop(out)
	if _, err := io.WriteString(c, "HTTP/1.1 200 OK\r\n\r\n"); err != nil {
		return
	}
	var wg sync.WaitGroup
	for _, way := range [][2]net.Conn{{out, buffered{c, br}}, {buffered{c, br}, out}} {
		wg.Go(func() {
			_, _ = io.Copy(way[0], way[1])
			if w, ok := way[0].(interface{ CloseWrite() error }); ok {
				_ = w.CloseWrite() // the other way may still be sending
			}
		})
	}
	wg.Wait()
}

// buffered is a connection some of whose bytes br has already read.
type buffered struct {
	net.Conn
	br *bufio.Reader
}

func (b buffered) Read(p []byte) (int, error) { return b.br.Read(p) }

func (b buffered) CloseWrite() error {
	if w, ok := b.Conn.(interface{ CloseWrite() error }); ok {
		return w.CloseWrite()
	}
	return b.Conn.Close()
}

// dial connects to target, through the upstream proxy if there is one. On failure the connection is
// nil and status is what to tell the client: the upstream proxy's own, or 502.
func (r *relay) dial(target string) (conn net.Conn, status int) {
	d := net.Dialer{Timeout: dialTimeout}
	addr := target
	if r.upstream != nil {
		addr = r.upstream.Host
		if r.upstream.Port() == "" {
			addr = net.JoinHostPort(r.upstream.Hostname(), "80")
		}
	}
	c, err := d.Dial("tcp", addr)
	if err != nil {
		return nil, http.StatusBadGateway
	}
	if r.upstream == nil {
		return c, http.StatusOK
	}
	req := &http.Request{Method: http.MethodConnect, URL: &url.URL{Opaque: target}, Host: target, Header: http.Header{}}
	if u := r.upstream.User; u != nil {
		pw, _ := u.Password()
		req.Header.Set("Proxy-Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(u.Username()+":"+pw)))
	}
	_ = c.SetDeadline(time.Now().Add(dialTimeout))
	br := bufio.NewReader(c)
	if err := req.Write(c); err == nil {
		var res *http.Response
		if res, err = http.ReadResponse(br, req); err == nil && res.StatusCode == http.StatusOK {
			_ = c.SetDeadline(time.Time{})
			return buffered{c, br}, http.StatusOK
		} else if err == nil {
			status = res.StatusCode
		}
	}
	_ = c.Close()
	if status < 400 {
		status = http.StatusBadGateway
	}
	return nil, status
}

// answer is oauthHost for one connection: agy's refresh, and nothing else.
func (r *relay) answer(c net.Conn) {
	tc := tls.Server(c, &tls.Config{Certificates: []tls.Certificate{r.leaf}, MinVersion: tls.VersionTLS12, NextProtos: []string{"http/1.1"}})
	defer tc.Close()
	br := bufio.NewReader(tc)
	for {
		_ = tc.SetReadDeadline(time.Now().Add(2 * time.Minute))
		req, err := http.ReadRequest(br)
		if err != nil {
			return
		}
		body, err := io.ReadAll(io.LimitReader(req.Body, 64<<10))
		if err != nil {
			return
		}
		status, v := r.refresh(req, body)
		b, _ := json.Marshal(v)
		res := http.Response{StatusCode: status, ProtoMajor: 1, ProtoMinor: 1, ContentLength: int64(len(b)), Body: io.NopCloser(strings.NewReader(string(b))),
			Header: http.Header{"Content-Type": {"application/json"}, "Cache-Control": {"no-store"}}}
		_ = tc.SetWriteDeadline(time.Now().Add(dialTimeout))
		if res.Write(tc) != nil || req.Close || req.ContentLength > 64<<10 {
			return
		}
	}
}

func (r *relay) refresh(req *http.Request, body []byte) (int, any) {
	type oauthError struct {
		Error string `json:"error"`
		Why   string `json:"error_description"`
	}
	form, err := url.ParseQuery(string(body))
	if err != nil || req.Method != http.MethodPost || req.URL.Path != "/token" || form.Get("grant_type") != "refresh_token" ||
		!same(form.Get("refresh_token"), devboxsecrets.AgyPlaceholder) {
		return http.StatusForbidden, oauthError{"access_denied", "only this agent's own token refresh is answered here"}
	}
	ctx, cancel := context.WithTimeout(context.Background(), tokenWait)
	defer cancel()
	for {
		token, expires, err := r.token()
		if errors.Is(err, errNoLease) {
			return http.StatusBadRequest, oauthError{"invalid_grant", errNoLease.Error()}
		}
		if left := time.Until(expires); err == nil && left > minLeft {
			return http.StatusOK, map[string]any{"access_token": token, "token_type": "Bearer", "expires_in": int64(left / time.Second)}
		}
		select {
		case <-ctx.Done():
			return http.StatusServiceUnavailable, oauthError{"temporarily_unavailable", "the leased token has ended and the next has not come yet"}
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func mintCA(now time.Time) (ca, leaf tls.Certificate, err error) {
	mint := func(tmpl, parent *x509.Certificate, parentKey *ecdsa.PrivateKey) (tls.Certificate, *ecdsa.PrivateKey, error) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return tls.Certificate{}, nil, err
		}
		if tmpl.SerialNumber, err = rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127)); err != nil {
			return tls.Certificate{}, nil, err
		}
		if parent == nil {
			parent, parentKey = tmpl, key
		}
		tmpl.NotBefore, tmpl.NotAfter = now.Add(-time.Hour), now.AddDate(1, 0, 0)
		der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, &key.PublicKey, parentKey)
		return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, key, err
	}
	caTmpl := &x509.Certificate{Subject: pkix.Name{CommonName: "Intelligence leased login " + strconv.FormatInt(now.Unix(), 36)},
		IsCA: true, BasicConstraintsValid: true, MaxPathLenZero: true, KeyUsage: x509.KeyUsageCertSign,
		PermittedDNSDomainsCritical: true, PermittedDNSDomains: []string{oauthHost}}
	ca, caKey, err := mint(caTmpl, nil, nil)
	if err != nil {
		return ca, leaf, err
	}
	leaf, _, err = mint(&x509.Certificate{Subject: pkix.Name{CommonName: oauthHost}, DNSNames: []string{oauthHost},
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}, caTmpl, caKey)
	return ca, leaf, err
}
