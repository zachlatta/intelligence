package gateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/zachlatta/intelligence/internal/gatewayauth"
)

// Upstream is the broker login a request is served by: its id, its current access token, and the
// provider account it signs in to where the provider wants it named (Codex: the ChatGPT account).
type Upstream struct {
	LoginID     string
	AccessToken string
	AccountID   string
}

// String never shows the token or the account, so a logged or printed Upstream is safe.
func (u Upstream) String() string   { return "login " + u.LoginID }
func (u Upstream) GoString() string { return u.String() }

// ErrNoLogin: the account has no broker login for the provider that can serve now (none enrolled,
// disabled, waiting for a new enrollment, or its access token ended).
var ErrNoLogin = errors.New("no broker login can serve this provider")

// ErrUnknownPeer: the caller's address is not a tailnet node.
var ErrUnknownPeer = errors.New("caller is not a known tailnet node")

// TokenVerifier checks a gateway token presented from host (gatewayauth.Verifier).
type TokenVerifier interface {
	Verify(ctx context.Context, tok, host string) (gatewayauth.Grant, error)
}

// HostResolver names the tailnet host an address belongs to (TailscaleWhoIs).
type HostResolver interface {
	WhoIs(ctx context.Context, ip netip.Addr) (string, error)
}

// LoginSource gives the login that serves an account's requests to a provider (Logins).
type LoginSource interface {
	Current(ctx context.Context, account int64, provider string) (Upstream, error)
}

// RequestRecorder takes each request's record, without blocking (Recorder).
type RequestRecorder interface {
	Record(Record)
}

// BudgetGuard knows how many tokens a grant's scope has used through the gateway (the whole run
// for a run's token, the token itself otherwise), and takes the signal that it went over its cap
// (Budgets).
type BudgetGuard interface {
	Used(ctx context.Context, g gatewayauth.Grant) (int64, error)
	// Exceeded is called for each request refused over the cap; it signals once per scope and
	// cap, and logs its own failures.
	Exceeded(ctx context.Context, g gatewayauth.Grant, provider string, used int64)
}

// DefaultIdleTimeout cuts an upstream response that sends nothing for this long. Streams send
// pings well within it.
const DefaultIdleTimeout = 10 * time.Minute

// Gateway-made error types, in the provider's error shape, so the agent's transcript says why.
const (
	errUnauthorized        = "intelligence_unauthorized"
	errBadRequest          = "intelligence_bad_request"
	errForbidden           = "intelligence_forbidden"
	errNoLogin             = "intelligence_no_login"
	errUnavailable         = "intelligence_gateway_unavailable"
	errUpstreamUnreachable = "intelligence_upstream_unreachable"
	errRunBusy             = "intelligence_run_busy"
	errThrottled           = "intelligence_throttled"
	errBudgetExceeded      = "intelligence_budget_exceeded"
)

// Proxy is the gateway's provider reverse proxy (mode A): auth → policy → inject → stream →
// account, for each provider under its path prefix.
//
// For each request it checks the igt_ token (Bearer or x-api-key) against the host the request
// came from (tailscale WhoIs), checks the provider and path against the token and the provider's
// allowlist, strips every client credential and forwarding header, injects the login's access
// token, and streams the response back as it arrives, flushing each chunk, while a tap counts
// usage. Request bodies pass byte for byte; upstream responses pass through verbatim but for
// Set-Cookie. No token is ever logged, recorded or echoed.
type Proxy struct {
	Providers []*Provider
	Verifier  TokenVerifier
	WhoIs     HostResolver
	Logins    LoginSource
	// Router, if set, picks the login instead of Logins: session affinity, quota pace, cooling and
	// failover, the 401 refresh, and the per-run cap and token buckets (doc 04 §1.6).
	Router   *Router
	Recorder RequestRecorder // nil: no records
	// Activity counts each run's requests in flight for the stall watchdog; nil counts none.
	Activity *RunActivity
	// Budgets, if set, enforces each token's cap (gatewayauth.Grant.CapTokens): a request whose
	// scope has used it is refused with intelligence_budget_exceeded, and signalled.
	Budgets BudgetGuard
	// Transport carries upstream requests; nil is a shared one with no proxy and no automatic
	// compression, so responses pass through as the provider encoded them.
	Transport http.RoundTripper
	// TrustForwardedFromLoopback takes the caller's address from the last X-Forwarded-For entry
	// when the connection comes from loopback: tailscale serve, terminating TLS in front of the
	// gateway, connects from localhost and appends the real peer. Anything else is taken from the
	// connection itself.
	TrustForwardedFromLoopback bool
	// TrustedForwarders are peers besides loopback read the same way (tailscale serve in a sidecar
	// container), when TrustForwardedFromLoopback is set.
	TrustedForwarders *Forwarders
	IdleTimeout       time.Duration // zero: DefaultIdleTimeout
	Logf              func(format string, args ...any)
	Now               func() time.Time
	// WebSockets relays upgrades on a provider's WebSocket routes (Codex's Responses over
	// WebSocket) frame by frame, reading usage from the frames. Off, every upgrade is refused
	// with 403, and Codex uses HTTP streaming.
	WebSockets bool

	transportOnce sync.Once
	transport     http.RoundTripper

	flights inFlight // requests in flight by gateway token id (Cut)

	wsMu       sync.Mutex
	wsSessions map[*wsSession]struct{}
	wsCut      bool // a drain is cutting the sessions: no new ones
}

