package gateway

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/big"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/gatewayauth"
)

// gatewayCA is a throwaway interception CA written as INTELLIGENCE_GATEWAY_CA holds it: the
// certificate and its key, PEM, in one file.
type gatewayCA struct {
	path   string
	pool   *x509.CertPool
	cert   *x509.Certificate
	keyDER []byte
	keyPEM []byte
}

func newGatewayCA(t *testing.T, dir string) *gatewayCA {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(7), Subject: pkix.Name{CommonName: "gateway interception test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(30 * 24 * time.Hour), IsCA: true,
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	c := &gatewayCA{path: filepath.Join(dir, "gateway-ca.pem"), pool: x509.NewCertPool(), cert: cert, keyDER: keyDER,
		keyPEM: pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})}
	c.pool.AddCert(cert)
	file := append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), c.keyPEM...)
	if err := os.WriteFile(c.path, file, 0o600); err != nil {
		t.Fatal(err)
	}
	return c
}

// googleUpstream stands in for Google's hard-coded hosts: one TLS server, under the upstream test
// CA, that every intercepted host's connection is dialed to. It counts dials per host.
type googleUpstream struct {
	mu    sync.Mutex
	dials map[string]int
	seen  []interceptSeen
	addr  string
}

type interceptSeen struct {
	host, method, uri string
	header            http.Header
	body              []byte
}

func (g *googleUpstream) dialed(host string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.dials[host]
}

func (g *googleUpstream) requests() []interceptSeen {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]interceptSeen(nil), g.seen...)
}

type interceptHarness struct {
	*connectHarness
	ca       *gatewayCA
	upCA     *testCA
	up       *googleUpstream
	rec      *memRecorder
	access   string
	expires  time.Time
	intercep *Intercept
	plogs    *lockedBuffer // the intercepted requests' log
	refusal  *refusingVerifier
	// answer, if set, answers upstream requests instead of the default echo (after they are seen).
	answer atomic.Pointer[http.HandlerFunc]
}

// refusingVerifier is the CONNECT proxy's verifier, until refuse makes every check fail with err:
// a run token revoked or expired while a tunnel is open.
type refusingVerifier struct {
	TokenVerifier
	err   atomic.Pointer[error]
	grant atomic.Pointer[gatewayauth.Grant] // set: every check returns it instead
}

func (r *refusingVerifier) refuse(err error)            { r.err.Store(&err) }
func (r *refusingVerifier) regrant(g gatewayauth.Grant) { r.grant.Store(&g) }

func (r *refusingVerifier) Verify(ctx context.Context, tok, host string) (gatewayauth.Grant, error) {
	if e := r.err.Load(); e != nil {
		return gatewayauth.Grant{}, *e
	}
	if g := r.grant.Load(); g != nil {
		return *g, nil
	}
	return r.TokenVerifier.Verify(ctx, tok, host)
}

var googleHostNames = []string{"www.googleapis.com", "aicode.googleapis.com", "play.googleapis.com", "oauth2.googleapis.com", "example.com"}

