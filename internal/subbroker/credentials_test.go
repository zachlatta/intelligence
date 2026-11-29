package subbroker

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// fakeJWT is an unsigned token whose payload is claims: enough for the expiry and email the broker
// reads (it never verifies a provider's token; the provider does).
func fakeJWT(t *testing.T, claims map[string]any) string {
	t.Helper()
	b, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	enc := base64.RawURLEncoding.EncodeToString
	return enc([]byte(`{"alg":"none"}`)) + "." + enc(b) + ".sig"
}

func TestParseClaudeFile(t *testing.T) {
	t.Parallel()
	exp := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	file := `{"claudeAiOauth":{"accessToken":"claude-access-1","refreshToken":"claude-refresh-1","expiresAt":` +
		jsonNum(exp.UnixMilli()) + `,"scopes":["user:inference","user:profile"],"subscriptionType":"max","rateLimitTier":"default_claude_max_20x",` +
		`"refreshTokenExpiresAt":` + jsonNum(exp.Add(29*24*time.Hour).UnixMilli()) + `},"other":true}`
	c, err := ParseFile(Claude, []byte(file))
	if err != nil {
		t.Fatal(err)
	}
	if c.AccessToken != "claude-access-1" || c.RefreshToken != "claude-refresh-1" || !c.ExpiresAt.Equal(exp) {
		t.Fatalf("parsed %+v", c)
	}
	if c.SubscriptionType != "max" || c.RateLimitTier != "default_claude_max_20x" || len(c.Scopes) != 2 {
		t.Fatalf("plan fields: %+v", c)
	}
	if !c.LoginExpiresAt.Equal(exp.Add(29 * 24 * time.Hour)) {
		t.Fatalf("login expires %v", c.LoginExpiresAt)
	}
	for _, bad := range []string{`{}`, `{"claudeAiOauth":{"accessToken":"a"}}`, `not json`} {
		if _, err := ParseFile(Claude, []byte(bad)); err == nil {
			t.Errorf("%s: parsed", bad)
		}
	}
}

func TestParseCodexFile(t *testing.T) {
	t.Parallel()
	exp := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
	access := fakeJWT(t, map[string]any{"exp": exp.Unix()})
	id := fakeJWT(t, map[string]any{"email": "Someone@Example.com", "https://api.openai.com/auth": map[string]any{"chatgpt_plan_type": "pro"}})
	file := `{"auth_mode":"chatgpt","OPENAI_API_KEY":null,"tokens":{"id_token":"` + id + `","access_token":"` + access +
		`","refresh_token":"codex-refresh-1","account_id":"acct-1"},"last_refresh":"2026-11-29T00:00:00Z"}`
	c, err := ParseFile(Codex, []byte(file))
	if err != nil {
		t.Fatal(err)
	}
	if c.AccessToken != access || c.RefreshToken != "codex-refresh-1" || c.AccountID != "acct-1" || c.IDToken != id {
		t.Fatalf("parsed %+v", c)
	}
	if !c.ExpiresAt.Equal(exp) || c.Email != "someone@example.com" || c.SubscriptionType != "pro" {
		t.Fatalf("claims: %+v", c)
	}
	if _, err := ParseFile(Codex, []byte(`{"auth_mode":"apikey","OPENAI_API_KEY":"x"}`)); err == nil {
		t.Fatal("an API-key login is not a subscription login")
	}
}

func TestParseAntigravityFile(t *testing.T) {
	t.Parallel()
	file := `{"access_token":"agy-access-1","token_type":"Bearer","refresh_token":"agy-refresh-1","expiry":"2026-11-29T21:00:00Z","auth_method":"consumer","id_token_email":"someone@example.com"}`
	c, err := ParseFile(Antigravity, []byte(file))
	if err != nil {
		t.Fatal(err)
	}
	if c.AccessToken != "agy-access-1" || c.RefreshToken != "agy-refresh-1" || c.TokenType != "Bearer" || c.Email != "someone@example.com" {
		t.Fatalf("parsed %+v", c)
	}
	if !c.ExpiresAt.Equal(time.Date(2026, 11, 29, 21, 0, 0, 0, time.UTC)) {
		t.Fatalf("expiry %v", c.ExpiresAt)
	}
}

