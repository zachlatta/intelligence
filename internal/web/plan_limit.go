package web

import (
	"encoding/json"
	"io"
	"net/http"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/audit"
)

// PUT /api/usage/limit sets one login's ceiling across all of its windows.
// Only an explicit JSON null resets the limit.
func (a *app) savePlanLimit(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Provider string          `json:"provider"`
			Login    string          `json:"login"`
			Limit    json.RawMessage `json:"limitPct"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxWorkflow))
		dec.DisallowUnknownFields()
		if dec.Decode(&req) != nil || dec.Decode(new(any)) != io.EOF || req.Provider == "" || req.Login == "" {
			http.Error(w, "Send a provider, login and limitPct in one JSON object", 400)
			return
		}
		var limit *int
		if json.Unmarshal(req.Limit, &limit) != nil || limit != nil && (*limit < 0 || *limit > 100) {
			http.Error(w, "limitPct must be a whole number from 0 to 100 or null to reset", 400)
			return
		}
		// Check the same account-scoped identities as the plan cards, including
		// saved logins that have never reported a reading.
		ctx := r.Context()
		var known bool
		err := v.pool.QueryRow(ctx, `SELECT EXISTS (
			SELECT FROM usage_accounts WHERE provider=$1 AND account=$2
			UNION ALL SELECT FROM broker_provider_logins WHERE provider=$1 AND login=$2
		)`, req.Provider, req.Login).Scan(&known)
		if err != nil {
			http.Error(w, "Plans unavailable", 500)
			return
		}
		if !known {
			http.Error(w, "Unknown plan", 404)
			return
		}
		err = pgx.BeginFunc(ctx, a.cfg.DB, func(tx pgx.Tx) error {
			// Set only the limit on conflict so concurrent fee edits survive.
			_, err := tx.Exec(ctx, `INSERT INTO plan_fees(account_id,provider,login,currency,limit_pct)
				VALUES ($1,$2,$3,'USD',$4)
				ON CONFLICT(account_id,provider,login) DO UPDATE SET limit_pct=excluded.limit_pct,updated_at=now()`,
				v.acct.ID, req.Provider, req.Login, limit)
			if err != nil {
				return err
			}
			return audit.RecordTx(ctx, tx, audit.Entry{
				CreatedAt:  a.cfg.Now(),
				AccountID:  audit.AccountID(v.acct.ID),
				Action:     "plan_limit.save",
				ObjectType: "plan",
				ObjectID:   req.Provider + "/" + req.Login,
				Summary:    map[string]any{"limitPct": limit},
			})
		})
		if err != nil {
			http.Error(w, "Could not save the plan limit", 500)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}
