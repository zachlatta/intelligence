-- Record gate-step agents alongside work-step agents in workflow_run_step_agents without
-- conflating a gate helper with a builder (README, Gate attestations).
--
-- Existing rows are all from work steps (step_kind defaults to 'step'), so historical records and
-- their semantics are unchanged. Gate-step rows (step_kind = 'gate') preserve first-step evidence
-- and parent links for agents that ran or archived on a gate without creating a verdict or
-- disqualifying them as builders.

ALTER TABLE workflow_run_step_agents
    ADD COLUMN step_kind text NOT NULL DEFAULT 'step' CHECK (step_kind IN ('step', 'gate'));

COMMENT ON TABLE workflow_run_step_agents IS
    'Which of a V2 run''s agents existed on each step (from its Paseo daemon, read by the host): step_kind = ''step'' (work step) disqualifies them and their descendants from reviewing; step_kind = ''gate'' preserves gate presence and parent links without conflating them with builders';
COMMENT ON COLUMN workflow_run_step_agents.step_kind IS
    'the kind of step the agent was recorded on: ''step'' (a work step; disqualifies from reviewing and gives role builder) or ''gate'' (a gate step; preserves first-step evidence and parent links without creating a verdict or builder role)';

CREATE OR REPLACE VIEW run_agent_roles WITH (security_invoker = true) AS
SELECT s.run_id,
       s.account_id,
       s.agent_id,
       max(s.parent_id) AS parent_id,
       CASE
           WHEN bool_or(s.role_at_report = 'orchestrator') OR s.agent_id = r.orchestrator_id THEN 'orchestrator'
           WHEN bool_or(s.role_at_report = 'project_finder') OR s.agent_id = r.project_agent_id THEN 'project_finder'
           WHEN EXISTS (SELECT 1 FROM gate_attestations a
                        WHERE a.run_id = s.run_id AND a.kind = 'review' AND a.agent_id = s.agent_id) THEN 'reviewer'
           WHEN EXISTS (SELECT 1 FROM workflow_run_step_agents w
                        WHERE w.run_id = s.run_id AND w.agent_id = s.agent_id AND w.step_kind = 'step') THEN 'builder'
           ELSE 'other'
       END AS role,
       count(*)::int AS sessions,
       min(s.first_seen_at) AS first_seen_at,
       max(s.last_seen_at) AS last_seen_at
FROM run_agent_sessions s
JOIN workflow_runs r ON r.id = s.run_id
GROUP BY s.run_id, s.account_id, s.agent_id, r.orchestrator_id, r.project_agent_id;
