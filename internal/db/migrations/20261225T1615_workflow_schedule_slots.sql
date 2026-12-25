-- Why a slot of a workflow schedule did not run (README, Workflow schedules, Slots that did not run).
-- workflow_schedule_periods keeps one row for each stretch in which a schedule was in one state on
-- one cadence, and workflow_schedule_slots works out every slot those stretches hold and says what
-- came of it. The database records both, in triggers, whoever writes: the scheduler is as it was, and
-- a server from before this migration is recorded too.

CREATE TABLE workflow_schedule_periods (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    schedule_id uuid NOT NULL REFERENCES workflow_schedules ON DELETE CASCADE,
    account_id bigint NOT NULL REFERENCES accounts ON DELETE CASCADE,
    state text NOT NULL CHECK (state IN ('active', 'paused', 'waiting_for_approval', 'ended', 'unrecorded')),
    state_since timestamptz NOT NULL,
    state_by text NOT NULL DEFAULT '',
    note text NOT NULL DEFAULT '',
    started_at timestamptz NOT NULL,
    ended_at timestamptz,
    ended_by text NOT NULL DEFAULT '',
    first_slot timestamptz,
    unfired_slot timestamptz,
    cron text NOT NULL,
    timezone text NOT NULL,
    every_seconds integer,
    run_at timestamptz,
    expires_at timestamptz
);
CREATE UNIQUE INDEX workflow_schedule_periods_open ON workflow_schedule_periods (schedule_id) WHERE ended_at IS NULL;
CREATE INDEX workflow_schedule_periods_schedule ON workflow_schedule_periods (schedule_id, id);
CREATE INDEX workflow_schedule_periods_started ON workflow_schedule_periods (schedule_id, started_at DESC, id DESC);
CREATE INDEX workflow_schedule_periods_account ON workflow_schedule_periods (account_id);
ALTER TABLE workflow_schedule_periods ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON workflow_schedule_periods FOR SELECT USING (account_id = (SELECT current_account_id()));

COMMENT ON TABLE workflow_schedule_periods IS 'Each stretch in which a workflow schedule was in one state on one cadence, written by a trigger on workflow_schedules: a pause is one row however many slots it covers, and a firing adds none. At most 500 are kept for a schedule; past that the oldest become one unrecorded row';
COMMENT ON COLUMN workflow_schedule_periods.state IS 'active, paused, waiting_for_approval (made or changed with a host key and not approved since, paused or not), ended, or unrecorded (before this record, or past the 500 kept)';
COMMENT ON COLUMN workflow_schedule_periods.state_since IS 'When it entered this state: earlier than started_at when its cadence changed meanwhile';
COMMENT ON COLUMN workflow_schedule_periods.state_by IS 'Who put it in this state (browser:<user>, host:<name>, run:<id>); empty when that is not recorded or the scheduler did';
COMMENT ON COLUMN workflow_schedule_periods.note IS 'Why it ended, for the state ended';
COMMENT ON COLUMN workflow_schedule_periods.ended_by IS 'Who made the change that ended this stretch; empty when that is not recorded or the scheduler did';
COMMENT ON COLUMN workflow_schedule_periods.first_slot IS 'The slot it was to fire at first when the stretch began; NULL when it was not active';
COMMENT ON COLUMN workflow_schedule_periods.unfired_slot IS 'The slot it was to fire at next when the change that ended this stretch passed over it: one already due (at or before ended_at), or one the new cadence dropped';

ALTER TABLE workflow_schedule_firings ADD COLUMN first_slot timestamptz;
COMMENT ON COLUMN workflow_schedule_firings.first_slot IS 'The oldest of the slots that had come due while the server was not firing, when there were several: this row, for the newest, stands for them all. NULL when it stands for its own slot only';

-- The states of a schedule as its periods name them.
CREATE FUNCTION workflow_schedule_state(status text, approved_at timestamptz) RETURNS text LANGUAGE sql IMMUTABLE AS $$
    SELECT CASE WHEN status = 'pending_approval' OR status = 'paused' AND approved_at IS NULL THEN 'waiting_for_approval' ELSE status END
