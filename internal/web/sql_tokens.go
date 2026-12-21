package web

import (
	"errors"
	"net/http"
	"time"

	"github.com/zachlatta/intelligence/internal/accounts"
)

// createSQLToken is POST /api/sql-tokens {"name", "ttl_days"} (signed-in browser session only):
// mints a narrow read-only SQL token (isql_) accepted only on /api/sql.
func (a *app) createSQLToken(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Name    string `json:"name"`
			TTLDays int    `json:"ttl_days"`
		}
		if !decodeJSON(w, r, &in) {
			return
		}
		if in.TTLDays < 0 || in.TTLDays > 3650 {
			workflowMessage(w, http.StatusBadRequest, "ttl_days must be between 1 and 3650")
			return
		}
		var ttl time.Duration
		if in.TTLDays > 0 {
			ttl = time.Duration(in.TTLDays) * 24 * time.Hour
		}
		tok, err := a.store.CreateSQLReadToken(r.Context(), v.acct, in.Name, ttl)
		if err != nil {
			var bad *accounts.BadInputError
			if errors.As(err, &bad) {
				workflowMessage(w, http.StatusBadRequest, bad.Error())
				return
			}
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSONStatus(w, http.StatusCreated, tok)
	}
}

// revokeSQLToken is POST /api/sql-tokens/{id}/revoke (signed-in browser session only): ends one
// of the account's live read-only SQL tokens at once.
func (a *app) revokeSQLToken(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		ok, err := a.store.RevokeSQLReadToken(r.Context(), v.acct, id)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if !ok {
			workflowMessage(w, http.StatusNotFound, "no live read-only SQL token with that id")
			return
		}
		writeJSON(w, map[string]any{"id": id, "revoked": true})
	}
}
