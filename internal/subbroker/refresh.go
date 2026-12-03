package subbroker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Endpoints are the providers' OAuth token endpoints and the public client IDs their CLIs sign in
// with. Each is the CLI's own, so a refreshed grant is exactly what the CLI would hold.
type Endpoints struct {
	ClaudeTokenURL, ClaudeClientID string
	// ClaudeProfileURL is where Claude Code reads a login's plan and rate-limit tier after sign-in.
	ClaudeProfileURL             string
	CodexTokenURL, CodexClientID string
	// Antigravity signs in with Google. Its CLI's OAuth client is not in the credential file, so
	// the server is given it (BROKER_ANTIGRAVITY_CLIENT_ID and BROKER_ANTIGRAVITY_CLIENT_SECRET).
	GoogleTokenURL, GoogleClientID, GoogleClientSecret string
	// The User-Agent each refresh sends: the provider's own CLI's, as that CLI would refresh the
	// same grant, never Go's default "Go-http-client". "" is the default (DefaultUserAgents).
	ClaudeUserAgent, CodexUserAgent, AntigravityUserAgent string
}

// DefaultUserAgents are the CLIs' own User-Agents, as of the versions the fleet runs (Claude Code
// 2.1.332, codex-cli 0.173.0, agy 1.5.22). BROKER_CLAUDE_USER_AGENT, BROKER_CODEX_USER_AGENT and
// BROKER_ANTIGRAVITY_USER_AGENT override them without a release.
var DefaultUserAgents = map[string]string{
	Claude:      "claude-cli/2.1.332 (external, cli)",
	Codex:       "codex_cli_rs/0.173.0 (Linux; x86_64) xterm-256color",
	Antigravity: "antigravity-cli/1.5.22 (linux; amd64)",
}

// userAgent is the User-Agent a refresh of provider sends.
func (e Endpoints) userAgent(provider string) string {
	ua := map[string]string{Claude: e.ClaudeUserAgent, Codex: e.CodexUserAgent, Antigravity: e.AntigravityUserAgent}[provider]
	if ua == "" {
		ua = DefaultUserAgents[provider]
	}
	return ua
}

// DefaultEndpoints are the providers' own, each overridable from the environment
// (BROKER_CLAUDE_TOKEN_URL, BROKER_CLAUDE_CLIENT_ID, BROKER_CODEX_TOKEN_URL,
// BROKER_CODEX_CLIENT_ID, BROKER_GOOGLE_TOKEN_URL, BROKER_ANTIGRAVITY_CLIENT_ID,
// BROKER_ANTIGRAVITY_CLIENT_SECRET), and the User-Agents they send (BROKER_*_USER_AGENT).
func DefaultEndpoints(getenv func(string) string) Endpoints {
	or := func(k, def string) string {
		if v := strings.TrimSpace(getenv(k)); v != "" {
			return v
		}
		return def
	}
	return Endpoints{
		ClaudeTokenURL:   or("BROKER_CLAUDE_TOKEN_URL", "https://platform.claude.com/v1/oauth/token"),
		ClaudeClientID:   or("BROKER_CLAUDE_CLIENT_ID", "9d1c250a-e61b-44d9-88ed-5944d1962f5e"),
		ClaudeProfileURL: or("BROKER_CLAUDE_PROFILE_URL", "https://api.anthropic.com/api/oauth/profile"),
		CodexTokenURL:    or("BROKER_CODEX_TOKEN_URL", "https://auth.openai.com/oauth/token"),
		CodexClientID:    or("BROKER_CODEX_CLIENT_ID", "app_EMoamEEZ73f0CkXaXp7hrann"),
		GoogleTokenURL:   or("BROKER_GOOGLE_TOKEN_URL", "https://oauth2.googleapis.com/token"),
		GoogleClientID:   or("BROKER_ANTIGRAVITY_CLIENT_ID", ""), GoogleClientSecret: or("BROKER_ANTIGRAVITY_CLIENT_SECRET", ""),
		ClaudeUserAgent:      or("BROKER_CLAUDE_USER_AGENT", DefaultUserAgents[Claude]),
		CodexUserAgent:       or("BROKER_CODEX_USER_AGENT", DefaultUserAgents[Codex]),
		AntigravityUserAgent: or("BROKER_ANTIGRAVITY_USER_AGENT", DefaultUserAgents[Antigravity]),
	}
}

// errNoGoogleClient: the server was not given agy's Google OAuth client, so it cannot refresh an
// Antigravity login.
var errNoGoogleClient = errors.New("this server cannot refresh Antigravity logins: it needs the agy CLI's Google OAuth client " +
	"(set BROKER_ANTIGRAVITY_CLIENT_ID and BROKER_ANTIGRAVITY_CLIENT_SECRET in its environment)")

// CanRefresh says whether the server can refresh provider's logins: Claude's and Codex's clients
// are public defaults; Antigravity's must be configured.
func (e Endpoints) CanRefresh(provider string) error {
	if provider == Antigravity && (e.GoogleClientID == "" || e.GoogleClientSecret == "") {
		return errNoGoogleClient
	}
	return nil
}

// claudeDefaultScopes are asked for when an enrolled Claude file names none: a claude.ai
// sign-in's (Claude Code's own credential files list them).
var claudeDefaultScopes = []string{"user:inference", "user:profile", "user:sessions:claude_code"}