// Cut ends every request in flight on the gateway token id at once (a hard revoke:
// gatewayauth.Verifier.OnCut), and returns how many it cut. Their records say "revoked".
func (p *Proxy) Cut(id string) int { return p.flights.cut(id) }

func (p *Proxy) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

func (p *Proxy) logf(format string, args ...any) {
	if p.Logf != nil {
		p.Logf(format, args...)
		return
	}
	log.Printf(format, args...)
}

func (p *Proxy) idleTimeout() time.Duration {
	if p.IdleTimeout > 0 {
		return p.IdleTimeout
	}
	return DefaultIdleTimeout
}

func (p *Proxy) upstreamTransport() http.RoundTripper {
	p.transportOnce.Do(func() {
		if p.Transport != nil {
			p.transport = p.Transport
			return
		}
		t := http.DefaultTransport.(*http.Transport).Clone()
		t.Proxy = nil               // the gateway is the egress: never through another proxy
		t.DisableCompression = true // pass the provider's encoding through untouched
		t.MaxIdleConnsPerHost = 64
		t.ForceAttemptHTTP2 = true
		p.transport = t
	})
	return p.transport
}

// route finds the provider whose prefix starts the path, and the rest of the escaped path.
func (p *Proxy) route(r *http.Request) (*Provider, string) {
	path := r.URL.EscapedPath()
	for _, prov := range p.Providers {
		pre := "/" + prov.Prefix
		if path == pre {
			return prov, ""
		}
		if rest, ok := strings.CutPrefix(path, pre+"/"); ok {
			return prov, "/" + rest
		}
	}
	return nil, ""
}

// clientToken is the gateway token the client sent: its bearer, else its x-api-key.
func clientToken(r *http.Request) string {
	if scheme, tok, ok := strings.Cut(r.Header.Get("Authorization"), " "); ok && strings.EqualFold(scheme, "Bearer") {
		return strings.TrimSpace(tok)
	}
	return strings.TrimSpace(r.Header.Get("X-Api-Key"))
}

// callerIP is the tailnet address the request came from: the connection's, or, when trustForwarded
// is set and the connection comes from loopback or one of fw (tailscale serve), the last
// X-Forwarded-For entry.
func callerIP(r *http.Request, trustForwarded bool, fw *Forwarders) (netip.Addr, bool) {
	ap, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return netip.Addr{}, false
	}
	ip := ap.Addr().Unmap()
	if !forwardedBy(r.Context(), ip, trustForwarded, fw) {
		return ip, true
	}
	vals := r.Header.Values("X-Forwarded-For")
	if len(vals) == 0 {
		return netip.Addr{}, false
	}
	parts := strings.Split(vals[len(vals)-1], ",")
	fwd, err := netip.ParseAddr(strings.TrimSpace(parts[len(parts)-1]))
	if err != nil {
		return netip.Addr{}, false
	}
	return fwd.Unmap(), true
}

