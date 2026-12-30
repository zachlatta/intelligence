package subbroker

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/mail"
	"net/url"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/secretbox"
)

// Browser enrollment: a broker login signed in from the Plans page, with the provider's own
// CLI OAuth client and PKCE, the way the CLI's "paste the code" sign-in works. StartEnroll gives
// the provider's authorize URL and an opaque ticket (the PKCE verifier and state, sealed for the
// account, valid 15 minutes, so the server keeps nothing between the two steps); the browser
// opens the URL, signs in, and pastes back what the provider shows (Claude: its code#state page;
// Codex: the localhost address its redirect could not load); FinishEnroll exchanges that code at
// the provider's token endpoint and returns the credential file to Enroll.
//
// Antigravity signs in only through agy itself (its Google client is not public): its page shows
// `intelligence broker enroll antigravity`, or takes a pasted credential file.

// enrollTicketLife is how long a started browser sign-in can be finished.
const enrollTicketLife = 15 * time.Minute

// The CLIs' own sign-in pages and redirects (Claude Code 2.1.332, codex-cli 0.173.0).
const (
	claudeAuthorizeURL = "https://claude.ai/oauth/authorize"
	claudeRedirectURL  = "https://platform.claude.com/oauth/code/callback"
	codexAuthorizeURL  = "https://auth.openai.com/oauth/authorize"
	codexRedirectURL   = "http://localhost:1455/auth/callback"
)

// claudeEnrollScopes are exactly what Claude Code 2.1.332 asks for at a claude.ai sign-in: the
// profile (its usage meter), inference, its sessions, MCP servers and file uploads.
var claudeEnrollScopes = []string{"user:profile", "user:inference", "user:sessions:claude_code", "user:mcp_servers", "user:file_upload"}

// claudePlans are Claude Code's names for a profile's organization_type.
var claudePlans = map[string]string{"claude_max": "max", "claude_pro": "pro", "claude_enterprise": "enterprise", "claude_team": "team"}

// claudeProfile reads a fresh sign-in's plan and rate-limit tier, as Claude Code does after
// signing in (it never learns them later from a leased copy). A failed read leaves them empty.
func claudeProfile(ctx context.Context, client *http.Client, e Endpoints, token string) (plan, tier, email string) {
	if e.ClaudeProfileURL == "" {
		return "", "", ""
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, e.ClaudeProfileURL, nil)
	if err != nil {
		return "", "", ""
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("anthropic-beta", "oauth-2025-04-20")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", e.userAgent(Claude))
	res, err := client.Do(req)
	if err != nil {
		return "", "", ""
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", "", ""
	}
	var p struct {
		Account struct {
			Email string `json:"email"`
		} `json:"account"`
		Organization struct {
			Type string `json:"organization_type"`
			Tier string `json:"rate_limit_tier"`
		} `json:"organization"`
	}
	if json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&p) != nil {
		return "", "", ""
	}
	return claudePlans[p.Organization.Type], p.Organization.Tier, NormalizeLogin(p.Account.Email)
}

// EnrollStart is what the browser needs to finish a sign-in: the page to open, and the ticket that
// alone ties the pasted code back to its PKCE verifier (the server keeps no state between steps).
type EnrollStart struct {
	Provider     string `json:"provider"`
	Login        string `json:"login,omitempty"`
	AuthorizeURL string `json:"authorizeUrl"`
	Ticket       string `json:"ticket"` // opaque: pass it back to finish
	Paste        string `json:"paste"`  // what to paste back, in words
}

// EnrollResult is a finished browser sign-in: the provider's credential file, for Enroll.
type EnrollResult struct {
	Provider, Login string
	File            []byte
}

type enrollTicket struct {
	Account  int64     `json:"a"`
	Provider string    `json:"p"`
	Login    string    `json:"l"`
	Verifier string    `json:"v"`
	State    string    `json:"s"`
	Expires  time.Time `json:"e"`
}

const ticketAAD = "broker-enroll-ticket"

