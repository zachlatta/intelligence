package hostclient

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/zachlatta/intelligence/internal/paseo"
)

// Gateway mode (V2's canary on a V1 host). The host's agents reach their providers through the
// agent API gateway (internal/gateway) instead of with leased logins: Claude Code calls the
// gateway's /anthropic route, which injects a broker login's token, and every agent's other
// provider traffic goes through the gateway's CONNECT port, so providers see the gateway's
// network. Both need a gateway token (igt_). The host's is host-scoped (no run), minted with the
// host key and good for a day at most, while an agent's env is fixed when Paseo starts it and
// replayed on every resume. So agents never hold the token: the host serves a relay on loopback
// that adds the current token to what it forwards, and agents are pointed at the relay with a
// placeholder credential (GatewayAgentEnv). The token is renewed in memory (GatewayToken) and
// is never written to disk or to an agent's env.

// GatewayRelayPlaceholder is the credential agents send the relay (ANTHROPIC_AUTH_TOKEN): not a
// secret, it only makes Claude Code send a bearer, which the relay replaces with the host token.
// It is paseo's, so paseo.CheckEnv lets it into an agent's env.
const GatewayRelayPlaceholder = paseo.GatewayRelayPlaceholder

// GatewayTokenSpec is what the host's gateway token may do (POST /api/v2/hosts/gateway-tokens).
type GatewayTokenSpec struct {
	Providers []string `json:"providers"`
	BudgetUSD *float64 `json:"budget_usd,omitempty"`
	CapTokens int64    `json:"cap_tokens,omitempty"`
}

// GatewayToken keeps the host's gateway token: it mints one when it has none, and a new one once
// the current one is past half its life. If minting fails, the current token serves while it has
// more than gatewayTokenMargin left.
type GatewayToken struct {
	Spec GatewayTokenSpec
	Mint func(ctx context.Context, spec GatewayTokenSpec) (token string, expires time.Time, err error)
	Now  func() time.Time
	Logf func(format string, args ...any)

	mu      sync.Mutex
	token   string
	minted  time.Time
	expires time.Time
	failed  time.Time // the last failed renewal, so the next waits gatewayTokenRetry
}

// gatewayTokenMargin is how long before its expiry a token is no longer handed out.
const gatewayTokenMargin = 5 * time.Minute

// gatewayTokenRetry is how long after a failed renewal the held token is handed out without
// another try, so requests do not each wait on a mint (under the lock) while the server is away.
const gatewayTokenRetry = time.Minute

func (g *GatewayToken) now() time.Time {
	if g.Now != nil {
		return g.Now()
	}
	return time.Now()
}

func (g *GatewayToken) logf(format string, args ...any) {
	if g.Logf != nil {
		g.Logf(format, args...)
		return
	}
	log.Printf(format, args...)
}

// Token answers with the token to send now, minting one first if there is none or the one held is
// past half its life; a failed mint falls back to the held token while it has time left.
func (g *GatewayToken) Token(ctx context.Context) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	if g.token != "" && now.Before(g.minted.Add(g.expires.Sub(g.minted)/2)) {
		return g.token, nil
	}
	good := g.token != "" && now.Before(g.expires.Add(-gatewayTokenMargin))
	if good && !g.failed.IsZero() && now.Before(g.failed.Add(gatewayTokenRetry)) {
		return g.token, nil
	}
	tok, exp, err := g.Mint(ctx, g.Spec)
	if err == nil && (!strings.HasPrefix(tok, "igt_") || !exp.After(now)) {
		err = errors.New("the server's answer holds no usable gateway token")
	}
	if err != nil {
		g.failed = now
		if good {
			g.logf("gateway token: renewing: %v; the current one serves until %s", err, g.expires.Format(time.RFC3339))
			return g.token, nil
		}
		return "", fmt.Errorf("gateway token: %w", err)
	}
	if g.token == "" {
		g.logf("gateway token: minted, good until %s", exp.Format(time.RFC3339))
	} else {
		g.logf("gateway token: renewed, good until %s", exp.Format(time.RFC3339))
	}
	g.token, g.minted, g.expires, g.failed = tok, now, exp, time.Time{}
	return tok, nil
}

