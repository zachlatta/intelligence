-- One table for what somebody chose and for what there is one of, in place of eight: bot_comms_settings,
-- devbox_allowed_work, devbox_quote_defaults, devbox_spend_limit_server, devbox_spend_limits,
-- ephemeral_host_device_ids, owner_time_zones and provider_plan_settings. Each kind of row is one type of the package
-- internal/settings, which checks what it holds (docs/architecture.md, State).
--
-- The eight stay as they are, as a copy to look back at, and nothing here reads or writes them. The next release drops
-- them. One program outside this repository reads one: the data warehouse copies bot_comms_settings every few minutes. It
-- has to read settings before that release, or its copy of Channels stops.
-- deploy: restart (the version before this writes the eight tables, and would not see what is written here)
-- schema-growth: tables +1, columns +6, functions -1 (this takes the place of eight tables, which go in the next release)

CREATE TABLE settings (
    account_id bigint REFERENCES accounts(id) ON DELETE CASCADE,
    scope      text NOT NULL,
    key        text NOT NULL,
    value      jsonb NOT NULL,
    updated_by text NOT NULL DEFAULT '',
    updated_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE NULLS NOT DISTINCT (account_id, scope, key)
) WITH (fillfactor = 70);

COMMENT ON TABLE settings IS 'What somebody chose, and what there is one of: one row per setting, by scope and key. Each kind of row is one type of internal/settings, which checks value. Never a secret';
COMMENT ON COLUMN settings.account_id IS 'The account whose setting it is; NULL: the whole server''s, which every account reads when its scope is provider or devbox';
COMMENT ON COLUMN settings.scope IS 'provider: whether a provider''s plan is on, by its name (none: on); devbox: limits, server_limits, quote_defaults and device_ids; devbox_work: each workflow and repository that a devbox may take by itself; channels: bot_wakes; owner: time_zone';
COMMENT ON COLUMN settings.key IS 'Which setting of the scope. In devbox_work, <workflow id>/<owner>/<name>';
COMMENT ON COLUMN settings.value IS 'An object. A field that is null was not chosen, so the server''s value applies';
COMMENT ON COLUMN settings.updated_by IS 'Who chose it. Empty: nobody did, or only audit_log says who (a provider''s plan)';

ALTER TABLE settings ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON settings FOR SELECT USING (account_id = (SELECT current_account_id())
    OR (account_id IS NULL AND scope IN ('provider', 'devbox')));

INSERT INTO settings (account_id, scope, key, value, updated_by, updated_at)
SELECT NULL::bigint, 'provider', provider, jsonb_build_object('enabled', enabled), '', now()
FROM provider_plan_settings
UNION ALL
SELECT NULL, 'devbox', 'server_limits', jsonb_build_object('monthly_usd', monthly_usd, 'box_usd', box_usd, 'max_active', max_active), '', updated_at
FROM devbox_spend_limit_server
UNION ALL
SELECT account_id, 'devbox', 'limits', jsonb_build_object('monthly_usd', monthly_usd, 'box_usd', box_usd, 'max_active', max_active, 'auto_approve', auto_approve), updated_by, updated_at
FROM devbox_spend_limits
UNION ALL
SELECT account_id, 'devbox', 'quote_defaults', jsonb_build_object('min_ram_gib', min_ram_gib, 'min_cpus', min_cpus, 'max_hourly_usd', max_hourly_usd, 'locations', locations, 'prefer_fast', prefer_fast), updated_by, updated_at
FROM devbox_quote_defaults
UNION ALL
SELECT account_id, 'devbox', 'device_ids', jsonb_build_object('claude_machine_id', claude_machine_id, 'claude_user_id', claude_user_id,
    'codex_installation_id', codex_installation_id, 'antigravity_installation_id', antigravity_installation_id), '', created_at
