// Package gatewayrelay is the loopback relay that adds a gateway token to what agents send the
// agent API gateway, so the agents themselves hold only a placeholder: a V1 host in gateway mode
// serves it on the host's loopback (hostclient.GatewayRelay), a V2 run container on its own
// (runner, Supervise), each with its own source of the current token.
package gatewayrelay

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

// ErrNoBotTurn is returned by Relay.BotToken when a bot has no active turn; the relay then falls
// back to the host-scoped Token so requests outside a turn still succeed.
var ErrNoBotTurn = errors.New("no active bot turn")

var botPathRe = regexp.MustCompile(`^/bot/([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})(/.*)$`)
var botUUIDRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func stripBotPath(p string) (botID, rest string) {
	m := botPathRe.FindStringSubmatch(p)
	if m == nil {
		return "", p
	}
	return m[1], m[2]
}

func botIDFromProxyAuth(h string) string {
	enc, ok := strings.CutPrefix(strings.TrimSpace(h), "Basic ")
	if !ok {
		return ""
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(enc))
	if err != nil {
		return ""
	}
	user, _, _ := strings.Cut(string(raw), ":")
	id, ok := strings.CutPrefix(user, "bot-")
	if !ok || !botUUIDRe.MatchString(id) {
		return ""
	}
	return id
}

// Relay is a loopback relay to the gateway. A CONNECT is sent on to the gateway's
// CONNECT port (Proxy) with the token as its Proxy-Authorization; any other request whose target
// is a path (/anthropic/..., the gateway's provider routes) goes to Gateway with the token as its
// bearer, its other headers and body as they are, streamed back as it comes. The agent's own
// credentials never go on. Serve it on loopback only.
type Relay struct {
	Gateway *url.URL // the gateway's HTTP port, https://<gateway>:8443
	Proxy   string   // the gateway's CONNECT port, <gateway>:3128
	Token   func(ctx context.Context) (string, error)
	// BotToken, when set, returns the active turn's gateway token for a Paseo bot (/bot/<botID>/...
	// or CONNECT Proxy-Authorization basic user bot-<botID>). ErrNoBotTurn falls back to Token.
	BotToken func(ctx context.Context, botID string) (string, error)
	// Dial reaches Proxy; nil is a net.Dialer.
	Dial func(ctx context.Context, network, addr string) (net.Conn, error)
	// Transport carries forwarded requests; nil is one with no proxy and no compression of its own.
	Transport http.RoundTripper
	Logf      func(format string, args ...any)

	once  sync.Once
	proxy *httputil.ReverseProxy
}

func (g *Relay) logf(format string, args ...any) {
	if g.Logf != nil {
		g.Logf(format, args...)
		return
	}
	log.Printf(format, args...)
}

type relayTokenKey struct{}
type relayPathKey struct{}

func (g *Relay) tokenFor(ctx context.Context, botID string) (string, error) {
	if botID != "" && g.BotToken != nil {
		tok, err := g.BotToken(ctx, botID)
		if err == nil {
			return tok, nil
		}
		if !errors.Is(err, ErrNoBotTurn) {
			return "", err
		}
	}
	return g.Token(ctx)
}

func (g *Relay) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect {
		g.connect(w, r)
		return
	}
	if r.URL.IsAbs() || !strings.HasPrefix(r.URL.Path, "/") {
		http.Error(w, "the gateway relay only tunnels (CONNECT) and serves the gateway's provider routes", http.StatusMethodNotAllowed)
		return
	}
	botID, restPath := "", ""
	if g.BotToken != nil {
		if id, rest := stripBotPath(r.URL.Path); id != "" {
			botID, restPath = id, rest
		}
	}
	tok, err := g.tokenFor(r.Context(), botID)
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
				if p, ok := pr.In.Context().Value(relayPathKey{}).(string); ok && p != "" {
					pr.Out.URL.Path = p
					pr.Out.URL.RawPath = ""
				}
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
	// The gateway may answer before it has the whole body (a stream's first event): an HTTP/1
	// server would then drain the body it has not sent on yet, so the forward of it fails and the
	// stream is cut off mid-answer. Keep the body flowing while the answer streams back.
	if err := http.NewResponseController(w).EnableFullDuplex(); err != nil && !errors.Is(err, http.ErrNotSupported) {
		g.logf("gateway relay: %s %s: %v", r.Method, r.URL.Path, err)
	}
	ctx := context.WithValue(r.Context(), relayTokenKey{}, tok)
	if restPath != "" {
		ctx = context.WithValue(ctx, relayPathKey{}, restPath)
	}
	g.proxy.ServeHTTP(w, r.WithContext(ctx))
}

// connect tunnels one CONNECT through the gateway's CONNECT port.
func (g *Relay) connect(w http.ResponseWriter, r *http.Request) {
	target := r.RequestURI
	if _, _, err := net.SplitHostPort(target); err != nil {
		http.Error(w, "CONNECT needs host:port", http.StatusBadRequest)
		return
	}
	tok, err := g.tokenFor(r.Context(), botIDFromProxyAuth(r.Header.Get("Proxy-Authorization")))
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
