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

// runBudgetSQL is what a refusal over the cap finds of the token's run ($1; $2 the token, $3 its cap,
// $4 the run's use, $5 now): whether it is a V2 run, whether it is starting or running, whether the
// run and cap have their event, and whether the run can go on: a token of it no older than the
// refused one is live, may call a provider and has room (its own row counts: a cap raised in place).
const runBudgetSQL = `SELECT r.runtime = 'container', r.status IN ('starting', 'running'),
		EXISTS (SELECT 1 FROM gateway_budget_events e WHERE e.run_id = r.id AND e.cap_tokens = $3),
		EXISTS (SELECT 1 FROM derived_credentials d JOIN run_credentials c ON c.id = d.run_credential_id
			WHERE c.run_id = r.id AND d.kind = 'gateway' AND d.providers <> '{}'
				AND d.minted_at >= (SELECT minted_at FROM derived_credentials WHERE id = $2::uuid)
				AND d.revoked_at IS NULL AND (d.expires_at IS NULL OR d.expires_at > $5)
				AND (d.cap_tokens IS NULL OR d.cap_tokens > $4))
	FROM workflow_runs r WHERE r.id = $1::uuid`

// Exceeded signals a refusal over the cap. It stamps the token's cap_exceeded_at and records a
// gateway_budget_events row (one per run and cap, or per token without a run), which the server
// pushes (gatewaybudget): action waiting_budget for a V2 run, alert for anything else. Every refusal
// that finds a V2 run starting or running moves it to waiting_budget, also when its event is there
// already (the run went over while parked, say), without a second push. A V2 run with a newer token
// that has room is not over its budget: a late call on the old one changes nothing. Neither does a
// refusal with nothing left to signal, which takes no lock on the run.
func (b *Budgets) Exceeded(ctx context.Context, g gatewayauth.Grant, provider string, used int64) {
	now := b.now()
	err := pgx.BeginFunc(ctx, b.DB, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE derived_credentials SET cap_exceeded_at = $2 WHERE id = $1::uuid AND cap_exceeded_at IS NULL`,
			g.CredentialID, now); err != nil {
			return err
		}
		action, park := "alert", false
		if g.RunID != "" {
			// Looked at first, then again with the run locked if there is something to do.
			for _, lock := range []string{"", " FOR UPDATE OF r"} {
				var v2, live, signalled, room bool
				if err := tx.QueryRow(ctx, runBudgetSQL+lock, g.RunID, g.CredentialID, g.CapTokens, used, now).
					Scan(&v2, &live, &signalled, &room); err != nil {
					return err
				}
				park = v2 && live && !room
				if (v2 && room) || (signalled && !park) {
					return nil
				}
				if v2 {
					action = "waiting_budget"
				}
			}
		}
		if park {
			if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET status = 'waiting_budget', updated_at = $2 WHERE id = $1::uuid`,
				g.RunID, now); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, fleet.NotifySQL, fleet.WorkflowRunTopic(g.RunID)); err != nil {
				return err
			}
		}
		var id int64
		err := tx.QueryRow(ctx, `INSERT INTO gateway_budget_events
			(account_id, credential_id, run_id, host, provider, action, used_tokens, cap_tokens, at)
			VALUES ($1, $2::uuid, nullif($3, '')::uuid, $4, $5, $6, $7, $8, $9)
			ON CONFLICT DO NOTHING RETURNING id`,
			g.AccountID, g.CredentialID, g.RunID, g.Host, provider, action, used, g.CapTokens, now).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil // recorded and pushed already
		}
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `SELECT pg_notify($1, $2)`, BudgetChannel, strconv.FormatInt(id, 10))
		return err
	})
	if err != nil {
		b.logf("gateway: signal token budget exceeded (credential %s): %v", g.CredentialID, err)
	}
}