func newInterceptHarness(t *testing.T, recorder RequestRecorder, mod func(*Intercept)) *interceptHarness {
	t.Helper()
	ih := &interceptHarness{ca: newGatewayCA(t, t.TempDir()), upCA: newTestCA(t, googleHostNames...), up: &googleUpstream{dials: map[string]int{}},
		rec: &memRecorder{}, access: newAccessToken(t), expires: time.Now().Add(2 * time.Hour).Truncate(time.Second)}
	if recorder == nil {
		recorder = ih.rec
	}
	_, port := ih.upCA.tlsServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		ih.up.mu.Lock()
		ih.up.seen = append(ih.up.seen, interceptSeen{r.Host, r.Method, r.URL.RequestURI(), r.Header.Clone(), b})
		ih.up.mu.Unlock()
		if a := ih.answer.Load(); a != nil {
			(*a)(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Set-Cookie", "NID=1; Domain=.googleapis.com")
		_, _ = io.WriteString(w, `{"from":"`+r.Host+`"}`)
	}))
	ih.up.addr = net.JoinHostPort("127.0.0.1", port)
	ca, err := LoadCA(ih.ca.path)
	if err != nil {
		t.Fatal(err)
	}
	var logs *lockedBuffer
	ih.connectHarness = newConnectHarness(t, func(p *ConnectProxy) {
		logs = &lockedBuffer{}
		ih.refusal = &refusingVerifier{TokenVerifier: p.Verifier}
		ih.intercep = &Intercept{
			CA: ca,
			Proxy: &Proxy{
				Verifier: ih.refusal,
				Logins:   &fakeLogins{up: Upstream{LoginID: "00000000-0000-4000-8000-0000000000a1", AccessToken: ih.access}},
				Recorder: recorder,
				Transport: &http.Transport{
					DisableCompression: true,
					TLSClientConfig:    &tls.Config{RootCAs: ih.upCA.pool},
					DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
						host, _, _ := net.SplitHostPort(addr)
						ih.up.mu.Lock()
						ih.up.dials[host]++
						ih.up.mu.Unlock()
						var d net.Dialer
						return d.DialContext(ctx, network, ih.up.addr)
					},
				},
				Logf: func(format string, args ...any) { logs.logf(format, args...) },
			},
		}
		if mod != nil {
			mod(ih.intercep)
		}
		p.Local = ih.intercep.Local
	})
	ih.plogs = logs
	for _, n := range googleHostNames {
		ih.dns.names[n] = ih.dns.names["example.com"]
	}
	ih.verifier.grants[ih.token] = gatewayauth.Grant{CredentialID: "00000000-0000-4000-8000-0000000000c1", AccountID: 1, RunID: testRunID,
		Host: "host-a", Providers: []string{"antigravity"}, ExpiresAt: ih.expires}
	return ih
}

// agyClient is what agy is in a V2 container: HTTPS_PROXY with the run token, trusting only the
// gateway's CA (SSL_CERT_FILE), so it can only talk to what the gateway intercepts.
func (ih *interceptHarness) agyClient(t *testing.T, roots *x509.CertPool) *http.Client {
	c := &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{
		Proxy:              http.ProxyURL(&url.URL{Scheme: "http", Host: ih.addr, User: url.UserPassword("run", ih.token)}),
		TLSClientConfig:    &tls.Config{RootCAs: roots},
		DisableCompression: true,
	}}
	t.Cleanup(c.CloseIdleConnections) // before the proxy's drain, which waits for open tunnels
	return c
}

func do(t *testing.T, c *http.Client, method, u, bearer string, body io.Reader) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, u, body)
	if err != nil {
		t.Fatal(err)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if strings.HasSuffix(req.URL.Path, "/token") {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded") // as agy sends its refresh
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, u, err)
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return resp, b
}

func TestInterceptInjectsTheBrokersBearerOnAllowlistedHosts(t *testing.T) {
	t.Parallel()
	ih := newInterceptHarness(t, nil, nil)
	c := ih.agyClient(t, ih.ca.pool)
	// agy holds a placeholder credential whose access token is the run token: it sends that.
	resp, b := do(t, c, "GET", "https://www.googleapis.com/oauth2/v2/userinfo?alt=json", ih.token, nil)
	if resp.StatusCode != 200 || string(b) != `{"from":"www.googleapis.com"}` {
		t.Fatalf("userinfo: status %d %q", resp.StatusCode, b)
	}
	if iss := resp.TLS.PeerCertificates[0].Issuer.CommonName; iss != ih.ca.cert.Subject.CommonName {
		t.Errorf("the client saw a certificate issued by %q, want the gateway CA's leaf", iss)
	}
	if resp.Header.Get("Set-Cookie") != "" {
		t.Error("Google's Set-Cookie reached the client")
	}
	// A second request on the same tunnel, and a Cloud Code config call on another host.
	if resp, _ := do(t, c, "GET", "https://www.googleapis.com/oauth2/v2/userinfo", ih.token, nil); resp.StatusCode != 200 {
		t.Errorf("second userinfo: status %d", resp.StatusCode)
	}
	if resp, b := do(t, c, "POST", "https://aicode.googleapis.com/v1alpha:fetchConfig", ih.token, strings.NewReader(`{"a":1}`)); resp.StatusCode != 200 ||
		string(b) != `{"from":"aicode.googleapis.com"}` {
		t.Errorf("fetchConfig: status %d %q", resp.StatusCode, b)
	}
	seen := ih.up.requests()
	if len(seen) != 3 {
		t.Fatalf("upstream saw %d requests, want 3", len(seen))
	}
	for _, s := range seen {
		if a := s.header.Values("Authorization"); len(a) != 1 || a[0] != "Bearer "+ih.access {
			t.Errorf("%s %s: upstream Authorization is not the login's bearer alone", s.host, s.uri)
		}
		if s.header.Get("Proxy-Authorization") != "" {
			t.Errorf("%s: the proxy credential went upstream", s.host)
		}
	}
	if seen[0].uri != "/oauth2/v2/userinfo?alt=json" || seen[2].method != "POST" || string(seen[2].body) != `{"a":1}` {
		t.Errorf("upstream saw %+v", seen)
	}
	recs := ih.rec.wait(t, 3)
	for _, r := range recs {
		if r.Provider != "antigravity" || r.RunID != testRunID || r.Host != "host-a" || r.Status != 200 || r.LoginID == "" {
			t.Errorf("record %+v", r)
		}
	}
	if recs[0].Path != "www.googleapis.com/oauth2/v2/userinfo" {
		t.Errorf("record path %q, want the host and path", recs[0].Path)
	}
	// The tunnel is still metered as egress, by its SNI.
	c.CloseIdleConnections()
	eventually(t, "the egress row", func() bool {
		r, ok := ih.store.bySNI("www.googleapis.com")
		return ok && r.Connections >= 1 && r.BytesUp > 0 && r.BytesDown > 0
	})
	for _, l := range []string{ih.plogs.String(), ih.logs.String()} {
		if strings.Contains(l, ih.token) || strings.Contains(l, ih.access) {
			t.Error("a token reached the log")
		}
	}
}

