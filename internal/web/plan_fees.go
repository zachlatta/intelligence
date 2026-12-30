package web

import (
	"context"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/zachlatta/intelligence/internal/audit"
)

type subscription struct {
	Provider, Login, Monthly, Currency, Renewal string
}

func (v viewer) subscriptions(ctx context.Context) ([]subscription, error) {
	rows, err := v.pool.Query(ctx, `SELECT s.provider,s.login,coalesce(f.monthly::text,''),coalesce(f.currency,'USD'),coalesce(f.renewal::text,'')
 FROM plan_subscriptions s LEFT JOIN plan_fees f USING(provider,login)
 ORDER BY s.provider,s.login`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[subscription])
}

var (
	monthlyFormat  = regexp.MustCompile(`^[0-9]{1,9}(\.[0-9]{1,2})?$`)
	currencyFormat = regexp.MustCompile(`^[A-Z]{3}$`)
)

// savePlanFees: PUT /api/usage/fees saves the monthly fee, currency and renewal date of
// each listed subscription, all or none.
func (a *app) savePlanFees(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Fees []struct {
				Provider string  `json:"provider"`
				Login    string  `json:"login"`
				Monthly  *string `json:"monthly"`
				Currency *string `json:"currency"`
				Renewal  *string `json:"renewal"`
			} `json:"fees"`
		}
		if !decodeJSON(w, r, &req) {
			return
		}
		ctx := r.Context()
		// Validate identities through the same RLS-bound view used to render the form.
		list, err := v.subscriptions(ctx)
		if err != nil {
			http.Error(w, "Subscriptions unavailable", http.StatusInternalServerError)
			return
		}
		available := map[[2]string]bool{}
		for _, s := range list {
			available[[2]string{s.Provider, s.Login}] = true
		}
		if len(req.Fees) == 0 {
			http.Error(w, "No fees supplied", http.StatusBadRequest)
			return
		}
		for _, f := range req.Fees {
			key := [2]string{f.Provider, f.Login}
			if ok, found := available[key]; !found {
				http.Error(w, "Unknown subscription", http.StatusNotFound)
				return
			} else if !ok {
				http.Error(w, "Duplicate subscription", http.StatusBadRequest)
				return
			}
			available[key] = false
			if f.Monthly == nil || f.Currency == nil || f.Renewal == nil ||
				(*f.Monthly != "" && !monthlyFormat.MatchString(*f.Monthly)) || !currencyFormat.MatchString(strings.ToUpper(*f.Currency)) {
				http.Error(w, "Check the monthly amount and currency", http.StatusBadRequest)
				return
			}
			if *f.Renewal != "" {
				if d, err := time.Parse(time.DateOnly, *f.Renewal); err != nil || d.Year() == 0 {
					http.Error(w, "Invalid renewal date", http.StatusBadRequest)
					return
				}
			}
		}
		err = pgx.BeginFunc(ctx, a.cfg.DB, func(tx pgx.Tx) error {
			for _, f := range req.Fees {
				_, err := tx.Exec(ctx, `INSERT INTO plan_fees(account_id,provider,login,monthly,currency,renewal)
 VALUES ($1,$2,$3,nullif($4,'')::numeric,$5,nullif($6,'')::date)
 ON CONFLICT(account_id,provider,login) DO UPDATE SET monthly=excluded.monthly,
 currency=excluded.currency,renewal=excluded.renewal,updated_at=now()`, v.acct.ID, f.Provider, f.Login, *f.Monthly, strings.ToUpper(*f.Currency), *f.Renewal)
				if err != nil {
					return err
				}
			}
			return audit.RecordTx(ctx, tx, audit.Entry{
				CreatedAt:  a.cfg.Now(),
				AccountID:  audit.AccountID(v.acct.ID),
				Action:     "plan_fees.save",
				ObjectType: "plan_fees",
				Summary:    map[string]any{"logins": len(req.Fees)},
			})
		})
		if err != nil {
			http.Error(w, "Could not save fees", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}