FROM ephemeral_host_device_ids
UNION ALL
SELECT account_id, 'devbox_work', workflow_id || '/' || repository, jsonb_build_object('workflow_id', workflow_id, 'repository', repository), created_by, created_at
FROM devbox_allowed_work
UNION ALL
SELECT account_id, 'channels', 'bot_wakes', jsonb_build_object('paused', bot_comms_paused), updated_by, updated_at
FROM bot_comms_settings
UNION ALL
SELECT account_id, 'owner', 'time_zone', jsonb_build_object('time_zone', time_zone), '', reported_at
FROM owner_time_zones;

-- Every field of every row, read back. A difference stops the deploy, with nothing changed.
DO $$
DECLARE
    wrong text;
BEGIN
    SELECT string_agg(n || ' of ' || place, ', ') INTO wrong FROM (
        SELECT 'provider_plan_settings' AS place, count(*) AS n
        FROM provider_plan_settings o FULL JOIN (SELECT * FROM settings WHERE scope = 'provider') s ON s.key = o.provider
        WHERE (o.enabled, NULL::bigint) IS DISTINCT FROM ((s.value->>'enabled')::boolean, s.account_id)
        UNION ALL
        SELECT 'devbox_spend_limit_server', count(*)
        FROM devbox_spend_limit_server o FULL JOIN (SELECT * FROM settings WHERE scope = 'devbox' AND key = 'server_limits') s ON (s.account_id IS NULL) = o.only_row
        WHERE (o.monthly_usd, o.box_usd, o.max_active, o.updated_at)
            IS DISTINCT FROM ((s.value->>'monthly_usd')::float8, (s.value->>'box_usd')::float8, (s.value->>'max_active')::int, s.updated_at)
        UNION ALL
        SELECT 'devbox_spend_limits', count(*)
        FROM devbox_spend_limits o FULL JOIN (SELECT * FROM settings WHERE scope = 'devbox' AND key = 'limits') s ON s.account_id = o.account_id
        WHERE (o.monthly_usd, o.box_usd, o.max_active, o.auto_approve, o.updated_by, o.updated_at)
            IS DISTINCT FROM ((s.value->>'monthly_usd')::float8, (s.value->>'box_usd')::float8, (s.value->>'max_active')::int, (s.value->>'auto_approve')::boolean,
                s.updated_by, s.updated_at)
        UNION ALL
        SELECT 'devbox_quote_defaults', count(*)
        FROM devbox_quote_defaults o FULL JOIN (SELECT * FROM settings WHERE scope = 'devbox' AND key = 'quote_defaults') s ON s.account_id = o.account_id
        WHERE (o.min_ram_gib, o.min_cpus, o.max_hourly_usd, o.locations, o.prefer_fast, o.updated_by, o.updated_at)
            IS DISTINCT FROM ((s.value->>'min_ram_gib')::int, (s.value->>'min_cpus')::int, (s.value->>'max_hourly_usd')::float8,
                CASE WHEN s.value->>'locations' IS NOT NULL THEN ARRAY(SELECT jsonb_array_elements_text(s.value->'locations')) END,
                (s.value->>'prefer_fast')::boolean, s.updated_by, s.updated_at)
        UNION ALL
        SELECT 'ephemeral_host_device_ids', count(*)
        FROM ephemeral_host_device_ids o FULL JOIN (SELECT * FROM settings WHERE scope = 'devbox' AND key = 'device_ids') s ON s.account_id = o.account_id
        WHERE (o.claude_machine_id, o.claude_user_id, o.codex_installation_id, o.antigravity_installation_id, o.created_at)
            IS DISTINCT FROM (s.value->>'claude_machine_id', s.value->>'claude_user_id', s.value->>'codex_installation_id', s.value->>'antigravity_installation_id', s.updated_at)
        UNION ALL
        SELECT 'devbox_allowed_work', count(*)
        FROM devbox_allowed_work o FULL JOIN (SELECT * FROM settings WHERE scope = 'devbox_work') s
            ON s.account_id = o.account_id AND (s.value->>'workflow_id')::uuid = o.workflow_id AND s.value->>'repository' = o.repository
        WHERE (o.workflow_id || '/' || o.repository, o.created_by, o.created_at) IS DISTINCT FROM (s.key, s.updated_by, s.updated_at)
        UNION ALL
        SELECT 'bot_comms_settings', count(*)
        FROM bot_comms_settings o FULL JOIN (SELECT * FROM settings WHERE scope = 'channels' AND key = 'bot_wakes') s ON s.account_id = o.account_id
        WHERE (o.bot_comms_paused, o.updated_by, o.updated_at) IS DISTINCT FROM ((s.value->>'paused')::boolean, s.updated_by, s.updated_at)
        UNION ALL
        SELECT 'owner_time_zones', count(*)
        FROM owner_time_zones o FULL JOIN (SELECT * FROM settings WHERE scope = 'owner' AND key = 'time_zone') s ON s.account_id = o.account_id
        WHERE (o.time_zone, o.reported_at) IS DISTINCT FROM (s.value->>'time_zone', s.updated_at)
    ) places WHERE n > 0;
    IF wrong IS NOT NULL THEN
        RAISE EXCEPTION 'settings does not hold what the old tables do: % differ. Nothing was changed', wrong;
    END IF;