// httpRefusal is how an HTTP request is refused: status, error type and message, none with a token.
type httpRefusal struct {
	status   int
	typ, msg string
}

// authenticate checks the gateway token tok against the tailnet host the request came from
// (WhoIs) and returns its grant and that host, or why it is refused.
func authenticate(ctx context.Context, r *http.Request, tok string, whois HostResolver, v TokenVerifier, trustForwarded bool,
	fw *Forwarders, logf func(string, ...any)) (gatewayauth.Grant, string, *httpRefusal) {
	if tok == "" {
		return gatewayauth.Grant{}, "", &httpRefusal{http.StatusUnauthorized, errUnauthorized, "no gateway token: send the run's igt_ token as the bearer"}
	}
	ip, ok := callerIP(r, trustForwarded, fw)
	if !ok {
		return gatewayauth.Grant{}, "", &httpRefusal{http.StatusUnauthorized, errUnauthorized, "the gateway cannot tell which host this request came from"}
	}
	host, err := whois.WhoIs(ctx, ip)
	switch {
	case errors.Is(err, ErrUnknownPeer):
		return gatewayauth.Grant{}, "", &httpRefusal{http.StatusUnauthorized, errUnauthorized, "the request did not come from a known tailnet host"}
	case err != nil:
		logf("gateway: whois %v: %v", ip, err)
		return gatewayauth.Grant{}, "", &httpRefusal{http.StatusServiceUnavailable, errUnavailable, "the gateway cannot identify the calling host right now"}
	}
	grant, err := v.Verify(ctx, tok, host)
	if err != nil {
		for known, msg := range refusals {
			if errors.Is(err, known) {
				return gatewayauth.Grant{}, host, &httpRefusal{http.StatusUnauthorized, errUnauthorized, msg}
			}
		}
		logf("gateway: verify: %v", err)
		return gatewayauth.Grant{}, host, &httpRefusal{http.StatusServiceUnavailable, errUnavailable, "the gateway cannot check tokens right now"}
	}
	return grant, host, nil
}

// clientOnlyHeaders never reach a provider: the client's credentials and anything that says the
// request was forwarded. Tailscale-* (identity headers tailscale serve adds) go by prefix.
var clientOnlyHeaders = []string{
	"Authorization", "X-Api-Key", "Proxy-Authorization", "Cookie",
	"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto", "X-Forwarded-Port", "X-Forwarded-Server", "X-Real-Ip",
}

func stripClientHeaders(h http.Header) {
	for _, k := range clientOnlyHeaders {
		h.Del(k)
	}
	for k := range h {
		if strings.HasPrefix(k, "Tailscale-") {
			delete(h, k)
		}
	}
}

func writeError(w http.ResponseWriter, prov *Provider, status int, typ, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(prov.errorBody(typ, msg))
}

// refusals says why a token was refused, without the token.
var refusals = map[error]string{
	gatewayauth.ErrInvalid:   "the gateway token is not recognised",
	gatewayauth.ErrRevoked:   "the gateway token was revoked",
	gatewayauth.ErrExpired:   "the gateway token has expired",
	gatewayauth.ErrWrongHost: "the gateway token belongs to another host",
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := p.now()
	prov, rest := p.route(r)
	if prov == nil {
		http.NotFound(w, r)
		return
	}
	ctx := r.Context()
	refuse := func(host string, status int, typ, msg string) {
		if status == http.StatusServiceUnavailable {
			w.Header().Set("Retry-After", "60")
		}
		writeError(w, prov, status, typ, msg)
		p.logf("gateway: %s %s %s host=%q refused %d: %s", prov.Name, r.Method, rest, host, status, msg)
	}

	grant, host, ref := authenticate(ctx, r, clientToken(r), p.WhoIs, p.Verifier, p.TrustForwardedFromLoopback, p.TrustedForwarders, p.logf)
	if ref != nil {
		refuse(host, ref.status, ref.typ, ref.msg)
		return
	}

	p.serveGranted(w, r, prov, rest, rest, grant, host, start)
}

