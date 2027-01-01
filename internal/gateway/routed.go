package gateway

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/zachlatta/intelligence/internal/gatewayauth"
	"github.com/zachlatta/intelligence/internal/subbroker"
)

// maxReplayBody is the largest request body kept to be sent again on a retry. A larger one is
// streamed once, and its response passes through whatever it is.
const maxReplayBody = 32 << 20

// sessionKey is the client's session id for affinity: the first of the provider's session headers
// sent, else "" (the run's one session).
func (p *Provider) sessionKey(h http.Header) string {
	for _, name := range p.sessionHeaders {
		if v := strings.TrimSpace(h.Get(name)); v != "" {
			return truncate(v, maxSessionKey)
		}
	}
	return ""
}

// Client session states, as gateway_requests.client_session_state stores them. A record with
// none ("") is one this gateway did not read a session for (a secret route), or one an older
// gateway spooled: it is stored as unrecorded.
const (
	SessionAbsent      = "absent"      // the request named no session
	SessionUUID        = "uuid"        // it named one in the shape the CLIs send: client_session holds it
	SessionMalformed   = "malformed"   // it named something else, which is not kept
	SessionConflicting = "conflicting" // it named more than one (repeated or several headers): none is kept
)

// clientSession is the session id the client sent, as evidence for reconciling requests with a
// run's agents (README, Agent API gateway, Which agent made a call). It reads every value of every
// one of the provider's session headers: one UUID (lower-cased; repeated as is counts once), the
// shape Claude Code's X-Claude-Code-Session-Id and Codex's session-id take, is kept; two or more
// different values are conflicting and none is picked; anything else is malformed. Only a UUID is
// ever kept, so no text a guest chooses reaches a row or a log. The client sends it, so it is never
// proof of which agent sent the request, only a key a run's own report of its agents can be
// matched on. Routing reads its own key (sessionKey) and is unchanged by it.
func (p *Provider) clientSession(h http.Header) (id, state string) {
	seen := map[string]bool{}
	malformed := false
	for _, name := range p.sessionHeaders {
		for _, v := range h.Values(name) {
			v = strings.TrimSpace(v)
			switch {
			case v == "":
			case sessionUUID.MatchString(v):
				seen[strings.ToLower(v)] = true
			default:
				malformed = true
			}
		}
	}
	switch {
	case len(seen) > 1 || (len(seen) == 1 && malformed):
		return "", SessionConflicting
	case malformed:
		return "", SessionMalformed
	}
	for v := range seen {
		return v, SessionUUID
	}
	return "", SessionAbsent
}

var sessionUUID = regexp.MustCompile(`^[0-9A-Fa-f]{8}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{12}$`)