END
$$;

-- What read an old table reads settings. Each is as it was but for that.
CREATE OR REPLACE VIEW model_group_candidates WITH (security_invoker = true) AS
WITH cur AS MATERIALIZED (
 SELECT u.*,
        -- What a reading must still show for its window to count in a stale-meter fallback.
        coalesce(u.last_observed >= now() - interval '2 hours' AND u.resets_at > now()
                 AND u.remaining_pct > greatest(model_group_reserve_pct() + 10, 15), false) AS fallback_ok
 FROM usage_current u
), pooled AS (
 SELECT m.*, (SELECT count(*) FROM workflow_model_suggestions s
                  WHERE s.account_id=m.account_id AND s.provider=m.provider
                    AND s.login=m.login
                    -- Fable also spends the shared Claude weekly allowance.
                    AND (s.long_window=m.long_window OR
                         (m.provider='claude' AND m.long_window IN ('7d','fable/7d')
                          AND s.long_window IN ('7d','fable/7d')))
                    -- As long as a fallback may rest on an old reading.
                    AND s.created_at > now() - interval '2 hours'
                    -- A later reading shows much of the spend of earlier suggestions.
                    AND s.created_at > coalesce((SELECT min(u.last_observed) FROM cur u
                        WHERE u.provider=m.provider AND u.account=m.login
                          AND (u.window_id=m.long_window OR
                               (m.provider='claude' AND m.model LIKE 'claude-fable-%'
                                AND u.window_id IN ('7d','fable/7d')))), '-infinity'))
        -- Each charges 2 points of a 5-hour window, and the same work as a share of a
        -- longer one, but at least half a point: a weekly Claude meter moved about 0.15
        -- points per suggestion under a busy fleet.
        * coalesce((SELECT greatest(0.5, 36000.0 / u.window_seconds) FROM cur u
                    WHERE u.provider=m.provider AND u.account=m.login AND u.window_id=m.long_window
                      AND u.window_seconds > 0), 2) AS penalty
 FROM model_group_members m
), inputs AS (
 SELECT m.*, g.token, g.name AS group_name, g.revision, h.name AS host,
        c.remaining_pct,
        CASE WHEN fallback.used THEN windows.oldest ELSE c.last_observed END AS last_observed,
        c.resets_at,
        expected.pct AS expected_remaining_pct,
        -- An eligible score is above -95 (over the reserve left, at most 100 expected) and at most
        -- 100, so 200 off puts every fallback below every candidate with a fresh meter.
        headroom.remaining_pct - expected.pct - m.penalty - CASE WHEN fallback.used THEN 200 ELSE 0 END AS score,
        CASE
          WHEN standing.broken THEN 'broken'
          WHEN bpl.id IS NOT NULL THEN
            CASE
              WHEN bpl.login_expires_at IS NOT NULL AND bpl.login_expires_at < now() + interval '5 days' THEN 'expiring'
              ELSE 'active'
            END
          ELSE coalesce(pha.status, 'inactive')
        END AS host_auth_status,
        CASE
          WHEN EXISTS (SELECT 1 FROM settings ps WHERE ps.account_id IS NULL AND ps.scope='provider' AND ps.key=m.provider AND ps.value->>'enabled'='false') THEN 'Provider disabled'
          WHEN NOT m.enabled THEN 'Disabled'
          WHEN m.eligible_until <= now() THEN 'Plan ended'
          WHEN NOT h.connected AND h.paseo_error <> '' THEN 'Host not connected to Paseo'
          WHEN NOT EXISTS (SELECT 1 FROM jsonb_array_elements(h.providers) p
                           WHERE p->>'name'=m.provider AND p->>'available'='true') THEN 'Provider unavailable'
          WHEN NOT EXISTS (SELECT 1 FROM provider_models p WHERE p.host=h.name AND p.provider=m.provider
                           AND p.id=m.model AND ((cardinality(p.thinking)=0 AND m.thinking='') OR m.thinking=ANY(p.thinking))) THEN 'Model or thinking unavailable'
          WHEN standing.broken THEN 'Login broken'
          WHEN NOT standing.active AND NOT standing.switchable THEN 'Inactive login'
          WHEN c.remaining_pct IS NULL OR (c.stale AND NOT fallback.used) OR up.window_left_pct IS NULL THEN 'Meter unknown or stale'
          WHEN limits.fable AND (shared.remaining_pct IS NULL OR (shared.stale AND NOT fallback.used) OR shared.resets_at IS NULL
                               OR scoped.remaining_pct IS NULL OR (scoped.stale AND NOT fallback.used) OR scoped.resets_at IS NULL) THEN 'Fable or shared weekly meter unknown or stale'
          WHEN headroom.remaining_pct <= model_group_reserve_pct() THEN 'Quota reserve'
          WHEN windows.short_blocked OR (windows.short_stale AND NOT fallback.used) THEN 'Short-window quota unavailable'
          WHEN headroom.remaining_pct - m.penalty <= model_group_reserve_pct()
            OR charged.least_left <= model_group_reserve_pct() THEN 'Quota reserved for recent suggestions'
          WHEN NOT standing.active THEN 'Needs login switch'
          WHEN fallback.used THEN 'Stale meter fallback'
          ELSE '' END AS reason
 FROM pooled m JOIN model_groups g ON g.id=m.group_id AND g.account_id=m.account_id AND g.deleted_at IS NULL
 JOIN host_keys k ON k.account_id=m.account_id JOIN hosts h ON h.name=k.host
 LEFT JOIN plan_host_auth pha ON pha.host=h.name AND pha.provider=m.provider AND pha.account=m.login
 LEFT JOIN usage_sources gw ON gw.host=h.name AND gw.provider=m.provider AND gw.account=''
   AND gw.gateway AND gw.ok AND (h.connected OR gw.received_at > now() - interval '15 minutes')
 LEFT JOIN broker_provider_logins bpl ON gw.host IS NOT NULL AND bpl.account_id=m.account_id
   AND bpl.provider=m.provider AND bpl.login=m.login AND bpl.enabled
   -- The gateway, not the host, calls with the broker's login, so a connected host's late usage
   -- read says nothing about one that works.
   AND (gw.received_at > now() - interval '15 minutes' OR bpl.status='active')
 LEFT JOIN cur c ON c.provider=m.provider AND c.account=m.login AND c.window_id=m.long_window
 LEFT JOIN LATERAL (
   SELECT r.resets_at, r.last_observed, r.used_pct
   FROM usage_readings r
   WHERE c.provider IS NOT NULL
     AND c.window_seconds > 0 AND c.resets_at IS NOT NULL AND NOT c.elapsed
     AND r.provider = c.provider AND r.account = c.account AND r.window_id = c.window_id
     AND r.last_observed < c.last_observed
   ORDER BY r.first_observed DESC LIMIT 1
 ) prior ON true
 CROSS JOIN LATERAL (
   SELECT CASE
     WHEN c.provider IS NULL OR c.window_seconds IS NULL OR c.window_seconds <= 0 OR c.resets_at IS NULL OR c.elapsed
       THEN NULL::numeric
     WHEN c.used_pct > 0 AND prior.used_pct > 0
       AND extract(epoch FROM c.resets_at - c.last_observed) < c.window_seconds - 60
       AND extract(epoch FROM prior.resets_at - prior.last_observed) < c.window_seconds - 60
       AND prior.last_observed >= c.last_observed - interval '15 minutes'
       AND prior.resets_at > c.last_observed
       AND c.resets_at > prior.resets_at + interval '1 minute'
     THEN 0::numeric
     ELSE 100 * extract(epoch FROM greatest(c.resets_at - now(), interval '0')) / c.window_seconds
   END AS window_left_pct
 ) up
 CROSS JOIN LATERAL (SELECT m.provider='claude' AND m.model LIKE 'claude-fable-%' AS fable) limits
 LEFT JOIN cur shared ON limits.fable AND shared.provider=m.provider AND shared.account=m.login AND shared.window_id='7d'
 LEFT JOIN cur scoped ON limits.fable AND scoped.provider=m.provider AND scoped.account=m.login AND scoped.window_id='fable/7d'
 CROSS JOIN LATERAL (SELECT least(c.remaining_pct, shared.remaining_pct, scoped.remaining_pct) AS remaining_pct) headroom
 CROSS JOIN LATERAL (
   SELECT CASE
     WHEN up.window_left_pct IS NULL THEN NULL
     -- When the plan's eligible_until expires before the window resets, cap the remaining
     -- horizon at eligible_until so expiring quota is spent before the plan ends.
     WHEN m.eligible_until IS NOT NULL AND m.eligible_until < c.resets_at
       THEN 100 * extract(epoch FROM greatest(m.eligible_until - now(), interval '0')) / nullif(c.window_seconds, 0)
     ELSE up.window_left_pct
   END AS pct
 ) expected
 CROSS JOIN LATERAL (SELECT
   (bpl.id IS NOT NULL AND (bpl.status = 'needs_enroll'
    OR (bpl.status = 'refresh_failing' AND bpl.access_expires_at <= now()))) AS bpl_broken
 ) gw_auth
 CROSS JOIN LATERAL (SELECT
   (coalesce(pha.active, false) OR (bpl.id IS NOT NULL AND NOT gw_auth.bpl_broken)) AS active,
   coalesce(pha.switchable, false) AS switchable,
   (coalesce(pha.status = 'broken', false)
    OR gw_auth.bpl_broken
    OR EXISTS (SELECT 1 FROM login_incidents li WHERE li.host=h.name AND li.provider=m.provider
               AND li.login=m.login AND li.resolved_at IS NULL)) AS broken
 ) standing
 -- The windows that limit the member: its own, both of Fable's weeks, and the pool's shorter ones.
 CROSS JOIN LATERAL (
   SELECT array_agg(w.window_id) AS ids, min(w.last_observed) AS oldest,
          coalesce(bool_or(w.stale), false) AS stale,
          coalesce(bool_and(w.fallback_ok), false) AS fallback_ok,
          coalesce(bool_or(w.short AND (w.remaining_pct IS NULL OR w.resets_at IS NULL
                                        OR w.remaining_pct<=model_group_reserve_pct())), false) AS short_blocked,
          coalesce(bool_or(w.short AND w.stale), false) AS short_stale
   FROM (SELECT gate.*, coalesce(gate.window_id<>m.long_window
                  AND ((regexp_replace(gate.window_id,'[^/]+$','')=regexp_replace(m.long_window,'[^/]+$','')
                        AND (gate.window_seconds<c.window_seconds OR gate.window_seconds IS NULL))
                       OR (limits.fable AND gate.window_id='5h')), false) AS short
         FROM cur gate WHERE gate.provider=m.provider AND gate.account=m.login) w
   WHERE w.short OR w.window_id=m.long_window OR (limits.fable AND w.window_id IN ('7d','fable/7d'))
 ) windows
 -- A login in use whose meter went quiet keeps serving on its last reading for up to 2 hours, when
 -- every window that limits the member allows it and nothing says the login itself is in trouble.
 CROSS JOIN LATERAL (SELECT
   windows.stale AND windows.fallback_ok AND standing.active AND NOT standing.broken
   AND (bpl.id IS NOT NULL OR coalesce(pha.login_expires_at > now(), true))
   AND NOT EXISTS (SELECT 1 FROM broker_provider_logins b LEFT JOIN gateway_login_state st ON st.login_id=b.id
                   WHERE b.account_id=m.account_id AND b.provider=m.provider AND b.login=m.login
                     AND (b.status<>'active' OR b.login_expires_at <= now() OR st.cooling_until > now()))
   AND NOT EXISTS (SELECT 1 FROM gateway_holds gh
                   WHERE gh.account_id=m.account_id AND gh.provider=m.provider AND gh.login=m.login
                     AND gh.scope='group' AND starts_with(m.long_window, gh.name || '/') AND gh.held)
   AND NOT EXISTS (SELECT 1 FROM login_incidents li JOIN host_keys ik ON ik.host=li.host AND ik.account_id=m.account_id
                   WHERE li.provider=m.provider AND li.login IN (m.login, '') AND li.resolved_at IS NULL) AS used
 ) fallback
 -- What a fallback has left in its tightest window: each one's last reading less the suggestions
 -- made since it that spend it, at penalty's rates. A window with no pool in its name is spent by
 -- every model of the login; Claude's plain and Fable windows are charged for each other's.
 CROSS JOIN LATERAL (SELECT CASE WHEN fallback.used THEN (
   SELECT min(w.remaining_pct - CASE WHEN w.window_seconds > 0 THEN greatest(0.5, 36000.0 / w.window_seconds) ELSE 2 END * (
            SELECT count(*) FROM workflow_model_suggestions s
            WHERE s.account_id=m.account_id AND s.provider=m.provider AND s.login=m.login
              AND s.created_at > w.last_observed
              AND (w.window_id NOT LIKE '%/%'
                   OR regexp_replace(s.long_window,'[^/]+$','')=regexp_replace(w.window_id,'[^/]+$','')
                   OR (m.provider='claude' AND w.window_id LIKE 'fable/%' AND s.long_window NOT LIKE '%/%'))))
   FROM cur w WHERE w.provider=m.provider AND w.account=m.login AND w.window_id=ANY(windows.ids)
 ) END AS least_left) charged
)
SELECT *, reason IN ('', 'Stale meter fallback') AS eligible, reason='Needs login switch' AS needs_switch
FROM inputs;

