-- A secret approval asks the owner about a run that is going: once the run has ended (succeeded,
-- failed or canceled) there is nothing left to decide, and a request still pending then is no
-- longer a live decision. The stored row is left exactly as the broker asked it (still pending,
-- decided by no one, at no time) as the record of what was asked: nothing is approved, denied or
-- granted for it, and no one is recorded as acting on it. secret_approval_status reads each
-- approval with its run: effective_status (pending, approved, denied, or run_ended for one left
-- pending when its run ended) and actionable (pending on a run that has not ended: queued,
-- waiting, parked for sign-off and running runs keep theirs). workflow_pdw_access's
-- pending_approvals counts only actionable ones, the workflow's PDW panel lists only those, and
-- the server refuses to decide any other (secretbroker Admin.DecideApproval), so the three agree.

CREATE VIEW secret_approval_status WITH (security_invoker = true) AS
SELECT sa.id,
       sa.account_id,
       sa.catalog_id,
       c.name AS catalog_name,
       c.engine AS catalog_engine,
       sa.run_id,
       r.workflow_id,
       r.title AS run_title,
       r.status AS run_status,
       sa.scope,
       sa.why,
       sa.cost_estimate,
       sa.status,
       sa.requested_at,
       sa.decided_at,
       sa.decided_by,
       sa.used_at,
       CASE WHEN sa.status = 'pending' AND x.ended THEN 'run_ended' ELSE sa.status END AS effective_status,
       (sa.status = 'pending' AND NOT x.ended) AS actionable
FROM secret_approvals sa
JOIN workflow_runs r ON r.id = sa.run_id
JOIN secret_catalog c ON c.id = sa.catalog_id
CROSS JOIN LATERAL (SELECT r.status IN ('succeeded', 'failed', 'canceled') AS ended) x;

COMMENT ON VIEW secret_approval_status IS
    'Each secret approval with its run: the stored status (pending, approved, denied), effective_status (run_ended for one still pending when its run ended: no longer a decision, never approved or denied) and actionable (pending on a run that has not ended; only these can be decided, POST /api/secret-approvals/{id}/approve|deny)';

CREATE OR REPLACE VIEW workflow_pdw_access WITH (security_invoker = true) AS
SELECT w.id AS workflow_id,
       w.account_id,
       w.name AS workflow_name,
       d.v2,
       d.declared AS declared_access,
       rp.clone AS fixed_repo,
       coalesce(c.name, '') AS catalog_name,
       c.approval AS catalog_approval,
       c.delivery_default AS catalog_delivery,
       g.id AS grant_id,
       CASE WHEN g.id IS NOT NULL THEN coalesce(g.access, 'write') END AS grant_access,
       g.approval AS grant_approval,
       g.delivery AS grant_delivery,
       g.expires_at AS grant_expires_at,
       g.granted_by AS grant_granted_by,
       g.granted_at AS grant_granted_at,
       CASE
           WHEN NOT d.v2 THEN 'not_v2'
           WHEN c.id IS NULL THEN 'setup_needed'
           WHEN g.id IS NULL THEN 'none'
           WHEN g.live THEN 'granted'
           ELSE 'expired'
       END AS state,
       CASE
           WHEN gov.kind IS NOT NULL THEN gov.kind
           WHEN rp.names IS NULL AND b.repo_grants > 0 THEN 'repo'
           ELSE 'none'
       END AS covered_by,
       coalesce(b.grants, '[]'::jsonb) AS broader_grants,
       e.runs_get_pdw,
       (gov.n > 1 AND (gov.access IS NULL OR gov.approval IS NULL OR gov.delivery IS NULL)) AS coverage_ambiguous,
       CASE
           WHEN NOT e.runs_get_pdw THEN 'none'
           WHEN d.declared = 'read' THEN 'read'
           ELSE gov.access -- NULL: the matching grants differ (coverage_ambiguous)
       END AS effective_access,
       CASE
           WHEN c.id IS NULL THEN NULL
           WHEN gov.n = 0 THEN c.approval
           ELSE gov.approval -- NULL: the matching grants differ (coverage_ambiguous)
       END AS effective_approval,
       CASE WHEN e.runs_get_pdw THEN gov.delivery END AS effective_delivery,
       coalesce(p.pending, 0) AS pending_approvals,
       d.by_default AS declared_by_default