// agy writes its token nested: {"token": {...}, "auth_method", "id_token_email"} (agy on Linux,
// checked 2026-11-29). A lease keeps that shape, with the nested refresh token empty.
func TestAntigravityNestedFile(t *testing.T) {
	t.Parallel()
	file := `{"token":{"access_token":"agy-access-1","token_type":"Bearer","refresh_token":"agy-refresh-1","expiry":"2026-11-29T21:00:00Z","expires_in":3599},` +
		`"auth_method":"consumer","id_token_email":"Someone@Example.com"}`
	c, err := ParseFile(Antigravity, []byte(file))
	if err != nil {
		t.Fatal(err)
	}
	if c.AccessToken != "agy-access-1" || c.RefreshToken != "agy-refresh-1" || c.TokenType != "Bearer" || c.Email != "someone@example.com" ||
		!c.ExpiresAt.Equal(time.Date(2026, 11, 29, 21, 0, 0, 0, time.UTC)) {
		t.Fatalf("parsed %+v", c)
	}
	now := time.Date(2026, 11, 29, 22, 0, 0, 0, time.UTC)
	c.AccessToken, c.ExpiresAt, c.LastRefresh = "fresh-access", now.Add(time.Hour), now
	out, err := LeaseFile(Antigravity, c)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Token        map[string]any `json:"token"`
		AccessToken  any            `json:"access_token"`
		RefreshToken any            `json:"refresh_token"`
		AuthMethod   string         `json:"auth_method"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	if got.Token["access_token"] != "fresh-access" || got.Token["refresh_token"] != "" || got.Token["expiry"] != "2026-11-29T23:00:00Z" ||
		got.Token["expires_in"] != float64(3600) || got.AccessToken != nil || got.RefreshToken != nil || got.AuthMethod != "consumer" {
		t.Fatalf("lease file %s", out)
	}
	if strings.Contains(string(out), "agy-refresh-1") {
		t.Fatalf("lease has the refresh token: %s", out)
	}
}

// A lease file is the provider's own file with the current access token and no refresh token, so
// a devbox can use the login and never refresh it.
func TestLeaseFilesCarryNoRefreshToken(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 29, 20, 0, 0, 0, time.UTC)
	exp := now.Add(8 * time.Hour)
	files := map[string]string{
		Claude: `{"claudeAiOauth":{"accessToken":"old","refreshToken":"claude-refresh-1","expiresAt":1,"scopes":["user:inference"],"subscriptionType":"max","rateLimitTier":"t"}}`,
		Codex:  `{"auth_mode":"chatgpt","tokens":{"id_token":"id-1","access_token":"old","refresh_token":"codex-refresh-1","account_id":"acct-1"},"last_refresh":"2026-11-01T00:00:00Z"}`,
		Antigravity: `{"access_token":"old","token_type":"Bearer","refresh_token":"agy-refresh-1","expiry":"2026-11-29T21:00:00Z",` +
			`"auth_method":"consumer","id_token_email":"someone@example.com"}`,
	}
	for provider, file := range files {
		t.Run(provider, func(t *testing.T) {
			c, err := ParseFile(provider, []byte(file))
			if err != nil {
				t.Fatal(err)
			}
			c.AccessToken, c.ExpiresAt, c.LastRefresh = "fresh-access", exp, now
			out, err := LeaseFile(provider, c)
			if err != nil {
				t.Fatal(err)
			}
			s := string(out)
			if strings.Contains(s, "refresh-1") {
				t.Fatalf("lease file has the refresh token: %s", s)
			}
			if !strings.Contains(s, "fresh-access") || strings.Contains(s, `"old"`) {
				t.Fatalf("lease file has not the fresh access token: %s", s)
			}
			back, err := ParseLeaseFile(provider, out)
			if err != nil {
				t.Fatal(err)
			}
			// Codex's file has no expiry of its own: its access token (a JWT) carries it
			if back.AccessToken != "fresh-access" || back.RefreshToken != "" || (provider != Codex && !back.ExpiresAt.Equal(exp)) {
				t.Fatalf("round trip %+v", back)
			}
		})
	}
}

func jsonNum(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}
