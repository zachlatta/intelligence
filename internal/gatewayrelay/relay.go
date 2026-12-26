// Package gatewayrelay is the loopback relay that adds a gateway token to what agents send the
// agent API gateway, so the agents themselves hold only a placeholder: a V1 host in gateway mode
// serves it on the host's loopback (hostclient.GatewayRelay), a V2 run container on its own
// (runner, Supervise), each with its own source of the current token.
package gatewayrelay

import (
	"bufio"
	"bytes"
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

// maxBotRetryBody is the largest request body buffered so a bot-token 401 can retry once with
// the fallback token. Larger bodies stream directly (still invalidating the cached bot token on 401).
const maxBotRetryBody = 32 << 20

// ErrNoBotTurn is returned by Relay.BotToken when a bot has no active turn; the relay then falls
// back to a host-scoped token (BotFallback) so requests outside a turn still succeed.
var ErrNoBotTurn = errors.New("no active bot turn")

// NotSentHeader is on a gateway's refusal of a secret route (/pdw/, ...) made before anything was
// sent upstream: the caller may do it another way without doing it twice.
const NotSentHeader = "X-Intelligence-Not-Sent"

// NoBotNameError is the gateway's error type for a bot's proposal that PDW would not take in the
// bot's own name, and so was not sent.
const NoBotNameError = "intelligence_no_bot_name"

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
	// or CONNECT Proxy-Authorization basic user bot-<botID>). ErrNoBotTurn falls back to
	// BotFallback (a CONNECT, to Token).
	BotToken func(ctx context.Context, botID string) (string, error)
	// BotFallback, when set, is the host-scoped token a bot route goes on with in Token's place when
	// BotToken has none or the gateway refused it: agy's bot routes need one that allows antigravity,
	// which Token never does (README, HOST_GATEWAY_PROVIDERS).
	BotFallback func(ctx context.Context) (string, error)
	// OnBotTokenRejected, when set, is called when the gateway refuses a bot token with 401 (or
	// 407 on CONNECT), so the caller can drop its cached token before the relay retries once with
	// that fallback.
	OnBotTokenRejected func(botID, token string)
	// BotPDW, when set, serves a bot's PDW calls (/bot/<botID>/pdw/<path>), with path from its slash
	// on: they never go out with the bot's or the host's model token.
	BotPDW func(w http.ResponseWriter, r *http.Request, botID, path string)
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

// botFallback is the host-scoped token for a provider request on a bot's route.
func (g *Relay) botFallback(ctx context.Context) (string, error) {
	if g.BotFallback != nil {
		return g.BotFallback(ctx)
	}
	return g.Token(ctx)
}

// tokenFor is the token a request goes on with: its bot's turn's, else fallback's.
func (g *Relay) tokenFor(ctx context.Context, botID string, fallback func(context.Context) (string, error)) (tok string, isBot bool, err error) {
	if botID != "" && g.BotToken != nil {
		tok, err = g.BotToken(ctx, botID)
		if err == nil {
			return tok, true, nil
		}
		if !errors.Is(err, ErrNoBotTurn) {
			return "", false, err
		}
	}
	tok, err = fallback(ctx)
	return tok, false, err
}

func (g *Relay) initProxy() {
	g.once.Do(func() {
		tr := g.Transport
		if tr == nil {
			tr = &http.Transport{Proxy: nil, DisableCompression: true, ForceAttemptHTTP2: true,
				MaxIdleConnsPerHost: 32, IdleConnTimeout: 90 * time.Second, TLSHandshakeTimeout: 15 * time.Second}
		}
		g.Transport = tr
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
	if g.BotPDW != nil {
		if id, rest := stripBotPath(r.URL.Path); id != "" {
			if path, ok := strings.CutPrefix(rest, "/pdw/"); ok {
				g.BotPDW(w, r, id, "/"+path)
				return
			}
		}
	}
	botID, restPath, fallback := "", "", g.Token
	if g.BotToken != nil {
		if id, rest := stripBotPath(r.URL.Path); id != "" {
			botID, restPath, fallback = id, rest, g.botFallback
		}
	}
	tok, isBot, err := g.tokenFor(r.Context(), botID, fallback)
	if err != nil {
		g.logf("gateway relay: %s %s: %v", r.Method, r.URL.Path, err)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"type":"error","error":{"type":"intelligence_gateway_unavailable","message":"this host has no gateway token right now"}}`)
		return
	}
	g.initProxy()
	// The gateway may answer before it has the whole body (a stream's first event): an HTTP/1
	// server would then drain the body it has not sent on yet, so the forward of it fails and the
	// stream is cut off mid-answer. Keep the body flowing while the answer streams back.
	if err := http.NewResponseController(w).EnableFullDuplex(); err != nil && !errors.Is(err, http.ErrNotSupported) {
		g.logf("gateway relay: %s %s: %v", r.Method, r.URL.Path, err)
	}
	if isBot {
		g.serveBotWithFallback(w, r, botID, restPath, tok)
		return
	}
	ctx := context.WithValue(r.Context(), relayTokenKey{}, tok)
	if restPath != "" {
		ctx = context.WithValue(ctx, relayPathKey{}, restPath)
	}
	g.proxy.ServeHTTP(w, r.WithContext(ctx))
}

// serveBotWithFallback forwards a Paseo bot request using its turn-scoped token and, if the
// gateway rejects that token with 401 (e.g. canceled or expired), invalidates the cached bot
// token and retries once with the host-scoped fallback so a warm agent never gets stuck on 401.
func (g *Relay) serveBotWithFallback(w http.ResponseWriter, r *http.Request, botID, restPath, botTok string) {
	var bodyBuf []byte
	replayable := true
	if r.Body != nil && r.Body != http.NoBody {
		b, err := io.ReadAll(io.LimitReader(r.Body, maxBotRetryBody+1))
		if err != nil {
			g.logf("gateway relay: %s %s: %v", r.Method, r.URL.Path, err)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, `{"type":"error","error":{"type":"intelligence_gateway_unavailable","message":"the gateway relay could not read the request body"}}`)
			return
		}
		if len(b) > maxBotRetryBody {
			replayable = false
			r.Body = struct {
				io.Reader
				io.Closer
			}{io.MultiReader(bytes.NewReader(b), r.Body), r.Body}
		} else {
			bodyBuf = b
		}
	}

	outURL := *g.Gateway
	outURL.Path = restPath
	outURL.RawPath = ""
	outURL.RawQuery = r.URL.RawQuery
	var outBody io.Reader = http.NoBody
	if replayable {
		if len(bodyBuf) > 0 {
			outBody = bytes.NewReader(bodyBuf)
		}
	} else {
		outBody = r.Body
	}
	outReq, err := http.NewRequestWithContext(r.Context(), r.Method, outURL.String(), outBody)
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	outReq.Host = g.Gateway.Host
	outReq.Header = r.Header.Clone()
	for _, h := range []string{"Authorization", "X-Api-Key", "Proxy-Authorization", "Cookie", "Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto", "Connection", "Keep-Alive", "Te", "Trailer", "Transfer-Encoding", "Upgrade"} {
		outReq.Header.Del(h)
	}
	outReq.Header.Set("Authorization", "Bearer "+botTok)

	resp, err := g.Transport.RoundTrip(outReq)
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			g.logf("gateway relay: %s %s: %v", r.Method, r.URL.Path, err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		_, _ = io.WriteString(w, `{"type":"error","error":{"type":"intelligence_gateway_unavailable","message":"the gateway relay could not reach the gateway"}}`)
		return
	}
	if resp.StatusCode == http.StatusUnauthorized {
		if g.OnBotTokenRejected != nil {
			g.OnBotTokenRejected(botID, botTok)
		}
		if replayable {
			if hostTok, herr := g.botFallback(r.Context()); herr == nil && hostTok != "" {
				_ = resp.Body.Close()
				retryReq := r.Clone(context.WithValue(context.WithValue(r.Context(), relayTokenKey{}, hostTok), relayPathKey{}, restPath))
				retryReq.Body = io.NopCloser(bytes.NewReader(bodyBuf))
				retryReq.ContentLength = int64(len(bodyBuf))
				g.proxy.ServeHTTP(w, retryReq)
				return
			}
		}
	}
	defer func() { _ = resp.Body.Close() }()
	for k, vv := range resp.Header {
		for _, v := range vv {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	rc := http.NewResponseController(w)
	buf := make([]byte, 32<<10)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
			_ = rc.Flush()
		}
		if rerr != nil {
			return
		}
	}
}

// connectUpstream dials the gateway's CONNECT port and asks it to tunnel to target with tok. On
// error it has already closed the connection it opened.
func (g *Relay) connectUpstream(ctx context.Context, dial func(context.Context, string, string) (net.Conn, error),
	target, tok string) (net.Conn, *bufio.Reader, *http.Response, error) {
	up, err := dial(ctx, "tcp", g.Proxy)
	if err != nil {
		return nil, nil, nil, err
	}
	_ = up.SetDeadline(time.Now().Add(30 * time.Second))
	if _, err := fmt.Fprintf(up, "CONNECT %s HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: Bearer %s\r\n\r\n", target, target, tok); err != nil {
		_ = up.Close()
		return nil, nil, nil, err
	}
	upr := bufio.NewReader(up)
	resp, err := http.ReadResponse(upr, &http.Request{Method: http.MethodConnect})
	if err != nil {
		_ = up.Close()
		return nil, nil, nil, err
	}
	return up, upr, resp, nil
}

// connect tunnels one CONNECT through the gateway's CONNECT port.
func (g *Relay) connect(w http.ResponseWriter, r *http.Request) {
	target := r.RequestURI
	if _, _, err := net.SplitHostPort(target); err != nil {
		http.Error(w, "CONNECT needs host:port", http.StatusBadRequest)
		return
	}
	botID := botIDFromProxyAuth(r.Header.Get("Proxy-Authorization"))
	tok, isBot, err := g.tokenFor(r.Context(), botID, g.Token)
	if err != nil {
		g.logf("gateway relay: CONNECT %s: %v", target, err)
		http.Error(w, "this host has no gateway token right now", http.StatusServiceUnavailable)
		return
	}
	dial := g.Dial
	if dial == nil {
		dial = (&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	}
	up, upr, resp, err := g.connectUpstream(r.Context(), dial, target, tok)
	if err != nil {
		g.logf("gateway relay: CONNECT %s: %v", target, err)
		http.Error(w, "the gateway relay could not reach the gateway", http.StatusBadGateway)
		return
	}
	if resp.StatusCode != http.StatusOK {
		if isBot && resp.StatusCode == http.StatusProxyAuthRequired {
			if g.OnBotTokenRejected != nil {
				g.OnBotTokenRejected(botID, tok)
			}
			if hostTok, herr := g.Token(r.Context()); herr == nil && hostTok != "" {
				_ = up.Close()
				up, upr, resp, err = g.connectUpstream(r.Context(), dial, target, hostTok)
				if err != nil {
					g.logf("gateway relay: CONNECT %s: retry with the host token: %v", target, err)
					http.Error(w, "the gateway relay could not reach the gateway", http.StatusBadGateway)
					return
				}
			}
		}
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
