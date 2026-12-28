-- Acquire the complete set or release it before waiting. An old
-- writer can take these tables in either order. A failed attempt
-- rolls back its subtransaction, including all partial locks.
DO $$
DECLARE
    deadline timestamptz := clock_timestamp() + interval '10 seconds';
    next_log timestamptz := clock_timestamp();
BEGIN
    LOOP
        BEGIN
            LOCK TABLE accounts, bots, bot_messages, bot_goals, bot_turns, bot_routines IN SHARE ROW EXCLUSIVE MODE NOWAIT;
            EXIT;
        EXCEPTION WHEN lock_not_available THEN
            IF clock_timestamp() >= deadline THEN
                RAISE EXCEPTION 'Timed out locking tables for owner requests. %', SQLERRM USING ERRCODE = '55P03';
            END IF;
            IF clock_timestamp() >= next_log THEN
                RAISE WARNING 'Migration waiting for owner requests. %', SQLERRM USING ERRCODE = '55P03';
                next_log := clock_timestamp() + interval '5 seconds';
            END IF;
            PERFORM pg_sleep(0.05);
        END;
    END LOOP;
END
$$;

-- The owner message is the request id. A retry, steer, return or hand-on
-- never changes that id. Remove on a still-queued message removes both.
CREATE TABLE bot_requests (
    asked_message_id bigint PRIMARY KEY REFERENCES bot_messages(id) ON DELETE CASCADE,
    account_id bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    bot_id uuid NOT NULL REFERENCES bots(id) ON DELETE CASCADE,
    -- Always derived from existing bot messages, turns, goals or work.
    -- A carrier FK would take KEY SHARE on a bot after locking a request,
    -- opposite a hand-on. Archiving returns its requests to the origin.
    carrier_bot_id uuid NOT NULL,
    asked_at timestamptz NOT NULL,
    historical boolean NOT NULL DEFAULT false,
    state text NOT NULL DEFAULT 'open' CHECK (state IN ('open','done','dropped','replaced','unknown')),
    ended_at timestamptz,
    ended_by_kind text CHECK (ended_by_kind IN ('bot','answer','run','goal','routine','owner','replaced','archive')),
    ended_by_id text,
    replacement_message_id bigint GENERATED ALWAYS AS
        (CASE WHEN state='replaced' THEN ended_by_id::bigint END) STORED,
    why text NOT NULL DEFAULT '',
    show_drop boolean GENERATED ALWAYS AS (state='dropped' AND ended_by_kind IN ('bot','archive')) STORED,
    shown_message_id bigint REFERENCES bot_messages(id) ON DELETE SET NULL,
    drop_seen_at timestamptz,
    alerted_at timestamptz,
    alert_suppressed_at timestamptz,
    CHECK (state <> 'unknown' OR historical),
    CHECK (ended_by_kind IS NULL OR CASE
        WHEN ended_by_kind='bot' THEN state IN ('done','dropped') AND btrim(why)<>''
        WHEN ended_by_kind IN ('owner','archive') THEN state='dropped'
        WHEN ended_by_kind='replaced' THEN state='replaced'
        ELSE state='done' END),
    CHECK (state <> 'replaced' OR (ended_by_kind='replaced' AND replacement_message_id>asked_message_id)),
    CHECK ((state IN ('done','dropped','replaced')) = (ended_at IS NOT NULL)),
    CHECK ((ended_at IS NULL) = (ended_by_kind IS NULL)),
    CHECK ((ended_at IS NULL) = (ended_by_id IS NULL))
);
ALTER TABLE bot_requests ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON bot_requests FOR SELECT USING (account_id = (SELECT current_account_id()));
CREATE INDEX bot_requests_open ON bot_requests (carrier_bot_id, asked_at, asked_message_id) WHERE state = 'open';
COMMENT ON TABLE bot_requests IS 'One original owner message and who carries it. Unknown means the historical links prove neither ongoing work nor an end';
COMMENT ON COLUMN bot_requests.ended_by_id IS 'Answer message, run, goal, quiet routine turn UUID or quiet gate firing number, owner action, archived bot, turn for a bot decision or successor for a repeated request';
COMMENT ON COLUMN bot_requests.replacement_message_id IS 'Next matching owner message after an owner stop. Only present in state replaced';

CREATE INDEX bot_requests_shown ON bot_requests (shown_message_id) WHERE shown_message_id IS NOT NULL;
CREATE INDEX bot_requests_unshown ON bot_requests (bot_id) WHERE show_drop AND drop_seen_at IS NULL;

