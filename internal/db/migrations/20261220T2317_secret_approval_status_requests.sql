-- The V2 run page's Access panel lists each approval a run waits on, and the ones decided before,
-- with what the run asked for and what the grants allow. secret_approval_status gains, at its end
-- (every existing column keeps its place and meaning):
--
-- run_runtime (container: a V2 run); from the run's own request of the entry (secret_requests,
-- the same name) requested_access (read or write; PDW only; NULL: not asked), requested_delivery
-- (NULL: the catalog's) and request_source (workflow, repo or run); catalog_delivery;
--
-- and what the live grants that could cover the run allow: live_grants (how many), grant_accesses
-- (the distinct access each would give, write where none is pinned) and possible_deliveries (the
-- distinct delivery each would give: its pinned one, else the request's when at least as strong
-- as the catalog's, else the catalog's, as secretbroker.effectiveDelivery). The broker uses the
-- most specific of them (the workflow's, then a repository's, then the account's), so these are a
-- superset of what the run gets: every repository grant of the entry counts, whatever repository
-- it names. The panel says read-only, or names one delivery, only when every candidate agrees (or
-- the run asked for read-only, which no grant widens). No value is ever in any of them.

CREATE OR REPLACE VIEW secret_approval_status WITH (security_invoker = true) AS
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
       (sa.status = 'pending' AND NOT x.ended) AS actionable,
       r.runtime AS run_runtime,
       sr.access AS requested_access,
       sr.delivery AS requested_delivery,
       sr.source AS request_source,
       c.delivery_default AS catalog_delivery,
       g.n AS live_grants,
       g.accesses AS grant_accesses,
       g.deliveries AS possible_deliveries
FROM secret_approvals sa
JOIN workflow_runs r ON r.id = sa.run_id
JOIN secret_catalog c ON c.id = sa.catalog_id
CROSS JOIN LATERAL (SELECT r.status IN ('succeeded', 'failed', 'canceled') AS ended) x
LEFT JOIN secret_requests sr ON sr.run_id = sa.run_id AND sr.name = c.name
CROSS JOIN LATERAL (
    -- The delivery a grant that pins none gives: the request's when at least as strong as the
    -- catalog's (tmpfs_file < exec_env < proxy), else the catalog's.
    SELECT CASE WHEN sr.delivery IS NOT NULL
                 AND array_position(ARRAY['tmpfs_file', 'exec_env', 'proxy'], sr.delivery)
                     >= array_position(ARRAY['tmpfs_file', 'exec_env', 'proxy'], c.delivery_default)
                THEN sr.delivery ELSE c.delivery_default END AS unpinned
) d
CROSS JOIN LATERAL (
    SELECT count(*)::int AS n,
           coalesce(array_agg(DISTINCT coalesce(sg.access, 'write') ORDER BY coalesce(sg.access, 'write')), '{}') AS accesses,
           coalesce(array_agg(DISTINCT coalesce(sg.delivery, d.unpinned) ORDER BY coalesce(sg.delivery, d.unpinned)), '{}') AS deliveries
    FROM secret_grants sg
    WHERE sg.catalog_id = sa.catalog_id AND sg.revoked_at IS NULL
      AND (sg.expires_at IS NULL OR sg.expires_at > now())
      AND (sg.principal_kind IN ('account_default', 'repo')
           OR (sg.principal_kind = 'workflow' AND sg.principal = r.workflow_id::text))
) g;

COMMENT ON VIEW secret_approval_status IS
    'Each secret approval with its run: the stored status (pending, approved, denied), effective_status (run_ended for one still pending when its run ended: no longer a decision, never approved or denied), actionable (pending on a run that has not ended; only these can be decided, POST /api/secret-approvals/{id}/approve|deny), run_runtime (container: V2), what the run requested of the entry (requested_access: PDW read or write, NULL not asked; requested_delivery, NULL the catalog''s; request_source), catalog_delivery, and what the live grants that could cover the run allow: live_grants, grant_accesses and possible_deliveries (a superset of what the broker gives: it uses the most specific grant)';
