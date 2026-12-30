package fleet

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
)

type containerTurn struct {
	account                int64
	id, container, collect string
}

// StoreBotTranscript records only the agent already assigned to a turn. The host,
// container and turn come from the authenticated request, never the guest.
func (r *Registry) StoreBotTranscript(ctx context.Context, account int64, host, turn, container, collect string, s runner.BotTranscript, at time.Time) error {
	return r.storeTranscript(ctx, snapshotBatch(host, s), at, &containerTurn{account, turn, container, collect})
}

// containerOwner is the container that a transcript is from. admit refuses an agent that is not its own, and
// may leave entries out of the batch.
type containerOwner interface {
	admit(ctx context.Context, tx pgx.Tx, b *hostclient.TranscriptBatch, at time.Time) error
}

func snapshotBatch(host string, s runner.BotTranscript) hostclient.TranscriptBatch {
	b := hostclient.TranscriptBatch{Host: host, AgentID: s.AgentID, Epoch: s.Epoch, Replace: true}
	for _, e := range s.Entries {
		b.Entries = append(b.Entries, hostclient.TranscriptEntry{SeqStart: e.SeqStart, SeqEnd: e.SeqEnd, TurnID: e.TurnID, Provider: e.Provider, At: e.Timestamp, Item: e.Item})
	}
	return b
}

// admit supplies the read-only transcript page with its archived agent and
// workspace. A guest could choose an existing ID. Never claim a host agent,
// a run's agent, another turn's agent or an existing archive for that ID.
func (t *containerTurn) admit(ctx context.Context, tx pgx.Tx, b *hostclient.TranscriptBatch, at time.Time) error {
	var bot string
	err := tx.QueryRow(ctx, `INSERT INTO bot_turn_agents AS k
		(host, agent_id, workspace_id, agent, workspace, captured_at, archived)
		SELECT t.host, t.agent_id, 'bot-turn-' || t.id,
			jsonb_build_object('container_turn', t.id, 'bot', t.bot_id, 'parent_id', '', 'title', b.name,
				'provider', t.provider, 'model', t.model, 'thinking', '', 'cwd', '',
				'created_at', t.started_at, 'updated_at', $6::timestamptz),
			jsonb_build_object('name', b.name, 'kind', 'directory', 'directory', '', 'project', '', 'project_root', '',
				'branch', '', 'dirty', false, 'additions', 0, 'deletions', 0, 'tags', '[]'::jsonb, 'created_at', t.started_at),
			$6, true
		FROM bot_turns t JOIN bots b ON b.id = t.bot_id
		WHERE t.id = $1 AND t.account_id = $2 AND t.runtime = 'container' AND t.container_id = $3 AND t.container_id <> ''
		  AND t.host = $4 AND t.agent_id = $5 AND t.agent_id <> ''
		  AND (($7::text = '' AND t.status IN ('starting', 'running'))
			OR ($7 <> '' AND t.status IN ('succeeded', 'failed', 'canceled') AND EXISTS (
				SELECT FROM commands c WHERE c.id IN (t.collect_command_id, t.lane_collect_command_id) AND c.id::text = $7
				  AND c.host = t.host AND c.kind = 'bot_workspace_collect'
				  AND c.args->>'turnId' = t.id::text AND c.args->>'container' = 'true'
				  AND c.status IN ('sent', 'running') AND c.expires_at > $6)))
		  AND NOT EXISTS (SELECT FROM agents WHERE host = $4 AND id = $5)
		  AND (NOT EXISTS (SELECT FROM transcripts WHERE host = $4 AND agent_id = $5)
			OR EXISTS (SELECT FROM bot_turn_agents k WHERE k.host = $4 AND k.agent_id = $5 AND k.agent->>'container_turn' = t.id::text))
		  AND NOT EXISTS (SELECT FROM workflow_run_agents WHERE host = $4 AND agent_id = $5)
		  AND NOT EXISTS (SELECT FROM bot_turns o WHERE o.host = $4 AND o.agent_id = $5 AND o.agent_id <> '' AND o.id <> t.id)
		ON CONFLICT (host, agent_id) DO UPDATE SET captured_at = excluded.captured_at, agent = excluded.agent
		WHERE k.agent->>'container_turn' = excluded.agent->>'container_turn' AND k.captured_at <= excluded.captured_at
		RETURNING agent->>'bot'`, t.id, t.account, t.container, b.Host, b.AgentID, at, t.collect).Scan(&bot)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrUnknownAgent
	}
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, notifySQL, BotTopic(bot))
	return err
}
