package gateway

import (
	"encoding/json"
	"net/http"
	"net/url"
	"time"
)

// GoogleUpstream is where the Google adapter sends requests: the Cloud Code backend agy uses
// (T0.1: agy 1.5.23 calls daily-cloudcode-pa, never cloudcode-pa).
const GoogleUpstream = "https://daily-cloudcode-pa.googleapis.com"

// antigravity is the broker's provider name for agy's Google logins, and what a gateway token
// must allow.
const antigravity = "antigravity"

// Google is Antigravity's adapter (agy, Google's Cloud Code backend). agy runs with
// CLOUD_CODE_URL=<gateway>/google and a placeholder ~/.gemini/antigravity-cli/antigravity-oauth-token
// whose access token is the run's igt_ token, which it sends as its bearer (T0.1: every
// v1internal RPC follows CLOUD_CODE_URL, and the path prefix is kept). upstream nil is
// daily-cloudcode-pa.googleapis.com.
//
// The gateway swaps the bearer for the login's Google access token. Only the listed Cloud Code
// RPCs are allowed, all POST. Usage comes from response.usageMetadata in the generateContent body
// or each streamGenerateContent chunk; Google sends no quota headers (retrieveUserQuotaSummary is
// the quota), so a 429 is weighed by its body and that meter (google_group.go). The few hosts agy reaches without CLOUD_CODE_URL are served by the CONNECT
// interception (googleInterceptHosts).
func Google(upstream *url.URL) *Provider {
	if upstream == nil {
		upstream, _ = url.Parse(GoogleUpstream)
	}
	allow := map[string]bool{}
	for _, rpc := range []string{"loadCodeAssist", "fetchAdminControls", "fetchUserInfo", "fetchAvailableModels",
		"listExperiments", "retrieveUserQuotaSummary", "writeTrajectoryAcls", "generateContent", "streamGenerateContent"} {
		allow["POST /v1internal:"+rpc] = true
	}
	p := googleProvider(upstream, "google", allow)
	p.generation = true
	return p
}

// googleProvider is a Google host served with the login's bearer: Cloud Code under its prefix,
// or one of the intercepted hosts.
func googleProvider(upstream *url.URL, prefix string, allow map[string]bool) *Provider {
	return &Provider{
		Prefix:   prefix,
		Name:     antigravity,
		Upstream: upstream,
		allow:    allow,
		inject: func(h http.Header, up Upstream) {
			h.Set("Authorization", "Bearer "+up.AccessToken)
			// agy asks for gzip; ask only for what the usage tap reads, whatever a client offers.
			if ae := readableEncodings(h.Values("Accept-Encoding")); ae != "" {
				h.Set("Accept-Encoding", ae)
			} else {
				h.Del("Accept-Encoding")
			}
		},
		newParser: func() usageParser { return &googleParser{} },
		quota:     func(http.Header) map[string]string { return nil },
		errorBody: googleError,
	}
}

// googleError is a gateway-made error in Google's shape: {"error": {"message", "status"}}.
func googleError(typ, msg string) []byte {
	b, _ := json.Marshal(map[string]any{"error": map[string]any{"message": msg, "status": typ}})
	return b
}

type googleUsageMetadata struct {
	PromptTokenCount        int64 `json:"promptTokenCount"`
	CandidatesTokenCount    int64 `json:"candidatesTokenCount"`
	CachedContentTokenCount int64 `json:"cachedContentTokenCount"`
	ThoughtsTokenCount      int64 `json:"thoughtsTokenCount"`
	ToolUsePromptTokenCount int64 `json:"toolUsePromptTokenCount"`
}

// googleResponse is one Cloud Code chunk or body: the Gemini response wrapped in "response".
type googleResponse struct {
	Response struct {
		UsageMetadata *googleUsageMetadata `json:"usageMetadata"`
		ModelVersion  string               `json:"modelVersion"`
	} `json:"response"`
}

// googleParser reads usageMetadata, which each chunk of a stream carries cumulatively (T0.1), so
// the last one wins, never a sum. The prompt count includes the cached tokens; the gateway's
// InputTokens is the rest (with any tool-use prompt), so input and cache read add up to Google's
// prompt. Output is the candidates and the thoughts, as Google bills them, and ReasoningTokens
// the thoughts' share; the classes add up to totalTokenCount.
type googleParser struct{ u Usage }

