package gateway

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"compress/zlib"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/zachlatta/intelligence/internal/subbroker"
)

// Google meters an Antigravity login in two model groups, each with its own 5-hour and weekly
// limit (subbroker.AntigravityGroup). So a 429 to a generation holds only that login's group, in
// gateway_login_group_holds: the other group's generations, and every call that is no generation,
// go on using the login. A refusal of a call that is no generation, which spends no group's quota,
// still cools the whole login (Router.Cool), as for the other providers.

// unknownGroup holds the generations whose group cannot be read: a body past the replay buffer,
// encoded or not plain JSON, or a model of neither group. They go upstream whatever group is held,
// and a 429 to one holds only them, for defaultCooling429 at most, as it may be about any model.
const unknownGroup = "unknown"

// maxModelName bounds the model name read from a request.
const maxModelName = 200

// modelGroup is the quota group a request spends, read from buf, the replay buffer: "" for one
// that is no Antigravity generation, unknownGroup for one whose group cannot be told. Nothing of
// the body is kept.
func (p *Provider) modelGroup(r *http.Request, rest string, buf []byte, replayable bool) string {
	path, _, _ := strings.Cut(rest, "?")
	if !p.generation || r.Method != http.MethodPost || path != googleGenerationPath && path != "/v1internal:generateContent" {
		return ""
	}
	if !replayable {
		return unknownGroup
	}
	for _, enc := range r.Header.Values("Content-Encoding") {
		if e := strings.TrimSpace(enc); e != "" && !strings.EqualFold(e, "identity") {
			return unknownGroup
		}
	}
	return cmp.Or(subbroker.AntigravityGroup(generationModel(buf)), unknownGroup)
}

// generationModel is the top-level "model" of a Cloud Code generation request, or "" unless body is
// exactly one JSON object that names it once, plainly: which one upstream reads must not be in
// doubt, as a 429 is charged to it. It walks body in place, so a long prompt is not copied.
func generationModel(body []byte) string {
	s := labelScanner{b: body}
	if !utf8.Valid(body) || !s.byte('{') || s.peek('}') {
		return ""
	}
	var model []byte
	for {
		key, plain := s.str()
		if !plain || !s.byte(':') {
			return ""
		}
		if bytes.EqualFold(key, []byte("model")) {
			v, plain := s.str()
			if !plain || model != nil || string(key) != "model" || len(v) == 0 || len(v) > maxModelName {
				return ""
			}
			model = v
		} else if !s.value(0) {
			return ""
		}
		if !s.byte(',') {
			break
		}
	}
	if !s.byte('}') {
		return ""
	}
	if s.ws(); s.i != len(s.b) {
		return ""
	}
	return string(model)
}

// Where a group hold's end comes from, as gateway_login_group_holds.source stores it.
const (
	holdByUpstream = "upstream" // Google's refusal said when to come back
	holdByMeter    = "meter"    // a fresh reading showed the group used up: until its reset, while readings confirm it
	holdByDefault  = "default"  // neither: a short pause
)

// groupHold is until when a login's model group is held, and how that is known. window is the
// used-up quota window (usage_current.window_id) of a hold by the meter.
type groupHold struct {
	until          time.Time
	source, window string
}

// holdFor is how long a 429 (or 529) to a generation of group on login holds it, the first that is
// known: the time the refusal itself gives; the reset of a window a fresh reading shows used up;
// a short default. body is the start of the refusal's, decoded.
func (r *Router) holdFor(ctx context.Context, loginID, group string, status int, h http.Header, body []byte) groupHold {
	now := r.now()
	out := groupHold{source: holdByDefault, until: coolUntil(status, http.Header{}, now)}
	told, ok := retryAfter(h.Get("Retry-After"), now)
	if at, inBody := googleRetryAt(body, now); inBody && (!ok || at.After(told)) {
		told, ok = at, true
	}
	switch {
	case ok:
		told = clampTime(told, now.Add(minCooling), now.Add(maxCooling))
		if group == unknownGroup && told.After(out.until) {
			return out
		}
		return groupHold{source: holdByUpstream, until: told}
	case group == unknownGroup || status != http.StatusTooManyRequests:
		return out // no meter reads it, or an overload, which says nothing of quota
	}
	window, reset, err := r.usedUpWindow(ctx, loginID, group, now)
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			r.logf("gateway: read the %s meter of login %s: %v", group, loginID, err)
		}
		return out
	}
	return groupHold{source: holdByMeter, until: reset, window: window}
}