CREATE OR REPLACE VIEW plan_subscriptions WITH (security_invoker = true) AS
SELECT coalesce(b.provider,a.provider) AS provider, coalesce(b.login,a.account) AS login
FROM usage_accounts a FULL JOIN broker_provider_logins b
  ON b.provider = a.provider AND b.login = a.account
WHERE coalesce(b.login,a.account) NOT IN ('','default')
  AND lower(coalesce(nullif(b.plan,''),a.plan,'')) NOT IN ('free','inactive')
  AND NOT EXISTS (SELECT 1 FROM settings p
                  WHERE p.account_id IS NULL AND p.scope = 'provider' AND p.key = coalesce(b.provider,a.provider) AND p.value->>'enabled' = 'false')
  AND (b.enabled OR (b.id IS NULL AND EXISTS (
      SELECT 1 FROM usage_sources s WHERE s.provider = a.provider AND s.account = a.account
      AND s.auth_source <> 'broker' AND s.received_at >= now() - interval '168 hours'
  )));

CREATE OR REPLACE VIEW workflow_proposal_status WITH (security_invoker = true) AS
SELECT p.id, p.account_id, p.proposer, p.operation, p.workflow_id, p.summary, p.proposed_by, p.run_id,
    p.withdraw_reason, p.replaces_id, p.before_state, p.proposed_state, p.after_state, p.status,
    p.created_at, p.expires_at, p.decided_at, p.undone_at, p.undo_state, p.input, p.started_run_id,
    CASE
    WHEN p.status <> 'pending' THEN p.status
    WHEN p.expires_at <= now() THEN 'expired'
    WHEN p.operation IN ('update', 'delete', 'run') AND p.before_state IS DISTINCT FROM
        jsonb_build_object('name', w.name, 'description', w.description,
          'version', w.version, 'isDefault', w.is_default,
          'deleted', w.deleted_at IS NOT NULL, 'definition', v.definition) THEN 'stale'
    WHEN p.operation IN ('bot_update', 'bot_delete') AND (
        b.id IS NULL
        OR b.deleted_at IS NOT NULL
        OR (p.before_state ? 'updatedAt' AND (p.before_state->>'updatedAt')::timestamptz IS DISTINCT FROM b.updated_at)
    ) THEN 'stale'
    WHEN p.operation = 'bot_unarchive' AND (
        b.id IS NULL
        OR b.deleted_at IS NULL
        OR (p.before_state ? 'updatedAt' AND (p.before_state->>'updatedAt')::timestamptz IS DISTINCT FROM b.updated_at)
    ) THEN 'stale'
    WHEN p.operation = 'channel_post' AND NOT channel_post_fresh(p.account_id, p.proposed_state) THEN 'stale'
    WHEN p.operation IN ('schedule_pause','schedule_resume','schedule_run','schedule_delete') AND NOT EXISTS (
        SELECT 1 FROM workflow_schedules s WHERE s.account_id = p.account_id AND s.id = p.object_id::uuid
          AND s.status = p.before_state->>'status' AND s.status <> 'ended'
          AND s.revision = (p.before_state->>'revision')::integer
          AND schedule_action_approval(s) = p.before_state->'approval'
          AND (p.operation IN ('schedule_pause','schedule_delete')
               OR (s.approved_at IS NOT NULL AND s.pending_host IS NULL AND s.pending_model IS NULL))
    ) THEN 'stale'
    WHEN p.operation IN ('workflow_update', 'schedule_update')
        AND public.workflow_proposal_group_changed(p.account_id, p.operation, p.before_state) THEN 'stale'
    WHEN p.operation IN ('bot_routine_create', 'bot_routine_update', 'bot_routine_delete') AND (b.id IS NULL OR b.deleted_at IS NOT NULL) THEN 'stale'
    WHEN p.operation IN ('bot_routine_update', 'bot_routine_delete') AND p.before_state IS DISTINCT FROM
        (SELECT bot_routine_state(r) FROM bot_routines r WHERE r.id = p.object_id::uuid) THEN 'stale'
    WHEN p.operation IN ('model_group_update', 'model_group_delete') AND NOT EXISTS (
        SELECT 1 FROM model_groups g WHERE g.id = p.object_id::uuid AND g.deleted_at IS NULL AND g.revision = (p.before_state->>'revision')::int) THEN 'stale'
    WHEN p.operation = 'plan_update' AND (p.before_state->>'enabled')::boolean IS DISTINCT FROM
        coalesce((SELECT (s.value->>'enabled')::boolean FROM settings s WHERE s.account_id IS NULL AND s.scope = 'provider' AND s.key = p.object_id), true) THEN 'stale'
    ELSE 'pending'