-- The trigger also covers a writer running the previous release during a deploy.
CREATE FUNCTION bot_request_message() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.origin_class = 'owner' AND NEW.copy_of_message_id IS NULL THEN
        INSERT INTO bot_requests (asked_message_id, account_id, bot_id, carrier_bot_id, asked_at)
        VALUES (NEW.id, NEW.account_id, NEW.bot_id, NEW.bot_id, NEW.created_at);
    END IF;
    RETURN NULL;
END
$$;
CREATE TRIGGER bot_request_message AFTER INSERT ON bot_messages
FOR EACH ROW WHEN (NEW.role = 'user') EXECUTE FUNCTION bot_request_message();

-- A newly created goal thread opens with the owner's objective. With a
-- slash command it is a second rendering of the original request. Only
-- consider a new thread and opening created by this same transaction.
CREATE FUNCTION bot_request_goal_opening() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE opening bigint;
BEGIN
    SELECT m.id INTO opening FROM bot_messages m JOIN bot_threads h ON h.id = m.thread_id
    WHERE h.id = NEW.thread_id AND m.bot_id = NEW.bot_id AND m.role = 'user' AND m.origin_class = 'owner'
      AND h.xmin = pg_current_xact_id()::xid AND m.xmin = h.xmin AND m.turn_id IS NULL
    ORDER BY m.id LIMIT 1;
    IF NEW.asked_message_id IS NULL THEN
        NEW.asked_message_id := opening;
    ELSIF opening IS NOT NULL AND opening <> NEW.asked_message_id THEN
        DELETE FROM bot_requests WHERE asked_message_id = opening;
    END IF;
    RETURN NEW;
END
$$;
CREATE TRIGGER bot_request_goal_opening BEFORE INSERT ON bot_goals
FOR EACH ROW WHEN (NEW.created_by = 'owner') EXECUTE FUNCTION bot_request_goal_opening();

CREATE FUNCTION bot_request_carrier() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    -- Another post holding this request may still need our bot. The
    -- pass derives the carrier again from the committed work links.
    UPDATE bot_requests SET carrier_bot_id = NEW.bot_id
    WHERE asked_message_id = (SELECT asked_message_id FROM bot_requests
        WHERE asked_message_id = NEW.asked_message_id AND account_id = NEW.account_id
          AND state = 'open' AND carrier_bot_id <> NEW.bot_id FOR UPDATE SKIP LOCKED);
    RETURN NULL;
END
$$;
CREATE TRIGGER bot_request_handoff AFTER INSERT ON bot_messages
FOR EACH ROW WHEN (NEW.role = 'user' AND NEW.asked_message_id IS NOT NULL
    AND (NEW.origin_class <> 'owner' OR NEW.copy_of_message_id IS NOT NULL)) EXECUTE FUNCTION bot_request_carrier();
CREATE TRIGGER bot_request_goal AFTER INSERT ON bot_goals
FOR EACH ROW WHEN (NEW.asked_message_id IS NOT NULL) EXECUTE FUNCTION bot_request_carrier();
CREATE TRIGGER bot_request_topic AFTER INSERT OR UPDATE OF asked_message_id ON bot_turns
FOR EACH ROW WHEN (NEW.kind = 'comms' AND NEW.asked_message_id IS NOT NULL) EXECUTE FUNCTION bot_request_carrier();

-- Deleting a routine cascades to its firings and clears its turns' routine_id.
-- Retain just the link and times needed to distinguish a removal from success.
CREATE TABLE bot_request_removed_routines (
    id uuid PRIMARY KEY,
    account_id bigint NOT NULL,
    bot_id uuid NOT NULL,
    asked_message_id bigint NOT NULL REFERENCES bot_messages(id) ON DELETE CASCADE,
    created_at timestamptz NOT NULL,
    run_at timestamptz NOT NULL,
    created_by text NOT NULL,
    removed_at timestamptz NOT NULL DEFAULT now()
);
ALTER TABLE bot_request_removed_routines ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON bot_request_removed_routines FOR SELECT USING (account_id = (SELECT current_account_id()));
CREATE INDEX bot_request_removed_asked ON bot_request_removed_routines (asked_message_id);

CREATE FUNCTION bot_request_removal() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    INSERT INTO bot_request_removed_routines(id,account_id,bot_id,asked_message_id,created_at,run_at,created_by)
    SELECT OLD.id,OLD.account_id,OLD.bot_id,m.id,OLD.created_at,OLD.run_at,OLD.created_by
    FROM bot_messages m WHERE m.id=OLD.asked_message_id AND m.account_id=OLD.account_id;
    RETURN OLD;
END
$$;
CREATE TRIGGER bot_request_removal BEFORE DELETE ON bot_routines
FOR EACH ROW WHEN (OLD.asked_message_id IS NOT NULL AND OLD.run_at IS NOT NULL) EXECUTE FUNCTION bot_request_removal();
