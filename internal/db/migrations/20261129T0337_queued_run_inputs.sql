-- Include queued input events (recorded before the run's orchestrator starts, with no delivery
-- command yet) in workflow_run_inputs so read-only SQL and the run page show them as pending
-- until a delivery command is enqueued (or the run ends).
CREATE OR REPLACE VIEW workflow_run_inputs WITH (security_invoker = true) AS
SELECT o.run_id, o.account_id, o.event_id, e.at, e.kind, o.command_id,
 EXISTS (SELECT 1 FROM workflow_run_input_deliveries d LEFT JOIN commands c ON c.id=d.command_id
   WHERE d.event_id=o.event_id AND (d.command_id IS NULL OR c.status='succeeded')) AS delivered,
 EXISTS (SELECT 1 FROM workflow_run_input_deliveries d JOIN commands c ON c.id=d.command_id
   WHERE d.event_id=o.event_id AND c.status IN ('queued','sent','running') AND c.expires_at>now()) AS pending,
 (SELECT count(*) FROM workflow_run_input_deliveries d WHERE d.event_id=o.event_id AND d.via<>'original') AS redeliveries
FROM workflow_run_input_deliveries o JOIN workflow_run_events e ON e.id=o.event_id
WHERE o.via='original'
UNION ALL
SELECT e.run_id, e.account_id, e.id AS event_id, e.at, e.kind, NULL::uuid AS command_id,
 false AS delivered,
 r.status NOT IN ('succeeded','failed','canceled') AS pending,
 0::bigint AS redeliveries
FROM workflow_run_events e
JOIN workflow_runs r ON r.id=e.run_id
WHERE e.kind='input'
  AND NOT EXISTS (SELECT 1 FROM workflow_run_input_deliveries d WHERE d.event_id=e.id);