// clampTime is t, at least lo and at most hi.
func clampTime(t, lo, hi time.Time) time.Time {
	if t.Before(lo) {
		return lo
	}
	if t.After(hi) {
		return hi
	}
	return t
}

// usedUpWindow is the window of login's group that a reading shows used up, the one that resets
// last, and when it resets. The reading must be the window's newest, under 15 minutes old
// (usage_current.stale), at 100%, with a reset to come that is no further off than the window is
// long (and 5 minutes, for rounding and clocks). pgx.ErrNoRows: there is none.
func (r *Router) usedUpWindow(ctx context.Context, loginID, group string, now time.Time) (window string, reset time.Time, err error) {
	ctx, cancel := context.WithTimeout(ctx, cmp.Or(r.QuotaWait, subbroker.DefaultQuotaWait))
	defer cancel()
	err = r.DB.QueryRow(ctx, `SELECT u.window_id, u.resets_at
		FROM broker_provider_logins l JOIN usage_current u ON u.provider = l.provider AND u.account = l.login
		WHERE l.id = $1::uuid AND starts_with(u.window_id, $2 || '/') AND u.used_pct >= 100 AND NOT u.stale
		AND u.resets_at > $3 AND u.resets_at <= u.last_observed + make_interval(secs => u.window_seconds) + interval '5 minutes'
		ORDER BY u.resets_at DESC, u.window_id LIMIT 1`, loginID, group, now).Scan(&window, &reset)
	return window, reset, err
}

// HoldGroup holds a login's model group: picks for the group skip the login, and nothing else
// does. A shorter hold never cuts a longer one short, but for one by the meter: a request got past
// it only because no reading confirms it any more, so what is known now replaces it.
func (r *Router) HoldGroup(ctx context.Context, account int64, loginID, group string, h groupHold, reason string) error {
	_, err := r.DB.Exec(ctx, `INSERT INTO gateway_login_group_holds AS g (login_id, account_id, model_group, held_until, source, window_id, reason, updated_at)
		VALUES ($1::uuid, $2, $3, $4, $5, $6, $7, now())
		ON CONFLICT (login_id, model_group) DO UPDATE SET held_until = EXCLUDED.held_until, source = EXCLUDED.source,
			window_id = EXCLUDED.window_id, reason = EXCLUDED.reason, updated_at = now()
		WHERE g.source = 'meter' OR EXCLUDED.held_until >= g.held_until`, loginID, account, group, h.until, h.source, h.window, reason)
	return err
}

// groupHolds are the holds of key's model group now, by login. If they cannot be read the request
// goes on as if there were none: at worst Google refuses it.
func (r *Router) groupHolds(ctx context.Context, key RouteKey, now time.Time) map[string]groupHold {
	soon, cancel := context.WithTimeout(ctx, cmp.Or(r.QuotaWait, subbroker.DefaultQuotaWait))
	defer cancel()
	out := map[string]groupHold{}
	rows, err := r.DB.Query(soon, `SELECT login_id::text, held_until, source FROM gateway_group_holds
		WHERE account_id = $1 AND provider = $2 AND model_group = $3 AND held_until > $4 AND confirmed`, key.AccountID, key.Provider, key.Group, now)
	if err == nil {
		var id string
		var h groupHold
		_, err = pgx.ForEachRow(rows, []any{&id, &h.until, &h.source}, func() error {
			out[id] = h
			return nil
		})
	}
	if err != nil && ctx.Err() == nil {
		r.logf("gateway: read the %s model group holds: %v", key.Provider, err)
	}
	return out
}

// clearGroupHolds ends every hold of a login's model groups, and says whether one was in force.
func (r *Router) clearGroupHolds(ctx context.Context, account int64, loginID string) (cleared bool, err error) {
	rows, err := r.DB.Query(ctx, `DELETE FROM gateway_login_group_holds WHERE login_id = $1::uuid AND account_id = $2 RETURNING held_until`, loginID, account)
	if err == nil {
		var until time.Time
		_, err = pgx.ForEachRow(rows, []any{&until}, func() error {
			cleared = cleared || until.After(r.now())
			return nil
		})
	}
	var pg *pgconn.PgError
	if errors.As(err, &pg) && pg.Code == "42P01" {
		return false, nil // the server has not added the table yet, so nothing is held
	}
	return cleared, err
}

// groupSession is the session key a model group is bound under when it left its session's login
// because only the group is held there. The session's own binding stays for everything else.
func (k RouteKey) groupSession() string { return strings.TrimSpace(k.Session + " group:" + k.Group) }

