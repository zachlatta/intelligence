package workflow

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/fleet"
)

// AgentTokenRaiseCap is the run action that raises the token cap of a V2 run: a bot's for its own runs, an
// agent's for those its token started, with the launch action, as to cancel one.
const AgentTokenRaiseCap = "raise-cap"

// maxRaisedCap is the most that a bot or an agent raises a run's cap to: three times the default. The cap is there
// to end a run that spends without end, and that must not depend on who watches it.
const maxRaisedCap = 300_000_000

// parseTokens reads a number of tokens such as 150000000, 150,000,000 or 150M.
func parseTokens(s string) (int64, error) {
	s, unit := strings.ToUpper(strings.NewReplacer(",", "", "_", "", " ", "").Replace(s)), int64(1)
	if n, ok := strings.CutSuffix(s, "M"); ok {
		s, unit = n, 1_000_000
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n <= 0 || n > maxRaisedCap/unit {
		return 0, bad("raise a run's cap to a number of tokens up to %dM, such as 150M", maxRaisedCap/1_000_000)
	}
	return n * unit, nil
}

// raiseCapWithAgentToken raises the token cap of run runID, and has one that waits for its budget go on. Before, a
// run at its cap could only be canceled, and another run did its work once more.
func (e *Engine) raiseCapWithAgentToken(ctx context.Context, t AgentToken, runID, text, agentID string) error {
	err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		tokens, err := parseTokens(text)
		if err != nil {
			return err
		}
		cur, r, err := e.ownRunForToken(ctx, tx, t, runID, agentID, "raise the cap of")
		if err != nil {
			return err
		}
		if r.Runtime != RuntimeContainer {
			return conflict("only a V2 run has a token cap")
		}
		switch r.Status {
		case Succeeded, Failed, Canceled:
			return conflict("this run is over (%s)", audit.Words(r.Status))
		}
		var now, used int64
		if err := tx.QueryRow(ctx, `SELECT coalesce((SELECT max(d.cap_tokens) FROM derived_credentials d JOIN run_credentials c ON c.id = d.run_credential_id
				WHERE c.run_id = $1 AND d.kind = 'gateway' AND d.revoked_at IS NULL), 0),
			coalesce((SELECT sum(input_tokens + cache_write_tokens + cache_read_tokens + output_tokens) FROM gateway_requests WHERE run_id = $1), 0)::bigint`, r.ID).Scan(&now, &used); err != nil {
			return err
		}
		if tokens <= now || tokens <= used {
			return conflict("the run's cap is %dM tokens and it has used %dM: name more than both", now/1_000_000, used/1_000_000)
		}
		at := e.Now()
		if _, err := tx.Exec(ctx, `UPDATE derived_credentials d SET cap_tokens = $2, cap_source = 'requested', cap_exceeded_at = NULL
			FROM run_credentials c WHERE c.id = d.run_credential_id AND c.run_id = $1 AND d.kind = 'gateway' AND d.revoked_at IS NULL AND d.cap_tokens < $2`, r.ID, tokens); err != nil {
			return err
		}
		waited := r.Status == WaitingBudget
		if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET token_cap_tokens = $2, status = CASE WHEN status = $3 THEN $4 ELSE status END, updated_at = $5 WHERE id = $1`,
			r.ID, tokens, WaitingBudget, Running, at); err != nil {
			return err
		}
		what := fmt.Sprintf("Token cap raised from %dM to %dM", now/1_000_000, tokens/1_000_000)
		actx := withAgentTokenActor(ctx, agentTokenActor{TokenID: cur.ID, AgentID: agentID})
		if err := e.event(actx, tx, r, "status", ptr(r.Step), nil, what+"."); err != nil {
			return err
		}
		if waited { // its orchestrator was refused, and waits for a word
			r.Status = Running
			if err := e.messageLocked(ctx, tx, r, what, "The gateway refused this run's model calls while it was over its cap. They work again: go on where you were. "+
				"Finish what is left with small steps, since the cap is not raised without end."); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, fleet.NotifySQL, fleet.WorkflowRunTopic(r.ID)); err != nil {
			return err
		}
		return e.usedAgentToken(ctx, tx, cur, r, AgentTokenRaiseCap, agentID)
	})
	return e.refusedAgentToken(ctx, t, AgentTokenRaiseCap, agentID, runID, err)
}

// ownRunForToken locks token t and account's run runID, and refuses a token without launch or a run that is neither
// the token's bot's nor started with the token. does is what the caller is about to do to it.
func (e *Engine) ownRunForToken(ctx context.Context, tx pgx.Tx, t AgentToken, runID, agentID, does string) (AgentToken, run, error) {
	cur, err := e.lockAgentToken(ctx, tx, t.Account, t.ID)
	if err != nil {
		return cur, run{}, err
	}
	if !agentTokenLive(cur, e.Now()) {
		return cur, run{}, ErrAgentTokenInvalid
	}
	if !cur.HasAction(AgentTokenLaunch) {
		return cur, run{}, forbidden("this agent approval token does not allow %s (needed to %s a run; it allows %s)", audit.Words(AgentTokenLaunch), audit.Words(does), cur.allows())
	}
	r, err := e.lockQueueAndRun(ctx, tx, cur.Account, runID)
	if err != nil {
		return cur, r, err
	}
	if err := r.checkAgentInput(agentID); err != nil {
		return cur, r, err
	}
	var bot, token string
	if err := tx.QueryRow(ctx, `SELECT coalesce(owner_bot_id::text, ''), coalesce(agent_token_id::text, '') FROM workflow_runs WHERE id = $1`, r.ID).Scan(&bot, &token); err != nil {
		return cur, r, err
	}
	switch {
	case cur.BotID != "" && bot != cur.BotID:
		return cur, r, forbidden("a bot can only %s its own runs", audit.Words(does))
	case cur.BotID == "" && token != cur.ID:
		return cur, r, forbidden("this agent approval token can only %s runs it started", audit.Words(does))
	}
	return cur, r, nil
}

// usedAgentToken records that cur did action on r.
func (e *Engine) usedAgentToken(ctx context.Context, tx pgx.Tx, cur AgentToken, r run, action, agentID string) error {
	return usedTokenTx(ctx, tx, audit.GrantUse{At: e.Now(), Account: cur.Account, TokenID: cur.ID, Permission: action, AgentID: agentID, RunID: r.ID, WorkflowID: r.WorkflowID})
}

// refusedAgentToken records err, if any, as the refusal of action on run runID, and returns it.
func (e *Engine) refusedAgentToken(ctx context.Context, t AgentToken, action, agentID, runID string, err error) error {
	if err == nil {
		return nil
	}
	return e.recordAgentTokenRefusal(ctx, t, e.useOnRun(ctx, t.Account, action, agentID, runID), err, "no such run in this account")
}

// useOnRun is a use of action on run runID and its workflow, when it is the account's.
func (e *Engine) useOnRun(ctx context.Context, account int64, action, agentID, runID string) audit.GrantUse {
	u := audit.GrantUse{Permission: action, AgentID: agentID}
	if uuidRe.MatchString(runID) {
		if err := e.p.QueryRow(ctx, `SELECT workflow_id::text FROM workflow_runs WHERE id = $1 AND account_id = $2`, runID, account).Scan(&u.WorkflowID); err == nil {
			u.RunID = runID
		}
	}
	return u
}
