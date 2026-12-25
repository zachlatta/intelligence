-- How a run that finishes accounts for its code (README, Workflows, Finishing).
--
-- workflow_runs.finish_rule: the rule holds runs started from here on, whatever CLI moves them. Those
-- that exist already finish as they always could.
--
-- workflow_run_landing_answers: a run with commits its base branch lacks names another run that
-- landed them, or says why nothing was to land. commits are the ones the answer was given for: a later
-- commit is not covered by it.
--
-- workflow_run_live_checks: whether the landed change was seen working. A check is recorded done,
-- with what was seen, or open, with what to check, who does it and by when; whoever does it closes
-- it later with the result.

ALTER TABLE workflow_runs ADD COLUMN finish_rule boolean NOT NULL DEFAULT false;
ALTER TABLE workflow_runs ALTER COLUMN finish_rule SET DEFAULT true;
COMMENT ON COLUMN workflow_runs.finish_rule IS 'Whether the run accounts for its code and its live check before it ends as succeeded; false for runs older than the rule';

CREATE TABLE workflow_run_landing_answers (
    run_id     uuid PRIMARY KEY REFERENCES workflow_runs(id) ON DELETE CASCADE,
    account_id bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    kind       text NOT NULL CHECK (kind IN ('landed_by', 'nothing')),
    landed_by  uuid REFERENCES workflow_runs(id) ON DELETE SET NULL,
    reason     text NOT NULL DEFAULT '',
    commits    text[] NOT NULL,
    unread     boolean NOT NULL DEFAULT false,
    landed_at  timestamptz,
    at         timestamptz NOT NULL,
    CHECK (kind <> 'nothing' OR (reason <> '' AND landed_by IS NULL))
);

COMMENT ON TABLE workflow_run_landing_answers IS 'What a run said of its commits that its base branch lacks: the run that landed them in another form, or why nothing was to land. A run with such commits and no answer cannot finish as succeeded. The latest answer replaces the one before';
COMMENT ON COLUMN workflow_run_landing_answers.landed_by IS 'landed_by: the run whose recorded landing carried them, checked when it was named';
COMMENT ON COLUMN workflow_run_landing_answers.commits IS 'The commits the answer was given for; a V2 run''s is its HEAD. A commit made later needs an answer of its own';
COMMENT ON COLUMN workflow_run_landing_answers.unread IS 'The run''s checkout could not be read as the answer was given: it holds only while that is so';
COMMENT ON COLUMN workflow_run_landing_answers.landed_at IS 'When a run named here landed: a live check from before it does not count';

CREATE TABLE workflow_run_live_checks (
    id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    account_id bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    run_id     uuid NOT NULL REFERENCES workflow_runs(id) ON DELETE CASCADE,
    what       text NOT NULL DEFAULT '',
    owner      text NOT NULL DEFAULT '',
    due_at     timestamptz,
    created_at timestamptz NOT NULL,
    commits    text[] NOT NULL DEFAULT '{}',
    result     text NOT NULL DEFAULT '',
    link       text NOT NULL DEFAULT '',
    closed_at  timestamptz,
    closed_by  text NOT NULL DEFAULT '',
    CHECK ((closed_at IS NULL) = (result = '')),
    CHECK (closed_at IS NOT NULL OR (what <> '' AND owner <> '' AND due_at IS NOT NULL))
);
CREATE INDEX workflow_run_live_checks_run ON workflow_run_live_checks (run_id);
CREATE INDEX workflow_run_live_checks_open ON workflow_run_live_checks (account_id, due_at) WHERE closed_at IS NULL;

COMMENT ON TABLE workflow_run_live_checks IS 'Checks that a run''s landed change works live: open (closed_at NULL: what to check, who does it, by when) or done (the result, and a link to it). workflow_live_checks_open lists the open ones';
COMMENT ON COLUMN workflow_run_live_checks.owner IS 'Who does an open check: a bot''s slug or a person, as the run named them; empty for one the run did itself';
COMMENT ON COLUMN workflow_run_live_checks.commits IS 'The run''s own commits its base branch had as the check was recorded: one that lands later needs a new check';
COMMENT ON COLUMN workflow_run_live_checks.result IS 'What was seen; empty while open';
COMMENT ON COLUMN workflow_run_live_checks.closed_by IS 'Who recorded the result: the agent and its host, or the signed-in account';

ALTER TABLE workflow_run_landing_answers ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON workflow_run_landing_answers FOR SELECT USING (account_id = (SELECT current_account_id()));
ALTER TABLE workflow_run_live_checks ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON workflow_run_live_checks FOR SELECT USING (account_id = (SELECT current_account_id()));

CREATE VIEW workflow_live_checks_open WITH (security_invoker = true) AS
SELECT c.id, c.account_id, c.run_id, r.title AS run_title, r.status AS run_status, c.what, c.owner, c.due_at,
       c.due_at <= now() AS overdue, c.created_at
FROM workflow_run_live_checks c
JOIN workflow_runs r ON r.id = c.run_id
WHERE c.closed_at IS NULL;

COMMENT ON VIEW workflow_live_checks_open IS 'Live checks still open: the run, what to check, who does it, by when and whether that has passed. Close one with intelligence workflow live-check --close <id> --result ''<what was seen>'' [--link <url>], or on the run page';