// refusal says why no login of provider can serve until RetryAt.
func (e *NoLoginError) refusal(provider string) string {
	at := e.RetryAt.UTC().Format(time.RFC3339)
	switch {
	case e.Group == "":
		return "every " + provider + " subscription login is rate-limited until " + at
	case e.Group == unknownGroup:
		return provider + " rate-limited a model whose quota group the gateway cannot tell; it refuses such models until " + at + ". Other models still work"
	case e.Source == holdByDefault:
		return "the " + e.Group + " model group of " + provider + " is used up or rate-limited on every login that could serve it. Its reset time is not known: the gateway tries again at " +
			at + ". Models of other groups still work"
	}
	return "the " + e.Group + " model group of " + provider + " is used up on every login that could serve it, until " + at + ". Models of other groups still work"
}

// maxRefusalBody bounds how much of a refusal is read for its retry time, on the wire and decoded.
const maxRefusalBody = 64 << 10

// refusalBodyWait is the longest a refusal's body is waited for.
const refusalBodyWait = 5 * time.Second

// peekRefusal reads the start of a refusal's body, decoded, and leaves resp's body whole for the
// client.
func peekRefusal(resp *http.Response) []byte {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxRefusalBody))
	resp.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(raw), resp.Body), resp.Body}
	var zr io.Reader
	var err error
	switch strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Encoding"))) {
	case "", "identity":
		return raw
	case "gzip", "x-gzip":
		zr, err = gzip.NewReader(bytes.NewReader(raw))
	case "deflate":
		zr, err = zlib.NewReader(bytes.NewReader(raw))
	default:
		return nil
	}
	if err != nil {
		return nil
	}
	b, _ := io.ReadAll(io.LimitReader(zr, maxRefusalBody))
	return b
}

// googleRetryIn is a retry time in an error's message: "Your quota will reset after 2h19m55s.",
// "Please retry in 44.09s."
var googleRetryIn = regexp.MustCompile(`(?i)\b(?:reset after|retry in) ((?:[0-9]+(?:\.[0-9]+)?(?:h|ms|m|s))+)`)

// googleRetryAt is when a Google refusal says to come back, if it does and the time is to come:
//
//	{"error": {"code": 429, "message": "...", "status": "RESOURCE_EXHAUSTED", "details": [
//	  {"@type": "type.googleapis.com/google.rpc.RetryInfo", "retryDelay": "8395.2s"},
//	  {"@type": "type.googleapis.com/google.rpc.ErrorInfo", "reason": "QUOTA_EXHAUSTED",
//	   "metadata": {"quotaResetDelay": "2h19m55.2s", "quotaResetTimeStamp": "2030-01-02T03:04:05Z"}}]}}
//
// (or an array of one such). Each detail names a limit that must pass, so the latest counts. The
// message is read only when no detail has a time.
func googleRetryAt(body []byte, now time.Time) (at time.Time, ok bool) {
	type refusal struct {
		Error struct {
			Message string            `json:"message"`
			Details []json.RawMessage `json:"details"`
		} `json:"error"`
	}
	var e refusal
	if b := bytes.TrimSpace(body); len(b) > 0 && b[0] == '[' {
		var es []refusal
		if json.Unmarshal(b, &es) != nil || len(es) == 0 {
			return time.Time{}, false
		}
		e = es[0]
	} else if json.Unmarshal(b, &e) != nil {
		return time.Time{}, false
	}
	take := func(t time.Time) {
		if t.After(now) && t.After(at) {
			at, ok = t, true
		}
	}
	wait := func(s string) {
		if d, err := time.ParseDuration(s); err == nil {
			take(now.Add(d))
		}
	}
	for _, raw := range e.Error.Details {
		var d struct {
			Type       string `json:"@type"`
			RetryDelay string `json:"retryDelay"`
			Metadata   struct {
				Delay string `json:"quotaResetDelay"`
				At    string `json:"quotaResetTimeStamp"`
			} `json:"metadata"`
		}
		if json.Unmarshal(raw, &d) != nil {
			continue
		}
		switch {
		case strings.HasSuffix(d.Type, "/google.rpc.RetryInfo"):
			wait(d.RetryDelay)
		case strings.HasSuffix(d.Type, "/google.rpc.ErrorInfo"):
			wait(d.Metadata.Delay)
			if t, err := time.Parse(time.RFC3339, d.Metadata.At); err == nil {
				take(t)
			}
		}
	}
	if !ok {
		if m := googleRetryIn.FindStringSubmatch(e.Error.Message); m != nil {
			wait(m[1])
		}
	}
	return at, ok
}
