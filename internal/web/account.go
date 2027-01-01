package web

import (
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/runcreds"
)

func loginPage(cfg Config) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		framedHere(w)
		var next string
		if u := localPageURL(r.URL.Query().Get("next")); u != nil {
			next = u.String()
		}
		render(w, "login", map[string]any{"Version": cfg.Version, "Next": next})
	}
}

// localPageURL accepts only a root-relative URL on this origin.
func localPageURL(raw string) *url.URL {
	u, err := url.Parse(raw)
	if err != nil || u.IsAbs() || u.Host != "" || u.User != nil || !strings.HasPrefix(u.Path, "/") ||
		strings.HasPrefix(raw, "//") || strings.HasPrefix(u.Path, "//") || strings.ContainsRune(u.Path, '\\') ||
		strings.IndexFunc(u.Path, unicode.IsControl) >= 0 {
		return nil
	}
	return u
}

var sessionPageID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// sessionSourcePath records a registered page path with record UUIDs. Keep
// other route parameters as placeholders, since they can carry arbitrary text.
func (a *app) sessionSourcePath(next string) string {
	u := localPageURL(next)
	if u == nil {
		return "/login"
	}
	_, pattern := a.routes.Handler(&http.Request{Method: http.MethodGet, URL: u})
	route, ok := strings.CutPrefix(pattern, "GET ")
	if !ok || strings.HasPrefix(route, "/api/") || strings.HasSuffix(route, "...}") {
		return "/login"
	}
	if route == "/{$}" {
		return "/"
	}
	parts, pathParts := strings.Split(route, "/"), strings.Split(u.Path, "/")
	if len(parts) == len(pathParts) {
		for i, part := range parts {
			if part == "{id}" && sessionPageID.MatchString(pathParts[i]) {
				parts[i] = pathParts[i]
			}
		}
	}
	return strings.Join(parts, "/")
}

// accountHost is one of an account's hosts, as the account page lists it.
type accountHost struct {
	Host   string
	Joined time.Time
	Used   *time.Time // when its key was last used; nil if never
	Online bool
	// Intermittent: it comes and goes (a laptop); Availability is available, returning, away, offline,
	// draining or archived.
	Intermittent bool
	Availability string
	Chats        int64 // saved agent chats, deleted with it
	BotTurns     bool  // bots' turns may run on it (hosts.bot_turns_allowed)
	Archived     bool  // an old host put away (hosts.archived_at): Unarchive brings it back
}

// accountHostsSQL is the account's hosts, read through its own role (so only its own).
const accountHostsSQL = `SELECT k.host, k.created_at, k.last_used_at, coalesce(s.online, false),
	coalesce(s.intermittent, false), coalesce(s.availability, 'offline'), coalesce(s.archived, false),
	(SELECT count(*) FROM transcripts t WHERE t.host = k.host),
	coalesce((SELECT h.bot_turns_allowed FROM hosts h WHERE h.name = k.host), false)
	FROM host_keys k LEFT JOIN host_status s ON s.name = k.host ORDER BY k.host`

type accountMCPToken struct {
	ID               string
	Created, Expires time.Time
	Active           bool
}

const accountMCPTokensSQL = `SELECT id, created_at, expires_at, expires_at > now() AS active
	FROM credentials WHERE kind = 'mcp' ORDER BY created_at DESC, id`

// accountClientToken is one of the account's live client gateway tokens (client_gateway_tokens),
// never its token.
type accountClientToken struct {
	ID, Name, Host string
	Providers      []string
	CapTokens      *int64
	Created        time.Time
	LastUsed       *time.Time
	Expires        time.Time
}

// CapText is the token's cap with thousands separators ("50,000,000"), or "" with none.
func (c accountClientToken) CapText() string {
	if c.CapTokens == nil {
		return ""
	}
	return groupDigits(*c.CapTokens)
}

const accountClientTokensSQL = `SELECT id::text, name, host, providers, cap_tokens, minted_at, last_used_at, expires_at
	FROM client_gateway_tokens WHERE active ORDER BY minted_at DESC, id`

type accountSQLToken struct {
	ID, Name, Prefix string
	Created          time.Time
	LastUsed         *time.Time
	Expires          time.Time
}

const accountSQLTokensSQL = `SELECT id::text, name, prefix, created_at, last_used_at, expires_at
	FROM credentials WHERE kind = 'sql' AND revoked_at IS NULL AND expires_at > now() ORDER BY created_at DESC, id`

type accountPushSub struct {
	ID           string
	EndpointHost string
	UserAgent    string
	Created      time.Time
	LastSent     *time.Time
	LastError    string
}

const accountPushSubsSQL = `SELECT id::text, endpoint_host, user_agent, created_at, last_sent_at, last_error
	FROM push_subscriptions ORDER BY created_at DESC, id`