func TestInterceptRefusesPathsAndHostsItDoesNotForward(t *testing.T) {
	t.Parallel()
	ih := newInterceptHarness(t, nil, nil)
	c := ih.agyClient(t, ih.ca.pool)
	for _, tc := range []struct{ method, url string }{
		{"GET", "https://www.googleapis.com/drive/v3/files"},
		{"POST", "https://www.googleapis.com/oauth2/v2/userinfo"},
		{"POST", "https://play.googleapis.com/log?format=json"}, // telemetry: denied, the token never sent
		{"GET", "https://oauth2.googleapis.com/tokeninfo"},
	} {
		resp, b := do(t, c, tc.method, tc.url, ih.token, strings.NewReader("{}"))
		if resp.StatusCode != http.StatusForbidden || !strings.Contains(string(b), errForbidden) {
			t.Errorf("%s %s: status %d %q, want 403", tc.method, tc.url, resp.StatusCode, b)
		}
	}
	if n := len(ih.up.requests()); n != 0 {
		t.Errorf("upstream saw %d refused requests", n)
	}
	for _, host := range []string{"play.googleapis.com", "oauth2.googleapis.com"} {
		if ih.up.dialed(host) != 0 || ih.dns.wasAsked(host) {
			t.Errorf("the gateway connected to %s, which it only ever answers itself", host)
		}
	}
}

// agy's refresh of its placeholder credential is answered with the run token and the run's
// remaining time, and never reaches Google.
func TestInterceptAnswersTheTokenRefreshAndNeverForwardsIt(t *testing.T) {
	t.Parallel()
	ih := newInterceptHarness(t, nil, nil)
	c := ih.agyClient(t, ih.ca.pool)
	var req struct {
		ContentType string            `json:"content_type"`
		FormFields  map[string]string `json:"form_fields"`
	}
	if err := json.Unmarshal(fixture(t, "google/oauth-token-refresh.request.json"), &req); err != nil {
		t.Fatal(err)
	}
	form := url.Values{}
	for k, v := range req.FormFields {
		form.Set(k, v)
	}
	r, _ := http.NewRequest("POST", "https://oauth2.googleapis.com/token", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", req.ContentType)
	resp, err := c.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
		t.Fatalf("refresh: status %d %q", resp.StatusCode, b)
	}
	var got map[string]any
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	var want map[string]any
	_ = json.Unmarshal(fixture(t, "google/oauth-token-refresh.synthetic-response.json"), &want)
	for k := range want {
		if _, ok := got[k]; !ok {
			t.Errorf("the synthetic answer has no %q, which agy accepted", k)
		}
	}
	if got["access_token"] != ih.token || got["token_type"] != "Bearer" || got["scope"] != want["scope"] {
		t.Errorf("synthetic answer: access_token is the run token %v, token_type %v, scope %v", got["access_token"] == ih.token, got["token_type"], got["scope"])
	}
	exp, _ := got["expires_in"].(float64)
	if left := time.Until(ih.expires).Seconds(); exp > left+1 || exp < left-60 {
		t.Errorf("expires_in %v, want the run token's remaining %v seconds", exp, left)
	}
	if _, ok := got["refresh_token"]; ok {
		t.Error("the synthetic answer hands out a refresh token")
	}
	if ih.up.dialed("oauth2.googleapis.com") != 0 || ih.dns.wasAsked("oauth2.googleapis.com") || len(ih.up.requests()) != 0 {
		t.Error("the refresh reached the token endpoint")
	}

	// Any other grant is refused in OAuth's shape, and also never forwarded.
	resp, b = do(t, c, "POST", "https://oauth2.googleapis.com/token", "", strings.NewReader("grant_type=authorization_code&code=x"))
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(b), "unsupported_grant_type") {
		t.Errorf("authorization_code grant: status %d %q, want 400 unsupported_grant_type", resp.StatusCode, b)
	}
	if ih.up.dialed("oauth2.googleapis.com") != 0 {
		t.Error("a token request reached the token endpoint")
	}
	if strings.Contains(ih.plogs.String(), ih.token) || strings.Contains(ih.logs.String(), ih.token) {
		t.Error("the run token reached the log")
	}
}

