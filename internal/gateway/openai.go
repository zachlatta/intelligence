package gateway

import (
	"cmp"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// OpenAIUpstream is where the OpenAI adapter sends requests: ChatGPT's backend, which serves
// Codex's subscription traffic.
const OpenAIUpstream = "https://chatgpt.com"

// OpenAI is Codex's adapter (ChatGPT subscription). The runner's ~/.codex/config.toml names a
// custom model_provider with base_url = <gateway>/openai/backend-api/codex, wire_api = "responses"
// and env_key set to the variable holding the run's igt_ token, which Codex sends as its bearer.
// upstream nil is chatgpt.com.
//
// The gateway swaps the bearer for the login's ChatGPT access token and sets chatgpt-account-id
// from the broker's credential: the client's is dropped, so a run can never pick the account.
// Codex's own headers (originator, version, session-id, thread-id, x-codex-turn-state, ...) and the
// body pass through. Allowed: the Responses stream, its remote compaction and the model list,
// which are all a custom provider sends to its base URL (T0.1). The Responses stream over a
// WebSocket (GET /backend-api/codex/responses with an Upgrade, what the built-in provider and a
// custom one with supports_websockets = true send) is relayed only when the proxy's WebSockets
// flag is on (webSocket in websocket.go); otherwise it is refused with 403 and Codex uses SSE.
func OpenAI(upstream *url.URL) *Provider {
	if upstream == nil {
		upstream, _ = url.Parse(OpenAIUpstream)
	}
	return &Provider{
		Prefix:   "openai",
		Name:     "codex",
		Upstream: upstream,
		allow: map[string]bool{
			"POST /backend-api/codex/responses":         true,
			"POST /backend-api/codex/responses/compact": true,
			"GET /backend-api/codex/models":             true,
		},
		webSocket: map[string]bool{
			"GET /backend-api/codex/responses": true,
		},
		// The Responses stream is SSE even when its media type arrives as text/plain or not at
		// all: read it as SSE then, or its usage goes uncounted. Compaction and the model list
		// answer JSON and are read by their media type alone.
		untypedStreams: map[string]bool{
			"POST /backend-api/codex/responses": true,
		},
		inject: func(h http.Header, up Upstream) {
			h.Set("Authorization", "Bearer "+up.AccessToken)
			h.Del("Chatgpt-Account-Id")
			if up.AccountID != "" {
				h.Set("Chatgpt-Account-Id", up.AccountID)
			}
			// Codex offers zstd, which the usage tap cannot read (no standard-library decoder):
			// ask only for encodings it reads, so every response is counted.
			if ae := readableEncodings(h.Values("Accept-Encoding")); ae != "" {
				h.Set("Accept-Encoding", ae)
			} else {
				h.Del("Accept-Encoding")
			}
		},
		newParser:      func() usageParser { return &openaiParser{} },
		sessionHeaders: []string{"Session-Id", "Session_id"},
		quota:          codexQuotaHeaders,
		errorBody: func(typ, msg string) []byte {
			b, _ := json.Marshal(map[string]any{"error": map[string]any{"type": typ, "code": typ, "message": msg}})
			return b
		},
	}
}

// readableEncodings keeps the client's Accept-Encoding entries the usage tap can decode.
func readableEncodings(values []string) string {
	var keep []string
	for _, v := range values {
		for _, e := range strings.Split(v, ",") {
			e = strings.TrimSpace(e)
			name, _, _ := strings.Cut(e, ";")
			switch strings.ToLower(strings.TrimSpace(name)) {
			case "gzip", "x-gzip", "deflate", "identity":
				keep = append(keep, e)
			}
		}
	}
	return strings.Join(keep, ", ")
}

// codexTurnState is opaque conversation state the server hands Codex for its next request: it
// passes through to the client, but it is not quota and is never kept.
const codexTurnState = "x-codex-turn-state"

// codexQuotaHeaders keeps Codex's x-codex-* response headers: the primary and secondary windows,
// credits, plan and active limit.
func codexQuotaHeaders(h http.Header) map[string]string {
	q := headersWithPrefix("x-codex-")(h)
	delete(q, codexTurnState)
	if len(q) == 0 {
		return nil
	}
	return q
}

type openaiUsage struct {
	InputTokens        *int64 `json:"input_tokens"`
	InputTokensDetails *struct {
		CachedTokens     *int64 `json:"cached_tokens"`
		CacheWriteTokens *int64 `json:"cache_write_tokens"`
	} `json:"input_tokens_details"`
	OutputTokens        *int64 `json:"output_tokens"`
	OutputTokensDetails *struct {
		ReasoningTokens *int64 `json:"reasoning_tokens"`
	} `json:"output_tokens_details"`
}

// openaiParser reads Responses API usage. A stream reports it once, on response.completed (or
// response.incomplete or response.failed, which also end it); a JSON body carries it at the top.
//
// OpenAI's input_tokens includes the cached and cache-written tokens; the gateway's InputTokens is
// the rest, so input, cache read and cache write add up to input_tokens and are each priced once,
// as Anthropic reports them.
type openaiParser struct {
	u    Usage
	done bool
}

func (p *openaiParser) add(model string, u *openaiUsage) {
	if model != "" {
		p.u.Model = model
	}
	if u == nil {
		return
	}
	var in, cached, written int64
	if u.InputTokens != nil {
		in = *u.InputTokens
	}
	if d := u.InputTokensDetails; d != nil {
		if d.CachedTokens != nil {
			cached = *d.CachedTokens
		}
		if d.CacheWriteTokens != nil {
			written = *d.CacheWriteTokens
		}
	}
	p.u.InputTokens = max(in-cached-written, 0)
	p.u.CacheReadTokens, p.u.CacheWriteTokens = cached, written
	if u.OutputTokens != nil {
		p.u.OutputTokens = *u.OutputTokens
	}
	if d := u.OutputTokensDetails; d != nil && d.ReasoningTokens != nil {
		p.u.ReasoningTokens = *d.ReasoningTokens
	}
}

func (p *openaiParser) event(name string, data []byte) {
	var e struct {
		Type     string       `json:"type"`
		Code     string       `json:"code"`
		Error    *openaiError `json:"error"`
		Response struct {
			Model string       `json:"model"`
			Usage *openaiUsage `json:"usage"`
			Error *openaiError `json:"error"`
		} `json:"response"`
	}
	if json.Unmarshal(data, &e) != nil {
		return
	}
	if name == "" {
		name = e.Type
	}
	switch name {
	case "response.created", "response.in_progress":
		p.add(e.Response.Model, nil)
	case "response.completed", "response.incomplete", "response.failed":
		p.add(e.Response.Model, e.Response.Usage)
		p.done = true
		if name == "response.failed" {
			p.u.StreamError = e.Response.Error.kind()
		}
	case "error":
		if k := e.Error.kind(); k != "" {
			p.u.StreamError = k
		} else if e.Code != "" {
			p.u.StreamError = e.Code
		}
	}
}

// openaiError is the error a failed response or an error event carries.
type openaiError struct {
	Type string `json:"type"`
	Code string `json:"code"`
}

// kind is the error's code, else its type.
func (e *openaiError) kind() string {
	if e == nil {
		return ""
	}
	return cmp.Or(e.Code, e.Type)
}

func (p *openaiParser) json(body []byte) {
	var r struct {
		Model string       `json:"model"`
		Usage *openaiUsage `json:"usage"`
	}
	if json.Unmarshal(body, &r) == nil {
		p.add(r.Model, r.Usage)
	}
}

func (p *openaiParser) usage() Usage { return p.u }

// complete: the stream's final event has come. Nothing after it matters to the client.
func (p *openaiParser) complete() bool { return p.done }

// quotaWindow is one quota window read from a response's quota headers, as usage_readings keeps
// it: window_id, its length, the percent used and the reset (to the minute; nil unknown).
type quotaWindow struct {
	ID       string
	Seconds  int
	UsedPct  float64
	ResetsAt *time.Time
}

// quotaWindows reads provider's quota windows from a record's quota headers.
//
// Codex: x-codex-{primary,secondary}-{used-percent,window-minutes,reset-at}. A window with no
// length (Codex sends 0 minutes for an unused secondary) or no readable percent is left out.
//
// Claude: anthropic-ratelimit-unified-7d-utilization (a fraction) and -7d-reset (Unix seconds), the
// week hosts' cswap meters report. A gateway-routed host runs no cswap, so without these the week
// goes stale while the login has quota. The 5h window is left out: hosts' meters keep none for
// Claude, and one only the gateway wrote would go stale between responses and hold the login back
// (model_group_candidates' short-window check); the gateway's routing reads it from the headers.
func quotaWindows(provider string, quota map[string]string) []quotaWindow {
	if len(quota) == 0 {
		return nil
	}
	switch provider {
	case "codex":
		return codexQuotaWindows(quota)
	case "claude":
		return claudeQuotaWindows(quota)
	}
	return nil
}

func claudeQuotaWindows(quota map[string]string) []quotaWindow {
	const pre = "anthropic-ratelimit-unified-7d-"
	u, err := strconv.ParseFloat(strings.TrimSpace(quota[pre+"utilization"]), 64)
	if err != nil || u < 0 || math.IsInf(u, 0) || math.IsNaN(u) {
		return nil
	}
	// to the hundredth of a percent, so 0.29 reads 29 as hosts' meters do, not 28.999999999999996
	qw := quotaWindow{ID: "7d", Seconds: 7 * 86400, UsedPct: math.Round(u*10000) / 100}
	if sec, err := strconv.ParseInt(strings.TrimSpace(quota[pre+"reset"]), 10, 64); err == nil && sec > 0 {
		t := time.Unix(sec, 0).UTC().Round(time.Minute)
		qw.ResetsAt = &t
	}
	return []quotaWindow{qw}
}

func codexQuotaWindows(quota map[string]string) []quotaWindow {
	var out []quotaWindow
	for _, w := range []string{"primary", "secondary"} {
		pre := "x-codex-" + w + "-"
		used, err := strconv.ParseFloat(strings.TrimSpace(quota[pre+"used-percent"]), 64)
		if err != nil || used < 0 {
			continue
		}
		minutes, err := strconv.Atoi(strings.TrimSpace(quota[pre+"window-minutes"]))
		if err != nil || minutes <= 0 {
			continue
		}
		qw := quotaWindow{ID: windowID(minutes * 60), Seconds: minutes * 60, UsedPct: used}
		if sec, err := strconv.ParseInt(strings.TrimSpace(quota[pre+"reset-at"]), 10, 64); err == nil && sec > 0 {
			t := time.Unix(sec, 0).UTC().Round(time.Minute)
			qw.ResetsAt = &t
		}
		out = append(out, qw)
	}
	return out
}

// windowID names a window by its length as hosts' meters do (internal/usage): 7d, 5h, ...
func windowID(seconds int) string {
	switch {
	case seconds%86400 == 0:
		return fmt.Sprintf("%dd", seconds/86400)
	case seconds%3600 == 0:
		return fmt.Sprintf("%dh", seconds/3600)
	default:
		return fmt.Sprintf("%ds", seconds)
	}
}