$$;

-- What the server kept before this migration. A schedule's row proves when it was paused, that it
-- waits for approval since its last change, and when it ended; who paused it, only if nothing
-- changed it since. All before that is unrecorded.
INSERT INTO workflow_schedule_periods (schedule_id, account_id, state, state_since, started_at, ended_at, cron, timezone, every_seconds, run_at, expires_at)
SELECT s.id, s.account_id, 'unrecorded', s.created_at, s.created_at, greatest(s.created_at, k.since), s.cron, s.timezone, s.every_seconds, s.run_at, s.expires_at
FROM workflow_schedules s
CROSS JOIN LATERAL (SELECT CASE s.status WHEN 'paused' THEN coalesce(s.paused_at, s.updated_at) WHEN 'pending_approval' THEN s.updated_at
    WHEN 'ended' THEN coalesce(s.ended_at, s.updated_at) ELSE now() END AS since) k;
INSERT INTO workflow_schedule_periods (schedule_id, account_id, state, state_since, state_by, note, started_at, first_slot, cron, timezone, every_seconds, run_at, expires_at)
SELECT s.id, s.account_id, workflow_schedule_state(s.status, s.approved_at), p.ended_at,
    CASE WHEN s.status = 'pending_approval' OR s.status = 'paused' AND s.paused_at = s.updated_at THEN s.updated_by ELSE '' END,
    CASE WHEN s.status = 'ended' THEN left(s.end_reason, 500) ELSE '' END,
    p.ended_at, s.next_fire_at, s.cron, s.timezone, s.every_seconds, s.run_at, s.expires_at
FROM workflow_schedules s JOIN workflow_schedule_periods p ON p.schedule_id = s.id;

CREATE FUNCTION workflow_schedules_record_period() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    kept CONSTANT integer := 500; -- periods of a schedule
    now_state text := workflow_schedule_state(NEW.status, NEW.approved_at);
    changed_at timestamptz;
    who text;
    recadenced boolean;
    passed boolean;
    was workflow_schedule_periods;
    since timestamptz;
    since_by text;
    oldest bigint;
    oldest_start timestamptz;
