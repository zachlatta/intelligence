-- One alert for one ask. An ask made ahead of the step that needs it alerted the owner when it was
-- made, and once more when the run reached that step with the ask still open. A workflow_ask notice
-- now names the ask it is about, and the same ask alerts again only when it is escalated.
ALTER TABLE notification_events
    ADD COLUMN ask_event_id bigint,
    ADD COLUMN ask_escalated boolean NOT NULL DEFAULT false;

COMMENT ON COLUMN notification_events.ask_event_id IS 'The ask a workflow_ask notice is about (workflow_run_events.id, which has its run); NULL for any other notice, and for a second alert of one ask from before this was recorded';
COMMENT ON COLUMN notification_events.ask_escalated IS 'The notice tells the owner that an agent escalated the ask to them, which may alert again; false for the ask itself, which alerts once';

-- The asks already told of: the first notice at or after each, so that one still open does not alert again.
UPDATE notification_events n
SET ask_event_id = first.ask
FROM (
    SELECT DISTINCT ON (x.ask) x.id, x.ask
    FROM (
        SELECT ne.id,
               (SELECT max(e.id) FROM workflow_run_events e
                WHERE e.run_id = CASE WHEN ne.conversation_id ~ '^workflow-[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$' THEN substr(ne.conversation_id, 10)::uuid END AND e.kind = 'ask' AND e.at <= ne.created_at) AS ask
        FROM notification_events ne
        WHERE ne.kind = 'workflow_ask'
    ) x
    WHERE x.ask IS NOT NULL
    ORDER BY x.ask, x.id
) first
WHERE first.id = n.id;

-- The ask itself alerts once, whoever writes the row.
CREATE UNIQUE INDEX notification_events_ask_once ON notification_events (ask_event_id) WHERE ask_event_id IS NOT NULL AND NOT ask_escalated;
CREATE INDEX notification_events_ask_event_idx ON notification_events (ask_event_id) WHERE ask_event_id IS NOT NULL;