// truncate keeps at most n bytes of s as valid UTF-8 (Postgres text refuses anything else): a cut
// never splits a character, and invalid bytes are dropped.
func truncate(s string, n int) string {
	s = strings.ToValidUTF8(s, "")
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// rateLimitedStream says whether an error event inside a stream is a rate-limit or overload one.
func rateLimitedStream(kind string) bool {
	k := strings.ToLower(kind)
	return strings.Contains(k, "rate_limit") || strings.Contains(k, "overloaded") || strings.Contains(k, "usage_limit") ||
		k == "insufficient_quota"
}

// replayBody reads the request body so it can be sent twice. replayable is false for a body over
// maxReplayBody: body then gives the one stream, and there is no second try.
// buf is the whole body when replayable (nil for none), for the gateway to read without a second
// copy (classifyGeneration); it must not be changed.
func replayBody(r *http.Request) (body func() io.ReadCloser, buf []byte, replayable bool, err error) {
	if r.Body == nil || r.Body == http.NoBody {
		return func() io.ReadCloser { return http.NoBody }, nil, true, nil
	}
	buf, err = io.ReadAll(io.LimitReader(r.Body, maxReplayBody+1))
	if err != nil {
		return nil, nil, false, err
	}
	if len(buf) > maxReplayBody {
		rest := r.Body
		return func() io.ReadCloser {
			return struct {
				io.Reader
				io.Closer
			}{io.MultiReader(bytes.NewReader(buf), rest), rest}
		}, nil, false, nil
	}
	return func() io.ReadCloser { return io.NopCloser(bytes.NewReader(buf)) }, buf, true, nil
}

// serveRouted serves a request on the login the Router picks (doc 04 §1.6):
//
//   - It takes a slot of the run's in-flight cap, then picks the session's login and a token from
//     the run's bucket on it.
//   - A rate-limit or overload response (429, 529, a rejected quota) whose head arrives before any
//     byte was sent to the client cools the login, rebinds the session to the next best login and
//     is tried there once; the client never sees it. One that comes later (the retry's, or an error
//     event inside a stream) passes through, and still cools the login, so the CLI's own retry lands
//     on the rebound login. For an Antigravity generation, "the login" is only its model there, or
//     its model's quota group (google_group.go).
//   - A 401 asks the broker to refresh the login if the token it refused is still current, and is
//     tried once more.
//   - With no login left to serve, the client gets the provider's 429 shape with retry-after the
//     soonest reset, which the workflow treats as a quota wait.
func (p *Proxy) serveRouted(w http.ResponseWriter, r *http.Request, prov *Provider, rest string, grant gatewayauth.Grant, rec *Record, start time.Time) {
	ctx := r.Context()
	rt := p.Router
	key := routeKey(r, prov, grant, rec)
	release, ok := p.admit(w, r, prov, key, rec)
	if !ok {
		return
	}
	defer release()
	body, buf, replayable, err := replayBody(r)
	if err != nil {
		rec.ErrorType = "client_closed"
		return
	}
	// A run's generation call keeps agy's own label of it, from the buffer just read, on every
	// attempt (base below); it changes neither the request nor its routing (key is already set).
	classifyGeneration(prov, r, rest, grant.RunID, buf, replayable, rec)
	var unread string
	if key.Model, key.Group, unread = prov.generationOf(r, rest, buf, replayable); unread != "" {
		rt.noteUnread(prov.Name, unread)
	}
	if prov.Name == subbroker.Claude {
		path, _, _ := strings.Cut(rest, "?")
		if path == "/v1/messages" {
			model := generationModel(buf)
			key.Unclassified = model == ""
			if strings.HasPrefix(model, "claude-fable-") {
				key.Group = "fable"
			}
		}
	}

	base := *rec
	avoid := ""
	refreshed := false
	for try := 0; ; try++ {
		final := try > 0 || !replayable
		up, ok := p.pickAndThrottle(w, r, prov, key, avoid, rec)
		if !ok {
			return
		}
		cool := p.cooler(ctx, prov, key, up)
		tryCtx, cut := ctx, context.CancelCauseFunc(func(error) {})
		if key.Model != "" {
			tryCtx, cut = context.WithCancelCause(ctx)
		}
		// A rate-limited head cools the login before anything reaches the client, so the CLI's own
		// retry of a passed-through 429 already lands on another login.
		head := func(resp *http.Response) bool {
			if rateLimited(resp.StatusCode, resp.Header) {
				reason := "status " + strconv.Itoa(resp.StatusCode)
				if key.Model == "" {
					cool(resp.StatusCode, resp.Header, reason)
					return !final
				}
				late := time.AfterFunc(refusalBodyWait, func() { cut(errIdle) }) // a body that stalls must not hold up the failover
				body := peekRefusal(resp)
				late.Stop()
				p.hold(ctx, prov, key, up, resp.StatusCode, resp.Header, body, reason)
				return !final
			}
			return !final && resp.StatusCode == http.StatusUnauthorized && rt.Refresher != nil && !refreshed
		}
		in := r.WithContext(tryCtx)
		in.Body = body()
		res := p.forward(w, in, prov, rest, up, rec, start, head)
		cut(nil)

		limited := rateLimited(res.status, res.header)
		if !limited && rateLimitedStream(rec.StreamError) {
			// An error event inside a stream that had begun: it has passed through; cool the login
			// so the CLI's retry is rebound.
			limited = true
			if rec.ErrorType == "" {
				rec.ErrorType = "rate_limited"
			}
			status := http.StatusTooManyRequests
			if strings.Contains(strings.ToLower(rec.StreamError), "overloaded") {
				status = 529
			}
			if key.Model != "" {
				p.hold(ctx, prov, key, up, status, res.header, nil, rec.StreamError)
			} else {
				cool(status, res.header, rec.StreamError)
			}
		}
		if !res.retried {
			return
		}

		tried := *rec
		dur := int(p.now().Sub(start).Milliseconds())
		tried.Duration = &dur
		*rec = base
		if limited {
			tried.ErrorType = "rate_limited"
			rec.FailoverFrom = &tried
			avoid = up.LoginID
			continue
		}
		// 401: the same login, once its token is refreshed (or the next best if the broker could not).
		refreshed = true
		tried.ErrorType = "upstream_unauthorized"
		if p.Recorder != nil {
			p.Recorder.Record(tried)
		}
		if err := rt.Refresh(ctx, key.AccountID, up); err != nil {
			p.logf("gateway: %s refresh login %s: %v", prov.Name, up.LoginID, err)
		}
	}
}

// routeKey is the session a request belongs to, for the Router.
func routeKey(r *http.Request, prov *Provider, grant gatewayauth.Grant, rec *Record) RouteKey {
	return RouteKey{AccountID: grant.AccountID, Provider: prov.Name, RunID: grant.RunID, Host: rec.Host,
		Session: prov.sessionKey(r.Header), Expires: grant.ExpiresAt}
}

// refuseRouted answers a routed request with a gateway-made error, and records it.
func refuseRouted(w http.ResponseWriter, prov *Provider, rec *Record, status int, typ, msg, retryAfter string) {
	rec.Status, rec.ErrorType = status, typ
	if retryAfter != "" {
		w.Header().Set("Retry-After", retryAfter)
	}
	writeError(w, prov, status, typ, msg)
}

// admit takes one of the run's in-flight slots, or answers the request (429 when the run is at
// its cap) and says not to go on.
func (p *Proxy) admit(w http.ResponseWriter, r *http.Request, prov *Provider, key RouteKey, rec *Record) (release func(), ok bool) {
	release, err := p.Router.Admit(r.Context(), key)
	if errors.Is(err, ErrRunBusy) {
		refuseRouted(w, prov, rec, http.StatusTooManyRequests, errRunBusy, "this run already has the most "+prov.Name+" requests in flight it may", "5")
		return nil, false
	}
	if err != nil {
		rec.ErrorType = "client_closed"
		return nil, false
	}
	return release, true
}

// pickAndThrottle picks the session's login (not avoid) and takes a token from the run's bucket on
// it, setting rec's login; or answers the request (429 or 503) and says not to go on.
func (p *Proxy) pickAndThrottle(w http.ResponseWriter, r *http.Request, prov *Provider, key RouteKey, avoid string, rec *Record) (Upstream, bool) {
	ctx := r.Context()
	rt := p.Router
	up, err := rt.Pick(ctx, key, avoid)
	var none *NoLoginError
	switch {
	case errors.As(err, &none) && !none.RetryAt.IsZero():
		now := p.now()
		refuseRouted(w, prov, rec, http.StatusTooManyRequests, errNoLogin, none.refusal(prov.Name), retryAfterSeconds(none.RetryAt, now))
		return Upstream{}, false
	case errors.Is(err, ErrNoLogin):
		refuseRouted(w, prov, rec, http.StatusServiceUnavailable, errNoLogin, "no subscription login can serve "+prov.Name+" right now", "60")
		return Upstream{}, false
	case err != nil:
		if ctx.Err() != nil {
			rec.ErrorType = "client_closed"
			return Upstream{}, false
		}
		p.logf("gateway: %s pick a login: %v", prov.Name, err)
		refuseRouted(w, prov, rec, http.StatusServiceUnavailable, errUnavailable, "the gateway cannot read the "+prov.Name+" logins right now", "60")
		return Upstream{}, false
	}
	rec.LoginID = up.LoginID
	if err := rt.Throttle(ctx, key, up.LoginID); err != nil {
		var th *ThrottledError
		if errors.As(err, &th) {
			refuseRouted(w, prov, rec, http.StatusTooManyRequests, errThrottled, "this run is sending "+prov.Name+" requests faster than its share of the login",
				strconv.FormatInt(max(int64(th.Wait/time.Second), 1), 10))
			return Upstream{}, false
		}
		rec.ErrorType = "client_closed"
		return Upstream{}, false
	}
	return up, true
}

// cooler cools up's login until the rate-limited response's reset.
func (p *Proxy) cooler(ctx context.Context, prov *Provider, key RouteKey, up Upstream) func(status int, h http.Header, reason string) {
	return func(status int, h http.Header, reason string) {
		until := coolUntil(status, h, p.now())
		if err := p.Router.Cool(context.WithoutCancel(ctx), key.AccountID, up.LoginID, until, reason); err != nil {
			p.logf("gateway: %s cool login %s: %v", prov.Name, up.LoginID, err)
		}
	}
}

// hold holds the request's model, and its quota group if that is used up, on up's login after a
// rate-limited response to a generation, whose body starts with body. The login serves everything
// else.
func (p *Proxy) hold(ctx context.Context, prov *Provider, key RouteKey, up Upstream, status int, h http.Header, body []byte, reason string) {
	ctx = context.WithoutCancel(ctx)
	holds := p.Router.holdsFor(ctx, up.LoginID, key, status, h, body)
	if err := p.Router.Hold(ctx, key.AccountID, up.LoginID, holds, reason); err != nil {
		p.logf("gateway: %s hold a model on login %s: %v", prov.Name, up.LoginID, err)
	}
}

// serveRoutedWebSocket serves a WebSocket upgrade on the login the Router picks, as serveRouted
// serves a request, but for a session:
//
//   - It holds one of the run's in-flight slots for the session's life: a session carries one
//     response at a time, so it counts as one request in flight.
//   - It picks the login by the session's key (affinity) and takes one token from the run's bucket.
//   - A handshake refused as rate-limited (429, 529) cools the login and reaches the client as
//     sent; so does a rate-limit error frame inside the session. Nothing is retried or failed over:
//     once upgraded, the session is the client's, and its own reconnect is picked afresh.
//
// It reports whether it ran a session (which records its own rows).
func (p *Proxy) serveRoutedWebSocket(w http.ResponseWriter, r *http.Request, prov *Provider, rest string, grant gatewayauth.Grant, rec *Record, start time.Time) bool {
	key := routeKey(r, prov, grant, rec)
	release, ok := p.admit(w, r, prov, key, rec)
	if !ok {
		return false
	}
	defer release()
	up, ok := p.pickAndThrottle(w, r, prov, key, "", rec)
	if !ok {
		return false
	}
	return p.webSocket(w, r, prov, rest, up, rec, start, p.cooler(r.Context(), prov, key, up))
}