func TestInterceptNeverTouchesNonAllowlistedConnects(t *testing.T) {
	t.Parallel()
	ih := newInterceptHarness(t, nil, nil)
	_, port := ih.upCA.tlsServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "real "+r.Host) }))
	trustsUpstream := ih.agyClient(t, ih.upCA.pool)
	trustsGateway := ih.agyClient(t, ih.ca.pool)
	for _, u := range []string{
		"https://example.com:" + port + "/",            // not a Google host
		"https://www.googleapis.com:" + port + "/x",    // an allowlisted host, but not on 443
		"https://oauth2.googleapis.com:" + port + "/x", // the same for the token endpoint
	} {
		resp, b := do(t, trustsUpstream, "GET", u, "", nil)
		if resp.StatusCode != 200 || !strings.HasPrefix(string(b), "real ") {
			t.Errorf("%s: status %d %q, want the real server's answer", u, resp.StatusCode, b)
		}
		if iss := resp.TLS.PeerCertificates[0].Issuer.CommonName; iss == ih.ca.cert.Subject.CommonName {
			t.Errorf("%s: the client saw the gateway's certificate", u)
		}
		req, _ := http.NewRequest("GET", u, nil)
		if resp, err := trustsGateway.Do(req); err == nil {
			_ = resp.Body.Close()
			t.Errorf("%s: a client trusting only the gateway CA got through: the tunnel was intercepted", u)
		} else if !errors.As(err, new(*tls.CertificateVerificationError)) {
			t.Errorf("%s: %v, want the real certificate refused", u, err)
		}
	}

	// A CONNECT to an address is not intercepted, whatever SNI the client sends.
	ipClient := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
		Proxy:           http.ProxyURL(&url.URL{Scheme: "http", Host: ih.addr, User: url.UserPassword("run", ih.token)}),
		TLSClientConfig: &tls.Config{RootCAs: ih.upCA.pool, ServerName: "www.googleapis.com"},
	}}
	t.Cleanup(ipClient.CloseIdleConnections)
	resp, b := do(t, ipClient, "GET", "https://127.0.0.1:"+port+"/", "", nil)
	if resp.StatusCode != 200 || !strings.HasPrefix(string(b), "real ") {
		t.Errorf("CONNECT to an address: status %d %q, want the real server", resp.StatusCode, b)
	}

	// A token without antigravity is never intercepted, and neither is anything off 443.
	for _, tn := range []*Tunnel{
		{Grant: gatewayauth.Grant{Providers: []string{"claude", "codex"}}, TargetHost: "www.googleapis.com", Port: "443"},
		{Grant: gatewayauth.Grant{Providers: []string{"antigravity"}}, TargetHost: "www.googleapis.com", Port: "8443"},
		{Grant: gatewayauth.Grant{Providers: []string{"antigravity"}}, TargetHost: "googleapis.com", Port: "443"},
		{Grant: gatewayauth.Grant{Providers: []string{"antigravity"}}, TargetHost: "evil.www.googleapis.com", Port: "443"},
		{Grant: gatewayauth.Grant{Providers: []string{"antigravity"}}, TargetHost: "daily-cloudcode-pa.googleapis.com", Port: "443"},
	} {
		if h := ih.intercep.Local(tn); h != nil {
			t.Errorf("%s:%s with %v is intercepted", tn.TargetHost, tn.Port, tn.Grant.Providers)
		}
	}
	if ih.intercep.Local(&Tunnel{Grant: gatewayauth.Grant{Providers: []string{"antigravity"}}, TargetHost: "www.googleapis.com", Port: "443"}) == nil {
		t.Error("www.googleapis.com:443 with antigravity is not intercepted")
	}
}

