-- Provider-error turn retries and routine gate observability (quiet runs, last run, gate errors).

ALTER TABLE bot_turns
    ADD COLUMN retry_of_turn_id uuid REFERENCES bot_turns(id) ON DELETE SET NULL,
    ADD COLUMN exclude_model    text NOT NULL DEFAULT '',
    ADD COLUMN retry_alerted_at timestamptz;

CREATE INDEX bot_turns_retry_of ON bot_turns (retry_of_turn_id) WHERE retry_of_turn_id IS NOT NULL;

COMMENT ON COLUMN bot_turns.retry_of_turn_id IS 'bot_turns.id of the failed turn this turn retries after a provider or API error; NULL for a first try';
COMMENT ON COLUMN bot_turns.exclude_model IS 'provider/model route avoided on this retry when the bot uses a model group; empty for none';
COMMENT ON COLUMN bot_turns.retry_alerted_at IS 'When the owner was alerted that this retry turn failed; NULL until alerted';

ALTER TABLE bot_routines
    ADD COLUMN consecutive_gate_errors integer NOT NULL DEFAULT 0,
    ADD COLUMN gate_error_alerted_at   timestamptz,
    ADD COLUMN pause_alerted_at        timestamptz;

COMMENT ON COLUMN bot_routines.consecutive_gate_errors IS 'Consecutive gate errors (nonzero exit, timeout or invalid output); reset when the gate runs cleanly';
COMMENT ON COLUMN bot_routines.gate_error_alerted_at IS 'When the owner was alerted of the current streak of gate errors; NULL until alerted or once the gate runs cleanly';
COMMENT ON COLUMN bot_routines.pause_alerted_at IS 'When the owner was alerted that this routine auto-paused; NULL until alerted or once resumed';

ALTER TABLE bot_goals
    ADD COLUMN pause_alerted_at timestamptz;

COMMENT ON COLUMN bot_goals.pause_alerted_at IS 'When the owner was alerted that this goal last auto-paused; NULL until alerted';

-- What paused itself before this was told of then, so it is not told of again.
UPDATE bot_routines SET pause_alerted_at = updated_at WHERE status = 'auto_paused';
UPDATE bot_goals SET pause_alerted_at = updated_at WHERE status = 'paused' AND pause_reason IN ('turn_failed', 'stalled', 'max_rounds_reached');

CREATE OR REPLACE VIEW bot_routine_status WITH (security_invoker = true) AS
SELECT r.id,
       r.account_id,
       r.bot_id,
       b.slug AS bot_slug,
       r.name,
       r.instructions,
       r.cron,
       r.every_seconds,
       r.run_at,
       r.tz,
       r.gate_command,
       r.isolated_session,
       r.overlap_policy,
       r.model_class,
       r.max_consecutive_failures,
       r.consecutive_failures,
       r.status,
       r.status_reason,
       r.next_at,
       r.last_fired_at,
       r.created_by,
       r.created_by_agent_token_id,
       r.approved_by,
       r.approved_at,
       r.created_at,
       r.updated_at,
       f.at AS last_firing_at,
       f.status AS last_firing_status,
       f.reason AS last_firing_reason,
       f.turn_id AS last_turn_id,
       t.status AS last_turn_status,
       t.outcome AS last_turn_outcome,
       (SELECT count(*) FROM bot_routine_firings x WHERE x.routine_id = r.id AND x.status = 'fired') AS fired,
       (SELECT count(*) FROM bot_routine_firings x WHERE x.routine_id = r.id AND x.status = 'skipped') AS skipped,
       (SELECT count(*) FROM bot_routine_firings x WHERE x.routine_id = r.id AND x.status = 'gate_skipped') AS gate_skipped,
       (SELECT count(*) FROM bot_routine_firings x WHERE x.routine_id = r.id AND x.status = 'gate_failed') AS gate_errors,
       r.consecutive_gate_errors,
       g.at AS last_gate_at,
       coalesce(g.status, '') AS last_gate_status,
       CASE WHEN g.status = 'gate_failed' THEN coalesce(g.reason, '') ELSE '' END AS last_gate_error
FROM bot_routines r
JOIN bots b ON b.id = r.bot_id
LEFT JOIN LATERAL (
    SELECT x.at, x.status, x.reason, x.turn_id FROM bot_routine_firings x
    WHERE x.routine_id = r.id ORDER BY x.at DESC, x.id DESC LIMIT 1
) f ON true
LEFT JOIN bot_turns t ON t.id = f.turn_id
LEFT JOIN LATERAL (
    SELECT x.at, x.status, x.reason FROM bot_routine_firings x
    WHERE x.routine_id = r.id
      AND (x.gate_command_id IS NOT NULL OR x.status IN ('gate_skipped', 'gate_failed', 'gating'))
    ORDER BY x.at DESC, x.id DESC LIMIT 1
) g ON true;

COMMENT ON VIEW bot_routine_status IS 'Each bot routine with its bot''s slug, its newest firing (and that turn''s status and outcome), its counts of fired, skipped, gate_skipped and gate_errors slots, its consecutive_gate_errors and its newest gate run (last_gate_at, last_gate_status, last_gate_error)';
