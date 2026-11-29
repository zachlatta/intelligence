-- Grimm's seed directive now lets a session land its own desk work/YYYY-MM-DD-* notes on desk main
-- with desk's bin/land (Zach, 2026-11-29). Each active session whose seed rule is still
-- Intelligence's untouched old text gets the new rule as a fresh directive, and the old one is
-- removed: a fresh seq is pushed to running workers with their next message, as any new directive
-- is. Both changes go in the session's activity feed as the API's directive_remove and
-- directive_add events would. A manager already running only had the old rule in its prompt, so
-- each migrated session also gets one manager wakeup quoting the new rule: it wakes the manager
-- (wakes_manager), because the rule changes what it must do before archiving workers or ending,
-- and an idle session may see no other update first. A seed rule the human removed, a rule anyone
-- else wrote, and archived sessions are left alone.
-- The new text must match grimm.SeedDirective.
WITH old AS (
    UPDATE grimm_directives d SET removed_at = now()
    FROM grimm_sessions s
    WHERE s.id = d.session_id AND s.status = 'active'
      AND d.added_by = 'intelligence' AND d.removed_at IS NULL
      AND d.text = 'Never push, deploy, publish, open pull requests or send external messages.'
    RETURNING d.session_id, d.account_id, d.seq, d.text
), added AS (
    INSERT INTO grimm_directives (session_id, account_id, seq, text, added_by)
    SELECT o.session_id, o.account_id,
           (SELECT coalesce(max(x.seq), 0) + 1 FROM grimm_directives x WHERE x.session_id = o.session_id),
           'Never push, deploy, publish, open pull requests or send external messages. One exception: in desk, land this session''s own work/YYYY-MM-DD-* notes on desk main with desk''s bin/land, after a secrets check and transient cleanup (desk AGENTS.md), and do so before archiving or ending the session. Never push other repositories or other files; production changes go through workflows.',
           'intelligence'
    FROM old o
    RETURNING session_id, account_id, seq, text
), replaced AS (
    SELECT a.session_id, a.account_id, a.seq, a.text, o.seq AS old_seq, o.text AS old_text
    FROM added a JOIN old o USING (session_id)
), logged AS (
    -- One insert, so the removal is logged before the addition. The new text is ASCII, so left()
    -- cuts it at 200 bytes with the ellipsis, as grimm's cut does.
    INSERT INTO grimm_events (session_id, account_id, actor, event, level, text, data)
    SELECT session_id, account_id, 'intelligence', event, 'info', text, data
    FROM (
        SELECT session_id, account_id, 1 AS ord, 'directive_remove' AS event,
               'Removed directive #' || old_seq || ': ' || old_text AS text,
               jsonb_build_object('seq', old_seq) AS data
        FROM replaced
        UNION ALL
        SELECT session_id, account_id, 2, 'directive_add',
               'Added directive #' || seq || ': ' || left(text, 200) || ' …',
               jsonb_build_object('seq', seq, 'pushedTo', '[]'::jsonb)
        FROM replaced
    ) e
    ORDER BY session_id, ord
)
INSERT INTO grimm_wakeups (session_id, account_id, worker, summary, detail, wakes_manager)
SELECT session_id, account_id, '', 'seed directive updated: landing desk notes allowed',
       'The session''s seed directive changed. Directive #' || seq || ' replaces #' || old_seq || ' and updates your Limits: ' || text ||
       ' So in desk, land your own and your workers'' work/YYYY-MM-DD-* notes with bin/land before archiving workers or ending the session. Running workers get the new rule with their next message.',
       true
FROM replaced;