FROM workflows w
JOIN workflow_versions v ON v.workflow_id = w.id AND v.version = w.version
CROSS JOIN LATERAL (
    SELECT x.v2,
           -- What its runs ask for (workflow.Definition.EffectivePDW): read when it names no pdw.
           CASE WHEN NOT x.v2 OR x.pdw = 'none' THEN ''
                WHEN x.pdw = '' THEN 'read'
                ELSE x.pdw END AS declared,
           (x.v2 AND x.pdw = '') AS by_default,
           CASE WHEN v.definition -> 'project' ->> 'mode' = 'fixed'
                THEN nullif(btrim(coalesce(v.definition -> 'project' ->> 'directory', '')), '') END AS dir
    FROM (SELECT coalesce(v.definition ->> 'runtime', '') IN ('v2', 'container') AS v2,
                 coalesce(v.definition ->> 'pdw', '') AS pdw) x
) d
-- The fixed project's names, as workflow.v2RepoURL and canonicalRepo make them.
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
LEFT JOIN LATERAL (
    -- The catalog's approval, or its sensitivity's default (low none, high per_run, spend per_use).
    SELECT sc.id, sc.name, sc.delivery_default, x.approval,
           CASE x.approval WHEN 'none' THEN 0 WHEN 'per_run' THEN 1 ELSE 2 END AS rank
    FROM secret_catalog sc
    CROSS JOIN LATERAL (
        SELECT coalesce(sc.approval, CASE sc.sensitivity WHEN 'low' THEN 'none' WHEN 'spend' THEN 'per_use' ELSE 'per_run' END) AS approval
    ) x
    WHERE sc.account_id = w.account_id AND sc.engine = 'pdw'
) c ON true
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
               'access', coalesce(sg.access, 'write'), 'approval', sg.approval, 'delivery', sg.delivery,
               'expires_at', sg.expires_at)
               ORDER BY sg.principal_kind DESC, sg.principal) AS grants,
           count(*) FILTER (WHERE sg.principal_kind = 'repo') AS repo_grants
    FROM secret_grants sg
    WHERE sg.catalog_id = c.id AND sg.principal_kind IN ('account_default', 'repo') AND sg.revoked_at IS NULL
      AND (sg.expires_at IS NULL OR sg.expires_at > now())
      AND (sg.principal_kind = 'account_default' OR rp.names IS NULL OR sg.principal = ANY (rp.names))
) b ON true
LEFT JOIN LATERAL (
    -- The grants that decide for every run of the workflow, as the broker picks them: its own
    -- while live, else its fixed project's repository's, else the account's. Each is what a run
    -- would get under it (access, approval never below the catalog's, delivery). Only repository
    -- grants can tie: several names of one repository (its URL, its last element, github.com/...)
    -- may each have a grant, and the broker takes whichever it reads first, so where they differ
    -- in a term that term is NULL here, never the stricter one, and coverage_ambiguous says so.
    SELECT min(t.kind) AS kind, count(*) AS n,
           CASE WHEN count(DISTINCT t.access) = 1 THEN min(t.access) END AS access,
           CASE WHEN count(DISTINCT t.approval) = 1 THEN min(t.approval) END AS approval,
           CASE WHEN count(DISTINCT t.delivery) = 1 THEN min(t.delivery) END AS delivery
    FROM (
        SELECT o.kind, o.pri, max(o.pri) OVER () AS top, coalesce(o.access, 'write') AS access,
               CASE WHEN (CASE o.approval WHEN 'none' THEN 0 WHEN 'per_run' THEN 1 WHEN 'per_use' THEN 2 END) > c.rank
                    THEN o.approval ELSE c.approval END AS approval,
               coalesce(o.delivery, c.delivery_default) AS delivery
        FROM (
            SELECT 'workflow' AS kind, 3 AS pri, g.access, g.approval, g.delivery WHERE g.live
            UNION ALL
            SELECT 'repo', 2, sg.access, sg.approval, sg.delivery FROM secret_grants sg
            WHERE rp.names IS NOT NULL AND sg.catalog_id = c.id AND sg.principal_kind = 'repo' AND sg.revoked_at IS NULL
              AND (sg.expires_at IS NULL OR sg.expires_at > now()) AND sg.principal = ANY (rp.names)
            UNION ALL
            SELECT 'account', 1, sg.access, sg.approval, sg.delivery FROM secret_grants sg
            WHERE sg.catalog_id = c.id AND sg.principal_kind = 'account_default' AND sg.revoked_at IS NULL
              AND (sg.expires_at IS NULL OR sg.expires_at > now())
        ) o
    ) t
    WHERE t.pri = t.top
) gov ON true
CROSS JOIN LATERAL (
    SELECT (d.v2 AND d.declared IN ('read', 'write') AND c.id IS NOT NULL AND gov.kind IS NOT NULL) AS runs_get_pdw
) e
LEFT JOIN LATERAL (
    SELECT count(*) AS pending
    FROM secret_approval_status sa
    WHERE sa.catalog_id = c.id AND sa.actionable AND sa.workflow_id = w.id
) p ON true
WHERE w.deleted_at IS NULL;


COMMENT ON VIEW workflow_pdw_access IS
    'Each workflow''s PDW access through the secret broker (V2): state (not_v2, setup_needed = no PDW catalog entry yet, none, granted, expired), declared_access (what its runs ask for: read by default for a V2 workflow that names no pdw, declared_by_default; empty when it opts out with pdw none, or for a V1 workflow), its own grant (access, approval, delivery, expiry, who granted it), fixed_repo, broader_grants (live account-wide grants and grants of its fixed project''s repository, or of any repository without one; never changed by the workflow''s), covered_by (the grant that decides for its runs as the broker picks it: workflow, then repo, then account; none), runs_get_pdw, coverage_ambiguous (several grants of the fixed project''s repository, under different names, decide with different terms: the broker takes whichever it reads first), effective_access, effective_approval (per_run: a run starts, but its PDW requests are refused until the owner approves PDW for it), effective_delivery (proxy: only through the gateway''s /pdw/ route), each NULL where the deciding grants differ, and pending_approvals (the approvals its runs wait on that the owner can still decide: a run that has ended waits on nothing, secret_approval_status)';
