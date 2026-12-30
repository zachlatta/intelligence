package app

import (
	"net/http"
	"testing"

	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/web/webtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// StartedBotTurn creates a bot, posts an initial message, and starts its first turn on host-1.
func StartedBotTurn(t *testing.T, h http.Handler, slug string) (bot.Bot, string) {
	t.Helper()
	ts := h.(*Server)
	rec := webtest.Call(t, h, http.MethodPost, "/api/bots", `{"slug":"`+slug+`","name":"Example Manager","provider":"claude","model":"m","bgProvider":"claude","bgModel":"m"}`, webtest.SameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create bot = %d %s", rec.Code, rec.Body)
	}
	var b bot.Bot
	webtest.Decode(t, rec.Body.Bytes(), &b)
	rec = webtest.Call(t, h, http.MethodPost, "/api/bots/"+slug+"/messages", `{"text":"Look after the runs."}`, webtest.SameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("message = %d %s", rec.Code, rec.Body)
	}
	var msg bot.Message
	webtest.Decode(t, rec.Body.Bytes(), &msg)
	if _, err := ts.App.Bots().StartTurn(t.Context(), ts.Account.ID, msg.TurnID, "host-1", "agent-1"); err != nil {
		t.Fatal(err)
	}
	return b, msg.TurnID
}

// ScopedBotToken inserts an approved agent approval token scoped to scope/value and returns its secret.
func ScopedBotToken(t *testing.T, h http.Handler, account int64, scope, value string, actions ...string) string {
	t.Helper()
	return webtest.ScopedBotToken(t, h.(*Server).DB, account, scope, value, actions...)
}

// BotToken inserts an approved agent approval token for all scopes and returns its secret.
func BotToken(t *testing.T, h http.Handler, account int64, actions ...string) string {
	t.Helper()
	return webtest.BotToken(t, h.(*Server).DB, account, actions...)
}

// WithTurnKey stamps BotTurnHeader and BotTurnKeyHeader for turn onto hdr.
func WithTurnKey(ts *Server, hdr map[string]string, turn string) map[string]string {
	hdr[workflow.BotTurnHeader], hdr[workflow.BotTurnKeyHeader] = turn, ts.App.BotTurnKey(turn)
	return hdr
}

// ProposalIs returns the effective_status of proposal id.
func (s *Server) ProposalIs(t *testing.T, id string) string {
	t.Helper()
	return webtest.ProposalStatus(t, s.DB, id)
}