// An intercepted CONNECT whose ClientHello names another server is cut: it is neither
// intercepted under another name nor passed on.
func TestInterceptCutsAMismatchedSNI(t *testing.T) {
	t.Parallel()
	ih := newInterceptHarness(t, nil, nil)
	resp, conn, br := ih.connect(t, "www.googleapis.com:443", basic("run", ih.token))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	// The client checks nothing, so only the gateway can stop the handshake.
	tc := tls.Client(&bufConn{Conn: conn, r: br}, &tls.Config{ServerName: "evil.example.com", InsecureSkipVerify: true})
	_ = tc.SetDeadline(time.Now().Add(5 * time.Second))
	if err := tc.Handshake(); err == nil {
		t.Fatal("the handshake for another name succeeded")
	}
	if ih.up.dialed("www.googleapis.com") != 0 || ih.up.dialed("evil.example.com") != 0 {
		t.Error("the gateway connected upstream for a mismatched SNI")
	}
}

func TestLoadCAAndMintLeaves(t *testing.T) {
	t.Parallel()
	gc := newGatewayCA(t, t.TempDir())
	ca, err := LoadCA(gc.path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	ca.Now = func() time.Time { return now }
	leaf, err := ca.Leaf("www.googleapis.com")
	if err != nil {
		t.Fatal(err)
	}
	again, _ := ca.Leaf("www.googleapis.com")
	if again != leaf {
		t.Error("a second leaf for the same host was minted, not cached")
	}
	x, err := x509.ParseCertificate(leaf.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	if _, err := x.Verify(x509.VerifyOptions{DNSName: "www.googleapis.com", Roots: gc.pool, CurrentTime: now}); err != nil {
		t.Errorf("the leaf does not verify against the CA: %v", err)
	}
	if x.IsCA || x.NotAfter.After(gc.cert.NotAfter) || len(x.DNSNames) != 1 {
		t.Errorf("leaf: CA %v, not after %v (CA's %v), names %v", x.IsCA, x.NotAfter, gc.cert.NotAfter, x.DNSNames)
	}
	other, _ := ca.Leaf("aicode.googleapis.com")
	if other == leaf {
		t.Error("two hosts share a leaf")
	}
	// Near its end, a leaf is minted again.
	now = x.NotAfter.Add(-time.Minute)
	if renewed, _ := ca.Leaf("www.googleapis.com"); renewed == leaf {
		t.Error("a leaf about to expire was served from the cache")
	}
	for _, s := range []string{fmt.Sprint(ca), fmt.Sprintf("%+v", ca), fmt.Sprintf("%#v", ca)} {
		if strings.Contains(s, "PRIVATE") || strings.Contains(s, string(gc.keyPEM)) {
			t.Errorf("printing the CA shows its key: %q", s)
		}
	}
}

func TestLoadCARefusesBadFiles(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	gc := newGatewayCA(t, dir)
	raw, _ := os.ReadFile(gc.path)
	certOnly, _ := pem.Decode(raw)
	other := newGatewayCA(t, t.TempDir())
	notCA := newTestCA(t, "leaf.example.com")
	leafKey, _ := x509.MarshalPKCS8PrivateKey(notCA.leaf.PrivateKey)
	write := func(name string, blocks ...*pem.Block) string {
		var b []byte
		for _, bl := range blocks {
			b = append(b, pem.EncodeToMemory(bl)...)
		}
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	for name, path := range map[string]string{
		"missing":       filepath.Join(dir, "nope.pem"),
		"cert only":     write("cert.pem", certOnly),
		"key only":      write("key.pem", &pem.Block{Type: "PRIVATE KEY", Bytes: gc.keyDER}),
		"wrong key":     write("wrong.pem", certOnly, &pem.Block{Type: "PRIVATE KEY", Bytes: other.keyDER}),
		"not a CA cert": write("leaf.pem", &pem.Block{Type: "CERTIFICATE", Bytes: notCA.leaf.Certificate[0]}, &pem.Block{Type: "PRIVATE KEY", Bytes: leafKey}),
		"junk":          write("junk.pem", &pem.Block{Type: "PRIVATE KEY", Bytes: []byte("junk")}, certOnly),
	} {
		_, err := LoadCA(path)
		if err == nil {
			t.Errorf("%s: loaded", name)
			continue
		}
		if strings.Contains(err.Error(), "PRIVATE") || strings.Contains(err.Error(), string(gc.keyPEM)) {
			t.Errorf("%s: the error shows key material: %v", name, err)
		}
	}
}

// failingStore fails every write, so the recorder spools to disk.
type failingStore struct{}

func (failingStore) Write(context.Context, []Record) (int, error) {
	return 0, errors.New("database down")
}

// The CA's key stays in its file: minting, intercepting, spooling records, and logging never write
// it (or any copy of it) anywhere else.
//
// Not parallel: it points TMPDIR at a directory it then searches (t.Setenv).
func TestTheCAKeyIsNeverWrittenOutsideItsPath(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	spool := t.TempDir()
	rec := &Recorder{Store: failingStore{}, SpoolDir: spool, FlushEvery: 10 * time.Millisecond, Logf: func(string, ...any) {}}
	runUntilCleanup(t, rec.Run)
	ih := newInterceptHarness(t, rec, nil)
	before, err := os.ReadFile(ih.ca.path)
	if err != nil {
		t.Fatal(err)
	}
	c := ih.agyClient(t, ih.ca.pool)
	for _, u := range []string{"https://www.googleapis.com/oauth2/v2/userinfo", "https://aicode.googleapis.com/v1alpha:fetchConfig"} {
		if resp, _ := do(t, c, "GET", u, ih.token, nil); resp.StatusCode != 200 {
			t.Errorf("%s: status %d", u, resp.StatusCode)
		}
	}
	if resp, _ := do(t, c, "POST", "https://oauth2.googleapis.com/token", "", strings.NewReader("grant_type=refresh_token&refresh_token=x")); resp.StatusCode != 200 {
		t.Errorf("refresh: status %d", resp.StatusCode)
	}
	c.CloseIdleConnections()
	eventually(t, "records spooled", func() bool {
		b, _ := os.ReadFile(filepath.Join(spool, spoolFile))
		return bytes.Count(b, []byte("\n")) >= 3
	})

	keyB64 := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: ih.ca.keyDER})
	needles := [][]byte{ih.ca.keyDER, keyB64, bytes.Split(keyB64, []byte("\n"))[1]}
	caDir := filepath.Dir(ih.ca.path)
	for _, root := range []string{tmp, spool, caDir} {
		_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || p == ih.ca.path {
				return nil
			}
			b, _ := os.ReadFile(p)
			for _, n := range needles {
				if bytes.Contains(b, n) {
					t.Errorf("%s holds the CA's key", p)
				}
			}
			return nil
		})
	}
	if entries, _ := os.ReadDir(caDir); len(entries) != 1 {
		t.Errorf("the CA's directory holds %d files, want only the CA", len(entries))
	}
	if after, _ := os.ReadFile(ih.ca.path); !bytes.Equal(before, after) {
		t.Error("the CA file was rewritten")
	}
	for _, l := range []string{ih.plogs.String(), ih.logs.String()} {
		for _, n := range needles {
			if bytes.Contains([]byte(l), n) {
				t.Error("the CA's key reached the log")
			}
		}
	}
}

