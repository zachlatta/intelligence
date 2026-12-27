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

// Google refuses an Antigravity generation with 429 for two reasons. One model may be out of
// capacity while the others of its quota group go on, or the group itself (subbroker.AntigravityGroup;
// each has its own 5-hour and weekly limit) may be used up. The refusal does not say which. So a 429
// holds the exact model it was about, for as long as Google says, and its group only when a fresh
// quota reading shows the group used up. Both are in gateway_login_holds, and every other model, and
// every call that is no generation, goes on using the login. A refusal of a call that is no
// generation, which spends no quota, still cools the whole login (Router.Cool), as for the other
// providers.

// unknownModel stands for the model of a generation the gateway cannot place: one whose body is past
// the replay buffer, encoded or not plain JSON, or that names a model of neither group. Such
// requests go upstream whatever else is held, and a 429 to one holds only them, for
// defaultCooling429 at most, as it may be about any model. No model of a group has this name.
const unknownModel = "unknown"

// plainModel is a model name as the gateway keeps it: a name comes from the client, and reaches a
// row and a refusal's message.
var plainModel = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@+-]{0,199}$`)

// generationOf is the model a request generates with, and the quota group it spends, read from buf,
// the replay buffer: both "" for a request that is no Antigravity generation, and unknownModel with
// no group for one that cannot be placed. unread says why the model could not be read, if it could
// not. Nothing else of the body is kept.
func (p *Provider) generationOf(r *http.Request, rest string, buf []byte, replayable bool) (model, group, unread string) {
	path, _, _ := strings.Cut(rest, "?")
	if !p.generation || r.Method != http.MethodPost || path != googleGenerationPath && path != "/v1internal:generateContent" {
		return "", "", ""
	}
	if !replayable {
		return unknownModel, "", "the body is too large to keep"
	}
	for _, enc := range r.Header.Values("Content-Encoding") {
		if e := strings.TrimSpace(enc); e != "" && !strings.EqualFold(e, "identity") {
			return unknownModel, "", "the body is compressed or otherwise encoded"
		}
	}
	if model = generationModel(buf); model == "" {
		return unknownModel, "", "the body is not one JSON object that names one plain model"
	}
	if group = subbroker.AntigravityGroup(model); group == "" {
		return unknownModel, "", ""
	}
	return model, group, ""
}

// unreadLogEvery is how often, at most, the gateway logs that it could not read a generation's model.
const unreadLogEvery = time.Hour

// noteUnread logs, once an hour at most, that a generation's model could not be read. Should agy
// start to compress its bodies, or change their shape, every generation would be of unknownModel, and
// no model or group held. It says why, and nothing of the request.
func (r *Router) noteUnread(provider, why string) {
	now := r.now()
	r.mu.Lock()
	due := r.unreadLogged.IsZero() || now.Sub(r.unreadLogged) >= unreadLogEvery
	if due {
		r.unreadLogged = now
	}
	r.mu.Unlock()
	if due {
		r.logf("gateway: %s generation whose model cannot be read (%s): a rate limit on it holds only such requests; logged once an hour at most", provider, why)
	}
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
			if !plain || model != nil || string(key) != "model" || !plainModel.Match(v) {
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

// What a hold is on, as gateway_login_holds.scope stores it.
const (
	holdModel = "model" // one model, by its exact name, or unknownModel
	holdGroup = "group" // a quota group: every model of it
)

// Where a hold's end comes from, as gateway_login_holds.source stores it. A group's is always the
// meter's, a model's never.
const (
	holdByUpstream = "upstream" // Google's refusal said when to come back
	holdByMeter    = "meter"    // a fresh reading showed the group used up: until its reset, while readings confirm it
	holdByDefault  = "default"  // neither: a short pause
)

// hold keeps a model or a group off a login until until. window is the used-up quota window
// (usage_current.window_id) of a group's.
type hold struct {
	scope, name    string
	until          time.Time
	source, window string
}

// loginHolds are what keeps a request off one login: its model's hold and its group's. The zero
// hold is none.
type loginHolds struct{ model, group hold }

// maxModelHolds is the most models held on one login at once. The names come from clients, so there
// must be a bound; past it the holds that end soonest go, which costs at worst one more request that
// Google refuses.
const maxModelHolds = 32

// holdsFor is what a 429 (or 529) to a generation of key's model on login holds:
//
//   - the model, until the time the refusal gives, else for a short default;
//   - its group too, for a 429, when a fresh reading shows a window of the group used up: until that
//     window's reset. The model's own hold stands beside it, for when a newer reading ends the
//     group's.
//
// body is the start of the refusal's, decoded.
func (r *Router) holdsFor(ctx context.Context, loginID string, key RouteKey, status int, h http.Header, body []byte) []hold {
	now := r.now()
	model := hold{scope: holdModel, name: key.Model, source: holdByDefault, until: coolUntil(status, http.Header{}, now)}
	told, ok := retryAfter(h.Get("Retry-After"), now)
	if at, inBody := googleRetryAt(body, now); inBody && (!ok || at.After(told)) {
		told, ok = at, true
	}
	if ok {
		told = clampTime(told, now.Add(minCooling), now.Add(maxCooling))
		if key.Model != unknownModel || told.Before(model.until) {
			model.until, model.source = told, holdByUpstream
		}
	}
	holds := []hold{model}
	if key.Group == "" || status != http.StatusTooManyRequests {
		return holds // no meter reads it, or an overload, which says nothing of quota
	}
	window, reset, err := r.usedUpWindow(ctx, loginID, key.Group, now)
	switch {
	case err == nil:
		holds = append(holds, hold{scope: holdGroup, name: key.Group, source: holdByMeter, until: reset, window: window})
	case !errors.Is(err, pgx.ErrNoRows):
		r.logf("gateway: read the %s meter of login %s: %v", key.Group, loginID, err)
	}
	return holds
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

// Hold holds models and groups on a login: picks for them skip the login, and nothing else does. A
// model's hold is never cut short by a shorter one; a group's is replaced by what the meter says now.
// It also deletes the login's ended holds, and keeps it to maxModelHolds models.
func (r *Router) Hold(ctx context.Context, account int64, loginID string, holds []hold, reason string) error {
	return pgx.BeginFunc(ctx, r.DB, func(tx pgx.Tx) error {
		// One writer at a time for a login, so the bound holds whatever comes at once.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('gateway_login_holds ' || $1::text, 0))`, loginID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM gateway_login_holds WHERE login_id = $1::uuid AND held_until <= $2`, loginID, r.now()); err != nil {
			return err
		}
		models := []string{}
		for _, h := range holds {
			if h.scope == holdModel {
				models = append(models, h.name)
			}
			if _, err := tx.Exec(ctx, `INSERT INTO gateway_login_holds AS g (login_id, account_id, scope, name, held_until, source, window_id, reason, updated_at)
				VALUES ($1::uuid, $2, $3, $4, $5, $6, $7, $8, now())
				ON CONFLICT (login_id, scope, name) DO UPDATE SET held_until = EXCLUDED.held_until, source = EXCLUDED.source,
					window_id = EXCLUDED.window_id, reason = EXCLUDED.reason, updated_at = now()
				WHERE g.scope = 'group' OR EXCLUDED.held_until >= g.held_until`,
				loginID, account, h.scope, h.name, h.until, h.source, h.window, reason); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, `DELETE FROM gateway_login_holds WHERE login_id = $1::uuid AND scope = 'model' AND name IN (
			SELECT name FROM gateway_login_holds WHERE login_id = $1::uuid AND scope = 'model' AND name <> ALL($2::text[])
			ORDER BY held_until DESC, name OFFSET $3)`, loginID, models, max(maxModelHolds-len(models), 0))
		return err
	})
}

// holdsOn are the holds in force on key's model and its group, by login. If they cannot be read the
// request goes on as if there were none: at worst Google refuses it.
func (r *Router) holdsOn(ctx context.Context, key RouteKey, now time.Time) map[string]loginHolds {
	soon, cancel := context.WithTimeout(ctx, cmp.Or(r.QuotaWait, subbroker.DefaultQuotaWait))
	defer cancel()
	out := map[string]loginHolds{}
	rows, err := r.DB.Query(soon, `SELECT login_id::text, scope, name, held_until, source FROM gateway_holds
		WHERE account_id = $1 AND provider = $2 AND held_until > $3 AND confirmed
		AND (scope = 'model' AND name = $4 OR scope = 'group' AND name = $5)`, key.AccountID, key.Provider, now, key.Model, key.Group)
	if err == nil {
		var id string
		var h hold
		_, err = pgx.ForEachRow(rows, []any{&id, &h.scope, &h.name, &h.until, &h.source}, func() error {
			on := out[id]
			if h.scope == holdGroup {
				on.group = h
			} else {
				on.model = h
			}
			out[id] = on
			return nil
		})
	}
	if err != nil && ctx.Err() == nil {
		r.logf("gateway: read the %s model and group holds: %v", key.Provider, err)
	}
	return out
}

// clearHolds ends every model's and group's hold on a login, and says whether one was still to end.
func (r *Router) clearHolds(ctx context.Context, account int64, loginID string) (cleared bool, err error) {
	rows, err := r.DB.Query(ctx, `DELETE FROM gateway_login_holds WHERE login_id = $1::uuid AND account_id = $2 RETURNING held_until`, loginID, account)
	if err == nil {
		var until time.Time
		_, err = pgx.ForEachRow(rows, []any{&until}, func() error {
			cleared = cleared || until.After(r.now())
			return nil
		})
	}
	if noHoldsTable(err) {
		return false, nil
	}
	return cleared, err
}

// PruneHolds deletes ended holds: Hold does so only for the login it writes.
func (r *Router) PruneHolds(ctx context.Context) error {
	_, err := r.DB.Exec(ctx, `DELETE FROM gateway_login_holds WHERE held_until <= $1`, r.now())
	if noHoldsTable(err) {
		return nil
	}
	return err
}

// noHoldsTable says whether err is that the server has not added gateway_login_holds yet, so that
// nothing is held.
func noHoldsTable(err error) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == "42P01"
}

// modelSession is the session key a model is bound under once its session's login is held for it
// alone. The session's own binding stays, so every other model keeps its login and its prompt cache.
func (k RouteKey) modelSession() string { return strings.TrimSpace(k.Session + " model:" + k.Model) }

// holdMixed is a NoLoginError's Scope when the logins are not all held for the same kind of reason.
const holdMixed = "mixed"

// add counts a login that cannot serve key before by.until, for reason by: the later of what is on
// it. cooling: the whole login is rate-limited. groupHeld: the group is held, by whatever reason.
func (e *NoLoginError) add(key RouteKey, by hold, cooling, groupHeld bool) {
	switch {
	case e.RetryAt.IsZero():
		e.Model, e.Group, e.Scope = key.Model, key.Group, by.scope
	case e.Scope != by.scope:
		e.Scope = holdMixed
	}
	if e.RetryAt.IsZero() || by.until.Before(e.RetryAt) {
		e.RetryAt, e.Known = by.until, by.source != holdByDefault
	}
	e.OthersServe = e.OthersServe || !cooling && !groupHeld
	e.OtherGroupsServe = e.OtherGroupsServe || !cooling
}

// refusal says why no login of provider can serve until RetryAt. It says a group is used up only
// when that is what keeps the request off every login, and else names the model.
func (e *NoLoginError) refusal(provider string) string {
	at := e.RetryAt.UTC().Format(time.RFC3339)
	var msg string
	switch {
	case e.Scope == "":
		return "every " + provider + " subscription login is rate-limited until " + at
	case e.Model == unknownModel:
		return provider + " rate-limited a model the gateway cannot tell from the request; it refuses such requests until " + at
	case e.Scope == holdGroup:
		msg = "the " + e.Group + " model group of " + provider + " is used up on every login that could serve it, until " + at
	case e.Scope == holdMixed:
		msg = "no " + provider + " login can serve the model " + e.Model + " until " + at
	case e.Known:
		msg = "the model " + e.Model + " of " + provider + " is used up or rate-limited on every login that could serve it, until " + at
	default:
		msg = "the model " + e.Model + " of " + provider + " is used up or rate-limited on every login that could serve it. Its reset time is not known: the gateway tries again at " + at
	}
	switch {
	case e.OthersServe:
		return msg + ". Other models still work"
	case e.OtherGroupsServe:
		return msg + ". Models of other groups still work"
	}
	return msg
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
