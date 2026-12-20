-- The owner's path for a static proxy secret (README "Secret broker", Proxy secrets from the
-- account page): two read-only views over the secret catalog and its grants, so the page (and any
-- /api/sql client) reads what an entry's policy is, whether this page may grant it, and what each
-- workflow's runs would get. Neither holds or reveals a value: the catalog never has one. Nothing
-- here changes a row, a grant or the secret broker's role.
--
-- proxy_secret_policy: each static catalog entry with its proxy rule spelled out, its approval
-- (set, or its sensitivity's default), whether the owner page may grant it (eligible: delivered
-- only by proxy, high or spend, approved at least once per run, a narrow path and explicit methods,
-- a header template holding only the value, an item id), why not (ineligible_reason), its live
-- grants and the V2 workflows that declare it.
--
-- proxy_secret_workflow_access: each static catalog entry with each of the account's workflows: is
-- it V2, does its current definition declare the entry, how far its runs reach (project_mode, the
-- fixed project's repository or the mapped repositories), the workflow's own grant, the live
-- broader grants (account-wide, repository) that also reach it, which grant decides for its runs as
-- the broker picks it, the terms they get, and review_digest: a digest of every term a review
-- shows (the entry's whole policy and identity, the workflow's version, its own grant, the broader
-- grants), which the grant route checks again in its transaction, so a stale review grants nothing.

CREATE VIEW proxy_secret_policy WITH (security_invoker = true) AS
SELECT c.id AS catalog_id,
       c.account_id,
       c.name,
       c.vault_item_id,
       c.field,
       c.kind,
       c.delivery_default,
       c.proxy_rule ->> 'host' AS host,
       coalesce(c.proxy_rule ->> 'path_prefix', '') AS path_prefix,
       coalesce(c.proxy_rule -> 'methods', '[]'::jsonb) AS methods,
       btrim(split_part(coalesce(c.proxy_rule ->> 'header', ''), ':', 1)) AS header_name,
       c.proxy_rule ->> 'header' AS header_template,
       c.sensitivity,
       c.approval AS approval_set,
       x.approval,
       extract(epoch FROM c.max_lease)::bigint AS max_lease_seconds,
       c.created_by,
       c.created_at,
       c.updated_at,
       r.reason IS NULL AS eligible,
       r.reason AS ineligible_reason,
       coalesce(g.grants, '[]'::jsonb) AS live_grants,
       coalesce(dcl.workflows, '[]'::jsonb) AS declared_by
FROM secret_catalog c
CROSS JOIN LATERAL (
    SELECT coalesce(c.approval, CASE c.sensitivity WHEN 'low' THEN 'none' WHEN 'spend' THEN 'per_use' ELSE 'per_run' END) AS approval
) x
CROSS JOIN LATERAL (
    SELECT CASE
        WHEN c.delivery_default <> 'proxy' THEN 'its default delivery puts the value in a run''s container: only a proxy entry is granted here'
        WHEN c.proxy_rule IS NULL THEN 'it has no proxy rule'
        WHEN c.sensitivity = 'low' THEN 'its sensitivity is low: only high or spend entries are granted here'
        WHEN x.approval = 'none' THEN 'it needs no approval: only entries approved at least once per run are granted here'
        WHEN coalesce(c.proxy_rule ->> 'path_prefix', '') IN ('', '/') THEN 'its proxy rule allows every path: it needs a narrow path prefix'
        WHEN (CASE WHEN jsonb_typeof(c.proxy_rule -> 'methods') = 'array' THEN jsonb_array_length(c.proxy_rule -> 'methods') ELSE 0 END) = 0 THEN 'its proxy rule allows every method: it needs a list of methods'
        WHEN coalesce(c.proxy_rule ->> 'header', '') !~ '^[A-Za-z][A-Za-z0-9-]{0,63}: ((Bearer|Token|Bot) )?\{\{value\}\}$'
            THEN 'its header template holds more than the value'
        WHEN lower(c.field) IN ('notes', 'totp', 'uri', 'username') THEN 'it reads the item''s ' || lower(c.field) || ', not a secret field'
        WHEN c.vault_item_id !~* '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$' THEN 'its Vaultwarden reference is not an item id'
    END AS reason
) r
LEFT JOIN LATERAL (
    SELECT jsonb_agg(jsonb_build_object(
               'id', sg.id, 'principal_kind', sg.principal_kind, 'principal', sg.principal,
               'workflow_name', wf.name, 'approval', sg.approval, 'delivery', sg.delivery,
               'expires_at', sg.expires_at, 'granted_by', sg.granted_by, 'granted_at', sg.granted_at)
               ORDER BY sg.principal_kind, sg.principal) AS grants
    FROM secret_grants sg
    LEFT JOIN workflows wf ON sg.principal_kind = 'workflow' AND wf.id::text = sg.principal AND wf.account_id = sg.account_id
    -- v2_workflows (standing read) is PDW's only: the broker never matches it for a static entry.
    WHERE sg.catalog_id = c.id AND sg.revoked_at IS NULL AND (sg.expires_at IS NULL OR sg.expires_at > now())
      AND sg.principal_kind IN ('workflow', 'repo', 'account_default')
) g ON true
LEFT JOIN LATERAL (
    SELECT jsonb_agg(jsonb_build_object('id', w.id, 'name', w.name) ORDER BY w.name, w.id) AS workflows
    FROM workflows w
    JOIN workflow_versions v ON v.workflow_id = w.id AND v.version = w.version
    WHERE w.account_id = c.account_id AND w.deleted_at IS NULL
      AND coalesce(v.definition ->> 'runtime', '') IN ('v2', 'container')
      AND jsonb_typeof(v.definition -> 'secrets') = 'array' AND v.definition -> 'secrets' ? c.name
) dcl ON true
WHERE c.engine = 'static';

COMMENT ON VIEW proxy_secret_policy IS
    'Each static secret catalog entry (a Vaultwarden item reference, never a value) with its proxy rule spelled out (host, path_prefix, methods, header_name, header_template), its approval (set, or by sensitivity), eligible (the account page may grant it: proxy only, high or spend, approval per_run or per_use, a narrow path, explicit methods, a header template holding only {{value}}, an item id) with ineligible_reason, its live grants and the V2 workflows whose definition declares it. An item reference is not proof the broker can read the item.';

CREATE VIEW proxy_secret_workflow_access WITH (security_invoker = true) AS
SELECT c.id AS catalog_id,
       w.account_id,
       c.name AS catalog_name,
       w.id AS workflow_id,
       w.name AS workflow_name,
       w.version AS workflow_version,
       d.v2,
       d.declared,
       d.mode AS project_mode,
       rp.clone AS fixed_repo,
       d.routes AS project_repos,
       pol.eligible,
       pol.approval AS catalog_approval,
       g.id AS grant_id,
       g.approval AS grant_approval,
       g.delivery AS grant_delivery,
       g.expires_at AS grant_expires_at,
       g.granted_by AS grant_granted_by,
       g.granted_at AS grant_granted_at,
       CASE
           WHEN NOT d.v2 THEN 'not_v2'
           WHEN g.id IS NULL THEN 'none'
           WHEN g.live AND (g.expires_at IS NULL OR coalesce(g.delivery, 'proxy') <> 'proxy') THEN 'broader'
           WHEN g.live THEN 'granted'
           ELSE 'expired'
       END AS state,
       coalesce(b.grants, '[]'::jsonb) AS broader_grants,
       CASE
           WHEN gov.kind IS NOT NULL THEN gov.kind
           WHEN rp.names IS NULL AND b.repo_grants > 0 THEN 'repo'
           ELSE 'none'
       END AS covered_by,
       (gov.n > 1 AND (gov.approval IS NULL OR gov.delivery IS NULL)) AS coverage_ambiguous,
       CASE WHEN gov.n IS NULL OR gov.n = 0 THEN NULL ELSE gov.approval END AS effective_approval,
       CASE WHEN gov.n IS NULL OR gov.n = 0 THEN NULL ELSE gov.delivery END AS effective_delivery,
       (d.v2 AND d.declared AND gov.kind IS NOT NULL) AS runs_get_secret,
       coalesce(p.pending, 0) AS pending_approvals,
       md5(jsonb_build_array(
           c.id, c.name, c.vault_item_id, c.field, c.kind, c.delivery_default, c.proxy_rule, c.sensitivity,
           c.approval, c.max_lease::text, c.updated_at,
           w.id, w.version, w.deleted_at,
           g.id, g.approval, g.delivery, g.expires_at,
           coalesce(b.grants, '[]'::jsonb))::text) AS review_digest
FROM secret_catalog c
JOIN proxy_secret_policy pol ON pol.catalog_id = c.id
JOIN workflows w ON w.account_id = c.account_id AND w.deleted_at IS NULL
JOIN workflow_versions v ON v.workflow_id = w.id AND v.version = w.version
CROSS JOIN LATERAL (
    SELECT x.v2,
           (x.v2 AND jsonb_typeof(v.definition -> 'secrets') = 'array' AND v.definition -> 'secrets' ? c.name) AS declared,
           coalesce(v.definition -> 'project' ->> 'mode', '') AS mode,
           CASE WHEN v.definition -> 'project' ->> 'mode' = 'fixed'
                THEN nullif(btrim(coalesce(v.definition -> 'project' ->> 'directory', '')), '') END AS dir,
           CASE WHEN v.definition -> 'project' ->> 'mode' = 'map' AND jsonb_typeof(v.definition -> 'project' -> 'routes') = 'array'
                THEN ARRAY(SELECT DISTINCT r ->> 'directory' FROM jsonb_array_elements(v.definition -> 'project' -> 'routes') r
                           WHERE coalesce(r ->> 'directory', '') <> '' ORDER BY 1)
                ELSE ARRAY[]::text[] END AS routes
    FROM (SELECT coalesce(v.definition ->> 'runtime', '') IN ('v2', 'container') AS v2) x
) d
-- The fixed project's names, as workflow.v2RepoURL and canonicalRepo make them (workflow_pdw_access).
CROSS JOIN LATERAL (
    SELECT regexp_match(d.dir, '^(?:https://github\.com/|github\.com/|git@github\.com:|ssh://git@github\.com/)([A-Za-z0-9][A-Za-z0-9-]*)/([A-Za-z0-9._-]+?)(?:\.git)?/*$', 'i') AS m
) gh
CROSS JOIN LATERAL (
    SELECT x.clone,
           CASE WHEN x.clone IS NULL THEN NULL
                WHEN gh.m IS NOT NULL THEN ARRAY[x.clone, gh.m[2], lower('github.com/' || gh.m[1] || '/' || gh.m[2])]
                ELSE ARRAY[x.clone, regexp_replace(x.clone, '^.*/', '')] END AS names
    FROM (SELECT CASE WHEN d.dir IS NULL THEN NULL
                      WHEN gh.m IS NOT NULL THEN 'https://github.com/' || gh.m[1] || '/' || gh.m[2]
                      ELSE regexp_replace(regexp_replace(d.dir, '/+$', ''), '\.git$', '') END AS clone) x
) rp
CROSS JOIN LATERAL (
    SELECT CASE pol.approval WHEN 'none' THEN 0 WHEN 'per_run' THEN 1 ELSE 2 END AS rank
) cr
LEFT JOIN LATERAL (
    SELECT sg.*, (sg.expires_at IS NULL OR sg.expires_at > now()) AS live
    FROM secret_grants sg
    WHERE sg.catalog_id = c.id AND sg.principal_kind = 'workflow' AND sg.principal = w.id::text AND sg.revoked_at IS NULL
) g ON true
LEFT JOIN LATERAL (
    -- The live broader grants that reach the workflow's runs: the account's, and its fixed
    -- project's repository's (with no fixed project, every repository grant may).
    SELECT jsonb_agg(jsonb_build_object(
               'id', sg.id, 'principal_kind', sg.principal_kind, 'principal', sg.principal,
               'approval', sg.approval, 'delivery', sg.delivery, 'expires_at', sg.expires_at)
               ORDER BY sg.principal_kind DESC, sg.principal, sg.id) AS grants,
           count(*) FILTER (WHERE sg.principal_kind = 'repo') AS repo_grants
    FROM secret_grants sg
    WHERE sg.catalog_id = c.id AND sg.principal_kind IN ('account_default', 'repo') AND sg.revoked_at IS NULL
      AND (sg.expires_at IS NULL OR sg.expires_at > now())
      AND (sg.principal_kind = 'account_default' OR rp.names IS NULL OR sg.principal = ANY (rp.names))
) b ON true
LEFT JOIN LATERAL (
    -- The grants that decide for every run of the workflow, as the broker picks them: its own
    -- while live, else its fixed project's repository's, else the account's. A run's request is
    -- for proxy delivery, the strongest, so it is proxy unless the deciding grant pins another;
    -- the approval is never below the catalog's. Repository grants under several names can tie
    -- (the broker takes whichever it reads first): a term they differ in is NULL.
    SELECT min(t.kind) AS kind, count(*) AS n,
           CASE WHEN count(DISTINCT t.approval) = 1 THEN min(t.approval) END AS approval,
           CASE WHEN count(DISTINCT t.delivery) = 1 THEN min(t.delivery) END AS delivery
    FROM (
        SELECT o.kind, o.pri, max(o.pri) OVER () AS top,
               CASE WHEN (CASE o.approval WHEN 'none' THEN 0 WHEN 'per_run' THEN 1 WHEN 'per_use' THEN 2 END) > cr.rank
                    THEN o.approval ELSE pol.approval END AS approval,
               coalesce(o.delivery, 'proxy') AS delivery
        FROM (
            SELECT 'workflow' AS kind, 3 AS pri, g.approval, g.delivery WHERE g.live
            UNION ALL
            SELECT 'repo', 2, sg.approval, sg.delivery FROM secret_grants sg
            WHERE rp.names IS NOT NULL AND sg.catalog_id = c.id AND sg.principal_kind = 'repo' AND sg.revoked_at IS NULL
              AND (sg.expires_at IS NULL OR sg.expires_at > now()) AND sg.principal = ANY (rp.names)
            UNION ALL
            SELECT 'account', 1, sg.approval, sg.delivery FROM secret_grants sg
            WHERE sg.catalog_id = c.id AND sg.principal_kind = 'account_default' AND sg.revoked_at IS NULL
              AND (sg.expires_at IS NULL OR sg.expires_at > now())
        ) o
    ) t
    WHERE t.pri = t.top
) gov ON true
LEFT JOIN LATERAL (
    SELECT count(*) AS pending
    FROM secret_approvals sa JOIN workflow_runs r ON r.id = sa.run_id
    WHERE sa.catalog_id = c.id AND sa.status = 'pending' AND r.workflow_id = w.id
      AND r.status NOT IN ('succeeded', 'failed', 'canceled')
) p ON true
WHERE c.engine = 'static';

COMMENT ON VIEW proxy_secret_workflow_access IS
    'Each static secret catalog entry with each of the account''s workflows: v2, declared (its current definition lists the entry under secrets; a grant without it reaches no run), project_mode and fixed_repo or project_repos (a workflow grant reaches every run of the workflow, in whatever repository it works), its own grant (state not_v2, none, granted, expired, or broader: no expiry or a pinned delivery other than proxy), broader_grants (live account-wide grants and grants of its fixed project''s repository, or of any repository without one; never changed by a workflow''s), covered_by (workflow, repo, account or none, as the broker picks), coverage_ambiguous, effective_approval and effective_delivery (NULL where nothing covers it or the deciding grants differ), runs_get_secret, pending_approvals of runs that have not ended, and review_digest (every term a review shows, checked again when the owner confirms a grant).';
