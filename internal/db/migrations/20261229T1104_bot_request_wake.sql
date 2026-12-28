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
            LOCK TABLE bot_followups IN ACCESS EXCLUSIVE MODE NOWAIT;
            LOCK TABLE bot_messages IN SHARE ROW EXCLUSIVE MODE NOWAIT;
            EXIT;
        EXCEPTION WHEN lock_not_available THEN
            IF clock_timestamp() >= deadline THEN
                RAISE EXCEPTION 'Timed out locking tables for follow-up wakes. %', SQLERRM USING ERRCODE = '55P03';
            END IF;
            IF clock_timestamp() >= next_log THEN
                RAISE WARNING 'Migration waiting for follow-up wakes. %', SQLERRM USING ERRCODE = '55P03';
                next_log := clock_timestamp() + interval '5 seconds';
            END IF;
            PERFORM pg_sleep(0.05);
        END;
    END LOOP;
END
$$;

-- The message follows its turn through steering and provider retries.
ALTER TABLE bot_followups ADD COLUMN wake_message_id bigint REFERENCES bot_messages(id) ON DELETE SET NULL;
