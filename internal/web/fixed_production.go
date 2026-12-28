package web

import (
	"net/http"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/workflow"
)

func (a *app) fixedProductionRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/bots/{id}/clears", a.botCaller(bot.ActionBotUpdate, a.setProductionApp))
	mux.HandleFunc("POST /api/bot-turns/{id}/production-clearances", a.hostWrite(a.botTurnBound(a.clearProduction)))
}

// setProductionApp: POST /api/bots/{id}/clears (bot.ProductionApp): 200 {"message"}. The app, and that this bot
// clears its rebuilds.
func (a *app) setProductionApp(account int64, actor bot.Actor) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var app bot.ProductionApp
		if !decodeBot(w, r, &app) {
			return
		}
		if err := a.bots.SetProductionApp(r.Context(), account, actor, r.PathValue("id"), app); err != nil {
			botAnswer(w, err)
			return
		}
		msg := "Bot " + r.PathValue("id") + " clears rebuilds of " + app.Name + "."
		if app.Remove {
			msg = "No fixed action builds " + app.Name + " again."
		}
		botJSON(w, http.StatusOK, map[string]string{"message": msg})
	}
}

// clearProduction: POST /api/bot-turns/{id}/production-clearances (workflow.ProductionClearance): 200 {"message"}.
// The turn's bot clears one rebuild for the bot that owns the release, or takes that back. It starts nothing.
func (a *app) clearProduction(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var c workflow.ProductionClearance
		if !decodeWorkflowJSON(w, r, &c) {
			return
		}
		turn, b, ok := a.sessionTurn(w, r, acct.ID, host)
		if !ok {
			return
		}
		msg, err := a.wf.ClearProduction(r.Context(), acct.ID, b.ID, turn.ID, c)
		if err != nil {
			workflowResult(w, "", err)
			return
		}
		botJSON(w, http.StatusOK, map[string]string{"message": msg})
	}
}