// serveGranted serves a request whose gateway token is verified, from host: the provider and
// path policy, the token budget, the login, the injection, the stream and its record (with
// recPath as its path). The provider routes and the CONNECT interception both end here, so both
// are capped (Budgets) and cut by a hard revoke (Cut).
func (p *Proxy) serveGranted(w http.ResponseWriter, r *http.Request, prov *Provider, rest, recPath string, grant gatewayauth.Grant, host string, start time.Time) {
	enableFullDuplex(w)
	// A hard revoke of the token cuts the request wherever it is (Cut).
	ctx, cancel := context.WithCancelCause(r.Context())
	defer cancel(nil)
	r = r.WithContext(ctx)
	defer p.flights.track(grant.CredentialID, cancel)()

	rec := Record{AccountID: grant.AccountID, RunID: grant.RunID, BotID: grant.BotID, BotTurnID: grant.BotTurnID,
		RoutineID: grant.RoutineID, CredentialID: grant.CredentialID, Host: host,
		Provider: prov.Name, Path: recPath, StartedAt: start}
	rec.ClientSession, rec.ClientSessionState = prov.clientSession(r.Header)
	session := false // a WebSocket session records each of its responses itself
	defer func() {
		if !session {
			p.finish(&rec, start)
		}
	}()
	refuseRecorded := func(status int, typ, msg string) {
		rec.Status, rec.ErrorType = status, typ
		if status == http.StatusServiceUnavailable {
			w.Header().Set("Retry-After", "60")
		}
		writeError(w, prov, status, typ, msg)
	}
	if !grant.AllowsProvider(prov.Name) {
		refuseRecorded(http.StatusForbidden, errForbidden, "this gateway token does not allow "+prov.Name)
		return
	}
	ws := p.WebSockets && isWebSocketUpgrade(r) && prov.allowsWebSocket(r.Method, rest)
	if !ws && !prov.allows(r.Method, rest) {
		refuseRecorded(http.StatusForbidden, errForbidden, "the gateway does not forward "+r.Method+" "+rest+" to "+prov.Name)
		return
	}
	if !ws && r.Header.Get("Upgrade") != "" {
		// Only a WebSocket route, with WebSockets on, is relayed (frame by frame, so usage is
		// counted); any other upgrade would carry what nothing counts or checks. Codex falls
		// back to SSE.
		refuseRecorded(http.StatusForbidden, errForbidden, "the gateway does not relay WebSockets yet: use HTTP streaming (SSE)")
		return
	}
	if p.Budgets != nil && grant.CapTokens > 0 {
		used, err := p.Budgets.Used(ctx, grant)
		if err != nil {
			p.logf("gateway: token budget: %v", err)
			refuseRecorded(http.StatusServiceUnavailable, errUnavailable, "the gateway cannot check this token budget right now")
			return
		}
		if used >= grant.CapTokens {
			p.Budgets.Exceeded(context.WithoutCancel(ctx), grant, prov.Name, used)
			scope, next := "this run", "raise the run's cap or cancel the run"
			if grant.RunID == "" {
				scope, next = "this gateway token", "raise its cap or mint a new token"
			}
			refuseRecorded(http.StatusForbidden, errBudgetExceeded, fmt.Sprintf(
				"%s has used %d of its %d-token gateway budget: %s", scope, used, grant.CapTokens, next))
			return
		}
	}
	// Only from here: a call refused over the cap is no life of the run (run_liveness_at). The other
	// refusals above count by their records.
	defer p.Activity.Begin(grant.AccountID, grant.RunID)()
	if p.Router != nil && ws {
		session = p.serveRoutedWebSocket(w, r, prov, rest, grant, &rec, start)
		return
	}
	if p.Router != nil {
		p.serveRouted(w, r, prov, rest, grant, &rec, start)
		return
	}
	up, err := p.Logins.Current(ctx, grant.AccountID, prov.Name)
	if errors.Is(err, ErrNoLogin) {
		refuseRecorded(http.StatusServiceUnavailable, errNoLogin, "no subscription login can serve "+prov.Name+" right now")
		return
	}
	if err != nil {
		p.logf("gateway: %s login: %v", prov.Name, err)
		refuseRecorded(http.StatusServiceUnavailable, errUnavailable, "the gateway cannot read the "+prov.Name+" login right now")
		return
	}
	rec.LoginID = up.LoginID
	if ws {
		session = p.webSocket(w, r, prov, rest, up, &rec, start, nil)
		return
	}
	p.forward(w, r, prov, rest, up, &rec, start, nil)
}