// MintHostGatewayToken mints a host-scoped gateway token for this host (POST
// /api/v2/hosts/gateway-tokens with its key).
func MintHostGatewayToken(client *http.Client, server string, keys *Keys) func(context.Context, GatewayTokenSpec) (string, time.Time, error) {
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	return func(ctx context.Context, spec GatewayTokenSpec) (string, time.Time, error) {
		key, err := keys.Key(ctx)
		if err != nil {
			return "", time.Time{}, err
		}
		body, err := json.Marshal(spec)
		if err != nil {
			return "", time.Time{}, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(server, "/")+"/api/v2/hosts/gateway-tokens", bytes.NewReader(body))
		if err != nil {
			return "", time.Time{}, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+key)
		res, err := client.Do(req)
		if err != nil {
			return "", time.Time{}, err
		}
		defer func() { _ = res.Body.Close() }()
		data, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
		if res.StatusCode != http.StatusCreated {
			return "", time.Time{}, fmt.Errorf("mint: %s", res.Status) // the body is the server's; never echo a token
		}
		var out struct {
			Token     string    `json:"token"`
			ExpiresAt time.Time `json:"expires_at"`
		}
		if err := json.Unmarshal(data, &out); err != nil {
			return "", time.Time{}, errors.New("mint: unreadable answer")
		}
		return out.Token, out.ExpiresAt, nil
	}
}

// GatewayRelay is the host's loopback relay to the gateway. A CONNECT is sent on to the gateway's
// CONNECT port (Proxy) with the token as its Proxy-Authorization; any other request whose target
// is a path (/anthropic/..., the gateway's provider routes) goes to Gateway with the token as its
// bearer, its other headers and body as they are, streamed back as it comes. The agent's own
// credentials never go on. Serve it on loopback only.
type GatewayRelay struct {
	Gateway *url.URL // the gateway's HTTP port, https://<gateway>:8443
	Proxy   string   // the gateway's CONNECT port, <gateway>:3128
	Token   func(ctx context.Context) (string, error)
	// Dial reaches Proxy; nil is a net.Dialer.
	Dial func(ctx context.Context, network, addr string) (net.Conn, error)
	// Transport carries forwarded requests; nil is one with no proxy and no compression of its own.
	Transport http.RoundTripper
	Logf      func(format string, args ...any)

	once  sync.Once
	proxy *httputil.ReverseProxy
}

func (g *GatewayRelay) logf(format string, args ...any) {
	if g.Logf != nil {
		g.Logf(format, args...)
		return
	}
	log.Printf(format, args...)
}

type relayTokenKey struct{}