BEGIN
    IF TG_OP = 'INSERT' THEN
        INSERT INTO workflow_schedule_periods (schedule_id, account_id, state, state_since, state_by, note, started_at, first_slot, cron, timezone, every_seconds, run_at, expires_at)
        VALUES (NEW.id, NEW.account_id, now_state, NEW.created_at, NEW.created_by, CASE WHEN NEW.status = 'ended' THEN left(NEW.end_reason, 500) ELSE '' END,
            NEW.created_at, NEW.next_fire_at, NEW.cron, NEW.timezone, NEW.every_seconds, NEW.run_at, NEW.expires_at);
        RETURN NULL;
    END IF;

    -- The server stamps each change with its own clock and who made it. A write that moves neither
    -- stamp says nothing of who, and the scheduler, which ends a schedule, leaves the last name.
    changed_at := CASE WHEN NEW.updated_at IS DISTINCT FROM OLD.updated_at THEN NEW.updated_at ELSE now() END;
    who := CASE WHEN NEW.updated_at IS NOT DISTINCT FROM OLD.updated_at OR NEW.status = 'ended' AND NEW.updated_by = OLD.updated_by THEN '' ELSE NEW.updated_by END;
    recadenced := (NEW.cron, NEW.timezone, NEW.every_seconds, NEW.run_at, NEW.expires_at)
        IS DISTINCT FROM (OLD.cron, OLD.timezone, OLD.every_seconds, OLD.run_at, OLD.expires_at);
    -- Did this pass over the slot it was to fire at next? A firing also moves it on, and has its row.
    passed := OLD.status = 'active' AND OLD.next_fire_at IS NOT NULL AND NEW.next_fire_at IS DISTINCT FROM OLD.next_fire_at
        AND (OLD.next_fire_at <= changed_at OR recadenced AND NEW.status <> 'ended' OR NOT recadenced AND NEW.next_fire_at > OLD.next_fire_at)
        AND NOT EXISTS (SELECT 1 FROM workflow_schedule_firings f WHERE f.schedule_id = NEW.id AND f.kind = 'scheduled' AND f.slot >= OLD.next_fire_at);
    IF NEW.status = OLD.status AND now_state = workflow_schedule_state(OLD.status, OLD.approved_at) AND NOT recadenced AND NOT passed THEN
        RETURN NULL;
    END IF;

    UPDATE workflow_schedule_periods SET ended_at = greatest(started_at, changed_at), ended_by = who,
        unfired_slot = CASE WHEN passed THEN OLD.next_fire_at END
    WHERE schedule_id = NEW.id AND ended_at IS NULL RETURNING * INTO was;
    changed_at := coalesce(was.ended_at, changed_at);
    IF was.state = now_state THEN
        since := was.state_since;
        since_by := was.state_by;
    ELSIF now_state = 'paused' AND NEW.paused_at < changed_at THEN
        -- Paused before it was approved, and still paused now that it is.
        since := NEW.paused_at;
        since_by := coalesce(
            (SELECT p.ended_by FROM workflow_schedule_periods p WHERE p.schedule_id = NEW.id AND p.ended_at = NEW.paused_at ORDER BY p.id LIMIT 1),
            (SELECT p.state_by FROM workflow_schedule_periods p WHERE p.schedule_id = NEW.id AND p.started_at = NEW.paused_at ORDER BY p.id LIMIT 1), '');
    ELSE
        since := changed_at;
        since_by := who;
    END IF;
    INSERT INTO workflow_schedule_periods (schedule_id, account_id, state, state_since, state_by, note, started_at, first_slot, cron, timezone, every_seconds, run_at, expires_at)
    VALUES (NEW.id, NEW.account_id, now_state, since, since_by, CASE WHEN NEW.status = 'ended' THEN left(NEW.end_reason, 500) ELSE '' END,
        changed_at, NEW.next_fire_at, NEW.cron, NEW.timezone, NEW.every_seconds, NEW.run_at, NEW.expires_at);

    -- Past the bound the oldest become one, whose slots are still listed, as not recorded.
    SELECT p.id INTO oldest FROM workflow_schedule_periods p WHERE p.schedule_id = NEW.id ORDER BY p.id DESC OFFSET kept - 1 LIMIT 1;
    IF FOUND THEN
        SELECT min(p.started_at) INTO oldest_start FROM workflow_schedule_periods p WHERE p.schedule_id = NEW.id AND p.id < oldest;
        IF oldest_start IS NOT NULL THEN
            DELETE FROM workflow_schedule_periods p WHERE p.schedule_id = NEW.id AND p.id < oldest;
            UPDATE workflow_schedule_periods p SET state = 'unrecorded', started_at = oldest_start, state_since = oldest_start, state_by = '',
                note = '', first_slot = NULL, unfired_slot = NULL
            WHERE p.id = oldest;
        END IF;
    END IF;
    RETURN NULL;
END $$;
CREATE TRIGGER workflow_schedules_record_period AFTER INSERT OR UPDATE ON workflow_schedules
    FOR EACH ROW EXECUTE FUNCTION workflow_schedules_record_period();

-- A firing is written before its schedule moves on, so next_fire_at is still the oldest due slot.
CREATE FUNCTION workflow_schedule_firings_first_slot() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    SELECT s.next_fire_at INTO NEW.first_slot FROM workflow_schedules s
    WHERE s.id = NEW.schedule_id AND s.status = 'active' AND s.next_fire_at < NEW.slot;
    RETURN NEW;
END $$;
CREATE TRIGGER workflow_schedule_firings_first_slot BEFORE INSERT ON workflow_schedule_firings
    FOR EACH ROW WHEN (NEW.kind = 'scheduled' AND NEW.first_slot IS NULL) EXECUTE FUNCTION workflow_schedule_firings_first_slot();