// enableFullDuplex lets the request body be read after the response headers are flushed. Go's
// HTTP/1 server closes an unread request body at the first flush otherwise, and a relayed request
// streams its body upstream while the upstream's response streams back: an upstream that answers
// before it has read the whole body (as a streaming one may) then lost the rest of it, and the
// transport closed its connection, cutting the stream. A writer that cannot (HTTP/2, which is
// full duplex already, or a hijacked tunnel's) is left as it is.
func enableFullDuplex(w http.ResponseWriter) {
	_ = http.NewResponseController(w).EnableFullDuplex()
}

// errIdle cuts an upstream that went quiet for longer than the idle timeout.
var errIdle = errors.New("upstream idle")

// errCompleted ends an upstream stream whose final event has come: T0.1 saw Codex streams held
// open after response.completed, and nothing after it matters to the client.
var errCompleted = errors.New("upstream stream complete")

// errRetry: the response is dropped unseen, for the request to be tried again.
var errRetry = errors.New("retry on another attempt")

// attempt is how one forward ended: the upstream status and headers (0 and nil if none came), and
// whether the response was dropped, unseen by the client, to be tried again.
type attempt struct {
	status  int
	header  http.Header
	retried bool
}

// forward streams the request to the provider and the response back. head, if not nil, sees the
// response's head before any byte reaches the client; if it says retry, the response is dropped.
func (p *Proxy) forward(w http.ResponseWriter, r *http.Request, prov *Provider, rest string, up Upstream, rec *Record, start time.Time,
	head func(*http.Response) (retry bool)) attempt {
	var res attempt
	ctx, cancel := context.WithCancelCause(r.Context())
	defer cancel(nil)
	idle := p.idleTimeout()
	timer := time.AfterFunc(idle, func() { cancel(errIdle) })
	defer timer.Stop()

	in := r.WithContext(ctx)
	var sent atomic.Int64 // the transport reads the request body in its own goroutine
	if r.Body != nil && r.Body != http.NoBody {
		in.Body = &countingBody{ReadCloser: r.Body, n: &sent}
	}
	var body *meteredBody
	var completed atomic.Bool
	// Whatever way the response ends (finished, cut, or ReverseProxy's abort panic on a broken
	// copy), close the tap and say how it ended.
	defer func() {
		rec.BytesUp = sent.Load()
		if body == nil {
			return
		}
		rec.Usage, _ = body.tap.Close()
		rec.BytesDown = body.n
		if !body.eof && rec.ErrorType == "" {
			switch {
			case errors.Is(context.Cause(ctx), errCut):
				rec.ErrorType = "revoked"
			case errors.Is(context.Cause(ctx), errIdle):
				rec.ErrorType = "upstream_idle"
			case r.Context().Err() != nil:
				rec.ErrorType = "client_closed"
			default:
				rec.ErrorType = "stream_cut"
			}
		}
	}()

	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			out := pr.Out
			out.URL.Scheme = prov.Upstream.Scheme
			out.URL.Host = prov.Upstream.Host
			// rest is an allowlisted path, matched exactly as escaped: it holds no escapes.
			out.URL.Path = strings.TrimSuffix(prov.Upstream.Path, "/") + rest
			out.URL.RawPath = ""
			out.URL.RawQuery = pr.In.URL.RawQuery
			out.Host = ""
			stripClientHeaders(out.Header)
			prov.inject(out.Header, up)
		},
		Transport:     p.upstreamTransport(),
		FlushInterval: -1, // flush every chunk: a stream reaches the client as it comes
		ModifyResponse: func(resp *http.Response) error {
			rec.QuotaAt = p.now()
			ttfb := int(rec.QuotaAt.Sub(start).Milliseconds())
			rec.TTFB = &ttfb
			rec.Status = resp.StatusCode
			resp.Header.Del("Set-Cookie")
			rec.Quota = prov.quota(resp.Header)
			res.status, res.header = resp.StatusCode, resp.Header.Clone()
			if head != nil && head(resp) {
				res.retried = true
				return errRetry // ReverseProxy closes the body and calls ErrorHandler, which writes nothing
			}
			body = &meteredBody{ReadCloser: resp.Body, timer: timer, idle: idle, completed: &completed,
				tap: newTap(prov.newParser(), prov.tapMediaType(r.Method, rest, resp.StatusCode, resp.Header.Get("Content-Type")),
					resp.Header.Get("Content-Encoding"), func() {
						completed.Store(true)
						cancel(errCompleted)
					})}
			resp.Body = body
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			switch {
			case errors.Is(err, errRetry):
			case errors.Is(context.Cause(ctx), errCut):
				rec.ErrorType = "revoked"
				writeError(w, prov, http.StatusUnauthorized, errUnauthorized, "the gateway token was revoked")
				rec.Status = http.StatusUnauthorized
			case r.Context().Err() != nil:
				rec.ErrorType = "client_closed"
			case errors.Is(context.Cause(ctx), errIdle):
				rec.ErrorType = "upstream_idle"
				writeError(w, prov, http.StatusGatewayTimeout, errUpstreamUnreachable, prov.Name+" sent nothing for "+idle.String())
				rec.Status = http.StatusGatewayTimeout
			default:
				p.logf("gateway: %s upstream: %v", prov.Name, err)
				rec.ErrorType = "upstream_unreachable"
				writeError(w, prov, http.StatusBadGateway, errUpstreamUnreachable, "the gateway could not reach "+prov.Name)
				rec.Status = http.StatusBadGateway
			}
		},
		ErrorLog: log.New(logWriter{p.logf}, "gateway: ", 0),
	}
	rp.ServeHTTP(w, in)
	return res
}

