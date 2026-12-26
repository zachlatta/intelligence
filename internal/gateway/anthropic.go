package gateway

import (
	"encoding/json"
	"mime"
	"net/http"
	"net/url"
	"strings"
)

// Provider is one upstream the gateway proxies in base-URL mode (mode A): requests to
// /<Prefix>/<path> go to Upstream/<path> with the login's credentials in place of the client's.
type Provider struct {
	Prefix   string   // the first path segment it serves: /anthropic/...
	Name     string   // the provider a gateway token must allow, and the broker's: claude
	Upstream *url.URL // scheme and host, and a path prefix if any

	// allow is the path allowlist: "METHOD /escaped/path", matched exactly. Anything else is 403.
	allow map[string]bool
	// webSocket is the allowlist, in the same form, of the routes that may upgrade to a WebSocket
	// when the proxy relays them (Proxy.WebSockets).
	webSocket map[string]bool
	// untypedStreams is the allowlist, in the same form, of the routes that answer only with an
	// event stream, whose successful response the usage tap reads as one when its media type is
	// text/plain or absent (untypedStream).
	untypedStreams map[string]bool
	// inject sets the login's credentials (and the headers they need) on the upstream request,
	// after every client credential is gone.
	inject    func(h http.Header, up Upstream)
	newParser func() usageParser
	// quota picks the response headers that report the login's quota (never identifiers or auth).
	quota func(h http.Header) map[string]string
	// sessionHeaders name the client's session id, for affinity, in the order they are read.
	sessionHeaders []string
	// errorBody is a gateway-made error in the provider's own JSON shape, so the CLI shows it.
	errorBody func(typ, msg string) []byte
	// generation: a run's streamGenerateContent through this provider is classified as agy labels
	// it (classifyGoogleGeneration). Only the Cloud Code route sets it.
	generation bool
}

func (p *Provider) allows(method, path string) bool { return p.allow[method+" "+path] }

func (p *Provider) allowsWebSocket(method, path string) bool { return p.webSocket[method+" "+path] }

// tapMediaType is the media type the usage tap reads a response of status and contentType as. It
// is contentType, except on a route in untypedStreams: there a successful (2xx) response whose
// media type is text/plain or absent is read as text/event-stream, since the stream may reach the
// gateway with its media type dropped upstream, or set to text/plain by an HTTP stack on the way.
// Only the tap's reading changes: the client gets the response's own headers and bytes.
func (p *Provider) tapMediaType(method, path string, status int, contentType string) string {
	if !p.untypedStreams[method+" "+path] || status < 200 || status > 299 {
		return contentType
	}
	if strings.TrimSpace(contentType) == "" {
		return "text/event-stream"
	}
	if media, _, err := mime.ParseMediaType(contentType); err == nil && media == "text/plain" {
		return "text/event-stream"
	}
	return contentType
}

// AnthropicUpstream is where the Anthropic adapter sends requests.
const AnthropicUpstream = "https://api.anthropic.com"

// anthropicOAuthBeta is the beta an OAuth bearer needs on api.anthropic.com. Claude Code sends it
// already when it holds an OAuth-shaped credential; it is merged in if missing (T0.1: not
// required today, cheap insurance).
const anthropicOAuthBeta = "oauth-2025-04-20"

// Anthropic is Claude Code's adapter: ANTHROPIC_BASE_URL=<gateway>/anthropic, with the run's igt_
// token as its bearer. upstream nil is api.anthropic.com.
//
// Allowed: the Messages API (and its token count), and the OAuth account reads /usage and
// /status make. Everything else on the host (event logging, MCP, settings, feedback, ...) is
// refused with 403: T0.1 found that only /v1/messages follows the base URL, and the CONNECT
// interception that serves the rest comes later (T1.3).
func Anthropic(upstream *url.URL) *Provider {
	if upstream == nil {
		upstream, _ = url.Parse(AnthropicUpstream)
	}
	return &Provider{
		Prefix:   "anthropic",
		Name:     "claude",
		Upstream: upstream,
		allow: map[string]bool{
			"POST /v1/messages":              true,
			"POST /v1/messages/count_tokens": true,
			"GET /api/oauth/usage":           true,
			"GET /api/oauth/profile":         true,
		},
		inject: func(h http.Header, up Upstream) {
			h.Set("Authorization", "Bearer "+up.AccessToken)
			h.Set("Anthropic-Beta", mergeBeta(h.Values("Anthropic-Beta"), anthropicOAuthBeta))
		},
		newParser:      func() usageParser { return &anthropicParser{} },
		sessionHeaders: []string{"X-Claude-Code-Session-Id"},
		quota:          headersWithPrefix("anthropic-ratelimit-unified-"),
		errorBody: func(typ, msg string) []byte {
			b, _ := json.Marshal(map[string]any{"type": "error", "error": map[string]string{"type": typ, "message": msg}})
			return b
		},
	}
}

