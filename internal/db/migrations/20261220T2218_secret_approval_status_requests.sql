-- The V2 run page's Access panel lists each approval a run waits on, and the ones decided before,
-- with what the run asked for. secret_approval_status gains, at its end (every existing column
-- keeps its place and meaning): run_runtime (container: a V2 run), and from the run's own request
-- of the catalog entry (secret_requests, the same name) requested_access (read or write; PDW
-- only), requested_delivery (the request's, else the catalog's default) and request_source
-- (workflow, repo or run). No value is ever in any of them.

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
       coalesce(sr.delivery, c.delivery_default) AS requested_delivery,
       sr.source AS request_source
FROM secret_approvals sa
JOIN workflow_runs r ON r.id = sa.run_id
JOIN secret_catalog c ON c.id = sa.catalog_id
CROSS JOIN LATERAL (SELECT r.status IN ('succeeded', 'failed', 'canceled') AS ended) x
LEFT JOIN secret_requests sr ON sr.run_id = sa.run_id AND sr.name = c.name;

COMMENT ON VIEW secret_approval_status IS
    'Each secret approval with its run: the stored status (pending, approved, denied), effective_status (run_ended for one still pending when its run ended: no longer a decision, never approved or denied), actionable (pending on a run that has not ended; only these can be decided, POST /api/secret-approvals/{id}/approve|deny), run_runtime (container: V2), and what the run requested of the entry: requested_access (PDW read or write), requested_delivery (the request''s, else the catalog''s default) and request_source';
