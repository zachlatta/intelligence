package web

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/devbox"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// Settings (/settings) is the account's own choices over the server's: its burst devbox spend
// limits and how many devboxes may be active at once, with this month's spend, how many are active
// and who changed what, whether V1 gates need verdicts, and a link to PDW settings. settings.js saves
// through PUT /api/devbox/spend-limits/{limit}, PUT /api/devbox/max-active and PUT /api/gate-reviews,
// which only the owner's browser may.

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
	mux.HandleFunc("PUT /api/gate-reviews", a.browserWrite(a.saveGateReviews))
}

func usdText(v float64) string { return fmt.Sprintf("$%.2f", v) }

// limitForm is one devbox limit as the page shows it, its values written out in its own unit.
type limitForm struct {
	Name         string // devbox.LimitName, in the route, or active
	Title, Help  string
	Field, Mode  string // the input's name (the request's field) and inputmode
	Unit         string // what to type
	InForce      string
	Saved        bool
	Server       string
	Input        string // the saved limit as the field holds it: empty when the server's applies
	Placeholder  string
	Used         string // how much of it is used now, if the page says so
	UsedPct      int    // at most 100
	UsedLevelCSS string
}

func usdForm(name devbox.LimitName, title, help string, inForce float64, saved *float64, server float64) limitForm {
	f := limitForm{Name: string(name), Title: title, Help: help, Field: "usd", Mode: "decimal", Unit: "dollars",
		InForce: usdText(inForce), Saved: saved != nil, Server: usdText(server), Placeholder: fmt.Sprintf("%.2f", server)}
	if saved != nil {
		f.Input = fmt.Sprintf("%.2f", *saved)
	}
	return f
}

type limitChange struct {
	Limit, Unit string
	Old, New    *float64
	Server      float64
	By          string
	At          time.Time
}

// Was and Now are the limits in force before and after the change.
func (c limitChange) Was() string { return c.text(c.Old) }
func (c limitChange) Now() string { return c.text(c.New) }

func (c limitChange) text(saved *float64) string {
	show := usdText
	if c.Unit == "count" {
		show = func(v float64) string { return strconv.Itoa(int(v)) }
	}
	if saved == nil {
		return show(c.Server) + " (the server's)"
	}
	return show(*saved)
}

func (a *app) settingsPage(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		data := struct {
			Configured, Reached bool
			Spent, Monthly      float64
			Limits              []limitForm
			Changes             []limitChange
			GateReviews         bool
		}{Configured: a.devboxRec != nil}
		var err error
		if data.GateReviews, err = workflow.GateReviewsEnforced(r.Context(), v.pool, v.acct.ID); err != nil {
			log.Printf("settings page: %v", err)
			http.Error(w, "could not read the settings", http.StatusInternalServerError)
			return
		}
		if a.devboxRec != nil {
			var active int
			limits, err := a.devboxRec.SpendLimits(r.Context(), v.acct.ID)
			if err == nil {
				data.Spent, err = a.devboxRec.MonthlySpend(r.Context(), v.acct.ID, a.cfg.Now())
			}
			if err == nil {
				active, err = a.devboxRec.ActiveBoxes(r.Context(), v.acct.ID)
			}
			if err == nil {
				data.Changes, err = devboxLimitChanges(r, v)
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
			monthly := usdForm(devbox.LimitMonthly, "Monthly limit", "What all your devboxes may cost in a calendar month (UTC).",
				limits.MonthlyUSD, limits.SavedMonthlyUSD, limits.ServerMonthlyUSD)
			monthly.Used, monthly.UsedPct, monthly.UsedLevelCSS = fmt.Sprintf("This month: %s spent of %s", usdText(data.Spent), usdText(limits.MonthlyUSD)),
				int(min(100*data.Spent/limits.MonthlyUSD, 100)), level
			box := usdForm(devbox.LimitBox, "Limit per devbox", boxHelp, limits.BoxUSD, limits.SavedBoxUSD, limits.ServerBoxUSD)
			server := strconv.Itoa(limits.ServerMaxActive)
			atOnce := limitForm{Name: "active", Title: "Max devboxes at once", Help: "How many devboxes may run at the same time, those being set up included. However many this allows, none starts once the monthly limit is reached, and each keeps to the limit per devbox.",
				Field: "count", Mode: "numeric", Unit: fmt.Sprintf("a whole number, 1 to %d", devbox.MaxMaxActive),
				InForce: strconv.Itoa(limits.MaxActive), Saved: limits.SavedMaxActive != nil, Server: server, Placeholder: server}
			if limits.SavedMaxActive != nil {
				atOnce.Input = strconv.Itoa(*limits.SavedMaxActive)
			}
			// All of them in use is no warning, unlike money spent.
			atOnce.Used, atOnce.UsedPct, atOnce.UsedLevelCSS = fmt.Sprintf("Now: %d of %d", active, limits.MaxActive), min(100*active/limits.MaxActive, 100), "ok"
			data.Limits = []limitForm{monthly, box, atOnce}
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

// devboxLimitChanges is the account's 20 newest changes of a devbox limit, newest first.
func devboxLimitChanges(r *http.Request, v viewer) ([]limitChange, error) {
	rows, err := v.pool.Query(r.Context(), `SELECT CASE limit_name WHEN 'monthly' THEN 'Monthly limit' WHEN 'active' THEN 'Max devboxes at once' ELSE 'Limit per devbox' END,
			unit, old_value, new_value, server_value, changed_by, changed_at
		FROM devbox_spend_limit_history ORDER BY changed_at DESC LIMIT 20`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (limitChange, error) {
		var c limitChange
		return c, row.Scan(&c.Limit, &c.Unit, &c.Old, &c.New, &c.Server, &c.By, &c.At)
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

// devboxMaxActiveSave is PUT /api/devbox/max-active {"count": 3 or null, "confirm"?}: it saves how
// many devboxes may be active at once, as devboxSpendLimitSave does a limit in dollars.
func (a *app) devboxMaxActiveSave(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if a.devboxRec == nil {
			http.Error(w, "devbox autoscaling is not configured on this server", http.StatusServiceUnavailable)
			return
		}
		var req saveDevboxMaxActiveRequest
		if !decode(w, r, &req) {
			return
		}
		// A missing count must not clear it: only an explicit null does.
		var count *int
		if len(req.Count) == 0 || json.Unmarshal(req.Count, &count) != nil {
			http.Error(w, `send "count" as a whole number of devboxes, or null for the server's value`, http.StatusBadRequest)
			return
		}
		limits, err := a.devboxRec.SaveMaxActive(r.Context(), v.acct.ID, v.acct.Username, count, req.Confirm)
		if raise := (*devbox.LargeActiveRaiseError)(nil); errors.As(err, &raise) {
			writeJSONStatus(w, http.StatusConflict, devboxLargeActiveRaise{Error: raise.Error(), ConfirmNeeded: true, From: raise.From, To: raise.To})
			return
		}
		if err != nil {
			devboxHTTPError(w, err)
			return
		}
		writeJSON(w, limits)
	}
}