// mergeBeta joins the client's beta values into one, adding want if it is not among them.
func mergeBeta(values []string, want string) string {
	var all []string
	for _, v := range values {
		for _, b := range strings.Split(v, ",") {
			if b = strings.TrimSpace(b); b != "" {
				all = append(all, b)
			}
		}
	}
	for _, b := range all {
		if b == want {
			return strings.Join(all, ",")
		}
	}
	return strings.Join(append(all, want), ",")
}

// headersWithPrefix keeps the response headers whose lower-case name starts with prefix: a
// family of quota headers, of any window (5h, 7d, ...).
func headersWithPrefix(prefix string) func(http.Header) map[string]string {
	return func(h http.Header) map[string]string {
		var out map[string]string
		for k, v := range h {
			k = strings.ToLower(k)
			if strings.HasPrefix(k, prefix) && len(v) > 0 {
				if out == nil {
					out = map[string]string{}
				}
				out[k] = v[0]
			}
		}
		return out
	}
}

type anthropicUsage struct {
	InputTokens         *int64 `json:"input_tokens"`
	CacheCreationTokens *int64 `json:"cache_creation_input_tokens"`
	CacheCreation       *struct {
		Ephemeral5mTokens *int64 `json:"ephemeral_5m_input_tokens"`
		Ephemeral1hTokens *int64 `json:"ephemeral_1h_input_tokens"`
	} `json:"cache_creation"`
	CacheReadTokens     *int64 `json:"cache_read_input_tokens"`
	OutputTokens        *int64 `json:"output_tokens"`
	OutputTokensDetails *struct {
		ThinkingTokens *int64 `json:"thinking_tokens"`
	} `json:"output_tokens_details"`
}

// anthropicParser reads Messages API usage: message_start carries the model and the input
// classes, and message_delta the final output count (repeating the input classes).
type anthropicParser struct{ u Usage }

func (p *anthropicParser) add(u *anthropicUsage) {
	if u == nil {
		return
	}
	set := func(dst *int64, src *int64) {
		if src != nil {
			*dst = *src
		}
	}
	set(&p.u.InputTokens, u.InputTokens)
	set(&p.u.CacheWriteTokens, u.CacheCreationTokens)
	if u.CacheCreation != nil {
		set(&p.u.CacheWrite5mTokens, u.CacheCreation.Ephemeral5mTokens)
		set(&p.u.CacheWrite1hTokens, u.CacheCreation.Ephemeral1hTokens)
	}
	set(&p.u.CacheReadTokens, u.CacheReadTokens)
	set(&p.u.OutputTokens, u.OutputTokens)
	if u.OutputTokensDetails != nil {
		set(&p.u.ReasoningTokens, u.OutputTokensDetails.ThinkingTokens)
	}
}

func (p *anthropicParser) event(name string, data []byte) {
	switch name {
	case "message_start":
		var e struct {
			Message struct {
				Model string          `json:"model"`
				Usage *anthropicUsage `json:"usage"`
			} `json:"message"`
		}
		if json.Unmarshal(data, &e) == nil {
			if e.Message.Model != "" {
				p.u.Model = e.Message.Model
			}
			p.add(e.Message.Usage)
		}
	case "message_delta":
		var e struct {
			Usage *anthropicUsage `json:"usage"`
		}
		if json.Unmarshal(data, &e) == nil {
			p.add(e.Usage)
		}
	case "error":
		var e struct {
			Error struct {
				Type string `json:"type"`
			} `json:"error"`
		}
		if json.Unmarshal(data, &e) == nil && e.Error.Type != "" {
			p.u.StreamError = e.Error.Type
		}
	}
}

func (p *anthropicParser) json(body []byte) {
	var m struct {
		Model string          `json:"model"`
		Usage *anthropicUsage `json:"usage"`
	}
	if json.Unmarshal(body, &m) == nil {
		p.u.Model = m.Model
		p.add(m.Usage)
	}
}

func (p *anthropicParser) usage() Usage { return p.u }
