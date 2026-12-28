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

// gateProposal checks a proposal that a bot's running turn files with its host's key. One whose agent is no bot's
// turn is not a bot's question, and goes as it is.
func (a *app) gateProposal(ctx context.Context, account int64, host, agent string, req workflow.ProposalRequest) (context.Context, error) {
	if !a.cfg.BotAskChecks {
		return ctx, nil
	}
	turn, b, err := a.bots.AgentTurn(ctx, account, host, agent)
	if err != nil || turn == "" {
		return ctx, err
	}
	if _, err := a.bots.GateAsk(ctx, account, host, turn, bot.AskGate{Check: req.Check, Filing: &req}); err != nil {
		return ctx, err
	}
	return a.liveChecked(ctx, b), nil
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
