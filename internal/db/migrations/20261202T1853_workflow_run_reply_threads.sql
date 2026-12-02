-- The email thread a run started from a proposal replies in (workflow.ReplyThreadOf).
--
-- A Voice Memo Received or Zach Email Task run that proposes a Factory Task answers Zach in an email
-- thread and records that answer (workflow_run_answers). The run Zach then approves knew nothing of
-- that thread, so when it landed nobody heard. A run proposal's runId (workflow_proposals.run_id) names the run that filed it; this
-- view follows it from the started run (or a retry of it) to that run's latest email answer with a
-- thread, checked answers first. It is read when the orchestrator starts and at each step, not
-- copied at approval: Zach can approve seconds after the email arrives, before its sender has
-- recorded it.
CREATE VIEW workflow_run_reply_threads WITH (security_invoker = true) AS
SELECT r.id AS run_id, r.account_id, p.id AS proposal_id, o.id AS origin_run_id, w.name AS origin_workflow,
       a.channel, a.thread_id, a.message_id, a.sent_at, a.checked
FROM workflow_runs r
CROSS JOIN LATERAL (
    WITH RECURSIVE chain (id, retried_from, depth) AS (
        SELECT r.id, r.retried_from_run_id, 0
        UNION ALL
        SELECT x.id, x.retried_from_run_id, c.depth + 1
        FROM chain c JOIN workflow_runs x ON x.id = c.retried_from
        WHERE c.depth < 20
    )
    SELECT wp.id, wp.run_id
    FROM chain c JOIN workflow_proposals wp ON wp.started_run_id = c.id AND wp.account_id = r.account_id
    ORDER BY c.depth
    LIMIT 1
) p
JOIN workflow_runs o ON o.id = CASE WHEN p.run_id ~* '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$' THEN p.run_id::uuid END
                    AND o.account_id = r.account_id AND o.id <> r.id
JOIN workflows w ON w.id = o.workflow_id
CROSS JOIN LATERAL (
    SELECT an.channel, an.thread_id, an.message_id, an.sent_at, an.checked
    FROM workflow_run_answers an
    WHERE an.run_id = o.id AND an.channel = 'email' AND an.thread_id <> ''
    ORDER BY an.checked DESC, an.sent_at DESC, an.id DESC
    LIMIT 1
) a;
COMMENT ON VIEW workflow_run_reply_threads IS 'For a run started from a run proposal (or a retry of one) whose proposing run answered in an email thread: that run, its workflow, and the thread its latest email answer went to (checked answers first). The run''s last step replies there.';