// Each request on an intercepted tunnel checks the run token again: once it is revoked or expires,
// a tunnel kept alive from before gets 401 in Google's shape, recorded, with no bearer injected,
// no synthetic token and nothing sent upstream.
func TestInterceptRechecksTheTokenOnEveryRequest(t *testing.T) {
	t.Parallel()
	for _, refusal := range []error{gatewayauth.ErrRevoked, gatewayauth.ErrExpired} {
		ih := newInterceptHarness(t, nil, nil)
		c := ih.agyClient(t, ih.ca.pool)
		reused := func(method, u string, body io.Reader) (*http.Response, []byte, bool) {
			t.Helper()
			var again bool
			req, _ := http.NewRequest(method, u, body)
			req.Header.Set("Authorization", "Bearer "+ih.token)
			if strings.HasSuffix(u, "/token") {
				req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			}
			req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
				GotConn: func(i httptrace.GotConnInfo) { again = i.Reused },
			}))
			resp, err := c.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			b, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			return resp, b, again
		}
		const userinfo = "https://www.googleapis.com/oauth2/v2/userinfo"
		const token = "https://oauth2.googleapis.com/token"
		if resp, _, _ := reused("GET", userinfo, nil); resp.StatusCode != 200 {
			t.Fatalf("before %v: userinfo status %d", refusal, resp.StatusCode)
		}
		if resp, _, _ := reused("POST", token, strings.NewReader("grant_type=refresh_token&refresh_token=x")); resp.StatusCode != 200 {
			t.Fatalf("before %v: refresh status %d", refusal, resp.StatusCode)
		}
		ih.refusal.refuse(refusal)
		for _, tc := range []struct{ method, url, body string }{
			{"GET", userinfo, ""},
			{"POST", token, "grant_type=refresh_token&refresh_token=x"},
			{"POST", "https://play.googleapis.com/log", "{}"},
		} {
			resp, b, again := reused(tc.method, tc.url, strings.NewReader(tc.body))
			if !again && !strings.Contains(tc.url, "play.") { // play's is a new tunnel, refused all the same
				t.Errorf("%v %s: not on the kept-alive connection, so the test proves nothing", refusal, tc.url)
			}
			var e struct {
				Error struct{ Message, Status string } `json:"error"`
			}
			if resp.StatusCode != http.StatusUnauthorized || json.Unmarshal(b, &e) != nil || e.Error.Status != errUnauthorized {
				t.Errorf("%v %s %s: status %d %q, want 401 in Google's error shape", refusal, tc.method, tc.url, resp.StatusCode, b)
			}
			if strings.Contains(string(b), ih.token) {
				t.Errorf("%v %s: the answer carries the run token", refusal, tc.url)
			}
		}
		if n := len(ih.up.requests()); n != 1 {
			t.Errorf("%v: upstream saw %d requests, want only the one before", refusal, n)
		}
		recs := ih.rec.wait(t, 5)
		refused := 0
		for _, r := range recs {
			if r.Status == http.StatusUnauthorized && r.ErrorType == errUnauthorized && r.Provider == "antigravity" && r.RunID == testRunID {
				refused++
			}
		}
		if refused != 3 {
			t.Errorf("%v: %d refusals recorded, want 3: %+v", refusal, refused, recs)
		}
	}
}

