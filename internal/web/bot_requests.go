package web

import (
	"net/http"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/bot"
)

func (a *app) botTurnRequest(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in bot.RequestDecision
		if !decodeBot(w, r, &in) {
			return
		}
		already, err := a.bots.DecideRequest(r.Context(), acct.ID, host, r.PathValue("id"), in)
		if err != nil {
			botAnswer(w, err)
			return
		}
		a.botEngine.Kick()
		botJSON(w, http.StatusOK, struct {
			ID      int64 `json:"id"`
			Already bool  `json:"already,omitempty"`
		}{in.ID, already})
	}
}

func (a *app) dismissBotRequest(account int64, _ bot.Actor) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			ID   int64 `json:"id"`
			Seen bool  `json:"seen"`
		}
		if !decodeBot(w, r, &in) {
			return
		}
		dismiss := a.bots.DismissRequest
		if in.Seen {
			dismiss = a.bots.SeeRequestDrop
		}
		if err := dismiss(r.Context(), account, r.PathValue("id"), in.ID); err != nil {
			botAnswer(w, err)
			return
		}
		a.botEngine.Kick()
		w.WriteHeader(http.StatusNoContent)
	}
}