func randomURLSafe(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// StartEnroll begins a browser sign-in of provider (Claude or Codex) for account.
func StartEnroll(box *secretbox.Box, e Endpoints, account int64, provider, login string, now time.Time) (EnrollStart, error) {
	if box == nil {
		return EnrollStart{}, ErrNotConfigured
	}
	login = NormalizeLogin(login)
	t := enrollTicket{Account: account, Provider: provider, Login: login, Verifier: randomURLSafe(48), State: randomURLSafe(24),
		Expires: now.Add(enrollTicketLife).UTC()}
	sum := sha256.Sum256([]byte(t.Verifier))
	q := url.Values{"response_type": {"code"}, "code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])},
		"code_challenge_method": {"S256"}, "state": {t.State}}
	out := EnrollStart{Provider: provider, Login: login}
	switch provider {
	case Claude:
		q.Set("code", "true")
		q.Set("client_id", e.ClaudeClientID)
		q.Set("redirect_uri", claudeRedirectURL)
		q.Set("scope", strings.Join(claudeEnrollScopes, " "))
		if login != "" {
			q.Set("login_hint", login)
		}
		out.AuthorizeURL = claudeAuthorizeURL + "?" + q.Encode()
		out.Paste = "the code Claude shows after you approve (it looks like code#state)"
	case Codex:
		q.Set("client_id", e.CodexClientID)
		q.Set("redirect_uri", codexRedirectURL)
		q.Set("scope", "openid profile email offline_access")
		q.Set("id_token_add_organizations", "true")
		q.Set("codex_cli_simplified_flow", "true")
		q.Set("originator", "codex_cli_rs")
		out.AuthorizeURL = codexAuthorizeURL + "?" + q.Encode()
		out.Paste = "the whole address your browser lands on after you approve (http://localhost:1455/auth/callback?code=…), even though the page does not load"
	case Antigravity:
		return out, invalid(errors.New("antigravity signs in only with agy: run `intelligence broker enroll antigravity --login <email>` on an enrolled host, or paste its credential file"))
	default:
		return out, invalid(fmt.Errorf("the broker holds no %q logins: want claude, codex or antigravity", provider))
	}
	plain, _ := json.Marshal(t)
	sealed, err := box.Seal(plain, ticketAAD)
	if err != nil {
		return out, err
	}
	out.Ticket = base64.RawURLEncoding.EncodeToString(sealed)
	return out, nil
}

// pastedCode reads the code (and state) from what the user pasted: Claude's "code#state", or a
// redirect address with ?code=&state=.
func pastedCode(pasted string) (code, state string) {
	pasted = strings.TrimSpace(pasted)
	if u, err := url.Parse(pasted); err == nil && u.Query().Get("code") != "" {
		return u.Query().Get("code"), u.Query().Get("state")
	}
	code, state, _ = strings.Cut(pasted, "#")
	return strings.TrimSpace(code), strings.TrimSpace(state)
}

// ErrTokenEndpointUnreachable carries no request or response data.
var ErrTokenEndpointUnreachable = errors.New("token endpoint unreachable")

func containsEnrollmentSecret(text string, private ...string) bool {
	text = strings.ToLower(text)
	for _, value := range private {
		if value != "" && strings.Contains(text, strings.ToLower(value)) {
			return true
		}
	}
	return false
}

// The account field may come from a pasted file or a provider response.
// Only show plain email addresses when explaining a mismatch.
func enrollmentMismatch(email, login string, private ...string) error {
	const fallback = "this sign-in belongs to a different account"
	for _, address := range []string{email, login} {
		parsed, err := mail.ParseAddress(address)
		if err != nil || parsed.Address != address || containsEnrollmentSecret(address, private...) {
			return invalid(errors.New(fallback))
		}
	}
	return invalid(fmt.Errorf("you signed in as %s, not %s: sign in as %s, or name %s", email, login, login, email))
}

// FinishEnroll exchanges the pasted code for the sign-in's grant and returns its credential file.
// The ticket must be account's, unexpired, and its state the one the provider sent back.
func FinishEnroll(ctx context.Context, client *http.Client, box *secretbox.Box, e Endpoints, account int64, ticket, pasted string, now time.Time) (EnrollResult, error) {
	if box == nil {
		return EnrollResult{}, ErrNotConfigured
	}
	if client == nil {
		client = noRedirects
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(ticket))
	if err != nil {
		return EnrollResult{}, invalid(errors.New("the sign-in ticket is unreadable: start again"))
	}
	plain, err := box.Open(raw, ticketAAD)
	var t enrollTicket
	if err != nil || json.Unmarshal(plain, &t) != nil || t.Account != account {
		return EnrollResult{}, invalid(errors.New("the sign-in ticket is not this account's: start again"))
	}
	if now.After(t.Expires) {
		return EnrollResult{}, invalid(errors.New("the sign-in took longer than 15 minutes: start again"))
	}
	code, state := pastedCode(pasted)
	if code == "" {
		return EnrollResult{}, invalid(errors.New("paste what the provider showed after you approved"))
	}
	if state != t.State {
		return EnrollResult{}, invalid(errors.New("that code is from another sign-in: paste the one this sign-in showed, or start again"))
	}
	var (
		u, ct string
		body  io.Reader
	)
	switch t.Provider {
	case Claude:
		u, ct = e.ClaudeTokenURL, "application/json"
		body = jsonBody(map[string]string{"grant_type": "authorization_code", "code": code, "state": state, "client_id": e.ClaudeClientID,
			"redirect_uri": claudeRedirectURL, "code_verifier": t.Verifier})
	case Codex:
		u, ct = e.CodexTokenURL, "application/x-www-form-urlencoded"
		body = strings.NewReader(url.Values{"grant_type": {"authorization_code"}, "code": {code}, "client_id": {e.CodexClientID},
			"redirect_uri": {codexRedirectURL}, "code_verifier": {t.Verifier}}.Encode())
	default:
		return EnrollResult{}, invalid(fmt.Errorf("no browser sign-in for %s", t.Provider))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, body)
	if err != nil {
		return EnrollResult{}, err
	}
	req.Header.Set("Content-Type", ct)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", e.userAgent(t.Provider))
	if t.Provider == Codex {
		req.Header.Set("Originator", "codex_cli_rs")
	}
	res, err := client.Do(req)
	if err != nil {
		return EnrollResult{}, fmt.Errorf("%s %w", t.Provider, ErrTokenEndpointUnreachable)
	}
	defer res.Body.Close()
	rawRes, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	var out struct {
		AccessToken  string          `json:"access_token"`
		RefreshToken string          `json:"refresh_token"`
		IDToken      string          `json:"id_token"`
		ExpiresIn    int64           `json:"expires_in"`
		RefreshIn    int64           `json:"refresh_token_expires_in"`
		Scope        string          `json:"scope"`
		Error        json.RawMessage `json:"error"`
		Account      struct {
			Email string `json:"email_address"`
		} `json:"account"`
	}
	_ = json.Unmarshal(rawRes, &out)
	if res.StatusCode != http.StatusOK {
		reason := errorCode(out.Error)
		if containsEnrollmentSecret(reason, code, state, out.AccessToken, out.RefreshToken, out.IDToken) {
			reason = ""
		}
		status := strings.TrimSpace(fmt.Sprintf("%d %s %s", res.StatusCode, http.StatusText(res.StatusCode), reason))
		return EnrollResult{}, invalid(fmt.Errorf("%s refused the code: %s (start again)", t.Provider, status))
	}
	if out.AccessToken == "" || out.RefreshToken == "" {
		return EnrollResult{}, invalid(fmt.Errorf("%s gave no access and refresh token", t.Provider))
	}
	var email string
	var file any
	switch t.Provider {
	case Claude:
		email = NormalizeLogin(out.Account.Email)
		scopes := strings.Fields(out.Scope)
		if len(scopes) == 0 {
			scopes = claudeEnrollScopes
		}
		exp := now.Add(time.Duration(out.ExpiresIn) * time.Second)
		if out.ExpiresIn <= 0 {
			exp = now.Add(8 * time.Hour)
		}
		oauth := map[string]any{"accessToken": out.AccessToken, "refreshToken": out.RefreshToken, "expiresAt": exp.UnixMilli(), "scopes": scopes}
		if out.RefreshIn > 0 {
			oauth["refreshTokenExpiresAt"] = now.Add(time.Duration(out.RefreshIn) * time.Second).UnixMilli()
		}
		plan, tier, profileEmail := claudeProfile(ctx, client, e, out.AccessToken)
		setIf(oauth, "subscriptionType", plan)
		setIf(oauth, "rateLimitTier", tier)
		if email == "" {
			email = profileEmail
		}
		file = map[string]any{"claudeAiOauth": oauth}
	case Codex:
		var claims struct {
			Email string `json:"email"`
			Auth  struct {
				Account string `json:"chatgpt_account_id"`
			} `json:"https://api.openai.com/auth"`
		}
		jwtClaims(out.IDToken, &claims)
		email = NormalizeLogin(claims.Email)
		file = map[string]any{"auth_mode": "chatgpt", "last_refresh": now.UTC().Format(time.RFC3339Nano),
			"tokens": map[string]any{"id_token": out.IDToken, "access_token": out.AccessToken, "refresh_token": out.RefreshToken,
				"account_id": claims.Auth.Account}}
	}
	login := t.Login
	if login == "" {
		login = email
	}
	if login == "" {
		return EnrollResult{}, invalid(errors.New("the provider did not say whose sign-in this is: name the login and start again"))
	}
	if email != "" && email != login {
		return EnrollResult{}, enrollmentMismatch(email, login, code, state, out.AccessToken, out.RefreshToken, out.IDToken)
	}
	b, err := json.MarshalIndent(file, "", "  ")
	return EnrollResult{Provider: t.Provider, Login: login, File: b}, err
}
