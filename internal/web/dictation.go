package web

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Dictation in the chat box: the browser streams the microphone to AssemblyAI's streaming
// speech-to-text and writes what comes back into the box. The browser never holds the server's
// key: POST /api/dictation/token mints a short-lived token for one streaming session with it.
// Nothing is stored, so the route has no state to read back through SQL.

// dictationModel is AssemblyAI's latest voice-agent streaming model ($0.45/hr, same as
// universal-3-6-pro). dictationFallbackModel is used if the primary model or manual mode is
// rejected on connect.
const (
	dictationModel         = "assemblyai-stt-3-7-realtime-agent"
	dictationFallbackModel = "universal-3-6-pro"
	dictationMaxKeyterms   = 100
	dictationMaxTermLen    = 50
)

// dictationKeyterms is the domain vocabulary list passed via keyterms_prompt (included at no
// extra cost on assemblyai-stt-3-7-realtime-agent, up to 100 terms of <= 50 characters each).
// General prompting (`prompt`) is intentionally omitted because AssemblyAI bills it as a
// +$0.05/hr beta add-on. Host names stay out of this public list: set DICTATION_KEYTERMS
// (comma-separated) to add them and any other extra terms.
var dictationKeyterms = []string{
	"Intelligence", "Factory Task", "PDW", "Outliner", "Hack Club", "Paseo", "Muse", "HCB", "YSWS", "Hackatime", "Orchard",
	"Coolify", "Vaultwarden", "Antigravity", "agy", "Codex", "Claude", "Opus", "Sonnet",
	"Fable", "Gemini", "Superhuman", "Airtable", "Loops", "Dagster", "Sunbeam", "Tailscale",
	"worktree", "OpenWhoop", "Hetzner", "AssemblyAI", "Zach Latta", "zrl-bot",
}

const (
	assemblyAITokenURL = "https://token.assemblyai.com/v1/token"
	assemblyAIOrigin   = "wss://streaming.assemblyai.com"
	assemblyAIStream   = assemblyAIOrigin + "/v3/ws"
	dictationTokenPath = "/api/dictation/token"
	// the token must be used to open a stream within this, and the stream lasts at most maxDictation
	dictationTokenTTL = 60
	maxDictation      = 30 * time.Minute
)

func mergedDictationKeyterms(extra []string) []string {
	seen := make(map[string]bool, len(dictationKeyterms)+len(extra))
	out := make([]string, 0, len(dictationKeyterms)+len(extra))
	add := func(list []string) {
		for _, raw := range list {
			if len(out) >= dictationMaxKeyterms {
				return
			}
			term := strings.TrimSpace(raw)
			if term == "" || len(term) > dictationMaxTermLen || seen[term] {
				continue
			}
			seen[term] = true
			out = append(out, term)
		}
	}
	add(dictationKeyterms)
	add(extra)
	return out
}

func dictationStreamURL(model, mode, maxTurnSilence string, extraKeyterms []string) string {
	q := url.Values{
		"speech_model":   {model},
		"encoding":       {"pcm_s16le"},
		"mode":           {mode},
		"language_codes": {`["en"]`},
	}
	if maxTurnSilence != "" {
		q.Set("max_turn_silence", maxTurnSilence)
	}
	if terms := mergedDictationKeyterms(extraKeyterms); len(terms) > 0 {
		encoded, _ := json.Marshal(terms)
		q.Set("keyterms_prompt", string(encoded))
	}
	return assemblyAIStream + "?" + q.Encode()
}

// dictationURL is the primary stream to open with the token; the browser adds the token and its
// own sample rate. Manual mode keeps one turn per dictation until ForceEndpoint on stop while
// continuing to stream live partials.
func dictationURL(extraKeyterms []string) string {
	return dictationStreamURL(dictationModel, "manual", "10000", extraKeyterms)
}

// dictationFallbackURL is used by the browser if the primary model or manual mode is rejected on
// connect. universal-3-6-pro rejects mode=manual with close code 3006, so fallback uses max_accuracy.
func dictationFallbackURL(extraKeyterms []string) string {
	return dictationStreamURL(dictationFallbackModel, "max_accuracy", "", extraKeyterms)
}

func dictationToken(cfg Config) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if cfg.AssemblyAIKey == "" {
			http.Error(w, "dictation is off: the server has no ASSEMBLYAI_API_KEY", http.StatusServiceUnavailable)
			return
		}
		body, _ := json.Marshal(map[string]any{"product": "streaming", "expires_in_seconds": dictationTokenTTL,
			"max_session_duration_seconds": int(maxDictation / time.Second)})
		req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, cfg.AssemblyAITokenURL, bytes.NewReader(body))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		req.Header.Set("Authorization", cfg.AssemblyAIKey)
		req.Header.Set("Content-Type", "application/json")
		client := &http.Client{Timeout: 10 * time.Second}
		res, err := client.Do(req)
		if err != nil {
			http.Error(w, "AssemblyAI: "+err.Error(), http.StatusBadGateway)
			return
		}
		defer res.Body.Close()
		raw, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
		var got struct {
			Token string `json:"token"`
			Error string `json:"error"`
		}
		_ = json.Unmarshal(raw, &got)
		if res.StatusCode != http.StatusOK || got.Token == "" {
			reason := got.Error
			if reason == "" {
				reason = strings.TrimSpace(string(raw))
			}
			http.Error(w, fmt.Sprintf("AssemblyAI refused a token (%d): %s", res.StatusCode, reason), http.StatusBadGateway)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, map[string]any{
			"token":       got.Token,
			"url":         dictationURL(cfg.DictationKeyterms),
			"fallbackUrl": dictationFallbackURL(cfg.DictationKeyterms),
			"expiresIn":   dictationTokenTTL,
		})
	}
}

// dictationPath is where the chat box gets its tokens, or "" when dictation is off.
func dictationPath(cfg Config) string {
	if cfg.AssemblyAIKey == "" {
		return ""
	}
	return dictationTokenPath
}
