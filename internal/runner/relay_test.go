package runner

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeGateway plays the agent API gateway: its provider routes answer only a live token's bearer
// (a stream on /anthropic/stream, which holds until released), and its CONNECT port answers only
// a live token's Proxy-Authorization. It counts what reached it.
type fakeGateway struct {
	t       *testing.T
	http    *httptest.Server
	connect net.Listener
	hits    atomic.Int64
	release chan struct{}

	mu   sync.Mutex
	live map[string]bool
	seen []string // the bearer of every request, in order
}

func newFakeGateway(t *testing.T, live ...string) *fakeGateway {
	t.Helper()
	g := &fakeGateway{t: t, live: map[string]bool{}, release: make(chan struct{})}
	for _, tok := range live {
		g.live[tok] = true
	}
	g.http = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.hits.Add(1)
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		g.mu.Lock()
		g.seen = append(g.seen, tok)
		ok := g.live[tok]
		g.mu.Unlock()
		if !ok || r.Header.Get("X-Api-Key") != "" {
			http.Error(w, `{"error":"revoked"}`, http.StatusUnauthorized)
			return
		}
		if r.URL.Path == "/anthropic/stream" {
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "first\n")
			w.(http.Flusher).Flush()
			<-g.release
			_, _ = io.WriteString(w, "last\n")
			return
		}
		_, _ = io.WriteString(w, "ok "+r.URL.Path)
	}))
	t.Cleanup(g.http.Close)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	g.connect = ln
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go g.serveConnect(c)
		}
	}()
	return g
}

func (g *fakeGateway) serveConnect(c net.Conn) {
	defer func() { _ = c.Close() }()
	g.hits.Add(1)
	req, err := http.ReadRequest(bufio.NewReader(c))
	if err != nil {
		return
	}
	tok := strings.TrimPrefix(req.Header.Get("Proxy-Authorization"), "Bearer ")
	g.mu.Lock()
	g.seen = append(g.seen, tok)
	ok := g.live[tok]
	g.mu.Unlock()
	if !ok {
		_, _ = io.WriteString(c, "HTTP/1.1 407 Proxy Authentication Required\r\nContent-Length: 7\r\n\r\nrevoked")
		return
	}
	_, _ = io.WriteString(c, "HTTP/1.1 200 Connection established\r\n\r\ntunnel "+req.RequestURI+"\n")
}

func (g *fakeGateway) revoke(tok string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.live, tok)
}

func (g *fakeGateway) allow(tok string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.live[tok] = true
}

func (g *fakeGateway) lastSeen() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.seen) == 0 {
		return ""
	}
	return g.seen[len(g.seen)-1]
}

// writeGatewayFile replaces io/gateway.json atomically, as the host's renewal does.
func writeGatewayFile(t *testing.T, ioDir string, g GatewayToken) {
	t.Helper()
	b, _ := json.Marshal(g)
	if err := writeFileAtomic(filepath.Join(ioDir, GatewayName), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// agentClient is an agent CLI started with env: it reaches the gateway at the URL and proxy env
// gives it, with the credential env gives it, the way Claude Code, Codex, agy and pdw do.
type agentClient struct {
	env map[string]string
}

// newAgentClient is an agent the daemon starts with env: the runtime image's entrypoint
// (intelligence-runtime-env) renders its logins and proxy from env, as in the container.
func newAgentClient(t *testing.T, env []string) agentClient {
	t.Helper()
	cmd := exec.Command("sh", "../../deploy/runtime/rootfs/usr/local/bin/intelligence-runtime-env", "env")
	cmd.Env = withEnv(env, "HOME="+t.TempDir())
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("intelligence-runtime-env: %v", err)
	}
	m := map[string]string{}
	for _, kv := range strings.Split(string(out), "\n") {
		if k, v, ok := strings.Cut(kv, "="); ok {
			m[k] = v
		}
	}
	return agentClient{env: m}
}

// get calls path on the gateway URL with the agent's bearer, as a provider CLI does.
func (a agentClient) get(t *testing.T, path string) (int, string) {
	t.Helper()
	code, body, err := a.call(t.Context(), path)
	if err != nil {
		t.Fatalf("%s: %v (%d %q)", path, err, code, body)
	}
	return code, body
}

// call is get for any goroutine: it returns what went wrong, a cut-off answer included, rather
// than failing the test.
func (a agentClient) call(ctx context.Context, path string) (int, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.env["INTELLIGENCE_GATEWAY_URL"]+path, strings.NewReader("{}"))
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Authorization", "Bearer "+a.env["INTELLIGENCE_RUN_TOKEN"])
	req.Header.Set("X-Api-Key", a.env["INTELLIGENCE_RUN_TOKEN"])
	tr := http.DefaultTransport.(*http.Transport).Clone()
	defer tr.CloseIdleConnections()
	res, err := tr.RoundTrip(req)
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = res.Body.Close() }()
	b, err := io.ReadAll(res.Body)
	return res.StatusCode, string(b), err
}