// ErrReenroll: the provider refused the grant (revoked, past its hard limit, or a refresh token
// already used). Refreshing again cannot help; Zach enrolls the login again.
var ErrReenroll = errors.New("the provider refused this login's refresh token: enroll it again")

// Refresh exchanges c's refresh token for a fresh access token (and, for Claude and Codex, a new
// refresh token: theirs rotate and are single-use). Errors never include a token.
func (e Endpoints) Refresh(ctx context.Context, client *http.Client, provider string, c Credential, now time.Time) (Credential, error) {
	if client == nil {
		client = noRedirects
	}
	var (
		u    string
		body io.Reader
		ct   string
	)
	switch provider {
	case Claude:
		u, ct = e.ClaudeTokenURL, "application/json"
		// as Claude Code does: JSON, its client, and the login's scopes space-separated
		scopes := c.Scopes
		if len(scopes) == 0 {
			scopes = claudeDefaultScopes
		}
		body = jsonBody(map[string]string{"grant_type": "refresh_token", "refresh_token": c.RefreshToken, "client_id": e.ClaudeClientID,
			"scope": strings.Join(scopes, " ")})
	case Codex:
		u, ct = e.CodexTokenURL, "application/json"
		body = jsonBody(map[string]string{"grant_type": "refresh_token", "refresh_token": c.RefreshToken, "client_id": e.CodexClientID,
			"scope": "openid profile email"})
	case Antigravity:
		if err := e.CanRefresh(Antigravity); err != nil {
			return c, err
		}
		u, ct = e.GoogleTokenURL, "application/x-www-form-urlencoded"
		body = strings.NewReader(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {c.RefreshToken},
			"client_id": {e.GoogleClientID}, "client_secret": {e.GoogleClientSecret}}.Encode())
	default:
		return c, fmt.Errorf("the broker holds no %q logins", provider)
	}
	if u == "" {
		return c, fmt.Errorf("no %s token endpoint", provider)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, body)
	if err != nil {
		return c, err
	}
	req.Header.Set("Content-Type", ct)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", e.userAgent(provider))
	if provider == Codex {
		req.Header.Set("Originator", "codex_cli_rs") // as codex-rs sends with every request
	}
	res, err := client.Do(req)
	if err != nil {
		return c, fmt.Errorf("%s token endpoint unreachable", provider)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	var out struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		IDToken      string `json:"id_token"`
		TokenType    string `json:"token_type"`
		ExpiresIn    int64  `json:"expires_in"`
		Scope        string `json:"scope"`
		// Claude may say when the new refresh token stops working.
		RefreshExpiresIn int64           `json:"refresh_token_expires_in"`
		Error            json.RawMessage `json:"error"`
	}
	_ = json.Unmarshal(raw, &out)
	if res.StatusCode != http.StatusOK {
		code := errorCode(out.Error)
		if (res.StatusCode == http.StatusBadRequest || res.StatusCode == http.StatusUnauthorized) &&
			(code == "invalid_grant" || code == "refresh_token_reused" || code == "refresh_token_expired" || code == "refresh_token_invalidated") {
			return c, fmt.Errorf("%w (%s %s)", ErrReenroll, provider, code)
		}
		return c, fmt.Errorf("%s token endpoint: %s %s", provider, res.Status, code)
	}
	if out.AccessToken == "" {
		return c, fmt.Errorf("%s token endpoint returned no access token", provider)
	}
	next := c
	next.AccessToken, next.LastRefresh = out.AccessToken, now.UTC()
	if out.RefreshToken != "" {
		next.RefreshToken = out.RefreshToken
	}
	if out.IDToken != "" {
		next.IDToken = out.IDToken
		if provider == Codex {
			if email, plan := codexClaims(out.IDToken); email != "" {
				next.Email, next.SubscriptionType = email, plan
			}
		}
	}
	if out.TokenType != "" {
		next.TokenType = out.TokenType
	}
	if out.Scope != "" && provider == Claude {
		next.Scopes = strings.Fields(out.Scope)
	}
	switch exp := jwtExpiry(out.AccessToken); {
	case out.ExpiresIn > 0:
		next.ExpiresAt = now.Add(time.Duration(out.ExpiresIn) * time.Second).UTC()
	case !exp.IsZero():
		next.ExpiresAt = exp
	default:
		next.ExpiresAt = now.Add(RefreshEvery[provider]).UTC()
	}
	if out.RefreshExpiresIn > 0 {
		next.LoginExpiresAt = now.Add(time.Duration(out.RefreshExpiresIn) * time.Second).UTC()
	}
	return next, nil
}

// noRedirects never follows a redirect, so a refresh token goes only to the endpoint named.
var noRedirects = &http.Client{Timeout: 30 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func jsonBody(v any) io.Reader {
	b, _ := json.Marshal(v)
	return bytes.NewReader(b)
}

// errorCode is an OAuth error's code: "error" is a string (RFC 6749), or an object with a code
// (OpenAI's).
func errorCode(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return safeCode(s)
	}
	var o struct {
		Code string `json:"code"`
		Type string `json:"type"`
	}
	if json.Unmarshal(raw, &o) == nil {
		if o.Code != "" {
			return safeCode(o.Code)
		}
		return safeCode(o.Type)
	}
	return ""
}

// safeCode keeps an OAuth error code only when it looks like one, never anything that could echo
// a token back.
func safeCode(s string) string {
	if len(s) > 40 {
		return ""
	}
	for _, r := range s {
		if !(r == '_' || r >= 'a' && r <= 'z') {
			return ""
		}
	}
	return s
}