-- The values a cron field matches, or NULL when it is not one (parseCronField in internal/schedule/cron.go).
-- names are the field's names in order from lo.
CREATE FUNCTION workflow_schedule_cron_field(spec text, lo integer, hi integer, names text[]) RETURNS integer[] LANGUAGE plpgsql IMMUTABLE AS $$
DECLARE
    part text;
    base text;
    ends text[];
    step bigint;
    bound integer[];
    val integer;
    vals integer[] := '{}';
BEGIN
    FOREACH part IN ARRAY string_to_array(spec, ',') LOOP
        base := split_part(part, '/', 1);
        step := 1;
        IF strpos(part, '/') > 0 THEN
            IF substr(part, strpos(part, '/') + 1) !~ '^[+]?[0-9]{1,18}$' THEN RETURN NULL; END IF;
            step := substr(part, strpos(part, '/') + 1)::bigint;
            IF step < 1 THEN RETURN NULL; END IF;
        END IF;
        IF base = '*' THEN
            bound := ARRAY[lo, hi];
        ELSE
            ends := CASE WHEN strpos(base, '-') > 0 THEN ARRAY[split_part(base, '-', 1), substr(base, strpos(base, '-') + 1)] ELSE ARRAY[base] END;
            bound := '{}';
            FOREACH base IN ARRAY ends LOOP
                val := array_position(names, lower(base)) - 1 + lo;
                IF val IS NULL THEN
                    IF base !~ '^[+]?[0-9]{1,9}$' THEN RETURN NULL; END IF;
                    val := base::integer;
                END IF;
                IF val < lo OR val > hi THEN RETURN NULL; END IF;
                bound := bound || val;
            END LOOP;
            IF cardinality(bound) = 1 THEN
                bound := bound || CASE WHEN strpos(part, '/') > 0 THEN hi ELSE bound[1] END;
            END IF;
            IF bound[1] > bound[2] THEN RETURN NULL; END IF;
        END IF;
        vals := vals || ARRAY(SELECT v::integer FROM generate_series(bound[1]::bigint, bound[2]::bigint, step) v);
    END LOOP;
    RETURN nullif(vals, '{}');
END $$;

-- The slots of a cadence after one instant and up to another: the instants Cron.Next and
-- cadence.next (internal/schedule) fire at, which TestTheDatabaseFindsTheSchedulersSlots compares.
-- A cadence that does not parse, or a zone the database does not know, has none.
CREATE FUNCTION workflow_schedule_cadence_slots(cron text, timezone text, every_seconds integer, anchor timestamptz, run_at timestamptz,
    after timestamptz, until timestamptz) RETURNS SETOF timestamptz LANGUAGE plpgsql STABLE AS $$
DECLARE
    f text[];
    minutes integer[];
    hours integer[];
    days integer[];
    months integer[];
    weekdays integer[];
    either boolean; -- both day fields are restricted: a day that matches one of them will do
    -- The database reads these as fixed offsets; the scheduler, as the zones they are.
    zone text := CASE timezone WHEN '' THEN 'UTC' WHEN 'CET' THEN 'Europe/Brussels' WHEN 'MET' THEN 'Europe/Brussels'
        WHEN 'EET' THEN 'Europe/Athens' WHEN 'WET' THEN 'Europe/Lisbon' ELSE timezone END;
    origin timestamptz;
