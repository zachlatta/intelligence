package web

import (
	_ "embed"
	"errors"
	"html/template"
	"log"
	"net/http"

	"github.com/zachlatta/intelligence/internal/secretbroker"
)

// PDW settings (README "Secret broker", Standing read-only PDW): the account's owner turns
// standing read-only PDW for every V2 workflow on or off. The page reads pdw_standing_read and
// secret_policy_events through /api/sql (pdw_settings.js); its changes go through the two signed-in
// browser routes below. Each V2 workflow's PDW panel links here.

//go:embed pdw_settings.html
var pdwSettingsHTML string

//go:embed dist/pdw_settings.js
var pdwSettingsJS []byte

var (
	pdwSettingsTmpl   = template.Must(template.New("pdw-settings").Funcs(localFuncs).Parse(pdwSettingsHTML + layoutHTML))
	pdwSettingsScript = asset("pdw_settings.js", "text/javascript; charset=utf-8", pdwSettingsJS)
)

func (a *app) pdwSettingsRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /settings/pdw", a.page(func(v viewer) http.HandlerFunc { return pdwSettingsPage }))
	mux.HandleFunc("GET /pdw_settings.js", pdwSettingsScript)
	mux.HandleFunc("POST /api/pdw/standing-read", a.write(a.enableStandingPDWRead))
	mux.HandleFunc("DELETE /api/pdw/standing-read", a.write(a.revokeStandingPDWRead))
}

func pdwSettingsPage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if err := pdwSettingsTmpl.ExecuteTemplate(w, "pdw-settings", nil); err != nil {
		log.Printf("pdw settings page: %v", err)
	}
}

// standingPDWError answers a refusal as JSON {"error"}: 409 with "setup_needed" when the account
// has no PDW catalog entry, with "stale" when the policy changed since the owner reviewed it, and
// for an unsafe or ambiguous decision; 400 for a malformed one; 404 when there is nothing to revoke.
func standingPDWError(w http.ResponseWriter, err error) {
	var bad *secretbroker.InputError
	var refused *secretbroker.RefusedError
	switch {
	case errors.Is(err, secretbroker.ErrSetupNeeded):
		writeJSONStatus(w, http.StatusConflict, map[string]any{"error": "PDW is not set up for this account yet: grant a V2 workflow PDW access from its page first", "setup_needed": true})
	case errors.Is(err, secretbroker.ErrStale):
		writeJSONStatus(w, http.StatusConflict, map[string]any{"error": err.Error(), "stale": true})
	case errors.Is(err, secretbroker.ErrConflict):
		apiError(w, http.StatusConflict, "standing read-only PDW is on already")
	case errors.As(err, &refused):
		apiError(w, http.StatusConflict, err.Error())
	case errors.As(err, &bad), errors.Is(err, secretbroker.ErrBadRequest):
		apiError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, secretbroker.ErrNotFound):
		apiError(w, http.StatusNotFound, "standing read-only PDW is not on")
	default:
		log.Printf("standing PDW read: %v", err)
		apiError(w, http.StatusInternalServerError, "internal error")
	}
}

// enableStandingPDWRead is POST /api/pdw/standing-read {"confirm", "review_token",
// "transition_grant_ids"} → 200 with the account's pdw_standing_read row.
func (a *app) enableStandingPDWRead(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var c secretbroker.StandingPDWReadChoice
		if !decodeSecretBroker(w, r, &c) {
			return
		}
		out, err := a.secretAdmin.EnableStandingPDWRead(r.Context(), v.acct.ID, v.acct.Username, c)
		if err != nil {
			standingPDWError(w, err)
			return
		}
		writeJSONStatus(w, http.StatusOK, out)
	}
}

// revokeStandingPDWRead is DELETE /api/pdw/standing-read {"grant_id"} → 200 with the account's
// pdw_standing_read row; the workflow grants it superseded are restored. grant_id is the standing
// grant the owner reviewed: another one is 409 stale.
func (a *app) revokeStandingPDWRead(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in secretbroker.StandingPDWReadRevoke
		if !decodeSecretBroker(w, r, &in) {
			return
		}
		out, err := a.secretAdmin.RevokeStandingPDWRead(r.Context(), v.acct.ID, v.acct.Username, in.GrantID)
		if err != nil {
			standingPDWError(w, err)
			return
		}
		writeJSONStatus(w, http.StatusOK, out)
	}
}
