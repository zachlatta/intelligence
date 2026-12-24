package fleet

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

// keepBotAgents remembers the agents of host that ran a bot's turn and are not in its report, whose agents
// are reported, before the report replaces their rows. An outage's report has none, so it keeps them all:
// the first one after it may lack an agent archived meanwhile.
func keepBotAgents(ctx context.Context, tx pgx.Tx, host string, reported []string, at time.Time) error {
	_, err := tx.Exec(ctx, `INSERT INTO bot_turn_agents (host, agent_id, workspace_id, agent, workspace, captured_at)
		SELECT a.host, a.id, a.workspace_id, to_jsonb(a), to_jsonb(w), $3 FROM agents a JOIN workspaces w ON w.host = a.host AND w.id = a.workspace_id
		WHERE a.host = $1 AND a.id <> ALL(coalesce($2::text[], '{}'))
			AND EXISTS (SELECT 1 FROM bot_turns b WHERE b.host = a.host AND b.agent_id = a.id AND b.agent_id <> '')
		ON CONFLICT (host, agent_id) DO UPDATE SET workspace_id = EXCLUDED.workspace_id, agent = EXCLUDED.agent, workspace = EXCLUDED.workspace,
			captured_at = EXCLUDED.captured_at, archived = false`, host, reported, at)
	return err
}

// confirmBotAgents settles host's kept agents by a connected daemon's report, whose agents are in place: one
// that is back is live alone, one whose bot is gone goes too, and the others are archived.
func confirmBotAgents(ctx context.Context, tx pgx.Tx, host string) error {
	if _, err := tx.Exec(ctx, `DELETE FROM bot_turn_agents k WHERE k.host = $1
		AND (EXISTS (SELECT 1 FROM agents a WHERE a.host = k.host AND a.id = k.agent_id)
			OR NOT EXISTS (SELECT 1 FROM bot_turns b WHERE b.host = k.host AND b.agent_id = k.agent_id AND b.agent_id <> ''))`, host); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE bot_turn_agents SET archived = true WHERE host = $1 AND NOT archived`, host)
	return err
}
