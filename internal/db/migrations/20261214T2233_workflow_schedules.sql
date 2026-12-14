-- Workflow schedules: a saved workflow, input and placement that the server starts as a normal
-- workflow run on a cadence (internal/schedule). The server fires them, not a host's daemon, so a
-- schedule outlives any one host; each slot is one firing row, unique per schedule and slot, so no
-- slot ever starts two runs.
CREATE TABLE workflow_schedules (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id bigint NOT NULL REFERENCES accounts ON DELETE CASCADE,
    workflow_id uuid NOT NULL REFERENCES workflows ON DELETE CASCADE,
    name text NOT NULL CHECK (btrim(name) <> '' AND char_length(name) <= 200),
    input text NOT NULL CHECK (btrim(input) <> ''),
    host text NOT NULL DEFAULT '',
    repo text NOT NULL DEFAULT '',
    orchestrator_provider text NOT NULL DEFAULT '',
    orchestrator_model text NOT NULL DEFAULT '',
    orchestrator_thinking text NOT NULL DEFAULT '',
    cron text NOT NULL DEFAULT '',
    timezone text NOT NULL DEFAULT '',
    every_seconds integer CHECK (every_seconds IS NULL OR every_seconds >= 60),
    run_at timestamptz,
    overlap text NOT NULL DEFAULT 'skip' CHECK (overlap IN ('skip', 'queue', 'allow')),
    catch_up_seconds integer NOT NULL DEFAULT 3600 CHECK (catch_up_seconds >= 0),
    max_runs integer CHECK (max_runs IS NULL OR max_runs > 0),
    expires_at timestamptz,
    status text NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'paused', 'pending_approval', 'ended')),
    next_fire_at timestamptz,
    fired_count integer NOT NULL DEFAULT 0,
    last_fired_at timestamptz,
    paused_at timestamptz,
    ended_at timestamptz,
    end_reason text NOT NULL DEFAULT '',
    created_by text NOT NULL DEFAULT '',
    updated_by text NOT NULL DEFAULT '',
    approved_at timestamptz,
    approved_by text NOT NULL DEFAULT '',
    source text NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    -- Exactly one cadence: cron (with its zone), every, or a one-shot instant.
    CHECK ((cron <> '')::int + (every_seconds IS NOT NULL)::int + (run_at IS NOT NULL)::int = 1)
);
CREATE INDEX workflow_schedules_due ON workflow_schedules (next_fire_at) WHERE status = 'active';
CREATE INDEX workflow_schedules_account ON workflow_schedules (account_id, created_at);
CREATE INDEX workflow_schedules_workflow ON workflow_schedules (workflow_id);

