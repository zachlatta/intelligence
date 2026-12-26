package web

import (
	"net/http"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/needshistory"
)

type needsShownRequest struct {
	Cards []needshistory.Card `json:"cards"`
}

func (a *app) needsShown(account int64, _ bot.Actor) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req needsShownRequest
		r.Body = http.MaxBytesReader(w, r.Body, 16384)
		if !decodeBot(w, r, &req) {
			return
		}
		if len(req.Cards) == 0 || len(req.Cards) > 100 {
			workflowMessage(w, 400, "expected 1 to 100 cards")
			return
		}
		for _, c := range req.Cards {
			var id pgtype.UUID
			if id.Scan(c.ID) != nil || c.Revision < 0 {
				workflowMessage(w, 400, "invalid card")
				return
			}
			switch c.Kind {
			case "proposal", "decision", "goal", "run", "failed", "permission":
			default:
				workflowMessage(w, 400, "unknown card")
				return
			}
		}
		if err := needshistory.Shown(r.Context(), a.bots.DB, account, req.Cards); err != nil {
			botAnswer(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}
