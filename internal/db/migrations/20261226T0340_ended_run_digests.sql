-- One notice a day lists the runs that ended failed or canceled and had no notice of their own.
-- ended_run_digests is each account's look for such runs, one a local day, whether or not it found
-- any; ended_run_digest_runs is the runs it listed, each in one digest only.
CREATE TABLE ended_run_digests (
    account_id  bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    day         date NOT NULL,
    checked_at  timestamptz NOT NULL,
    event_id    bigint,
    PRIMARY KEY (account_id, day)
);

CREATE TABLE ended_run_digest_runs (
    run_id      uuid PRIMARY KEY REFERENCES workflow_runs(id) ON DELETE CASCADE,
    account_id  bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    day         date
);

CREATE INDEX ended_run_digest_runs_day ON ended_run_digest_runs (account_id, day);

-- A follow-up that started fresh names the run it follows only in its events: the digest looks there.
CREATE INDEX workflow_run_events_continued ON workflow_run_events (continued_run_id) WHERE continued_run_id IS NOT NULL;

COMMENT ON TABLE ended_run_digests IS 'each account''s morning look for runs that ended failed or canceled without a notice of their own, at most one a day';
COMMENT ON COLUMN ended_run_digests.day IS 'The day where the account''s owner was then; the digest''s page is /ended-runs/<day>';
COMMENT ON COLUMN ended_run_digests.event_id IS 'notification_events.id of the notice; NULL when there was nothing to tell';
COMMENT ON TABLE ended_run_digest_runs IS 'the runs that ended failed or canceled and that a digest (ended_run_digests) listed, each once';
COMMENT ON COLUMN ended_run_digest_runs.day IS 'ended_run_digests.day of the digest that listed it; NULL for a run that ended over a day before there were digests, which none lists';

-- Runs that ended over a day before there were digests are not news. The first digest lists the others.
INSERT INTO ended_run_digest_runs (run_id, account_id)
SELECT id, account_id FROM workflow_runs
WHERE status IN ('failed', 'canceled') AND coalesce(finished_at, updated_at) < now() - interval '24 hours';

ALTER TABLE ended_run_digests ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON ended_run_digests FOR SELECT
    USING (account_id = (SELECT current_account_id()));
ALTER TABLE ended_run_digest_runs ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON ended_run_digest_runs FOR SELECT
    USING (account_id = (SELECT current_account_id()));
