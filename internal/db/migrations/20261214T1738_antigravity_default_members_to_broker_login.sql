-- On a host routed through Intelligence's gateway, the meters no longer read the host's own agy
-- sign-in, which usage names 'default' (agy does not say whose it is): only the broker login the
-- host leases, under its email. A model group member naming 'default' then sees only the last
-- reading from before the move, stale, and is never eligible, while the same Google account's
-- readings under its email are fresh.
--
-- Move each Antigravity member on 'default' to its account's enabled broker login when the
-- readings show they are one account: a run of each, in the same window, with the same percent
-- used (above 0) and the same reset, within 10 minutes of each other. Only an account with exactly
-- one such login moves; a 'default' that matches no broker login, or several, stays as it is.

-- Group editors read the revision before writing. Wait for edits already in progress and make
-- later editors read the new revision.
LOCK TABLE model_groups IN ACCESS EXCLUSIVE MODE;

WITH same AS (
    SELECT DISTINCT l.account_id, l.login
    FROM broker_provider_logins l
    JOIN usage_readings n ON n.provider = l.provider AND n.account = l.login
    JOIN usage_readings d ON d.provider = 'antigravity' AND d.account = 'default'
        AND d.window_id = n.window_id AND d.used_pct = n.used_pct AND d.used_pct > 0
        AND d.resets_at = n.resets_at
        AND d.first_observed <= n.last_observed + interval '10 minutes'
        AND n.first_observed <= d.last_observed + interval '10 minutes'
    WHERE l.provider = 'antigravity' AND l.enabled AND l.login <> 'default'
), target AS (
    SELECT account_id, min(login) AS login FROM same GROUP BY account_id HAVING count(*) = 1
), moved AS (
    UPDATE model_group_members m SET login = t.login
    FROM target t
    WHERE m.account_id = t.account_id AND m.provider = 'antigravity' AND m.login = 'default'
    RETURNING m.group_id
)
UPDATE model_groups SET revision = revision + 1 WHERE id IN (SELECT group_id FROM moved);
