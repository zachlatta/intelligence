package gateway

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/zachlatta/intelligence/internal/gatewayauth"
)

// maxReplayBody is the largest request body kept to be sent again on a retry. A larger one is
// streamed once, and its response passes through whatever it is.
const maxReplayBody = 32 << 20

// sessionKey is the client's session id for affinity: the first of the provider's session headers
// sent, else the token's own session, else "" (the run's one session).
func (p *Provider) sessionKey(h http.Header, tokenSession string) string {
	for _, name := range p.sessionHeaders {
		if v := strings.TrimSpace(h.Get(name)); v != "" {
			return truncate(v, maxSessionKey)
		}
	}
	return truncate(tokenSession, maxSessionKey)
}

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
func replayBody(r *http.Request) (body func() io.ReadCloser, replayable bool, err error) {
	if r.Body == nil || r.Body == http.NoBody {
		return func() io.ReadCloser { return http.NoBody }, true, nil
	}
	buf, err := io.ReadAll(io.LimitReader(r.Body, maxReplayBody+1))
	if err != nil {
		return nil, false, err
	}
	if len(buf) > maxReplayBody {
		rest := r.Body
		return func() io.ReadCloser {
			return struct {
				io.Reader
				io.Closer
			}{io.MultiReader(bytes.NewReader(buf), rest), rest}
		}, false, nil
	}
	return func() io.ReadCloser { return io.NopCloser(bytes.NewReader(buf)) }, true, nil
}

// serveRouted serves a request on the login the Router picks (doc 04 §1.6):
//
//   - It takes a slot of the run's in-flight cap, then picks the session's login and a token from
//     the run's bucket on it.
//   - A rate-limit or overload response (429, 529, a rejected quota) whose head arrives before any
//     byte was sent to the client cools the login, rebinds the session to the next best login and
//     is tried there once; the client never sees it. One that comes later (the retry's, or an error
//     event inside a stream) passes through, and still cools the login, so the CLI's own retry lands
//     on the rebound login.
//   - A 401 asks the broker to refresh the login if the token it refused is still current, and is
//     tried once more.
//   - With no login left to serve, the client gets the provider's 429 shape with retry-after the
//     soonest reset, which the workflow treats as a quota wait.
func (p *Proxy) serveRouted(w http.ResponseWriter, r *http.Request, prov *Provider, rest string, grant gatewayauth.Grant, rec *Record, start time.Time) {
	ctx := r.Context()
	rt := p.Router
	key := RouteKey{AccountID: grant.AccountID, Provider: prov.Name, RunID: grant.RunID, Host: rec.Host,
		Session: prov.sessionKey(r.Header, grant.SessionID), Expires: grant.ExpiresAt}
	refuse := func(status int, typ, msg, retryAfter string) {
		rec.Status, rec.ErrorType = status, typ
		if retryAfter != "" {
			w.Header().Set("Retry-After", retryAfter)
		}
		writeError(w, prov, status, typ, msg)
	}

	release, err := rt.Admit(ctx, key)
	if errors.Is(err, ErrRunBusy) {
		refuse(http.StatusTooManyRequests, errRunBusy, "this run already has the most "+prov.Name+" requests in flight it may", "5")
		return
	}
	if err != nil {
		rec.ErrorType = "client_closed"
		return
	}
	defer release()
	body, replayable, err := replayBody(r)
	if err != nil {
		rec.ErrorType = "client_closed"
		return
	}

	base := *rec
	avoid := ""
	refreshed := false
	for try := 0; ; try++ {
		final := try > 0 || !replayable
		up, err := rt.Pick(ctx, key, avoid)
		var none *NoLoginError
		switch {
		case errors.As(err, &none) && !none.RetryAt.IsZero():
			now := p.now()
			refuse(http.StatusTooManyRequests, errNoLogin, "every "+prov.Name+" subscription login is rate-limited until "+
				none.RetryAt.UTC().Format(time.RFC3339), retryAfterSeconds(none.RetryAt, now))
			return
		case errors.Is(err, ErrNoLogin):
			refuse(http.StatusServiceUnavailable, errNoLogin, "no subscription login can serve "+prov.Name+" right now", "60")
			return
		case err != nil:
			if ctx.Err() != nil {
				rec.ErrorType = "client_closed"
				return
			}
			p.logf("gateway: %s pick a login: %v", prov.Name, err)
			refuse(http.StatusServiceUnavailable, errUnavailable, "the gateway cannot read the "+prov.Name+" logins right now", "60")
			return
		}
		rec.LoginID = up.LoginID
		if err := rt.Throttle(ctx, key, up.LoginID); err != nil {
			var th *ThrottledError
			if errors.As(err, &th) {
				refuse(http.StatusTooManyRequests, errThrottled, "this run is sending "+prov.Name+" requests faster than its share of the login",
					strconv.FormatInt(max(int64(th.Wait/time.Second), 1), 10))
				return
			}
			rec.ErrorType = "client_closed"
			return
		}
		cool := func(status int, h http.Header, reason string) {
			until := coolUntil(status, h, p.now())
			if err := rt.Cool(context.WithoutCancel(ctx), key.AccountID, up.LoginID, until, reason); err != nil {
				p.logf("gateway: %s cool login %s: %v", prov.Name, up.LoginID, err)
			}
		}
		// A rate-limited head cools the login before anything reaches the client, so the CLI's own
		// retry of a passed-through 429 already lands on another login.
		head := func(resp *http.Response) bool {
			if rateLimited(resp.StatusCode, resp.Header) {
				cool(resp.StatusCode, resp.Header, "status "+strconv.Itoa(resp.StatusCode))
				return !final
			}
			return !final && resp.StatusCode == http.StatusUnauthorized && rt.Refresher != nil && !refreshed
		}
		in := r.WithContext(ctx)
		in.Body = body()
		res := p.forward(w, in, prov, rest, up, rec, start, head)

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
			cool(status, res.header, rec.StreamError)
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
