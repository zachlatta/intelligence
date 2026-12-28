-- Leave existing cancel events and morning lists untouched.
ALTER TABLE workflow_run_events
    ADD COLUMN replaced_by uuid REFERENCES workflow_runs(id) ON DELETE SET NULL,
    ADD COLUMN finished_in uuid REFERENCES workflow_runs(id) ON DELETE SET NULL,
    ADD COLUMN dropped_because text,
    ADD CONSTRAINT cancel_outcome CHECK (
        num_nonnulls(replaced_by, finished_in, dropped_because) <= CASE WHEN kind = 'cancel' THEN 1 ELSE 0 END
        AND replaced_by IS DISTINCT FROM run_id AND finished_in IS DISTINCT FROM run_id
        AND (dropped_because IS NULL OR btrim(dropped_because) <> '')
    );

-- A destination can have ended before this morning's set of runs. Save what the notice
-- counted independently of the once-only list, even on a quiet morning.
ALTER TABLE ended_run_digests ADD COLUMN dropped_run_ids uuid[];
COMMENT ON COLUMN ended_run_digests.dropped_run_ids IS 'Distinct runs dropped as of this morning, including earlier destinations. NULL for lists made before drops were recorded.';

CREATE INDEX workflow_runs_continued ON workflow_runs (continued_run_id) WHERE continued_run_id IS NOT NULL;

-- One row per recorded handoff, or a null destination for a run with none.
-- A fresh follow-up has only the event link. Prose never creates a handoff.
CREATE VIEW workflow_run_handoffs WITH (security_invoker = true) AS
SELECT r.id AS run_id, r.account_id, r.status, coalesce(r.finished_at, r.updated_at) AS ended_at,
       link.id AS next_run_id, link.handed_at, coalesce(link.finished_in, false) AS finished_in,
       CASE WHEN r.status = 'canceled' AND c.caller->>'kind' = 'browser'
         AND c.caller->>'session_id' <> '' AND c.caller->>'id' <> ''
         AND c.agent_token_id IS NULL AND c.api_key_id IS NULL AND c.step IS NULL
         THEN c.at END AS owner_canceled_at
FROM workflow_runs r
LEFT JOIN LATERAL (
    SELECT e.* FROM workflow_run_events e
    WHERE e.run_id = r.id AND e.kind = 'cancel' ORDER BY e.id DESC LIMIT 1
) c ON true
LEFT JOIN LATERAL (
    SELECT coalesce(c.replaced_by, c.finished_in) AS id, c.at AS handed_at, c.finished_in IS NOT NULL AS finished_in
    WHERE coalesce(c.replaced_by, c.finished_in) IS NOT NULL
    UNION
    SELECT n.id, n.created_at, false FROM (
        SELECT id FROM workflow_runs WHERE retried_from_run_id = r.id
        UNION ALL SELECT id FROM workflow_runs WHERE continued_run_id = r.id
        UNION ALL SELECT run_id FROM workflow_run_events WHERE continued_run_id = r.id
    ) links JOIN workflow_runs n ON n.id = links.id
    WHERE n.account_id = r.account_id AND n.id <> r.id
) link ON true;
