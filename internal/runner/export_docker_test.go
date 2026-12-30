package runner

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// BotTurnsOnDocker is a host whose container bot turns are real containers, on fenced networks that reach model and
// nothing else, for the tests that drive it as the host client does (which this package cannot import).
type BotTurnsOnDocker struct {
	*Manager
	State       string
	server      *stubServer
	mu          sync.Mutex
	turns       *[]string
	finished    map[string]chan BotTurnFinish
	transcripts map[string]BotTranscript
}

// Turn is the id of a new turn, whose container goes when the test ends, and what the server is told of its end.
func (b *BotTurnsOnDocker) Turn(t *testing.T) (string, <-chan BotTurnFinish) {
	id, ch := randomRunID(t), make(chan BotTurnFinish, 1)
	b.mu.Lock()
	defer b.mu.Unlock()
	*b.turns = append(*b.turns, id)
	b.finished[id] = ch
	return id, ch
}

func (b *BotTurnsOnDocker) Transcript(turn string) BotTranscript {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.transcripts[turn]
}

func NewBotTurnsOnDocker(t *testing.T, model http.Handler) *BotTurnsOnDocker {
	t.Helper()
	out := &BotTurnsOnDocker{turns: new([]string), finished: map[string]chan BotTurnFinish{}, transcripts: map[string]BotTranscript{}}
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if turn, ok := strings.CutPrefix(r.URL.Path, "/api/bot-turns/"); ok && strings.HasSuffix(turn, "/transcript") {
			var snapshot BotTranscript
			if err := json.Unmarshal(b, &snapshot); err != nil {
				t.Errorf("transcript: %v", err)
			}
			out.mu.Lock()
			out.transcripts[strings.TrimSuffix(turn, "/transcript")] = snapshot
			out.mu.Unlock()
			_, _ = io.WriteString(w, "{}")
			return
		}
		if strings.Contains(r.URL.Path, "/bot-turns/") && strings.HasSuffix(r.URL.Path, "/finish") {
			var f BotTurnFinish
			if err := json.Unmarshal(b, &f); err != nil {
				t.Errorf("finish: %v: %s", err, b)
			}
			out.mu.Lock()
			ch := out.finished[strings.Split(strings.TrimSuffix(r.URL.Path, "/finish"), "/bot-turns/")[1]]
			out.mu.Unlock()
			ch <- f
		}
		r.Body = io.NopCloser(bytes.NewReader(b))
		out.server.handler(w, r)
	}))
	t.Cleanup(hs.Close)
	rig := newDockerRig(t, out.turns, func(cfg *HostConfig) {
		cfg.Server, cfg.Engine = hs.URL, Docker{}
		cfg.GatewayURL = "http://" + onDockerBridge(t, model, cfg)
	})
	out.Manager, out.State, out.server = rig.m, rig.state, rig.server
	return out
}

// Revoked are the run credentials the host has given back.
func (b *BotTurnsOnDocker) Revoked() []string { return b.server.revokedTokens() }

// RequireDocker is whether a missing Docker fails the tests that need it.
func RequireDocker() bool { return requireDocker() }

// RandomRunID is one no other test has.
func RandomRunID(t *testing.T) string { return randomRunID(t) }
