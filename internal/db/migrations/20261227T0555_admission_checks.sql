-- What the queue's two checks for room each say of a run (README, The run queue, Room by what the
-- host reports): the static one, and the dynamic one that is to replace it. Until the server's switch is
-- on (WORKFLOW_QUEUE_DYNAMIC_ADMISSION), the static one decides and this only records.
-- It changes no host's limits. Zero-downtime: a new table.
CREATE TABLE admission_checks (
    id                  bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    account_id          bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    run_id              uuid NOT NULL REFERENCES workflow_runs(id) ON DELETE CASCADE,
    at                  timestamptz NOT NULL,
    host                text NOT NULL,
    outcome             text NOT NULL CHECK (outcome IN ('admitted', 'waited')),
    decided_by          text NOT NULL CHECK (decided_by IN ('static', 'dynamic', 'host cap', 'priority')),
    static_admits       boolean NOT NULL,
    static_reason       text NOT NULL,
    dynamic_admits      boolean NOT NULL,
    dynamic_reason      text NOT NULL,
    basis               text NOT NULL CHECK (basis IN ('pressure', 'no pressure', 'none')),
    score               integer CHECK (score BETWEEN 0 AND 100),
    measured_at         timestamptz,
    cpu_pressure        real,
    cpu_pct             real,
    load_per_cpu        real,
    mem_used_pct        real,
    swap_growth_pct     real,
    active_runs         integer NOT NULL,
    starting_runs       integer NOT NULL,
    max_concurrent_runs integer
);
CREATE INDEX admission_checks_run ON admission_checks (run_id, id DESC);
CREATE INDEX admission_checks_account ON admission_checks (account_id, at DESC);
ALTER TABLE admission_checks ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_checks ON admission_checks FOR SELECT USING (account_id = (SELECT current_account_id()));
COMMENT ON TABLE admission_checks IS 'What the static and the dynamic check each say of whether a host has room for a run: a row each time a run is let start or go on, and for one that waits in the queue, a row when an answer changes';
COMMENT ON COLUMN admission_checks.outcome IS 'admitted: the run started or went on then; waited: it stayed in the queue';
COMMENT ON COLUMN admission_checks.decided_by IS 'static (also with the switch off, and without a reading to judge by), dynamic, host cap (the switch is on, but max_concurrent_runs set by hand on the host wins, with the static check), priority (started by hand or of immediate priority: only the host''s own floors and cap hold it)';
COMMENT ON COLUMN admission_checks.static_reason IS 'Why the static check lets it start, or holds it';
COMMENT ON COLUMN admission_checks.dynamic_admits IS 'What the dynamic check says, as if the host had no max_concurrent_runs set by hand';
COMMENT ON COLUMN admission_checks.basis IS 'What the dynamic check judges by: pressure, no pressure (the host reports none, as on macOS: CPU use and a lower load instead), or none (no fresh reading: it says what the static check says)';
COMMENT ON COLUMN admission_checks.score IS 'Room left with the run on the host, 100 (idle) to 0 (at a limit or a stop level); NULL without a reading';
COMMENT ON COLUMN admission_checks.measured_at IS 'The host''s minute that both checks read';
COMMENT ON COLUMN admission_checks.cpu_pressure IS 'host_minutes.psi_cpu_some in that minute';
COMMENT ON COLUMN admission_checks.swap_growth_pct IS 'How much swap in use grew in the five minutes up to it, in % of the host''s memory';
COMMENT ON COLUMN admission_checks.active_runs IS 'Other runs going on the host, not counting those that wait for a person or another run';
COMMENT ON COLUMN admission_checks.starting_runs IS 'Those of them that no minute shows yet';
COMMENT ON COLUMN admission_checks.max_concurrent_runs IS 'The cap on runs set by hand on the host then; NULL without one';
