package gateway

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/runcreds"
	"github.com/zachlatta/intelligence/internal/secretbox"
	"github.com/zachlatta/intelligence/internal/subbroker"
)

// Hub limits.
const (
	// MinHubKeyLength is the shortest management key the gateway takes.
	MinHubKeyLength = 32
	// hubCallTimeout bounds one upstream api-call.
	hubCallTimeout = 30 * time.Second
	// maxHubRequest bounds a management request body; maxHubResponse an upstream answer's.
	maxHubRequest  = 1 << 20
	maxHubResponse = 4 << 20
)

// hubAllowed is every upstream call the hub's api-call makes: exactly the usage and reset-credit
// endpoints T3 Code reads, each with its one method and the provider whose login it takes. The URL
// must match as sent, byte for byte, so no query, port, user, escape or dot segment gets through.
var hubAllowed = map[string]string{
	"GET https://api.anthropic.com/api/oauth/usage":                              subbroker.Claude,
	"GET https://chatgpt.com/backend-api/wham/usage":                             subbroker.Codex,
	"GET https://chatgpt.com/backend-api/wham/rate-limit-reset-credits":          subbroker.Codex,
	"POST https://chatgpt.com/backend-api/wham/rate-limit-reset-credits/consume": subbroker.Codex,
}

// hubForwardHeaders are the client's headers an api-call passes upstream (any others are
// dropped): content negotiation and the identifying headers the usage endpoints want. The
// credential headers are always the gateway's own.
var hubForwardHeaders = []string{"Accept", "Content-Type", "User-Agent", "Anthropic-Beta", "Anthropic-Version", "Openai-Beta", "Originator"}

// Hub serves the CLIProxyAPI management routes T3 Code reads pooled limits from
// (Settings -> Providers -> Usage providers -> Add hub), on the gateway's own origin, so T3 Code
// binds them to the Claude and Codex instances whose endpoints are the gateway's
// /anthropic and /openai routes:
//
//   - GET /v0/management/auth-files: the account's Claude and Codex broker logins.
//   - POST /v0/management/api-call: one call, with a login's access token injected, to one of the
//     few upstream usage and reset-credit endpoints in hubAllowed; anything else is 403, so the
//     management key can never make the gateway a general credential-injecting proxy.
//   - POST /v0/management/reset-quota: ends a login's cooling in the Router, after T3 Code redeems
//     a Codex reset credit.
//   - GET /v0/management/auth-files/models: 404, so each login counts for every model of its
//     provider.
//
// Every route takes the management key as its bearer, compared in constant time, and never an
// igt_ or irt_ token. With no key, every route is 404. The caller must also be a tailnet node when
// WhoIs is set. No token reaches a log, an error or an answer.
type Hub struct {
	DB  *pgxpool.Pool
	Box *secretbox.Box
	// Key is the management key; empty turns the hub off.
	Key string
	// AccountID is the account whose broker logins the hub serves.
	AccountID int64
	// Router, if set, is the one reset-quota clears cooling in.
	Router *Router
	// Refresher refreshes a login whose token ended or that the provider refused; nil: none.
	Refresher Refresher
	// WhoIs, if set, refuses callers that are not tailnet nodes.
	WhoIs                      HostResolver
	TrustForwardedFromLoopback bool
	TrustedForwarders          *Forwarders
	// Transport carries the upstream calls; nil is a shared one with no proxy. Redirects are never
	// followed whatever it is: the hub sends one request and reads its answer.
	Transport http.RoundTripper
	Now       func() time.Time
	Logf      func(format string, args ...any)

	transportOnce sync.Once
	transport     http.RoundTripper
}

func (h *Hub) now() time.Time {
	if h.Now != nil {
		return h.Now()
	}
	return time.Now()
}

func (h *Hub) logf(format string, args ...any) {
	if h.Logf != nil {
		h.Logf(format, args...)
		return
	}
	log.Printf(format, args...)
}

func (h *Hub) upstream() http.RoundTripper {
	if h.Transport != nil {
		return h.Transport
	}
	h.transportOnce.Do(func() {
		t := http.DefaultTransport.(*http.Transport).Clone()
		t.Proxy = nil // the gateway is the egress: never through another proxy
		h.transport = t
	})
	return h.transport
}

// hubError answers a management request with CLIProxyAPI's error shape. msg never holds a token.
func hubError(w http.ResponseWriter, status int, msg string) {
	hubJSON(w, status, map[string]string{"error": msg})
}

func hubJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (h *Hub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h.Key == "" {
		hubError(w, http.StatusNotFound, "the hub's management routes are off: set INTELLIGENCE_GATEWAY_HUB_MANAGEMENT_KEY")
		return
	}
	if !h.authorized(r) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="intelligence-hub"`)
		hubError(w, http.StatusUnauthorized, "send the hub's management key as the bearer")
		return
	}
	if h.WhoIs != nil {
		ip, ok := callerIP(r, h.TrustForwardedFromLoopback, h.TrustedForwarders)
		if !ok {
			hubError(w, http.StatusUnauthorized, "the gateway cannot tell which host this request came from")
			return
		}
		if _, err := h.WhoIs.WhoIs(r.Context(), ip); err != nil {
			if errors.Is(err, ErrUnknownPeer) {
				hubError(w, http.StatusUnauthorized, "the request did not come from a known tailnet host")
				return
			}
			h.logf("gateway hub: whois %v: %v", ip, err)
			hubError(w, http.StatusServiceUnavailable, "the gateway cannot identify the calling host right now")
			return
		}
	}
	switch path := strings.TrimSuffix(r.URL.Path, "/"); {
	case path == "/v0/management/auth-files" && r.Method == http.MethodGet:
		h.authFiles(w, r)
	case path == "/v0/management/api-call" && r.Method == http.MethodPost:
		h.apiCall(w, r)
	case path == "/v0/management/reset-quota" && r.Method == http.MethodPost:
		h.resetQuota(w, r)
	case path == "/v0/management/auth-files/models":
		hubError(w, http.StatusNotFound, "the gateway does not limit a login to some models: each serves every model of its provider")
	case path == "/v0/management/auth-files", path == "/v0/management/api-call", path == "/v0/management/reset-quota":
		hubError(w, http.StatusMethodNotAllowed, "method not allowed")
	default:
		hubError(w, http.StatusNotFound, "not a management route the gateway serves")
	}
}

// authorized compares the bearer with the key in constant time (over their digests, so neither's
// length shows). A run or gateway token is never a management key.
func (h *Hub) authorized(r *http.Request) bool {
	scheme, tok, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return false
	}
	tok = strings.TrimSpace(tok)
	if tok == "" || strings.HasPrefix(tok, runcreds.GatewayPrefix) || strings.HasPrefix(tok, runcreds.RunPrefix) {
		return false
	}
	got, want := sha256.Sum256([]byte(tok)), sha256.Sum256([]byte(h.Key))
	return subtle.ConstantTimeCompare(got[:], want[:]) == 1
}

// hubAuthFile is one login as CLIProxyAPI lists an auth file.
type hubAuthFile struct {
	ID        string      `json:"id"`
	AuthIndex string      `json:"auth_index"`
	Name      string      `json:"name"`
	Type      string      `json:"type"`
	Provider  string      `json:"provider"`
	Email     string      `json:"email,omitempty"`
	Label     string      `json:"label,omitempty"`
	Status    string      `json:"status"`
	Disabled  bool        `json:"disabled"`
	IDToken   *hubIDToken `json:"id_token,omitempty"`
}

type hubIDToken struct {
	ChatGPTAccountID string `json:"chatgpt_account_id,omitempty"`
	PlanType         string `json:"plan_type,omitempty"`
}

func (h *Hub) authFiles(w http.ResponseWriter, r *http.Request) {
	rows, err := h.DB.Query(r.Context(), `SELECT id::text, provider, login, plan, enabled, status, sealed FROM broker_provider_logins
		WHERE account_id = $1 AND provider IN ('claude', 'codex') ORDER BY provider, login, id`, h.AccountID)
	if err != nil {
		h.logf("gateway hub: list logins: %v", err)
		hubError(w, http.StatusServiceUnavailable, "the gateway cannot read the logins right now")
		return
	}
	defer rows.Close()
	files := []hubAuthFile{}
	for rows.Next() {
		var id, provider, login, plan, status string
		var enabled bool
		var sealed []byte
		if err := rows.Scan(&id, &provider, &login, &plan, &enabled, &status, &sealed); err != nil {
			h.logf("gateway hub: list logins: %v", err)
			hubError(w, http.StatusServiceUnavailable, "the gateway cannot read the logins right now")
			return
		}
		disabled := !enabled || status == "needs_enroll"
		shown := status
		if !enabled {
			shown = "disabled"
		}
		f := hubAuthFile{ID: id, AuthIndex: id, Name: id, Type: provider, Provider: provider, Email: login, Label: login,
			Status: shown, Disabled: disabled}
		if provider == subbroker.Codex {
			// The ChatGPT account (workspace) and plan, so T3 Code tells logins apart and labels them.
			c, err := subbroker.Open(h.Box, sealed, id, h.AccountID, provider, login)
			if err != nil {
				h.logf("gateway hub: open login %s: %v", id, err)
			}
			if c.SubscriptionType != "" {
				plan = c.SubscriptionType
			}
			if c.AccountID != "" || plan != "" {
				f.IDToken = &hubIDToken{ChatGPTAccountID: c.AccountID, PlanType: plan}
			}
		}
		files = append(files, f)
	}
	if err := rows.Err(); err != nil {
		h.logf("gateway hub: list logins: %v", err)
		hubError(w, http.StatusServiceUnavailable, "the gateway cannot read the logins right now")
		return
	}
	hubJSON(w, http.StatusOK, map[string]any{"files": files})
}

// hubLogin is a login as an api-call uses it.
type hubLogin struct {
	id, provider, login string
	usable              bool
	expires             time.Time
	cred                subbroker.Credential
}

var errHubUnknownLogin = errors.New("no such login")

func (h *Hub) readLogin(ctx context.Context, id string) (hubLogin, error) {
	l := hubLogin{id: id}
	var enabled bool
	var status string
	var sealed []byte
	err := h.DB.QueryRow(ctx, `SELECT provider, login, enabled, status, sealed, access_expires_at FROM broker_provider_logins
		WHERE id::text = $1 AND account_id = $2`, id, h.AccountID).Scan(&l.provider, &l.login, &enabled, &status, &sealed, &l.expires)
	if errors.Is(err, pgx.ErrNoRows) {
		return l, errHubUnknownLogin
	}
	if err != nil {
		return l, err
	}
	l.usable = enabled && status != "needs_enroll"
	c, err := subbroker.Open(h.Box, sealed, id, h.AccountID, l.provider, l.login)
	if err != nil {
		return l, fmt.Errorf("broker login %s: %w", id, err)
	}
	l.cred = c
	return l, nil
}

// hubCall is CLIProxyAPI's api-call request, as T3 Code's cliproxyApi.ts sends it: data is a JSON
// string, not an object.
type hubCall struct {
	AuthIndex string            `json:"auth_index"`
	Method    string            `json:"method"`
	URL       string            `json:"url"`
	Header    map[string]string `json:"header"`
	// Data is the request body: a JSON string (as T3 Code sends it), or any other JSON value,
	// sent as its JSON.
	Data json.RawMessage `json:"data"`
}

func (c hubCall) body() ([]byte, error) {
	d := bytes.TrimSpace(c.Data)
	if len(d) == 0 || bytes.Equal(d, []byte("null")) {
		return nil, nil
	}
	if d[0] == '"' {
		var s string
		if err := json.Unmarshal(d, &s); err != nil {
			return nil, err
		}
		return []byte(s), nil
	}
	return d, nil
}

func (h *Hub) apiCall(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var call hubCall
	if err := json.NewDecoder(io.LimitReader(r.Body, maxHubRequest)).Decode(&call); err != nil {
		hubError(w, http.StatusBadRequest, "the body is not an api-call: want {auth_index, method, url, header, data}")
		return
	}
	body, err := call.body()
	if err != nil {
		hubError(w, http.StatusBadRequest, "data is not a JSON string")
		return
	}
	provider, ok := hubAllowed[call.Method+" "+call.URL]
	if !ok {
		hubError(w, http.StatusForbidden, "the hub only calls Claude's and Codex's usage and reset-credit endpoints")
		return
	}
	if call.Method == http.MethodGet && len(body) > 0 {
		hubError(w, http.StatusBadRequest, "a GET takes no data")
		return
	}
	l, err := h.readLogin(ctx, call.AuthIndex)
	switch {
	case errors.Is(err, errHubUnknownLogin):
		hubError(w, http.StatusNotFound, "no such login")
		return
	case err != nil:
		h.logf("gateway hub: read login: %v", err)
		hubError(w, http.StatusServiceUnavailable, "the gateway cannot read the login right now")
		return
	}
	if l.provider != provider {
		hubError(w, http.StatusForbidden, "that endpoint is not this login's provider's")
		return
	}
	if !l.usable {
		hubError(w, http.StatusForbidden, "the login is disabled or waiting for a new sign-in")
		return
	}
	if provider == subbroker.Codex {
		if v := headerValue(call.Header, "Chatgpt-Account-Id"); v != "" && v != l.cred.AccountID {
			hubError(w, http.StatusForbidden, "the ChatGPT account is not this login's")
			return
		}
	}
	// A token at or near its end is refreshed first (the broker's refresh, under its lock).
	if l.cred.AccessToken == "" || !l.expires.After(h.now().Add(loginMargin)) {
		if l, err = h.refresh(ctx, l); err != nil {
			h.logf("gateway hub: refresh login %s: %v", l.id, err)
			hubError(w, http.StatusServiceUnavailable, "the login's access token ended and could not be refreshed")
			return
		}
	}

	resp, err := h.send(ctx, call, body, l)
	if err == nil && resp.status == http.StatusUnauthorized && h.Refresher != nil {
		// The provider refused the token: refresh if it is still the login's current one, once.
		var nl hubLogin
		if nl, err = h.refresh(ctx, l); err == nil && nl.cred.AccessToken != l.cred.AccessToken {
			l = nl
			resp, err = h.send(ctx, call, body, l)
		} else if err != nil {
			h.logf("gateway hub: refresh login %s: %v", l.id, err)
			err = nil // answer with the provider's 401
		}
	}
	if err != nil {
		h.logf("gateway hub: %s %s for login %s: %s", call.Method, call.URL, l.id, redact(err.Error(), l.cred.AccessToken))
		hubError(w, http.StatusBadGateway, "the provider could not be reached")
		return
	}
	if resp.redirect {
		h.logf("gateway hub: %s %s for login %s answered %d, a redirect; not followed", call.Method, call.URL, l.id, resp.status)
		hubError(w, http.StatusForbidden, "the provider answered with a redirect, which the hub never follows")
		return
	}
	h.logf("gateway hub: %s %s for login %s: %d", call.Method, call.URL, l.id, resp.status)
	hubJSON(w, http.StatusOK, map[string]any{"status_code": resp.status, "body": redact(resp.body, l.cred.AccessToken)})
}

func headerValue(h map[string]string, name string) string {
	for k, v := range h {
		if strings.EqualFold(k, name) {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// redact masks token wherever it shows in s.
func redact(s, token string) string {
	if token == "" {
		return s
	}
	return strings.ReplaceAll(s, token, "[redacted]")
}

func (h *Hub) refresh(ctx context.Context, l hubLogin) (hubLogin, error) {
	if h.Refresher == nil {
		return l, errors.New("no refresher")
	}
	if _, err := h.Refresher.RefreshIfStale(ctx, h.AccountID, l.id, l.cred.AccessToken); err != nil {
		return l, err
	}
	nl, err := h.readLogin(ctx, l.id)
	if err != nil {
		return l, err
	}
	if nl.cred.AccessToken == "" || !nl.expires.After(h.now()) {
		return l, errors.New("the login holds no live access token")
	}
	return nl, nil
}

type hubUpstreamAnswer struct {
	status   int
	redirect bool
	body     string
}

// send makes the one upstream request, with the login's token as the bearer, and reads its answer.
func (h *Hub) send(ctx context.Context, call hubCall, body []byte, l hubLogin) (hubUpstreamAnswer, error) {
	ctx, cancel := context.WithTimeout(ctx, hubCallTimeout)
	defer cancel()
	var rd io.Reader = http.NoBody
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, call.Method, call.URL, rd)
	if err != nil {
		return hubUpstreamAnswer{}, errors.New("bad request")
	}
	for _, name := range hubForwardHeaders {
		if v := headerValue(call.Header, name); v != "" {
			req.Header.Set(name, v)
		}
	}
	if body != nil && req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+l.cred.AccessToken)
	switch l.provider {
	case subbroker.Claude:
		if !strings.Contains(req.Header.Get("Anthropic-Beta"), "oauth-2025-04-20") {
			req.Header.Set("Anthropic-Beta", strings.TrimLeft(req.Header.Get("Anthropic-Beta")+",oauth-2025-04-20", ","))
		}
	case subbroker.Codex:
		if l.cred.AccountID != "" {
			req.Header.Set("Chatgpt-Account-Id", l.cred.AccountID)
		}
	}
	resp, err := h.upstream().RoundTrip(req)
	if err != nil {
		return hubUpstreamAnswer{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return hubUpstreamAnswer{status: resp.StatusCode, redirect: true}, nil
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxHubResponse+1))
	if err != nil {
		return hubUpstreamAnswer{}, err
	}
	if len(b) > maxHubResponse {
		return hubUpstreamAnswer{}, errors.New("the answer is too large")
	}
	return hubUpstreamAnswer{status: resp.StatusCode, body: string(b)}, nil
}

func (h *Hub) resetQuota(w http.ResponseWriter, r *http.Request) {
	var req struct {
		AuthIndex string `json:"auth_index"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, maxHubRequest)).Decode(&req); err != nil || req.AuthIndex == "" {
		hubError(w, http.StatusBadRequest, "want {auth_index}")
		return
	}
	var rt *Router
	if rt = h.Router; rt == nil {
		rt = &Router{DB: h.DB, Box: h.Box}
	}
	cleared, err := rt.ClearCooling(r.Context(), h.AccountID, req.AuthIndex)
	switch {
	case errors.Is(err, ErrNoLogin):
		hubError(w, http.StatusNotFound, "no such login")
		return
	case err != nil:
		h.logf("gateway hub: reset quota of login %s: %v", req.AuthIndex, err)
		hubError(w, http.StatusServiceUnavailable, "the gateway cannot clear the login's cooling right now")
		return
	}
	h.logf("gateway hub: reset quota of login %s (cooling cleared: %v)", req.AuthIndex, cleared)
	hubJSON(w, http.StatusOK, map[string]any{"status": "ok", "auth_index": req.AuthIndex, "cleared": cleared})
}
