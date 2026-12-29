package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// Where a check is held to outside the bot package: requests for a session, proposals and runs handed over (bot.GateAsk).

// liveChecked has what ctx records for bot read what covers it once more, while checks are held to.
func (a *app) liveChecked(ctx context.Context, bot string) context.Context {
	if !a.cfg.BotAskChecks {
		return ctx
	}
	return workflow.WithLiveCheck(ctx, bot)
}

// proposalTurn finds whose question to check. Older host clients send only the agent.
// Inferring a turn for this check never gives the client that turn's session.
func (a *app) proposalTurn(r *http.Request, account int64, host string) (string, string, error) {
	if !a.cfg.BotAskChecks {
		return "", "", nil
	}
	turn := r.PathValue("id")
	if turn == "" {
		turn = strings.TrimSpace(r.Header.Get(workflow.BotTurnHeader))
	}
	if turn != "" {
		b, err := a.bots.TurnBot(r.Context(), account, host, turn)
		return turn, b, err
	}
	return a.bots.AgentTurn(r.Context(), account, host, r.Header.Get(workflow.AgentHeader))
}

// gateEscalation checks a run's ask that a bot's turn hands over to the owner. It answers r, as it is to go on, or
// nil once it has refused it.
func (a *app) gateEscalation(w http.ResponseWriter, r *http.Request, account int64, host string) *http.Request {
	if !a.cfg.BotAskChecks {
		return r
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxWorkflow))
	if err != nil {
		workflowMessage(w, http.StatusRequestEntityTooLarge, "the request is too long")
		return nil
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	var req struct {
		Check string `json:"check"`
	}
	ref := strings.ToLower(strings.TrimSpace(r.PathValue("run")))
	// a Decoder, as the route itself reads the first value of the body and no more (decodeWorkflowJSON)
	if json.NewDecoder(bytes.NewReader(body)).Decode(&req) != nil || !runPrefixRe.MatchString(ref) {
		return r // refused as it is without checks
	}
	run, err := a.resolveRunRef(r.Context(), account, ref)
	switch {
	case errors.Is(err, errNoRunMatch), errors.Is(err, errAmbiguousRunRef):
		return r
	case err != nil:
		workflowResult(w, "", err)
		return nil
	}
	state, err := a.bots.GateAsk(r.Context(), account, host, r.PathValue("id"), bot.AskGate{Check: req.Check, Run: run})
	if err != nil {
		botAnswer(w, err)
		return nil
	}
	if state != "" {
		r = r.WithContext(workflow.WithCheckedAsk(r.Context(), state))
	}
	return r
}
