package grimm

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// SandboxAllows checks a request a sandbox's agent socket forwarded for session (the session the
// host named, never the caller in the sandbox): an agent call must come from one of that session's
// own agents, and a run route must name a run the session is linked to (proposed, watched or
// steered, and not released). run is "" on the agent route; everything else is refused.
func (s *Service) SandboxAllows(ctx context.Context, account int64, host, session, agent, run string, agentRoute bool) error {
	if !ValidID(session) {
		return refuse(403, "the sandbox agent socket named no valid Grimm session")
	}
	return pgx.BeginTxFunc(ctx, s.DB, pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		switch {
		case agentRoute:
			who, err := whoIs(ctx, tx, account, host, agent)
			if err != nil {
				return err
			}
			if who.Session != session {
				return refuse(403, "this agent is not part of the Grimm session whose sandbox it called from")
			}
			return nil
		case ValidID(run):
			var linked bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM grimm_workflow_runs g JOIN grimm_sessions s ON s.id = g.session_id
				WHERE g.session_id = $1 AND g.account_id = $2 AND s.host = $3 AND g.run_id = $4 AND g.link_status <> 'released')`,
				session, account, host, run).Scan(&linked); err != nil {
				return err
			}
			if !linked {
				return refuse(403, "this workflow run is not linked to the Grimm session whose sandbox it was called from")
			}
			return nil
		default:
			return refuse(403, "a sandbox's agent socket reaches only its session's grimm, workflow-run and secret routes")
		}
	})
}