END AS effective_status,
    p.host,
    p.reject_reason,
    p.repo,
    p.secret_slots,
    p.revision,
    p.approved_at,
    p.approved_by,
    p.decided_by,
    p.decided_agent_token_id,
    p.decided_agent_id,
    p.filed_by_agent_id,
    p.bot_id,
    coalesce(b.slug, p.proposed_state->>'slug', p.before_state->>'slug', '') AS bot_slug,
    coalesce(b.name, p.proposed_state->>'name', p.before_state->>'name', '') AS bot_name,
    p.reason,
    p.auto_approved_action,
    p.filed_by_bot_id,
    p.object_id,
    p.pre_approval,
    p.owner_bot_id,
    coalesce(b.emoji, p.proposed_state->>'emoji', p.before_state->>'emoji', '') AS bot_emoji
FROM workflow_proposals p
LEFT JOIN workflows w ON w.id = p.workflow_id
LEFT JOIN workflow_versions v ON v.workflow_id = w.id AND v.version = w.version
LEFT JOIN bots b ON b.id = p.bot_id;

CREATE OR REPLACE FUNCTION devbox_allows(p_account bigint, p_workflow uuid, p_run uuid, p_directories text[]) RETURNS boolean
LANGUAGE sql STABLE AS $$
    WITH RECURSIVE lineage AS (
        SELECT r.id, r.schedule_id, r.burst_barred, r.retried_from_run_id, r.continued_run_id
        FROM workflow_runs r WHERE r.id = p_run
        UNION
        SELECT r.id, r.schedule_id, r.burst_barred, r.retried_from_run_id, r.continued_run_id
        FROM lineage l JOIN workflow_runs r ON r.id IN (l.retried_from_run_id, l.continued_run_id)
    ), origins AS (
        SELECT w.dir, github_repository(hr.origin_url) AS repository
        FROM unnest(p_directories) w(dir)
        LEFT JOIN host_repositories hr ON hr.directory = w.dir AND hr.origin_url <> ''
            AND hr.host IN (SELECT k.host FROM host_keys k WHERE k.account_id = p_account)
    )
    SELECT coalesce(cardinality(p_directories), 0) > 0
        AND NOT EXISTS (SELECT 1 FROM lineage WHERE schedule_id IS NOT NULL OR burst_barred NOT IN ('', 'landing'))
        AND NOT EXISTS (SELECT 1 FROM workflow_runs r WHERE r.id = p_run AND r.burst_barred = 'landing'
            AND r.status NOT IN ('succeeded', 'failed', 'canceled'))
        AND NOT EXISTS (SELECT 1 FROM origins o WHERE NOT EXISTS (
            SELECT 1 FROM settings a
            WHERE a.account_id = p_account AND a.scope = 'devbox_work' AND a.key = p_workflow || '/' || o.repository))
