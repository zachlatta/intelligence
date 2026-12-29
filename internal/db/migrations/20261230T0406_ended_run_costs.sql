-- What ended workflow runs cost, readable with one query each (docs/runtime-and-security.md, Agent
-- API gateway, What ended runs cost). Two views and nothing else: tokens, roles and prices are the
-- ones gateway_request_agents, run_agent_roles, run_llm_usage and model_prices already hold.
--
-- "Finished" is workflow_runs.finished_at, and all of a run's requests count, whenever they were
-- made. Windows are in hours, so a session's time zone cannot move them.

-- Requests with no tokens (errors, calls that generate nothing, the secret broker's) are left out:
-- they cost nothing, and most name no model, so they would only add rows with no price.
--
-- The price expression, and the choice of the price in effect, are run_llm_usage's, repeated here
-- because that view has no role. Change them there and here together.
CREATE VIEW succeeded_run_costs WITH (security_invoker = true) AS
WITH per_run AS MATERIALIZED (
    -- One row for each run, provider, model and role that used tokens.
    SELECT a.account_id, a.workflow_id, a.run_id, a.provider, a.model,
           coalesce(ro.role, 'unknown') AS role,
           sum(a.tokens) AS tokens,
           CASE WHEN bool_and(a.usd IS NOT NULL) THEN sum(a.usd) END AS usd
    FROM (
        SELECT r.account_id, r.workflow_id, r.id AS run_id, q.provider, q.model, q.agent_id,
               sum(q.total_tokens) AS tokens,
               CASE WHEN bool_and(p.model IS NOT NULL) THEN
                   sum(q.input_tokens * p.input_usd_per_mtok
                       + q.cache_write_tokens * p.cache_write_usd_per_mtok
                       + q.cache_write_1h_tokens * p.cache_write_usd_per_mtok * 0.6
                       + q.cache_read_tokens * p.cache_read_usd_per_mtok
                       + q.output_tokens * p.output_usd_per_mtok) / 1000000
               END AS usd
        FROM workflow_runs r
        JOIN gateway_request_agents q ON q.run_id = r.id
        LEFT JOIN LATERAL (
            SELECT mp.model, mp.input_usd_per_mtok, mp.cache_write_usd_per_mtok, mp.cache_read_usd_per_mtok, mp.output_usd_per_mtok
            FROM model_prices mp
            WHERE mp.provider = q.provider AND mp.model = q.model AND mp.effective_from <= q.started_at
            ORDER BY mp.effective_from DESC
            LIMIT 1
        ) p ON true
        WHERE r.status = 'succeeded' AND r.finished_at >= now() - interval '168 hours'
          AND q.total_tokens > 0
        GROUP BY r.account_id, r.workflow_id, r.id, q.provider, q.model, q.agent_id
    ) a
    LEFT JOIN run_agent_roles ro ON ro.run_id = a.run_id AND ro.agent_id = a.agent_id
    GROUP BY a.account_id, a.workflow_id, a.run_id, a.provider, a.model, coalesce(ro.role, 'unknown')
), pairs AS MATERIALIZED (
    SELECT account_id, workflow_id, provider, model, role,
           count(*)::bigint AS succeeded_runs,
           round(percentile_cont(0.5) WITHIN GROUP (ORDER BY tokens))::bigint AS median_tokens,
           max(tokens)::bigint AS max_tokens,
           CASE WHEN bool_and(usd IS NOT NULL) THEN
               round((percentile_cont(0.5) WITHIN GROUP (ORDER BY usd))::numeric, 6)
           END AS median_est_cost_usd,
           CASE WHEN bool_and(usd IS NOT NULL) THEN round(max(usd), 6) END AS max_est_cost_usd,
           sum(tokens)::bigint AS tokens,
           CASE WHEN bool_and(usd IS NOT NULL) THEN round(sum(usd), 6) END AS est_cost_usd
    FROM per_run
    GROUP BY account_id, workflow_id, provider, model, role
)
SELECT p.account_id,
       p.workflow_id,
       w.name AS workflow_name,
       p.provider,
       p.model,
       p.role,
       p.succeeded_runs,
       p.median_tokens,
       p.max_tokens,
       p.median_est_cost_usd,
       p.max_est_cost_usd,
       p.tokens,
       p.est_cost_usd,
       o.pairs AS compared_pairs,
       o.median_usd AS compared_median_est_cost_usd,
       p.median_est_cost_usd > 2 * o.median_usd AS outlier
FROM pairs p
JOIN workflows w ON w.id = p.workflow_id
CROSS JOIN LATERAL (
    SELECT count(*)::integer AS pairs,
           round((percentile_cont(0.5) WITHIN GROUP (ORDER BY x.median_est_cost_usd))::numeric, 6) AS median_usd
    FROM pairs x
    WHERE x.account_id = p.account_id AND x.workflow_id = p.workflow_id AND x.role = p.role
      AND (x.provider, x.model) <> (p.provider, p.model)
      AND x.succeeded_runs >= 3 AND x.median_est_cost_usd IS NOT NULL
) o;

COMMENT ON VIEW succeeded_run_costs IS
    'What a succeeded run costs by workflow, provider, model and agent role, over runs whose finished_at is in the last 168 hours (7 days). Tokens are input + cache write + cache read + output; costs are list-price estimates (model_prices, as run_llm_usage), NULL when any of the tokens has no price. tokens and est_cost_usd add up to run_llm_usage for the same runs; medians and maximums do not add up. V2 (container) runs only: V1 (paseo) runs have no gateway attribution, so they have no row here, which does not mean they cost nothing (security_invoker: account rows only)';
COMMENT ON COLUMN succeeded_run_costs.role IS
    'orchestrator, project_finder, reviewer, builder or other (run_agent_roles, guest-reported), or unknown: no agent, or more than one, is known to have made the requests';
COMMENT ON COLUMN succeeded_run_costs.succeeded_runs IS
    'Succeeded runs in which this role used tokens of this provider and model; one run can count in several rows';
COMMENT ON COLUMN succeeded_run_costs.compared_pairs IS
    'How many other provider and model pairs of the same workflow and role have at least three runs and a known cost';
COMMENT ON COLUMN succeeded_run_costs.compared_median_est_cost_usd IS
    'The median of those pairs'' median_est_cost_usd; NULL when there are none';
COMMENT ON COLUMN succeeded_run_costs.outlier IS
    'median_est_cost_usd is more than twice compared_median_est_cost_usd (exactly twice is not); NULL when there is nothing to compare with or no price. The row itself may have fewer than three runs: see succeeded_runs';

-- A run ended over its token cap when the gateway recorded a cap hit (gateway_budget_events) and the
-- run got no further: it is still at or over the cap of its newest token, or it used no tokens in a
-- request started after its last hit (a renewed token can carry a slightly larger cap that nobody
-- used). A run that went on under a raised cap did not end over it.
CREATE VIEW ended_run_spend WITH (security_invoker = true) AS
WITH ended AS MATERIALIZED (
    SELECT r.account_id, r.workflow_id, r.runtime, r.status, r.finished_at,
           u.requests, u.tokens, u.unpriced_tokens, u.usd,
           r.status = 'canceled' AND EXISTS (
               SELECT 1 FROM workflow_run_events e
               WHERE e.run_id = r.id AND e.kind = 'cancel' AND e.replaced_by IS NOT NULL) AS replaced,
           hit.at IS NOT NULL AND (
               -- run_gateway_budgets.over_cap, without that view's sum of the run for each of its tokens.
               coalesce(u.tokens >= (
                   SELECT d.cap_tokens
                   FROM run_credentials c JOIN derived_credentials d ON d.run_credential_id = c.id
                   WHERE c.run_id = r.id AND d.kind = 'gateway'
                   ORDER BY d.minted_at DESC LIMIT 1), false)
               OR NOT EXISTS (
                   SELECT 1 FROM gateway_requests g
                   WHERE g.run_id = r.id AND g.started_at > hit.at
                     AND g.input_tokens + g.cache_write_tokens + g.cache_read_tokens + g.output_tokens > 0)
           ) AS over_cap
    FROM workflow_runs r
    CROSS JOIN LATERAL (
        SELECT coalesce(sum(m.requests), 0) AS requests,
               coalesce(sum(m.tokens), 0) AS tokens,
               coalesce(sum(m.tokens) FILTER (WHERE m.est_cost_usd IS NULL), 0) AS unpriced_tokens,
               sum(m.est_cost_usd) FILTER (WHERE m.tokens > 0) AS usd
        FROM (
            SELECT l.requests, l.est_cost_usd,
                   l.input_tokens + l.cache_write_tokens + l.cache_read_tokens + l.output_tokens AS tokens
            FROM run_llm_usage l WHERE l.run_id = r.id
        ) m
    ) u
    CROSS JOIN LATERAL (
        SELECT max(e.at) AS at FROM gateway_budget_events e WHERE e.run_id = r.id
    ) hit
    WHERE r.status IN ('succeeded', 'canceled', 'failed') AND r.finished_at >= now() - interval '168 hours'
), sums AS (
    SELECT e.account_id, e.workflow_id, e.runtime, h.window_hours,
           -- Only container runs' requests carry their run: without one, nothing is known.
           e.runtime = 'container' OR sum(e.requests) > 0 AS known,
           count(*) AS runs,
           count(*) FILTER (WHERE e.status = 'succeeded') AS succeeded_runs,
           count(*) FILTER (WHERE e.status = 'canceled') AS canceled_runs,
           count(*) FILTER (WHERE e.status = 'failed') AS failed_runs,
           count(*) FILTER (WHERE e.replaced) AS replaced_runs,
           count(*) FILTER (WHERE e.over_cap) AS over_cap_runs,
           sum(e.tokens) AS tokens,
           coalesce(sum(e.tokens) FILTER (WHERE e.status = 'succeeded'), 0) AS succeeded_tokens,
           coalesce(sum(e.tokens) FILTER (WHERE e.status = 'canceled'), 0) AS canceled_tokens,
           coalesce(sum(e.tokens) FILTER (WHERE e.status = 'failed'), 0) AS failed_tokens,
           coalesce(sum(e.tokens) FILTER (WHERE e.replaced), 0) AS replaced_tokens,
           coalesce(sum(e.tokens) FILTER (WHERE e.over_cap), 0) AS over_cap_tokens,
           sum(e.unpriced_tokens) AS unpriced_tokens,
           sum(e.usd) AS usd,
           sum(e.usd) FILTER (WHERE e.status = 'succeeded') AS succeeded_usd,
           sum(e.usd) FILTER (WHERE e.status = 'canceled') AS canceled_usd,
           sum(e.usd) FILTER (WHERE e.status = 'failed') AS failed_usd,
           sum(e.usd) FILTER (WHERE e.replaced) AS replaced_usd,
           sum(e.usd) FILTER (WHERE e.over_cap) AS over_cap_usd
    FROM ended e
    JOIN (VALUES (24), (72), (168)) h(window_hours) ON e.finished_at >= now() - make_interval(hours => h.window_hours)
    GROUP BY e.account_id, e.workflow_id, e.runtime, h.window_hours
)
-- No tokens cost nothing; tokens with no list price at all have an unknown cost, NULL.
SELECT s.account_id,
       s.workflow_id,
       w.name AS workflow_name,
       s.runtime,
       s.window_hours,
       s.runs,
       s.succeeded_runs,
       s.canceled_runs,
       s.failed_runs,
       s.replaced_runs,
       CASE WHEN s.known THEN s.over_cap_runs END AS over_cap_runs,
       CASE WHEN s.known THEN s.tokens::bigint END AS tokens,
       CASE WHEN s.known THEN s.succeeded_tokens::bigint END AS succeeded_tokens,
       CASE WHEN s.known THEN s.canceled_tokens::bigint END AS canceled_tokens,
       CASE WHEN s.known THEN s.failed_tokens::bigint END AS failed_tokens,
       CASE WHEN s.known THEN s.replaced_tokens::bigint END AS replaced_tokens,
       CASE WHEN s.known THEN s.over_cap_tokens::bigint END AS over_cap_tokens,
       round(s.succeeded_tokens / nullif(s.tokens, 0), 4) AS succeeded_token_share,
       CASE WHEN s.known THEN CASE WHEN s.tokens = 0 THEN 0 ELSE s.usd END END AS est_cost_usd,
       CASE WHEN s.known THEN CASE WHEN s.succeeded_tokens = 0 THEN 0 ELSE s.succeeded_usd END END AS succeeded_est_cost_usd,
       CASE WHEN s.known THEN CASE WHEN s.canceled_tokens = 0 THEN 0 ELSE s.canceled_usd END END AS canceled_est_cost_usd,
       CASE WHEN s.known THEN CASE WHEN s.failed_tokens = 0 THEN 0 ELSE s.failed_usd END END AS failed_est_cost_usd,
       CASE WHEN s.known THEN CASE WHEN s.replaced_tokens = 0 THEN 0 ELSE s.replaced_usd END END AS replaced_est_cost_usd,
       CASE WHEN s.known THEN CASE WHEN s.over_cap_tokens = 0 THEN 0 ELSE s.over_cap_usd END END AS over_cap_est_cost_usd,
       CASE WHEN s.known THEN s.unpriced_tokens::bigint END AS unpriced_tokens
FROM sums s
JOIN workflows w ON w.id = s.workflow_id;

COMMENT ON VIEW ended_run_spend IS
    'Where the tokens and estimated list-price cost of ended runs went, by workflow, runtime and window_hours (24, 72 and 168, each including the shorter ones: never add them up), for runs whose finished_at is in the window. succeeded + canceled + failed = the total, which is run_llm_usage''s for the same runs. replaced_* is part of canceled_*, and over_cap_* overlaps succeeded, canceled and failed: never add either to them. V1 (runtime paseo) runs have no gateway attribution: their runs are counted, and their tokens, costs, over_cap_runs and share are NULL, which means unknown, not zero (security_invoker: account rows only)';
COMMENT ON COLUMN ended_run_spend.window_hours IS 'Runs that finished in the last 24, 72 or 168 hours (24 hours, 3 days, 7 days)';
COMMENT ON COLUMN ended_run_spend.replaced_runs IS
    'Canceled runs whose cancel names the run that replaced them (workflow_run_events.replaced_by); part of canceled_runs';
COMMENT ON COLUMN ended_run_spend.over_cap_runs IS
    'Runs, whatever their status, that ended over their token cap: a gateway_budget_events hit, and no use under a raised cap after it';
COMMENT ON COLUMN ended_run_spend.replaced_tokens IS 'The part of canceled_tokens used by runs that another run carried on';
COMMENT ON COLUMN ended_run_spend.over_cap_tokens IS
    'All tokens of the runs that ended over their cap, also counted in succeeded_tokens, canceled_tokens or failed_tokens';
COMMENT ON COLUMN ended_run_spend.succeeded_token_share IS
    'succeeded_tokens / tokens, from 0 to 1; NULL when no spend is attributed. Over several rows divide the sums, do not average the shares';
COMMENT ON COLUMN ended_run_spend.est_cost_usd IS
    'The sum of run_llm_usage.est_cost_usd: the priced tokens only, so a lower bound when unpriced_tokens is not 0, and NULL when tokens were used and none has a price. The other costs are read the same way';
COMMENT ON COLUMN ended_run_spend.unpriced_tokens IS
    'Tokens in run_llm_usage rows with no est_cost_usd: counted in tokens, missing from the costs';
