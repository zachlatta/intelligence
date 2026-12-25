-- One routine of a bot may run on another computer than its bot (bot_routines.host), so that a check still
-- runs when the bot's own computer is dead. Such a turn is counted apart from the rest of its bot's
-- (bot_turns.away): neither side waits for the other, and at most one of them starts or runs at a time.
--
-- It only adds. A server from before it reads and writes none of it: there a routine with a host runs on its
-- bot's host again, as before it had one, and keeps the host for when this server is back.

ALTER TABLE bot_routines
    ADD COLUMN host text CHECK (host <> ''),
    ADD COLUMN host_alerted_at timestamptz;
COMMENT ON COLUMN bot_routines.host IS 'The host its turns and its gate run on, whatever its bot''s is; NULL for the bot''s own (bots.host). It never moves to another by itself';
COMMENT ON COLUMN bot_routines.host_alerted_at IS 'When the owner was told that it cannot run on its own host; NULL once it ran there again';

ALTER TABLE bot_turns ADD COLUMN away boolean NOT NULL DEFAULT false;
COMMENT ON COLUMN bot_turns.away IS 'It was started on its routine''s own host (bot_routines.host), another than its bot''s: it is counted apart from the bot''s other turns, which do not wait for it, nor it for them. False while queued';

CREATE UNIQUE INDEX bot_turns_one_away ON bot_turns (bot_id) WHERE away AND status IN ('starting', 'running');

-- A turn queued again is where its next start puts it; an older server, which knows no such turn, starts it on the bot's host.
CREATE FUNCTION bot_turns_queued_not_away() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    NEW.away := false;
    RETURN NEW;
END
$$;
CREATE TRIGGER bot_turns_queued_not_away BEFORE INSERT OR UPDATE ON bot_turns
    FOR EACH ROW WHEN (NEW.away AND NEW.status = 'queued') EXECUTE FUNCTION bot_turns_queued_not_away();

CREATE FUNCTION host_off(host_name text, at timestamptz) RETURNS text LANGUAGE sql STABLE AS $$
SELECT coalesce((SELECT CASE WHEN h.connected AND h.last_seen > at - interval '1 minute' THEN ''
        WHEN h.last_seen > at - interval '1 minute' THEN 'its computer ' || h.name || ' is connected, but Paseo does not run there'
        ELSE 'its computer ' || h.name || ' is not connected (last seen ' || coalesce(to_char(h.last_seen AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"'), 'never') || ')' END
    FROM hosts h WHERE h.name = host_name), 'its computer ' || host_name || ' is not enrolled')
$$;
COMMENT ON FUNCTION host_off(text, timestamptz) IS 'Why nothing runs on a host as of a time, in words: that it is not connected, and since when; empty while it is';

-- bot_routine_status is 20261223T1706's, with the routine's host at its end.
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
       CASE WHEN g.status = 'gate_failed' THEN coalesce(g.reason, '') ELSE '' END AS last_gate_error,
       r.posts_to_main,
       r.host,
       CASE WHEN r.host IS NULL THEN '' ELSE host_off(r.host, now()) END AS host_off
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

COMMENT ON COLUMN bot_routine_status.host IS 'The host its turns and gate run on; NULL for its bot''s own';
COMMENT ON COLUMN bot_routine_status.host_off IS 'Why nothing of it runs now: its own host is not connected, and since when; empty while it is, or with no host of its own';