// A token whose providers no longer include antigravity is refused on the open tunnel too.
func TestInterceptRechecksTheProvider(t *testing.T) {
	t.Parallel()
	ih := newInterceptHarness(t, nil, nil)
	c := ih.agyClient(t, ih.ca.pool)
	if resp, _ := do(t, c, "GET", "https://www.googleapis.com/oauth2/v2/userinfo", ih.token, nil); resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	ih.refusal.regrant(gatewayauth.Grant{AccountID: 1, Host: "host-a", Providers: []string{"claude"}})
	if resp, _ := do(t, c, "GET", "https://www.googleapis.com/oauth2/v2/userinfo", ih.token, nil); resp.StatusCode != http.StatusForbidden {
		t.Errorf("a token without antigravity: status %d, want 403", resp.StatusCode)
	}
	if n := len(ih.up.requests()); n != 1 {
		t.Errorf("upstream saw %d requests, want 1", n)
	}
}

// With no verifier, an intercepted tunnel serves nothing: it fails closed.
func TestInterceptWithoutAVerifierFailsClosed(t *testing.T) {
	t.Parallel()
	ih := newInterceptHarness(t, nil, func(i *Intercept) { i.Proxy.Verifier = nil })
	c := ih.agyClient(t, ih.ca.pool)
	if resp, _ := do(t, c, "GET", "https://www.googleapis.com/oauth2/v2/userinfo", ih.token, nil); resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("status %d, want 503", resp.StatusCode)
	}
	if n := len(ih.up.requests()); n != 0 {
		t.Errorf("upstream saw %d requests", n)
	}
}