$$;

COMMENT ON FUNCTION devbox_allows(bigint, uuid, uuid, text[]) IS 'Whether the system may put a run on a burst devbox: its workflow is listed in settings (scope devbox_work) for the repository of every directory it works in, neither it nor a run it retries or continues was started by a schedule or came back from a box for a missing login, and it has not left a box to land';

-- No program calls it.
DROP FUNCTION eval_plan_candidate(bigint, text, text, text, text, text, text, boolean, timestamptz);

COMMENT ON TABLE bot_comms_settings IS 'Frozen: a copy from before settings (scope channels, key bot_wakes) took its place. The next release drops it, once the data warehouse reads settings';
COMMENT ON TABLE devbox_allowed_work IS 'Frozen: a copy from before settings (scope devbox_work) took its place. The next release drops it';
COMMENT ON TABLE devbox_quote_defaults IS 'Frozen: a copy from before settings (scope devbox, key quote_defaults) took its place. The next release drops it';
COMMENT ON TABLE devbox_spend_limit_server IS 'Frozen: a copy from before settings (scope devbox, key server_limits) took its place. The next release drops it';
COMMENT ON TABLE devbox_spend_limits IS 'Frozen: a copy from before settings (scope devbox, key limits) took its place. The next release drops it';
COMMENT ON TABLE ephemeral_host_device_ids IS 'Frozen: a copy from before settings (scope devbox, key device_ids) took its place. The next release drops it';
COMMENT ON TABLE owner_time_zones IS 'Frozen: a copy from before settings (scope owner, key time_zone) took its place. The next release drops it';
COMMENT ON TABLE provider_plan_settings IS 'Frozen: a copy from before settings (scope provider) took its place. The next release drops it';
