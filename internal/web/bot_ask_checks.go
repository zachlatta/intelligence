package web

import (
	"net/http"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/bot"
)

// The check before a bot asks the owner (README, Bots: Check before asking; bot/ask_check.go).

// botTurnCheck: POST /api/bot-turns/{id}/checks (bot.CheckRequest): 201 the bot.AskCheck: how each thing stands now,
// whether the owner is needed, and the id that the question goes with.
func (a *app) botTurnCheck(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req bot.CheckRequest
		if !decodeBot(w, r, &req) {
			return
		}
		c, err := a.bots.CheckAsk(r.Context(), acct.ID, host, r.PathValue("id"), req)
		if err != nil {
			botAnswer(w, err)
			return
		}
		botJSON(w, http.StatusCreated, c)
	}
}
