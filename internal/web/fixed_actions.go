package web

import (
	"errors"
	"net/http"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// Fixed actions (docs/workflows.md#fixed-actions; workflow/fixed_action.go): a bot asks for one in its turn, the
// run's host asks to act once, and the owner says which bot maintains which shared skill.

func (a *app) fixedActionRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/bot-turns/{id}/workflows/{workflow}/actions", a.hostWrite(a.botTurnBound(func(acct accounts.Account, host string) http.HandlerFunc {
		return a.actAsBot(acct, host, "workflow", a.startFixedAction)
	})))
	mux.HandleFunc("POST /api/fixed-actions/{run}/grant", a.hostWrite(a.grantFixedAction))
	mux.HandleFunc("POST /api/bots/{id}/maintains", a.botCaller(bot.ActionBotUpdate, a.setSkillMaintainer))
}

// startFixedAction: POST /api/bot-turns/{id}/workflows/{workflow}/actions {"kind", "reason", "ci", "skill" or "production"}:
// 201 {"runId", "replayed": false, "status", "runURL", "message"} at once, or 200 with the run the same request
// already has.
func (a *app) startFixedAction(t workflow.AgentToken) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req workflow.FixedActionRequest
		if !decodeWorkflowJSON(w, r, &req) {
			return
		}
		out, err := a.wf.StartFixedAction(r.Context(), t, r.PathValue("id"), req, r.Header.Get(workflow.AgentHeader))
		if !agentTokenAnswer(w, err, "no such workflow in this account") {
			return
		}
		code := http.StatusCreated
		msg := "Started run " + out.RunID + ", with no agent. Nothing was sent yet: its host checks first, then acts once. " +
			"You are woken with what came of it: end your turn, and never poll it or do it yourself meanwhile."
		if out.Replayed {
			code = http.StatusOK
			msg = "Run " + out.RunID + " (" + out.Status + ") already has this request: nothing new was started. Read it in workflow_fixed_actions."
		}
		writeJSONStatus(w, code, map[string]any{"runId": out.RunID, "replayed": out.Replayed, "status": out.Status,
			"runURL": requestOrigin(a.cfg, r) + "/workflow-runs/" + out.RunID, "message": msg})
	}
}

// grantFixedAction: POST /api/fixed-actions/{run}/grant {"command"} with the key of the run's host: 200
// {"granted": true} once for a run, ever; {"granted": false, "given"?, "why"} otherwise.
func (a *app) grantFixedAction(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Command string `json:"command"`
		}
		if !decodeWorkflowJSON(w, r, &req) {
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		grant, err := a.wf.GrantFixedAction(r.Context(), acct.ID, host, r.PathValue("run"), req.Command)
		if errors.Is(err, workflow.ErrNotFound) {
			http.NotFound(w, r)
			return
		}
		if err != nil {
			workflowResult(w, "", err)
			return
		}
		writeJSON(w, grant)
	}
}

// setSkillMaintainer: POST /api/bots/{id}/maintains {"skill", "maintains"}: 200 {"message"}. Whether the bot may edit that shared
// skill with a fixed action.
func (a *app) setSkillMaintainer(account int64, actor bot.Actor) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Skill     string `json:"skill"`
			Maintains bool   `json:"maintains"`
		}
		if !decodeBot(w, r, &req) {
			return
		}
		if err := a.bots.SetSkillMaintainer(r.Context(), account, actor, r.PathValue("id"), req.Skill, req.Maintains); err != nil {
			botAnswer(w, err)
			return
		}
		how := " may edit "
		if !req.Maintains {
			how = " may not edit "
		}
		botJSON(w, http.StatusOK, map[string]string{"message": "Bot " + r.PathValue("id") + how + "the shared skill " + req.Skill + " with a fixed action."})
	}
}