BEGIN
    IF after >= until THEN
        RETURN;
    ELSIF run_at IS NOT NULL THEN
        IF run_at > after AND run_at <= until THEN RETURN NEXT run_at; END IF;
        RETURN;
    ELSIF every_seconds IS NOT NULL THEN
        origin := date_trunc('second', anchor);
        RETURN QUERY SELECT t FROM (
            SELECT origin + make_interval(secs => n * every_seconds) AS t
            FROM generate_series(greatest(0, floor(extract(epoch FROM after - origin) / every_seconds))::bigint,
                floor(extract(epoch FROM until - origin) / every_seconds)::bigint) n) e
            WHERE t > after AND t <= until;
        RETURN;
    END IF;
    f := regexp_split_to_array(btrim(CASE lower(btrim(cron)) WHEN '@yearly' THEN '0 0 1 1 *' WHEN '@annually' THEN '0 0 1 1 *'
        WHEN '@monthly' THEN '0 0 1 * *' WHEN '@weekly' THEN '0 0 * * 0' WHEN '@daily' THEN '0 0 * * *'
        WHEN '@midnight' THEN '0 0 * * *' WHEN '@hourly' THEN '0 * * * *' ELSE cron END, E' \t\n\r\f\v'), '\s+');
    IF cardinality(f) <> 5 THEN RETURN; END IF;
    minutes := workflow_schedule_cron_field(f[1], 0, 59, NULL);
    hours := workflow_schedule_cron_field(f[2], 0, 23, NULL);
    days := workflow_schedule_cron_field(f[3], 1, 31, NULL);
    months := workflow_schedule_cron_field(f[4], 1, 12, '{jan,feb,mar,apr,may,jun,jul,aug,sep,oct,nov,dec}');
    weekdays := workflow_schedule_cron_field(f[5], 0, 7, '{sun,mon,tue,wed,thu,fri,sat}');
    IF minutes IS NULL OR hours IS NULL OR days IS NULL OR months IS NULL OR weekdays IS NULL THEN RETURN; END IF;
    either := f[3] NOT LIKE '*%' AND f[5] NOT LIKE '*%';
    -- Most days have one offset from UTC, the day before and the day after them too, and their slots
    -- are that far from the wall times. Near a clock change each wall time goes to an instant step by
    -- step, as Go's time.Date does it and Cron.Next then corrects it: so a wall time that the change
    -- skips or repeats gives the scheduler's instant.
    RETURN QUERY
        WITH dates AS (
            SELECT d, (d - ((d - interval '1 day') AT TIME ZONE 'UTC') AT TIME ZONE zone) - interval '1 day' AS west,
                (d - ((d + interval '2 days') AT TIME ZONE 'UTC') AT TIME ZONE zone) + interval '2 days' AS west_after
            FROM generate_series((after AT TIME ZONE zone)::date::timestamp - interval '1 day', (until AT TIME ZONE zone)::date::timestamp + interval '1 day', interval '1 day') d
            WHERE extract(month FROM d) = ANY (months)
                AND CASE WHEN either THEN extract(day FROM d) = ANY (days) OR extract(dow FROM d) = ANY (weekdays) OR extract(isodow FROM d) = ANY (weekdays)
                    ELSE extract(day FROM d) = ANY (days) AND (extract(dow FROM d) = ANY (weekdays) OR extract(isodow FROM d) = ANY (weekdays)) END),
        clock AS (SELECT make_interval(mins => h * 60 + m) AS i FROM unnest(hours) h, unnest(minutes) m),
        guess AS (SELECT d + i AS w, ((d + i) AT TIME ZONE 'UTC') - ((((d + i) AT TIME ZONE 'UTC') AT TIME ZONE zone) - (d + i)) AS u
            FROM dates, clock WHERE west <> west_after),
        dated AS (SELECT w, (w AT TIME ZONE 'UTC') - ((u AT TIME ZONE zone) - (u AT TIME ZONE 'UTC')) AS t FROM guess),
        slots AS (
            SELECT ((d + west) AT TIME ZONE 'UTC') + i AS t FROM dates, clock WHERE west = west_after
            UNION ALL
            SELECT DISTINCT t + (w - (t AT TIME ZONE zone)) FROM dated)
        SELECT s.t FROM slots s WHERE s.t > after AND s.t <= until;
EXCEPTION WHEN invalid_parameter_value THEN
    RETURN;
END $$;

