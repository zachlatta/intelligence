-- A V2 run's agents work in its container's own Paseo daemon, which no host report shows. Its host now sends
-- them and their timelines (POST /api/v2/runs/{id}/container/transcript), and they are kept where a V1 run's
-- are: workflow_run_agents, transcripts and transcript_entries (internal/fleet/run_transcript.go). The columns
-- are added with constant defaults, so nothing is rewritten, and a server from before this ignores them.
ALTER TABLE workflow_run_agents
    ADD COLUMN container_id text NOT NULL DEFAULT '',
    ADD COLUMN transcript_entries integer NOT NULL DEFAULT 0,
    ADD COLUMN transcript_bytes bigint NOT NULL DEFAULT 0,
    ADD COLUMN transcript_limit text NOT NULL DEFAULT '';

COMMENT ON COLUMN workflow_run_agents.container_id IS
    'The V2 run container whose Paseo daemon has the agent (and generation); empty for an agent of the host''s own Paseo. What it says of itself is the guest''s account';
COMMENT ON COLUMN workflow_run_agents.transcript_entries IS 'A container''s agent: how many entries of its transcript are stored; 0 for a host''s agent';
COMMENT ON COLUMN workflow_run_agents.transcript_bytes IS 'A container''s agent: the size of those entries, as JSON text; 0 for a host''s agent';
COMMENT ON COLUMN workflow_run_agents.transcript_limit IS
    'A container''s agent whose transcript was cut: agent (its own limit) or run (what all of the run''s transcripts may take). What came before stays, what came after was not stored. Empty: not cut';

ALTER TABLE run_containers
    ADD COLUMN transcripts_unread_since timestamptz,
    ADD COLUMN transcripts_omitted integer NOT NULL DEFAULT 0;
COMMENT ON COLUMN run_containers.transcripts_omitted IS
    'How many of its agents are past the most that are kept of a run (500), so nothing of them is';
COMMENT ON COLUMN run_containers.transcripts_unread_since IS
    'Since when its host cannot read its agents'' messages from this container; NULL while it can';

ALTER TABLE hosts ADD COLUMN run_transcripts_since timestamptz;
COMMENT ON COLUMN hosts.run_transcripts_since IS
    'Since when its host client sends the messages of agents in V2 run containers; NULL: it does not, or is too old to';

-- agent_minutes has containers' agents too (the host measures their processes). What these views estimate is
-- the room of runs on a host's own Paseo: they keep to its agents, as they did.
CREATE OR REPLACE VIEW workflow_run_memory WITH (security_invoker = true) AS
SELECT r.id AS run_id, p.peak_memory_bytes
FROM workflow_runs r
CROSS JOIN LATERAL (
    SELECT max(minutes.memory_bytes)::bigint AS peak_memory_bytes
    FROM (
        SELECT sum(m.mem_max) AS memory_bytes
        FROM workflow_run_agents h
        JOIN agent_minutes m ON m.host = h.host AND m.agent_id = h.agent_id
        WHERE h.run_id = r.id AND h.container_id = ''
          AND m.minute >= date_trunc('minute', r.created_at)
          AND (r.finished_at IS NULL OR m.minute <= r.finished_at)
        GROUP BY m.minute
    ) minutes
    HAVING count(*) > 0
) p;

CREATE OR REPLACE VIEW workflow_cpu_estimate WITH (security_invoker = true) AS
SELECT r.account_id, r.workflow_id, count(*) AS observed_runs,
    percentile_cont(0.95) WITHIN GROUP (ORDER BY c.cores) AS p95_cores,
    avg(c.cores) AS mean_cores
FROM workflow_runs r
CROSS JOIN LATERAL (
    SELECT sum(m.cpu_seconds::float8) / (60 * count(DISTINCT m.minute)) AS cores
    FROM workflow_run_agents h
    JOIN agent_minutes m ON m.host = h.host AND m.agent_id = h.agent_id
    WHERE h.run_id = r.id AND h.container_id = '' AND m.cpu_seconds IS NOT NULL
      AND m.minute >= date_trunc('minute', r.created_at) AND m.minute <= r.finished_at
    HAVING count(*) > 0
) c
WHERE r.status = 'succeeded' AND r.finished_at >= CURRENT_TIMESTAMP - interval '14 days'
  AND r.finished_at <= CURRENT_TIMESTAMP
GROUP BY r.account_id, r.workflow_id;
