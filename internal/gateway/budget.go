package gateway

import (
	"context"
	"errors"
	"log"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/gatewayauth"
	"github.com/zachlatta/intelligence/internal/gatewaybudget"
)

// BudgetChannel is the NOTIFY channel a new gateway_budget_events row is announced on, so the
// server pushes it without waiting for its next poll.
const BudgetChannel = gatewaybudget.Channel

// Budgets reads each token's use against its cap from gateway_requests, and signals the server
// when a scope goes over (gateway_budget_events), as the database owner.
//
// A run's token counts every gateway request of the run; a host-scoped or session token counts
// its own. Use is what has been recorded: the recorder writes rows every second, and the request
// that crosses the cap is not cut, so a scope can end a turn or so over.
type Budgets struct {
	DB   *pgxpool.Pool
	Now  func() time.Time // nil: time.Now
	Logf func(format string, args ...any)
}

func (b *Budgets) now() time.Time {
	if b.Now != nil {
		return b.Now()
	}
	return time.Now()
}

func (b *Budgets) logf(format string, args ...any) {
	if b.Logf != nil {
		b.Logf(format, args...)
		return
	}
	log.Printf(format, args...)
}

// Used is the tokens (input, cache write, cache read, output) the grant's scope has used through
// the gateway.
func (b *Budgets) Used(ctx context.Context, g gatewayauth.Grant) (int64, error) {
	col, id := "credential_id", g.CredentialID
	if g.RunID != "" {
		col, id = "run_id", g.RunID
	}
	var n int64
	err := b.DB.QueryRow(ctx, `SELECT coalesce(sum(input_tokens + cache_write_tokens + cache_read_tokens + output_tokens), 0)::bigint
		FROM gateway_requests WHERE `+col+` = $1::uuid`, id).Scan(&n)
	return n, err
}

// Exceeded signals once per scope and cap: it stamps the token's cap_exceeded_at, records a
// gateway_budget_events row (one per run and cap, or per token without a run), and moves a V2 run
// that is starting or running to waiting_budget (action waiting_budget); anything else is an alert.
// The server pushes each new row (gatewaybudget). Later refusals change nothing.
func (b *Budgets) Exceeded(ctx context.Context, g gatewayauth.Grant, provider string, used int64) {
	now := b.now()
	err := pgx.BeginFunc(ctx, b.DB, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE derived_credentials SET cap_exceeded_at = $2 WHERE id = $1::uuid AND cap_exceeded_at IS NULL`,
			g.CredentialID, now); err != nil {
			return err
		}
		action, status := "alert", ""
		if g.RunID != "" {
			var runtime string
			err := tx.QueryRow(ctx, `SELECT runtime, status FROM workflow_runs WHERE id = $1::uuid FOR UPDATE`, g.RunID).Scan(&runtime, &status)
			if err != nil {
				return err
			}
			if runtime == "container" {
				action = "waiting_budget"
			}
		}
		var id int64
		err := tx.QueryRow(ctx, `INSERT INTO gateway_budget_events
			(account_id, credential_id, run_id, host, provider, action, used_tokens, cap_tokens, at)
			VALUES ($1, $2::uuid, nullif($3, '')::uuid, $4, $5, $6, $7, $8, $9)
			ON CONFLICT DO NOTHING RETURNING id`,
			g.AccountID, g.CredentialID, g.RunID, g.Host, provider, action, used, g.CapTokens, now).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil // signalled already
		}
		if err != nil {
			return err
		}
		if action == "waiting_budget" && (status == "starting" || status == "running") {
			if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET status = 'waiting_budget', updated_at = $2 WHERE id = $1::uuid`,
				g.RunID, now); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, fleet.NotifySQL, fleet.WorkflowRunTopic(g.RunID)); err != nil {
				return err
			}
		}
		_, err = tx.Exec(ctx, `SELECT pg_notify($1, $2)`, BudgetChannel, strconv.FormatInt(id, 10))
		return err
	})
	if err != nil {
		b.logf("gateway: signal token budget exceeded (credential %s): %v", g.CredentialID, err)
	}
}
