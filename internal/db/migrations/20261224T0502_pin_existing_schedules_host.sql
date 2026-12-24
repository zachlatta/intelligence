-- A schedule with no host now lets its runs leave their workflow's full host for another
-- (workflow_runs.host_named). Those that exist were made when their runs stayed there, and many look
-- after that computer or name its folders, so they keep it by name: clearing the host on /schedules
-- sets one free. Left alone: a workflow with no one host (auto, or none), one that runs in a container
-- (its pool places it), and one set to a burst devbox, which no schedule may name.
-- updated_at moves, so an approval of a schedule as it was shown before this is refused.
-- Zero-downtime: only a value the previous server version writes itself, in a column it reads.
UPDATE workflow_schedules s
SET host = btrim(v.definition->>'host'), updated_at = now()
FROM workflows w
JOIN workflow_versions v ON v.workflow_id = w.id AND v.version = w.version
WHERE w.id = s.workflow_id
  AND btrim(coalesce(s.host, '')) = ''
  AND btrim(coalesce(v.definition->>'host', '')) NOT IN ('', 'auto')
  AND coalesce(v.definition->>'runtime', '') NOT IN ('v2', 'container')
  AND NOT EXISTS (SELECT 1 FROM hosts h WHERE h.name = btrim(v.definition->>'host') AND h.ephemeral);

COMMENT ON COLUMN workflow_schedules.host IS
    'The host its runs start on and wait for, by name; auto for any with room; empty for the workflow''s, or another with room when that one is full';