CREATE TABLE workflow_schedule_firings (
    id bigserial PRIMARY KEY,
    schedule_id uuid NOT NULL REFERENCES workflow_schedules ON DELETE CASCADE,
    account_id bigint NOT NULL REFERENCES accounts ON DELETE CASCADE,
    slot timestamptz NOT NULL,
    kind text NOT NULL CHECK (kind IN ('scheduled', 'manual')),
    outcome text NOT NULL CHECK (outcome IN ('started', 'skipped', 'missed', 'refused')),
    run_id uuid REFERENCES workflow_runs ON DELETE SET NULL,
    reason text NOT NULL DEFAULT '',
    actor text NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX workflow_schedule_firings_slot ON workflow_schedule_firings (schedule_id, slot) WHERE kind = 'scheduled';
CREATE INDEX workflow_schedule_firings_recent ON workflow_schedule_firings (schedule_id, created_at DESC);
CREATE INDEX workflow_schedule_firings_run ON workflow_schedule_firings (run_id) WHERE run_id IS NOT NULL;

ALTER TABLE workflow_runs ADD COLUMN IF NOT EXISTS schedule_id uuid REFERENCES workflow_schedules ON DELETE SET NULL;
CREATE INDEX IF NOT EXISTS workflow_runs_schedule ON workflow_runs (schedule_id, created_at DESC) WHERE schedule_id IS NOT NULL;

ALTER TABLE workflow_schedules ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON workflow_schedules FOR SELECT USING (account_id = (SELECT current_account_id()));
ALTER TABLE workflow_schedule_firings ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON workflow_schedule_firings FOR SELECT USING (account_id = (SELECT current_account_id()));

-- Each schedule with its workflow, its newest firing and newest run, and its counts: what the
-- schedules page and `intelligence schedule ls` read.
CREATE VIEW workflow_schedule_status WITH (security_invoker = true) AS
SELECT s.id, s.account_id, s.name, s.status, s.workflow_id, w.name AS workflow_name,
    s.cron, s.timezone, s.every_seconds, s.run_at, s.host, s.repo, s.overlap,
    s.next_fire_at, s.last_fired_at, s.fired_count, s.max_runs, s.expires_at,
    s.approved_at, s.created_by, s.source, s.end_reason,
    lf.outcome AS last_outcome, lf.slot AS last_slot, lf.reason AS last_reason,
    lr.id AS last_run_id, lr.status AS last_run_status,
    (SELECT count(*) FROM workflow_runs r WHERE r.schedule_id = s.id
        AND r.status NOT IN ('succeeded', 'failed', 'canceled')) AS live_runs,
    (SELECT count(*) FROM workflow_schedule_firings f WHERE f.schedule_id = s.id AND f.outcome = 'started') AS started,
    (SELECT count(*) FROM workflow_schedule_firings f WHERE f.schedule_id = s.id AND f.outcome = 'skipped') AS skipped,
    (SELECT count(*) FROM workflow_schedule_firings f WHERE f.schedule_id = s.id AND f.outcome = 'missed') AS missed,
    (SELECT count(*) FROM workflow_schedule_firings f WHERE f.schedule_id = s.id AND f.outcome = 'refused') AS refused
FROM workflow_schedules s
JOIN workflows w ON w.id = s.workflow_id
LEFT JOIN LATERAL (SELECT f.outcome, f.slot, f.reason FROM workflow_schedule_firings f
    WHERE f.schedule_id = s.id ORDER BY f.created_at DESC, f.id DESC LIMIT 1) lf ON true
LEFT JOIN LATERAL (SELECT r.id, r.status FROM workflow_runs r
    WHERE r.schedule_id = s.id ORDER BY r.created_at DESC LIMIT 1) lr ON true;

COMMENT ON TABLE workflow_schedules IS 'Workflow schedules: a workflow, its input and placement, started as a normal workflow run on a cron (in timezone), every interval, or once at run_at. status: active, paused, pending_approval (made or changed with a host key; never fires until approved in a browser) or ended (max_runs, expires_at, a one-shot fired, or deleted workflow)';
COMMENT ON COLUMN workflow_schedules.host IS 'Where each run goes: empty for the workflow''s host, auto for any connected host with the repository and room, or a host name';
COMMENT ON COLUMN workflow_schedules.repo IS 'Explicit repository directory for a match-project workflow (as repo on POST /api/workflow-runs); empty lets the project finder choose';
COMMENT ON COLUMN workflow_schedules.overlap IS 'When a slot fires while a run of this schedule is unfinished: skip (record skipped), queue (start a run that waits on the live one) or allow (start anyway)';
COMMENT ON COLUMN workflow_schedules.catch_up_seconds IS 'How late a slot may still fire (after a restart or outage); later slots are recorded missed and not run';
COMMENT ON COLUMN workflow_schedules.next_fire_at IS 'The next slot it fires at while active; NULL when paused, pending approval or ended';
COMMENT ON COLUMN workflow_schedules.source IS 'Where it came from, such as paseo:<host>:<schedule id> for one migrated from a Paseo daemon';
COMMENT ON TABLE workflow_schedule_firings IS 'Each slot a schedule reached (kind scheduled) or each run now (kind manual): outcome started (run_id), skipped (a run was still unfinished), missed (too late to catch up) or refused (the engine would not start it; reason says why)';
COMMENT ON COLUMN workflow_runs.schedule_id IS 'The workflow schedule that started this run; NULL for runs started any other way';
COMMENT ON VIEW workflow_schedule_status IS 'Each workflow schedule with its workflow name, newest firing, newest run and its status, unfinished runs and firing counts by outcome';
