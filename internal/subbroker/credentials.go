// Package subbroker is the subscription credential broker: Intelligence holds one dedicated OAuth
// grant per subscription login (Claude, Codex, Antigravity), sealed in Postgres, and is the only
// thing that ever refreshes them. Ephemeral devboxes get access-token-only leases: the provider's
// own credential file with the current access token and an empty refresh token, which the host
// writes into RAM (/run/devbox-secrets). A refresh token never leaves the server, so no two
// holders of one rotating refresh token can race, and a devbox lost at teardown exposes at most
// an access token that ends within hours.
package subbroker

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Providers the broker holds logins for. Muse and standalone Gemini are disabled subscriptions.
const (
	Claude      = "claude"
	Codex       = "codex"
	Antigravity = "antigravity"
)

// Providers in the order leases are listed.
var Providers = []string{Claude, Codex, Antigravity}

// RefreshEvery is each provider's proactive refresh cadence, about 70-75% of its access token's
// life: Claude's last 8 h, Codex's 10 days, Antigravity's (Google's) 1 h.
var RefreshEvery = map[string]time.Duration{
	Claude:      6 * time.Hour,
	Codex:       7 * 24 * time.Hour,
	Antigravity: 40 * time.Minute,
}

// claudeLoginLife is how long a Claude sign-in lasts when its file does not say: its refresh
// token has a hard limit of about 30 days.
const claudeLoginLife = 30 * 24 * time.Hour

// Credential is one login's grant, as sealed in broker_provider_logins.
type Credential struct {
	AccessToken  string    `json:"accessToken"`
	RefreshToken string    `json:"refreshToken"`
	ExpiresAt    time.Time `json:"expiresAt"` // the access token's
	IDToken      string    `json:"idToken,omitempty"`
	AccountID    string    `json:"accountId,omitempty"` // Codex: the ChatGPT account
	TokenType    string    `json:"tokenType,omitempty"`
	Scopes       []string  `json:"scopes,omitempty"`
	// SubscriptionType and RateLimitTier are Claude's plan; Codex's plan is in SubscriptionType.
	SubscriptionType string    `json:"subscriptionType,omitempty"`
	RateLimitTier    string    `json:"rateLimitTier,omitempty"`
	Email            string    `json:"email,omitempty"`
	LoginExpiresAt   time.Time `json:"loginExpiresAt,omitzero"` // the sign-in's hard end, where there is one
	LastRefresh      time.Time `json:"lastRefresh,omitzero"`
	// File is the provider's credential file as enrolled, so a lease keeps its other fields.
	File json.RawMessage `json:"file"`
}

// ParseFile reads a provider's own credential file: Claude's .credentials.json, Codex's auth.json
// or Antigravity's antigravity-oauth-token. It needs a refresh token: the broker refreshes.
func ParseFile(provider string, raw []byte) (Credential, error) {
	c, err := parse(provider, raw)
	if err != nil {
		return c, err
	}
	if c.AccessToken == "" || c.RefreshToken == "" {
		return c, fmt.Errorf("%s credential file has no access and refresh token", provider)
	}
	return c, nil
}

// ParseLeaseFile reads a lease file (ParseFile's format with no refresh token).
func ParseLeaseFile(provider string, raw []byte) (Credential, error) {
	c, err := parse(provider, raw)
	if err == nil && c.AccessToken == "" {
		err = fmt.Errorf("%s lease file has no access token", provider)
	}
	return c, err
}

func parse(provider string, raw []byte) (Credential, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return Credential{}, fmt.Errorf("%s credential file is not JSON", provider)
	}
	c := Credential{File: json.RawMessage(bytes.Clone(raw))}
	switch provider {
	case Claude:
		var f struct {
			OAuth *struct {
				AccessToken           string          `json:"accessToken"`
				RefreshToken          string          `json:"refreshToken"`
				ExpiresAt             json.RawMessage `json:"expiresAt"`
				Scopes                []string        `json:"scopes"`
				SubscriptionType      string          `json:"subscriptionType"`
				RateLimitTier         string          `json:"rateLimitTier"`
				RefreshTokenExpiresAt json.RawMessage `json:"refreshTokenExpiresAt"`
			} `json:"claudeAiOauth"`
		}
		if err := json.Unmarshal(raw, &f); err != nil || f.OAuth == nil {
			return c, errors.New("claude credential file has no claudeAiOauth")
		}
		o := f.OAuth
		c.AccessToken, c.RefreshToken, c.Scopes = o.AccessToken, o.RefreshToken, o.Scopes
		c.SubscriptionType, c.RateLimitTier = o.SubscriptionType, o.RateLimitTier
		c.ExpiresAt, _ = flexTime(o.ExpiresAt)
		c.LoginExpiresAt, _ = flexTime(o.RefreshTokenExpiresAt)
	case Codex:
		var f struct {
			Mode   string `json:"auth_mode"`
			Tokens *struct {
				IDToken      string `json:"id_token"`
				AccessToken  string `json:"access_token"`
				RefreshToken string `json:"refresh_token"`
				AccountID    string `json:"account_id"`
			} `json:"tokens"`
			LastRefresh string `json:"last_refresh"`
		}
		if err := json.Unmarshal(raw, &f); err != nil || f.Tokens == nil {
			return c, errors.New("codex credential file has no ChatGPT tokens (an API-key login is not a subscription)")
		}
		c.AccessToken, c.RefreshToken, c.IDToken, c.AccountID = f.Tokens.AccessToken, f.Tokens.RefreshToken, f.Tokens.IDToken, f.Tokens.AccountID
		c.ExpiresAt = jwtExpiry(c.AccessToken)
		c.Email, c.SubscriptionType = codexClaims(c.IDToken)
		if t, err := time.Parse(time.RFC3339Nano, f.LastRefresh); err == nil {
			c.LastRefresh = t.UTC()
		}
	case Antigravity:
		// agy keeps its OAuth token under "token" beside auth_method and id_token_email; a flat
		// token (no "token" key) is read too.
		type tok struct {
			AccessToken  string `json:"access_token"`
			TokenType    string `json:"token_type"`
			RefreshToken string `json:"refresh_token"`
			Expiry       string `json:"expiry"`
		}
		var f struct {
			tok
			Token *tok   `json:"token"`
			Email string `json:"id_token_email"`
		}
		if err := json.Unmarshal(raw, &f); err != nil {
			return c, errors.New("antigravity credential file is unreadable")
		}
		t := f.tok
		if f.Token != nil {
			t = *f.Token
		}
		c.AccessToken, c.TokenType, c.RefreshToken, c.Email = t.AccessToken, t.TokenType, t.RefreshToken, strings.ToLower(f.Email)
		if e, err := time.Parse(time.RFC3339Nano, t.Expiry); err == nil {
			c.ExpiresAt = e.UTC()
		}
	default:
		return c, fmt.Errorf("the broker holds no %q logins: want claude, codex or antigravity", provider)
	}
	return c, nil
}