func (g *GatewayRelay) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect {
		g.connect(w, r)
		return
	}
	if r.URL.IsAbs() || !strings.HasPrefix(r.URL.Path, "/") {
		http.Error(w, "the gateway relay only tunnels (CONNECT) and serves the gateway's provider routes", http.StatusMethodNotAllowed)
		return
	}
	tok, err := g.Token(r.Context())
	if err != nil {
		g.logf("gateway relay: %s %s: %v", r.Method, r.URL.Path, err)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"type":"error","error":{"type":"intelligence_gateway_unavailable","message":"this host has no gateway token right now"}}`)
		return
	}
	g.once.Do(func() {
		tr := g.Transport
		if tr == nil {
			tr = &http.Transport{Proxy: nil, DisableCompression: true, ForceAttemptHTTP2: true,
				MaxIdleConnsPerHost: 32, IdleConnTimeout: 90 * time.Second, TLSHandshakeTimeout: 15 * time.Second}
		}
		target := g.Gateway
		g.proxy = &httputil.ReverseProxy{
			Rewrite: func(pr *httputil.ProxyRequest) {
				pr.SetURL(target)
				pr.Out.Host = target.Host
				for _, h := range []string{"Authorization", "X-Api-Key", "Proxy-Authorization", "Cookie", "Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto"} {
					pr.Out.Header.Del(h)
				}
				if tok, ok := pr.In.Context().Value(relayTokenKey{}).(string); ok {
					pr.Out.Header.Set("Authorization", "Bearer "+tok)
				}
			},
			Transport:     tr,
			FlushInterval: -1,
			ErrorLog:      log.New(io.Discard, "", 0),
			ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
				if !errors.Is(err, context.Canceled) {
					g.logf("gateway relay: %s %s: %v", r.Method, r.URL.Path, err)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadGateway)
				_, _ = io.WriteString(w, `{"type":"error","error":{"type":"intelligence_gateway_unavailable","message":"the gateway relay could not reach the gateway"}}`)
			},
		}
	})
	g.proxy.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), relayTokenKey{}, tok)))
}

// connect tunnels one CONNECT through the gateway's CONNECT port.
func (g *GatewayRelay) connect(w http.ResponseWriter, r *http.Request) {
	target := r.RequestURI
	if _, _, err := net.SplitHostPort(target); err != nil {
		http.Error(w, "CONNECT needs host:port", http.StatusBadRequest)
		return
	}
	tok, err := g.Token(r.Context())
	if err != nil {
		g.logf("gateway relay: CONNECT %s: %v", target, err)
		http.Error(w, "this host has no gateway token right now", http.StatusServiceUnavailable)
		return
	}
	dial := g.Dial
	if dial == nil {
		dial = (&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	}
	up, err := dial(r.Context(), "tcp", g.Proxy)
	if err != nil {
		g.logf("gateway relay: CONNECT %s: %v", target, err)
		http.Error(w, "the gateway relay could not reach the gateway", http.StatusBadGateway)
		return
	}
	_ = up.SetDeadline(time.Now().Add(30 * time.Second))
	if _, err := fmt.Fprintf(up, "CONNECT %s HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: Bearer %s\r\n\r\n", target, target, tok); err != nil {
		_ = up.Close()
		http.Error(w, "the gateway relay could not reach the gateway", http.StatusBadGateway)
		return
	}
	upr := bufio.NewReader(up)
	resp, err := http.ReadResponse(upr, &http.Request{Method: http.MethodConnect})
	if err != nil {
		_ = up.Close()
		g.logf("gateway relay: CONNECT %s: %v", target, err)
		http.Error(w, "the gateway relay could not reach the gateway", http.StatusBadGateway)
		return
	}
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		_ = up.Close()
		code := resp.StatusCode
		if code == http.StatusProxyAuthRequired {
			// the host's token was refused: asking the agent for proxy credentials would not help
			code = http.StatusBadGateway
		}
		g.logf("gateway relay: CONNECT %s: the gateway answered %s", target, resp.Status)
		http.Error(w, strings.TrimSpace(string(msg)), code)
		return
	}
	_ = up.SetDeadline(time.Time{})
	hj, ok := w.(http.Hijacker)
	if !ok {
		_ = up.Close()
		http.Error(w, "cannot tunnel", http.StatusInternalServerError)
		return
	}
	client, cbuf, err := hj.Hijack()
	if err != nil {
		_ = up.Close()
		return
	}
	defer func() { _, _ = client.Close(), up.Close() }()
	if _, err := io.WriteString(client, "HTTP/1.1 200 Connection established\r\n\r\n"); err != nil {
		return
	}
	done := make(chan struct{}, 2)
	go func() {
		// what the client sent after its CONNECT, then the rest
		_, _ = io.Copy(up, io.MultiReader(io.LimitReader(cbuf, int64(cbuf.Reader.Buffered())), client))
		closeWrite(up)
		done <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(client, io.MultiReader(io.LimitReader(upr, int64(upr.Buffered())), up))
		closeWrite(client)
		done <- struct{}{}
	}()
	<-done
	<-done
}

func closeWrite(c net.Conn) {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
		return
	}
	_ = c.Close()
}

// ParseGatewayRelayAddr checks the relay's listen address: a loopback address and port, so only
// this host's processes reach it.
func ParseGatewayRelayAddr(addr string) (string, error) {
	ap, err := netip.ParseAddrPort(strings.TrimSpace(addr))
	if err != nil || !ap.Addr().IsLoopback() || ap.Port() == 0 {
		return "", fmt.Errorf("gateway relay %q: want a loopback address and port, such as 127.0.0.1:13128", addr)
	}
	return ap.String(), nil
}

// GatewayAgentEnv is the env every agent the host starts gets in gateway mode: the relay (at addr)
// as its proxy, with AgentProxyEnv's NO_PROXY (serverURL and extra included), and Claude Code
// pointed at the relay's /anthropic route with the placeholder as its credential. The relay adds
// the token, so the env holds none.
func GatewayAgentEnv(addr, serverURL string, extra []string) (map[string]string, error) {
	addr, err := ParseGatewayRelayAddr(addr)
	if err != nil {
		return nil, err
	}
	env, err := AgentProxyEnv("http://"+addr, serverURL, extra)
	if err != nil {
		return nil, err
	}
	env["ANTHROPIC_BASE_URL"] = "http://" + addr + "/anthropic"
	env["ANTHROPIC_AUTH_TOKEN"] = GatewayRelayPlaceholder
	return env, nil
}