type accountStreamClient struct {
	ClientID             string
	DeviceName           string
	Platform             string
	SuppressPhoneWebPush bool
	Connected            bool
	LastSeen             time.Time
}

const accountStreamClientsSQL = `SELECT client_id, device_name, platform, suppress_phone_web_push, connected, last_seen_at
	FROM notification_stream_clients ORDER BY connected DESC, last_seen_at DESC, client_id`

// gatewayPrefill presets the client gateway token form from the account page's query
// (?host=<host>&providers=<csv>&name=<name>), so an orchestrator asking for a token can link a form
// already set for the host it needs. Only one of the account's live hosts, known client providers
// and a valid token name are taken; anything else is ignored.
type gatewayPrefill struct {
	Host      string
	Name      string
	providers []string
}

// Provider reports whether the form checks provider p: the prefilled ones, else Claude and Codex.
func (g gatewayPrefill) Provider(p string) bool {
	if len(g.providers) == 0 {
		return p == "claude" || p == "codex"
	}
	return slices.Contains(g.providers, p)
}

func gatewayPrefillFrom(q url.Values, hosts []accountHost) gatewayPrefill {
	var g gatewayPrefill
	if want := q.Get("host"); want != "" {
		for _, h := range hosts {
			if h.Host == want && !h.Archived {
				g.Host = want
			}
		}
	}
	for _, p := range strings.Split(q.Get("providers"), ",") {
		p = strings.ToLower(strings.TrimSpace(p))
		if slices.Contains(runcreds.ClientProviders, p) && !slices.Contains(g.providers, p) {
			g.providers = append(g.providers, p)
		}
	}
	if name := strings.TrimSpace(q.Get("name")); runcreds.ValidClientName(name) {
		g.Name = name
	}
	return g
}

// accountPage shows the account's hosts, how to add one, notifications, MCP connections and password form.
func accountPage(cfg Config, v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rows, err := v.pool.Query(r.Context(), accountHostsSQL)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		hosts, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (accountHost, error) {
			var b accountHost
			return b, row.Scan(&b.Host, &b.Joined, &b.Used, &b.Online, &b.Intermittent, &b.Availability, &b.Archived, &b.Chats, &b.BotTurns)
		})
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		rows, err = v.pool.Query(r.Context(), accountMCPTokensSQL)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		tokens, err := pgx.CollectRows(rows, pgx.RowToStructByPos[accountMCPToken])
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		rows, err = v.pool.Query(r.Context(), accountClientTokensSQL)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		clientTokens, err := pgx.CollectRows(rows, pgx.RowToStructByPos[accountClientToken])
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		rows, err = v.pool.Query(r.Context(), accountSQLTokensSQL)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		sqlTokens, err := pgx.CollectRows(rows, pgx.RowToStructByPos[accountSQLToken])
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		rows, err = v.pool.Query(r.Context(), accountPushSubsSQL)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		pushSubs, err := pgx.CollectRows(rows, pgx.RowToStructByPos[accountPushSub])
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		rows, err = v.pool.Query(r.Context(), accountStreamClientsSQL)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		streamClients, err := pgx.CollectRows(rows, pgx.RowToStructByPos[accountStreamClient])
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		vapidPub := ""
		if cfg.VAPID != nil {
			vapidPub = cfg.VAPID.PublicKey
		}
		w.Header().Set("Cache-Control", "no-store")
		render(w, "account", map[string]any{
			"Version": cfg.Version, "Username": v.acct.Username, "Hosts": hosts,
			"MCPTokens": tokens, "MCPTokensSQL": accountMCPTokensSQL,
			"ClientTokens": clientTokens, "ClientTokensSQL": accountClientTokensSQL,
			"SQLTokens": sqlTokens, "SQLTokensSQL": accountSQLTokensSQL,
			"PushSubs": pushSubs, "PushSubsSQL": accountPushSubsSQL, "VAPIDPublicKey": vapidPub,
			"StreamClients": streamClients, "GatewayPrefill": gatewayPrefillFrom(r.URL.Query(), hosts),
			"Now": cfg.Now(), "Server": requestOrigin(cfg, r),
		})
	}
}

// requestOrigin is the server's origin as the browser reaches it: PUBLIC_URL, else the request's.
func requestOrigin(cfg Config, r *http.Request) string {
	if cfg.PublicURL != "" {
		return strings.TrimRight(cfg.PublicURL, "/")
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if p := r.Header.Get("X-Forwarded-Proto"); p == "https" || p == "http" {
		scheme = p
	}
	host := r.Host
	if h := r.Header.Get("X-Forwarded-Host"); h != "" {
		host = h
	}
	return scheme + "://" + host
}
