-- Recurring work runs as workflow schedules. Of each schedule that a host's own Paseo daemon still has, the host's
-- row keeps its state, so that one query shows that none runs, and its provider: one of a provider that is off is paused.
-- The server before this one writes schedules and schedule_runs until it stops. From then on nothing does.
-- deploy: overlap (the UPDATE writes only the new column, which the server before this one does not know, of a few hosts)
-- schema-growth: columns +1 (takes the place of two tables and a view, which the next release drops)
ALTER TABLE hosts ADD COLUMN engine_schedules jsonb NOT NULL DEFAULT '[]';

COMMENT ON COLUMN hosts.engine_schedules IS
    'The schedules of the host''s own Paseo daemon, as it last listed them (schedules_at; schedules_error says why it could not, and then the last list stays): id, name, status (active, paused or completed), provider (empty for one that runs in an existing agent) and next_run_at (null: none) of each';

UPDATE hosts h SET engine_schedules = s.list
FROM (SELECT host, jsonb_agg(jsonb_build_object('id', id, 'name', name, 'status', status, 'provider', provider, 'next_run_at', next_run_at) ORDER BY id) AS list
    FROM schedules GROUP BY host) s
WHERE s.host = h.name;