// finish records the request and logs one line for it: never a header, body or token.
func (p *Proxy) finish(rec *Record, start time.Time) {
	finishRecord(p.Recorder, p.logf, rec, start, p.now())
}

// finishRecord sets the request's duration unless it is set (a WebSocket response's row has its
// own), records it, and logs one line for it: never a header, body, token or value.
func finishRecord(recorder RequestRecorder, logf func(string, ...any), rec *Record, start, now time.Time) {
	if rec.Duration == nil {
		dur := int(now.Sub(start).Milliseconds())
		rec.Duration = &dur
	}
	dur := *rec.Duration
	if recorder != nil {
		recorder.Record(*rec)
	}
	suffix := ""
	if rec.ErrorType != "" {
		suffix = " " + rec.ErrorType
	}
	logf("gateway: %s %s host=%q status=%d %dms in=%d out=%d%s", rec.Provider, rec.Path, rec.Host, rec.Status, dur,
		rec.InputTokens+rec.CacheReadTokens+rec.CacheWriteTokens, rec.OutputTokens, suffix)
}

type logWriter struct{ logf func(string, ...any) }

func (l logWriter) Write(b []byte) (int, error) {
	l.logf("%s", strings.TrimRight(string(b), "\n"))
	return len(b), nil
}

// countingBody counts atomically: the transport reads the request body in its own goroutine.
type countingBody struct {
	io.ReadCloser
	n *atomic.Int64
}

func (c *countingBody) Read(b []byte) (int, error) {
	n, err := c.ReadCloser.Read(b)
	c.n.Add(int64(n))
	return n, err
}

// meteredBody is the upstream response as the client is sent it: it counts bytes, feeds the
// usage tap, and holds off the idle cut while bytes keep coming. Once the tap has read the
// stream's final event (completed), the upstream is cut and the client's stream ends cleanly.
type meteredBody struct {
	io.ReadCloser
	timer     *time.Timer
	idle      time.Duration
	tap       *tap
	completed *atomic.Bool
	n         int64
	eof       bool
}

func (m *meteredBody) Read(b []byte) (int, error) {
	n, err := m.ReadCloser.Read(b)
	if n > 0 {
		m.timer.Reset(m.idle)
		m.n += int64(n)
		m.tap.Write(b[:n])
	}
	if err != nil && !errors.Is(err, io.EOF) && m.completed.Load() {
		err = io.EOF
	}
	if errors.Is(err, io.EOF) {
		m.eof = true
	}
	return n, err
}