CREATE FUNCTION workflow_schedule_utc(at timestamptz) RETURNS text LANGUAGE sql STABLE AS $$
    SELECT to_char(at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"')
$$;

-- Every slot after after_at and up to until_at of the schedules the caller reads, with what came of
-- it. Each is a firing, or else a slot of a period with none. A firing over a minute after its slot
-- is late; the scheduler looks every 15 seconds.
CREATE FUNCTION workflow_schedule_slots_between(after_at timestamptz, until_at timestamptz) RETURNS TABLE (
    schedule_id uuid, account_id bigint, name text, slot timestamptz, outcome text, cause text, reason text,
    gap_from timestamptz, gap_until timestamptz, gap_by text, gap_until_by text, fired_at timestamptz, late_seconds integer, run_id uuid)
LANGUAGE sql STABLE AS $$
    WITH joined AS (
        SELECT p.*, s.name AS schedule_name, s.created_at AS anchor, s.status, s.next_fire_at,
            last_value(p.ended_at) OVER same AS state_until, last_value(p.ended_by) OVER same AS state_until_by,
            lead(p.state) OVER line AS next_state, lag(p.ended_by) OVER line AS begun_by
        FROM workflow_schedule_periods p JOIN workflow_schedules s ON s.id = p.schedule_id
        WINDOW line AS (PARTITION BY p.schedule_id ORDER BY p.id),
            same AS (PARTITION BY p.schedule_id, p.state, p.state_since ORDER BY p.id ROWS BETWEEN UNBOUNDED PRECEDING AND UNBOUNDED FOLLOWING)
    ), periods AS MATERIALIZED (
        SELECT j.*, CASE j.state
            WHEN 'paused' THEN 'paused since ' || workflow_schedule_utc(j.state_since) || coalesce(' by ' || nullif(j.state_by, ''), '')
                || CASE WHEN j.state_until IS NULL THEN ', still paused' ELSE ', until ' || workflow_schedule_utc(j.state_until) || coalesce(' by ' || nullif(j.state_until_by, ''), '') END
            WHEN 'waiting_for_approval' THEN 'waiting for approval since ' || workflow_schedule_utc(j.state_since) || coalesce(' (made or changed by ' || nullif(j.state_by, '') || ')', '')
                || CASE WHEN j.state_until IS NULL THEN ', not approved yet' ELSE ', until ' || workflow_schedule_utc(j.state_until) || coalesce(' by ' || nullif(j.state_until_by, ''), '') END
            WHEN 'ended' THEN 'the schedule had ended at ' || workflow_schedule_utc(j.state_since) || coalesce(' (' || nullif(j.note, '') || ')', '')
                || coalesce(', until it was started again at ' || workflow_schedule_utc(j.state_until) || coalesce(' by ' || nullif(j.state_until_by, ''), ''), '')
            END AS state_reason
        FROM joined j
        WHERE j.started_at < until_at AND (j.ended_at IS NULL OR j.ended_at > after_at OR j.unfired_slot > after_at)
    ), held AS (
        SELECT p.id, c.slot, false AS dropped FROM periods p
        CROSS JOIN LATERAL workflow_schedule_cadence_slots(p.cron, p.timezone, p.every_seconds, p.anchor, p.run_at,
            greatest(p.started_at, after_at), least(p.ended_at, p.expires_at, until_at)) c(slot)
        WHERE p.state <> 'ended' OR p.ended_at IS NOT NULL -- one that stays ended has no slots
        UNION ALL
        SELECT p.id, p.unfired_slot, true FROM periods p WHERE p.unfired_slot > p.ended_at AND p.unfired_slot > after_at AND p.unfired_slot <= until_at
    ), unfired AS (
        -- A slot the old cadence dropped and a later one holds is the later one's.
        SELECT DISTINCT ON (p.schedule_id, h.slot) h.slot AS due_slot, h.dropped, p.* FROM held h JOIN periods p ON p.id = h.id
        WHERE NOT EXISTS (SELECT 1 FROM workflow_schedule_firings f WHERE f.schedule_id = p.schedule_id AND f.slot = h.slot AND f.kind = 'scheduled')
        ORDER BY p.schedule_id, h.slot, h.dropped, p.id DESC
    ), judged AS (
        SELECT u.*, f.slot AS stood_slot, f.first_slot AS stood_from, f.created_at AS stood_at, f.outcome AS stood_outcome,
            coalesce(nullif(u.ended_by, ''), 'someone not recorded') AS changer,
            CASE
                WHEN u.dropped THEN 'dropped'
                WHEN u.state NOT IN ('active', 'unrecorded') THEN u.state
                WHEN f.first_slot <= u.due_slot THEN 'server_down'
                WHEN u.unfired_slot <= u.due_slot THEN 'passed'
                WHEN u.status = 'active' AND u.next_fire_at <= u.due_slot THEN 'not_fired_yet'
                WHEN u.first_slot > u.due_slot AND u.begun_by IS NOT NULL THEN 'moved'
                ELSE 'not_recorded' END AS finding
        FROM unfired u
        LEFT JOIN LATERAL (SELECT n.slot, n.first_slot, n.created_at, n.outcome FROM workflow_schedule_firings n
            WHERE n.schedule_id = u.schedule_id AND n.kind = 'scheduled' AND n.slot > u.due_slot ORDER BY n.slot LIMIT 1) f ON true
    ), fired AS (
        SELECT f.*, s.name AS schedule_name, greatest(0, extract(epoch FROM f.created_at - f.slot))::integer AS late,
            p.state, p.state_since, p.state_by, p.state_until, p.state_until_by, p.state_reason,
            CASE
                WHEN f.outcome = 'skipped' THEN 'overlap'
                WHEN f.outcome = 'refused' THEN 'refused'
                WHEN f.outcome = 'started' AND f.created_at <= f.slot + interval '1 minute' THEN ''
                WHEN p.state IN ('paused', 'waiting_for_approval', 'ended') THEN p.state
                WHEN p.state = 'unrecorded' AND p.run_at IS NOT NULL THEN 'not_recorded' -- a one-shot may have been paused over its slot
                ELSE 'server_down' END AS cause
        FROM workflow_schedule_firings f JOIN workflow_schedules s ON s.id = f.schedule_id
        LEFT JOIN LATERAL (SELECT q.id FROM workflow_schedule_periods q WHERE q.schedule_id = f.schedule_id AND q.started_at < f.slot
            ORDER BY q.started_at DESC, q.id DESC LIMIT 1) at_slot ON f.outcome = 'missed' OR f.created_at > f.slot + interval '1 minute'
        LEFT JOIN periods p ON p.id = at_slot.id
        WHERE f.kind = 'scheduled' AND f.slot > after_at AND f.slot <= until_at
    )
    SELECT f.schedule_id, f.account_id, f.schedule_name, f.slot, f.outcome, f.cause,
        CASE WHEN f.cause IN ('', 'overlap', 'refused') THEN f.reason
            ELSE concat_ws('. ', nullif(btrim(f.reason), ''),
                f.outcome || ' ' || CASE WHEN f.late < 60 THEN f.late || 's' WHEN f.late < 3600 THEN f.late / 60 || 'm' ELSE f.late / 3600 || 'h' || f.late / 60 % 60 || 'm' END || ' late: '
                || CASE f.cause WHEN 'server_down' THEN 'the server was not firing when it came due' WHEN 'not_recorded' THEN 'why is not recorded' ELSE f.state_reason END) END,
        CASE f.cause WHEN 'server_down' THEN coalesce(f.first_slot, f.slot) WHEN f.state THEN f.state_since END,
        CASE f.cause WHEN 'server_down' THEN f.created_at WHEN f.state THEN f.state_until END,
        CASE f.cause WHEN f.state THEN f.state_by ELSE '' END,
        CASE f.cause WHEN f.state THEN f.state_until_by ELSE '' END,
        f.created_at, f.late, f.run_id
    FROM fired f
    UNION ALL
    SELECT j.schedule_id, j.account_id, j.schedule_name, j.due_slot,
        CASE j.finding WHEN 'server_down' THEN 'missed' WHEN 'not_fired_yet' THEN 'due' WHEN 'not_recorded' THEN 'not_recorded' ELSE 'not_run' END,
        CASE WHEN j.finding = 'passed' AND j.next_state IN ('paused', 'ended') THEN j.next_state
            WHEN j.finding IN ('dropped', 'passed', 'moved') THEN 'changed' ELSE j.finding END,
        CASE j.finding
            WHEN 'dropped' THEN j.changer || ' changed the schedule at ' || workflow_schedule_utc(j.ended_at) || ', and it has had no such slot since'
            WHEN 'passed' THEN 'came due but was not fired yet when ' || CASE j.next_state WHEN 'ended' THEN 'the schedule ended' WHEN 'paused' THEN j.changer || ' paused the schedule'
                ELSE j.changer || ' changed the schedule' END || ' at ' || workflow_schedule_utc(j.ended_at)
            WHEN 'moved' THEN coalesce(nullif(j.begun_by, ''), 'someone not recorded') || ' changed the schedule at ' || workflow_schedule_utc(j.started_at)
                || ' and moved its next slot to ' || workflow_schedule_utc(j.first_slot)
            WHEN 'server_down' THEN 'the server was not firing from ' || workflow_schedule_utc(j.stood_from) || ' to ' || workflow_schedule_utc(j.stood_at)
                || '; the slot at ' || workflow_schedule_utc(j.stood_slot) || ' (' || j.stood_outcome || ') stands for this one'
            WHEN 'not_fired_yet' THEN 'due, and the server has not fired it yet'
            WHEN 'not_recorded' THEN 'not recorded: nothing says why it did not run'
                || CASE WHEN j.state = 'unrecorded' THEN ', and the schedule may have had another cadence then' ELSE '' END
            ELSE j.state_reason END,
        CASE j.finding WHEN 'dropped' THEN j.ended_at WHEN 'passed' THEN j.ended_at WHEN 'moved' THEN j.started_at WHEN 'server_down' THEN j.stood_from
            WHEN j.state THEN j.state_since END,
        CASE j.finding WHEN 'moved' THEN j.first_slot WHEN 'server_down' THEN j.stood_at WHEN j.state THEN j.state_until END,
        CASE j.finding WHEN 'dropped' THEN j.ended_by WHEN 'passed' THEN j.ended_by WHEN 'moved' THEN j.begun_by WHEN j.state THEN j.state_by ELSE '' END,
        CASE j.finding WHEN j.state THEN j.state_until_by ELSE '' END,
        NULL::timestamptz, NULL::integer, NULL::uuid
    FROM judged j
$$;

CREATE VIEW workflow_schedule_slots WITH (security_invoker = true) AS
SELECT b.schedule_id, b.account_id, b.name, b.slot, b.outcome, b.cause, b.reason, b.gap_from, b.gap_until, b.gap_by, b.gap_until_by, b.fired_at, b.late_seconds, b.run_id
FROM workflow_schedule_slots_between(now() - interval '30 days', now()) b;

COMMENT ON VIEW workflow_schedule_slots IS 'Every slot of the last 30 days that each workflow schedule was to run at, with what came of it and why it did not run or ran late. An ended schedule has none after its end, unless it was started again. For other days: SELECT * FROM workflow_schedule_slots_between(from, until)';
COMMENT ON COLUMN workflow_schedule_slots.outcome IS 'As its firing says: started, skipped, missed or refused. With no firing of its own: missed (the server was not firing), not_run (the schedule was not running), due (the server has yet to fire it) or not_recorded';
COMMENT ON COLUMN workflow_schedule_slots.cause IS 'Why it did not run, or ran over a minute late: paused, waiting_for_approval, ended (and started again later), changed, server_down (the server was not firing), overlap, refused, not_fired_yet or not_recorded; empty when it started on time';
COMMENT ON COLUMN workflow_schedule_slots.reason IS 'The cause in words, with from when to when and by whom where that is recorded';
COMMENT ON COLUMN workflow_schedule_slots.gap_from IS 'When what kept it from running began: the pause, the wait, the change, or the first slot the server did not fire';
COMMENT ON COLUMN workflow_schedule_slots.gap_until IS 'When that was over; NULL while it goes on, and for a change';
COMMENT ON COLUMN workflow_schedule_slots.gap_by IS 'Who paused or changed it; empty when that is not recorded';
COMMENT ON COLUMN workflow_schedule_slots.gap_until_by IS 'Who resumed or approved it; empty when that is not recorded';
COMMENT ON COLUMN workflow_schedule_slots.late_seconds IS 'How long after the slot its firing was; NULL with no firing';