func (p *googleParser) add(body []byte) {
	var r googleResponse
	if json.Unmarshal(body, &r) != nil {
		return
	}
	if r.Response.ModelVersion != "" {
		p.u.Model = r.Response.ModelVersion
	}
	m := r.Response.UsageMetadata
	if m == nil {
		return
	}
	p.u.InputTokens = max(m.PromptTokenCount-m.CachedContentTokenCount, 0) + m.ToolUsePromptTokenCount
	p.u.CacheReadTokens = m.CachedContentTokenCount
	p.u.CacheWriteTokens = 0
	p.u.OutputTokens = m.CandidatesTokenCount + m.ThoughtsTokenCount
	p.u.ReasoningTokens = m.ThoughtsTokenCount
}

func (p *googleParser) event(_ string, data []byte) { p.add(data) }
func (p *googleParser) json(body []byte)            { p.add(body) }
func (p *googleParser) usage() Usage                { return p.u }

// interceptHost is a host the CONNECT proxy intercepts for antigravity: requests its provider
// allows go to the host with the login's bearer, the answers are made by the gateway itself, and
// anything else is refused with 403 and never sent. With no provider, nothing is forwarded and
// the gateway never connects to the host.
type interceptHost struct {
	prov    *Provider
	answers map[string]func(w http.ResponseWriter, r *http.Request, t *Tunnel, now time.Time)
}

// googleInterceptHosts are the hosts agy reaches outside CLOUD_CODE_URL (T0.1), each by its
// name:
//   - www.googleapis.com and aicode.googleapis.com: the account's profile and agy's remote config,
//     which need the login's bearer;
//   - play.googleapis.com: telemetry, refused, so the run token agy holds is never sent there;
//   - oauth2.googleapis.com: the token endpoint. agy's refresh of its placeholder credential is
//     answered with the run token and never forwarded; anything else there is refused.
//
// The rest of what agy reaches (its avatar, update check and git remote) carries no Google
// credential and stays an opaque tunnel.
func googleInterceptHosts() map[string]*interceptHost {
	at := func(host string, allow ...string) *Provider {
		m := map[string]bool{}
		for _, a := range allow {
			m[a] = true
		}
		return googleProvider(&url.URL{Scheme: "https", Host: host}, "", m)
	}
	return map[string]*interceptHost{
		"www.googleapis.com":    {prov: at("www.googleapis.com", "GET /oauth2/v2/userinfo")},
		"aicode.googleapis.com": {prov: at("aicode.googleapis.com", "POST /v1alpha:fetchConfig", "GET /v1alpha:fetchConfig")},
		"play.googleapis.com":   {},
		"oauth2.googleapis.com": {answers: map[string]func(http.ResponseWriter, *http.Request, *Tunnel, time.Time){
			"POST /token": googleTokenRefresh,
		}},
	}
}

// googleSyntheticScope is the scope agy's credential carries, as the refresh answer names it.
const googleSyntheticScope = "https://www.googleapis.com/auth/cloud-platform"

// googleTokenRefresh answers agy's refresh of its placeholder credential: the access token is the
// run token again, lasting as long as the run token does. It hands out no refresh token, and
// the request (with its placeholder refresh token and client secret) goes nowhere.
func googleTokenRefresh(w http.ResponseWriter, r *http.Request, t *Tunnel, now time.Time) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if err := r.ParseForm(); err != nil || r.PostForm.Get("grant_type") != "refresh_token" {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"unsupported_grant_type","error_description":"the intelligence gateway answers only refresh_token grants"}`))
		return
	}
	expiresIn := int64(3599)
	if !t.Grant.ExpiresAt.IsZero() {
		expiresIn = max(int64(t.Grant.ExpiresAt.Sub(now)/time.Second), 1)
	}
	b, _ := json.Marshal(map[string]any{
		"access_token": t.token,
		"expires_in":   expiresIn,
		"token_type":   "Bearer",
		"scope":        googleSyntheticScope,
	})
	_, _ = w.Write(b)
}