// pdw calls the pdw route as the pdw CLI does: PDW_API_URL with Bearer <client>:<token>.
func (a agentClient) pdw(t *testing.T) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, a.env["PDW_API_URL"]+"/v1/whoami", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+a.env["PDW_CLIENT_NAME"]+":"+a.env["PDW_SECRET_TOKEN"])
	res, err := http.DefaultTransport.(*http.Transport).Clone().RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

// connect opens a CONNECT tunnel through the agent's HTTPS_PROXY, with the credentials it names.
func (a agentClient) connect(t *testing.T, target string) (int, string) {
	t.Helper()
	p, err := url.Parse(a.env["HTTPS_PROXY"])
	if err != nil {
		t.Fatal(err)
	}
	c, err := net.DialTimeout("tcp", p.Host, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	pass, _ := p.User.Password()
	fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: Basic %s\r\n\r\n", target, target, basic(p.User.Username(), pass))
	br := bufio.NewReader(c)
	res, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b)
	}
	line, _ := br.ReadString('\n')
	return res.StatusCode, strings.TrimSpace(line)
}

func basic(user, pass string) string {
	return base64.StdEncoding.EncodeToString([]byte(user + ":" + pass))
}

// A run container's Paseo daemon and every agent it starts hold a stable placeholder pointed at
// the runner's loopback relay, never the gateway token: the relay reads the current token from
// io/gateway.json for each request. So when the host replaces the file and revokes the old token,
// agents started before (an already-open terminal) and after both reach the gateway with the new
// one, a stream already flowing finishes, and with no usable token nothing reaches the gateway.
func TestRunContainerAgentsFollowGatewayTokenRotation(t *testing.T) {
	oldTok, newTok := "igt_"+strings.Repeat("o", 43), "igt_"+strings.Repeat("n", 43)
	gw := newFakeGateway(t, oldTok)
	c := testConfig(t, origin(t))
	c.Paseo = true
	c.PDW = true
	c.Environ = append(c.Environ, "INTELLIGENCE_GATEWAY_URL="+gw.http.URL, "INTELLIGENCE_GATEWAY_PROXY="+gw.connect.Addr().String())
	if err := os.MkdirAll(c.IO, 0o700); err != nil {
		t.Fatal(err)
	}
	writeGatewayFile(t, c.IO, GatewayToken{Token: oldTok, ExpiresAt: time.Now().Add(time.Hour)})
	envs := make(chan []string, 1)
	c.StartPaseo = func(_ context.Context, home string, env []string) error {
		envs <- env
		return os.WriteFile(filepath.Join(home, "paseo.pid"), []byte(`{"ownerEndpoint":"`+filepath.Join(home, "owner.sock")+`"}`), 0o600)
	}
	c.StopPaseo = func(context.Context, string, []string) error { return nil }
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- Supervise(ctx, c) }()
	t.Cleanup(func() { cancel(); <-done })
	var env []string
	select {
	case env = <-envs:
	case <-time.After(20 * time.Second):
		t.Fatal("the daemon never started")
	}
	for _, kv := range env {
		if strings.Contains(kv, oldTok) {
			t.Fatalf("the daemon's environment holds the gateway token: %s", strings.ReplaceAll(kv, oldTok, "igt_…"))
		}
	}
	open := newAgentClient(t, env) // an agent (a terminal) started before the rotation
	if !strings.HasSuffix(open.env["HTTPS_PROXY"], "@"+strings.TrimPrefix(open.env["INTELLIGENCE_GATEWAY_URL"], "http://")) ||
		!strings.HasSuffix(open.env["ANTHROPIC_BASE_URL"], "/anthropic") {
		t.Fatalf("the image's entrypoint did not point the agent at the relay: %v", open.env)
	}
	if open.env["INTELLIGENCE_RUN_TOKEN"] != RelayPlaceholder || open.env["PDW_SECRET_TOKEN"] != RelayPlaceholder ||
		!strings.HasPrefix(open.env["INTELLIGENCE_GATEWAY_URL"], "http://127.0.0.1:") ||
		open.env["PDW_API_URL"] != open.env["INTELLIGENCE_GATEWAY_URL"]+"/pdw" ||
		!strings.Contains(open.env["NO_PROXY"], "127.0.0.1") {
		t.Fatalf("the daemon is not pointed at the relay: %v", open.env)
	}

	if code, body := open.get(t, "/anthropic/v1/messages"); code != http.StatusOK || gw.lastSeen() != oldTok {
		t.Fatalf("before rotation: %d %s", code, body)
	}
	// A stream starts on the old token.
	type answer struct {
		code int
		body string
		err  error
	}
	streamDone := make(chan answer, 1)
	go func() {
		code, body, err := open.call(t.Context(), "/anthropic/stream")
		streamDone <- answer{code, body, err}
	}()
	deadline := time.Now().Add(5 * time.Second)
	for gw.lastSeen() != oldTok || gw.hits.Load() < 2 {
		if time.Now().After(deadline) {
			t.Fatal("the stream never started")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// The host renews: a new token in place of the old, which it revokes.
	gw.allow(newTok)
	writeGatewayFile(t, c.IO, GatewayToken{Token: newTok, ExpiresAt: time.Now().Add(2 * time.Hour)})
	gw.revoke(oldTok)
	fresh := newAgentClient(t, env) // an agent started after it: the same env
	for name, a := range map[string]agentClient{"an open terminal": open, "a new terminal": fresh} {
		if code, body := a.get(t, "/anthropic/v1/messages"); code != http.StatusOK || gw.lastSeen() != newTok {
			t.Errorf("%s after rotation: %d %s", name, code, body)
		}
		if code, body := a.get(t, "/openai/backend-api/codex/responses"); code != http.StatusOK {
			t.Errorf("%s: codex after rotation: %d %s", name, code, body)
		}
		if code, body := a.pdw(t); code != http.StatusOK || body != "ok /pdw/v1/whoami" || gw.lastSeen() != newTok {
			t.Errorf("%s: pdw after rotation: %d %s", name, code, body)
		}
		if code, body := a.connect(t, "cloudcode-pa.googleapis.com:443"); code != http.StatusOK || gw.lastSeen() != newTok {
			t.Errorf("%s: CONNECT after rotation: %d %s", name, code, body)
		}
	}
	close(gw.release)
	if a := <-streamDone; a.err != nil || a.code != http.StatusOK || a.body != "first\nlast\n" {
		t.Fatalf("the stream in flight across the rotation: %d %q %v", a.code, a.body, a.err)
	}

	// No usable token: missing, expired or malformed. Nothing reaches the gateway.
	for name, write := range map[string]func(){
		"missing": func() { _ = os.Remove(filepath.Join(c.IO, GatewayName)) },
		"expired": func() {
			writeGatewayFile(t, c.IO, GatewayToken{Token: newTok, ExpiresAt: time.Now().Add(-time.Minute)})
		},
		"malformed": func() {
			_ = writeFileAtomic(filepath.Join(c.IO, GatewayName), []byte(`{"token":"sk-not-a-gateway-token"}`), 0o600)
		},
		"empty": func() { writeGatewayFile(t, c.IO, GatewayToken{}) },
	} {
		write()
		before := gw.hits.Load()
		if code, _ := open.get(t, "/anthropic/v1/messages"); code != http.StatusServiceUnavailable {
			t.Errorf("%s token: %d, want 503", name, code)
		}
		if code, _ := open.connect(t, "example.com:443"); code/100 == 2 {
			t.Errorf("%s token: CONNECT %d", name, code)
		}
		if n := gw.hits.Load(); n != before {
			t.Errorf("%s token: %d requests reached the gateway", name, n-before)
		}
	}
	// A token the gateway revoked is refused there.
	writeGatewayFile(t, c.IO, GatewayToken{Token: oldTok, ExpiresAt: time.Now().Add(time.Hour)})
	if code, _ := open.get(t, "/anthropic/v1/messages"); code != http.StatusUnauthorized {
		t.Fatalf("a revoked token: %d, want the gateway's 401", code)
	}
}
