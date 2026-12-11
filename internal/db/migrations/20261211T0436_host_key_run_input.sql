-- An agent on an enrolled host can send a run more input with its host's key
-- (`intelligence workflow input`). Its input is attributed to that host and agent, so the
-- orchestrator and the run page read it as an agent's, not the human's.

ALTER TABLE workflow_run_events
    ADD COLUMN actor_host text,
    ADD COLUMN actor_agent_id text;

COMMENT ON COLUMN workflow_run_events.actor_host IS 'Enrolled host (host_keys.host) whose key sent this event, such as input from `intelligence workflow input`; NULL for the human, an API key or an MCP token';
COMMENT ON COLUMN workflow_run_events.actor_agent_id IS 'Paseo agent (PASEO_AGENT_ID) on actor_host that sent this event, when it said; NULL otherwise';

CREATE INDEX workflow_run_events_host_input
    ON workflow_run_events (run_id, at)
    WHERE actor_host IS NOT NULL AND kind = 'input';