// LeaseFile is the provider's credential file for a devbox: c's access token, its expiry and the
// file's other fields as enrolled, and an empty refresh token, so the provider's CLI uses the
// login and never refreshes it.
func LeaseFile(provider string, c Credential) ([]byte, error) {
	var obj map[string]any
	if len(c.File) > 0 {
		if err := json.Unmarshal(c.File, &obj); err != nil {
			return nil, fmt.Errorf("%s credential file is not JSON", provider)
		}
	}
	if obj == nil {
		obj = map[string]any{}
	}
	sub := func(m map[string]any, k string) map[string]any {
		v, _ := m[k].(map[string]any)
		if v == nil {
			v = map[string]any{}
			m[k] = v
		}
		return v
	}
	switch provider {
	case Claude:
		o := sub(obj, "claudeAiOauth")
		o["accessToken"], o["refreshToken"], o["expiresAt"] = c.AccessToken, "", c.ExpiresAt.UnixMilli()
		delete(o, "refreshTokenExpiresAt")
		if c.Scopes != nil {
			o["scopes"] = c.Scopes
		}
		setIf(o, "subscriptionType", c.SubscriptionType)
		setIf(o, "rateLimitTier", c.RateLimitTier)
	case Codex:
		obj["auth_mode"] = "chatgpt"
		tk := sub(obj, "tokens")
		tk["access_token"], tk["refresh_token"] = c.AccessToken, ""
		setIf(tk, "id_token", c.IDToken)
		setIf(tk, "account_id", c.AccountID)
		if !c.LastRefresh.IsZero() {
			obj["last_refresh"] = c.LastRefresh.UTC().Format(time.RFC3339Nano)
		}
	case Antigravity:
		t := obj
		if _, nested := obj["token"].(map[string]any); nested {
			t = sub(obj, "token")
		}
		t["access_token"], t["refresh_token"], t["expiry"] = c.AccessToken, "", c.ExpiresAt.UTC().Format(time.RFC3339Nano)
		setIf(t, "token_type", c.TokenType)
		if _, ok := t["expires_in"]; ok && !c.LastRefresh.IsZero() {
			t["expires_in"] = int64(c.ExpiresAt.Sub(c.LastRefresh).Seconds())
		}
	default:
		return nil, fmt.Errorf("the broker holds no %q logins", provider)
	}
	return json.MarshalIndent(obj, "", "  ")
}

func setIf(m map[string]any, k, v string) {
	if v != "" {
		m[k] = v
	}
}

// flexTime reads a time given as Unix milliseconds or RFC 3339.
func flexTime(raw json.RawMessage) (time.Time, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return time.Time{}, false
	}
	var ms float64
	if json.Unmarshal(raw, &ms) == nil && ms > 0 {
		return time.UnixMilli(int64(ms)).UTC(), true
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

// jwtClaims reads a JWT's payload without verifying it: the broker only reads when its own token
// ends and whose it is; the provider checks the signature.
func jwtClaims(tok string, into any) bool {
	parts := strings.Split(tok, ".")
	if len(parts) < 2 {
		return false
	}
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	return err == nil && json.Unmarshal(b, into) == nil
}

func jwtExpiry(tok string) time.Time {
	var c struct {
		Exp int64 `json:"exp"`
	}
	if !jwtClaims(tok, &c) || c.Exp <= 0 {
		return time.Time{}
	}
	return time.Unix(c.Exp, 0).UTC()
}

func codexClaims(idToken string) (email, plan string) {
	var c struct {
		Email string `json:"email"`
		Auth  struct {
			Plan string `json:"chatgpt_plan_type"`
		} `json:"https://api.openai.com/auth"`
	}
	if !jwtClaims(idToken, &c) {
		return "", ""
	}
	return strings.ToLower(c.Email), c.Auth.Plan
}
