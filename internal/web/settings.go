package web

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/devbox"
)

// Settings (/settings) is the account's own choices over the server's: its burst devbox spend
// limits, with this month's spend and who changed what, and a link to PDW settings. settings.js
// saves a limit through PUT /api/devbox/spend-limits/{limit}, which only the owner's browser may.

//go:embed settings.html
var settingsHTML string

//go:embed dist/settings.js
var settingsJS []byte

var (
	settingsTmpl = template.Must(template.New("settings").Funcs(localFuncs).
			Funcs(template.FuncMap{"usd": usdText}).Parse(settingsHTML + layoutHTML))
	settingsScript = asset("settings.js", "text/javascript; charset=utf-8", settingsJS)
)

func (a *app) settingsRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /settings", a.page(a.settingsPage))
	mux.HandleFunc("GET /settings.js", settingsScript)
}

func usdText(v float64) string { return fmt.Sprintf("$%.2f", v) }

// limitForm is one spend limit as the page shows it.
type limitForm struct {
	Name          string // devbox.LimitName, in the route
	Title, Help   string
	InForce       float64
	Saved         *float64
	Server        float64
	Spent         *float64 // this month's spend, beside the monthly limit
	SpentPct      int      // of InForce, at most 100
	SpentLevelCSS string
}

// Input is the saved limit as the form's field holds it: empty when the server's applies.
func (f limitForm) Input() string {
	if f.Saved == nil {
		return ""
	}
	return fmt.Sprintf("%.2f", *f.Saved)
}

type limitChange struct {
	Limit    string
	Old, New *float64
	Server   float64
	By       string
	At       time.Time
}

// Was and Now are the limits in force before and after the change.
func (c limitChange) Was() string { return changedLimit(c.Old, c.Server) }
func (c limitChange) Now() string { return changedLimit(c.New, c.Server) }

func changedLimit(saved *float64, server float64) string {
	if saved == nil {
		return usdText(server) + " (the server's)"
	}
	return usdText(*saved)
}

func (a *app) settingsPage(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		data := struct {
			Configured, Reached bool
			Spent, Monthly      float64
			Limits              []limitForm
			Changes             []limitChange
		}{Configured: a.devboxRec != nil}
		if a.devboxRec != nil {
			limits, err := a.devboxRec.SpendLimits(r.Context(), v.acct.ID)
			if err == nil {
				data.Spent, err = a.devboxRec.MonthlySpend(r.Context(), v.acct.ID, a.cfg.Now())
			}
			if err == nil {
				data.Changes, err = spendLimitChanges(r, v)
			}
			if err != nil {
				log.Printf("settings page: %v", err)
				http.Error(w, "could not read the settings", http.StatusInternalServerError)
				return
			}
			data.Monthly, data.Reached = limits.MonthlyUSD, data.Spent >= limits.MonthlyUSD
			level := "ok"
			if data.Spent >= limits.MonthlyUSD*0.8 {
				level = "full"
			} else if data.Spent >= limits.MonthlyUSD*0.5 {
				level = "near"
			}
			boxHelp := "What one devbox may cost before it is torn down. It never gets more than the monthly limit."
			if limits.SavedBoxUSD == nil {
				boxHelp = "What one devbox may cost before it is torn down. Asking for a dearer devbox in Hosts goes over the server's value, never over a limit you save."
			}
			data.Limits = []limitForm{
				{Name: string(devbox.LimitMonthly), Title: "Monthly limit", Help: "What all your devboxes may cost in a calendar month (UTC).",
					InForce: limits.MonthlyUSD, Saved: limits.SavedMonthlyUSD, Server: limits.ServerMonthlyUSD,
					Spent: &data.Spent, SpentPct: int(min(100*data.Spent/limits.MonthlyUSD, 100)), SpentLevelCSS: level},
				{Name: string(devbox.LimitBox), Title: "Limit per devbox", Help: boxHelp,
					InForce: limits.BoxUSD, Saved: limits.SavedBoxUSD, Server: limits.ServerBoxUSD},
			}
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		// No other page may frame this one and trick a click on Save.
		w.Header().Set("Content-Security-Policy", "frame-ancestors 'none'")
		w.Header().Set("X-Frame-Options", "DENY")
		if err := settingsTmpl.ExecuteTemplate(w, "settings", data); err != nil {
			log.Printf("settings page: %v", err)
		}
	}
}

// spendLimitChanges is the account's 20 newest spend limit changes, newest first.
func spendLimitChanges(r *http.Request, v viewer) ([]limitChange, error) {
	rows, err := v.pool.Query(r.Context(), `SELECT CASE limit_name WHEN 'monthly' THEN 'Monthly limit' ELSE 'Limit per devbox' END,
			old_usd, new_usd, server_usd, changed_by, changed_at
		FROM devbox_spend_limit_changes ORDER BY id DESC LIMIT 20`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (limitChange, error) {
		var c limitChange
		return c, row.Scan(&c.Limit, &c.Old, &c.New, &c.Server, &c.By, &c.At)
	})
}

// devboxSpendLimitSave is PUT /api/devbox/spend-limits/{monthly|box} {"usd": 25 or null, "confirm"?}:
// it saves the limit (null: the server's again) and answers with the limits now in force. A large
// raise without confirm is 409 with confirmNeeded, and saves nothing.
func (a *app) devboxSpendLimitSave(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if a.devboxRec == nil {
			http.Error(w, "devbox autoscaling is not configured on this server", http.StatusServiceUnavailable)
			return
		}
		var req saveDevboxSpendLimitRequest
		if !decode(w, r, &req) {
			return
		}
		// A missing usd must not clear the limit: only an explicit null does.
		var usd *float64
		if len(req.USD) == 0 || json.Unmarshal(req.USD, &usd) != nil {
			http.Error(w, `send "usd" as a number of dollars, or null for the server's value`, http.StatusBadRequest)
			return
		}
		limits, err := a.devboxRec.SaveSpendLimit(r.Context(), v.acct.ID, v.acct.Username, devbox.LimitName(r.PathValue("limit")), usd, req.Confirm)
		if raise := (*devbox.LargeRaiseError)(nil); errors.As(err, &raise) {
			writeJSONStatus(w, http.StatusConflict, devboxLargeRaise{Error: raise.Error(), ConfirmNeeded: true, FromUSD: raise.FromUSD, ToUSD: raise.ToUSD})
			return
		}
		if err != nil {
			devboxHTTPError(w, err)
			return
		}
		writeJSON(w, limits)
	}
}
