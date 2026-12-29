-- V1 runs leave a gate only on a recorded verdict (docs/workflows.md, Gate verdicts (V1)). It is the V2 review
-- record: a gate_attestations row of kind review, for the run, the gate and the exact work.
--
-- Safe start: workflow_runs.gate_reviews is set as a run is created by a server that has this rule,
-- while the account's setting is on. A run from before (or made by an older server during a deploy or
-- after a rollback) keeps the default, false, and its gates are as they were. The column defaults and
-- the new tables leave an older server working on this schema.

ALTER TABLE workflow_runs ADD COLUMN gate_reviews boolean NOT NULL DEFAULT false;
COMMENT ON COLUMN workflow_runs.gate_reviews IS
    'V1 runs: whether leaving a gate needs a recorded verdict (gate_attestations, kind review) on its exact work. Set at creation while gate_review_settings is on; false for runs from before the rule and for V2 runs, whose gates always need one';

ALTER TABLE gate_attestations
    ADD COLUMN work text NOT NULL DEFAULT 'commit' CHECK (work IN ('commit', 'report')),
    ADD COLUMN report_name text NOT NULL DEFAULT '';
COMMENT ON TABLE gate_attestations IS
    'Runs'' gate attestations: each mechanical check the runner ran at a commit (kind check, V2 runs) and each review verdict recorded on a run''s exact work (kind review, V1 and V2 runs)';
COMMENT ON COLUMN gate_attestations.sha IS 'the work it attests, which any change ends: a commit (work commit), or the SHA-256 of a report''s bytes (work report)';
COMMENT ON COLUMN gate_attestations.work IS 'what sha is: commit, or report for a V1 run with no commits of its own';
COMMENT ON COLUMN gate_attestations.report_name IS 'work report: the report file as its reviewer named it';

-- Which agents may not review a V1 run's work, beside those its step visits show.
ALTER TABLE workflow_run_step_agents ADD COLUMN brief timestamptz[];
COMMENT ON COLUMN workflow_run_step_agents.brief IS
    'V1 runs: when an agent from before the step was last active in it, for one that ended its turn within two minutes of each visit''s start. It may have been ending an earlier turn, so it counts as a worker only if the work had changed in the visit by then. NULL: it worked on the step';
COMMENT ON TABLE workflow_run_step_agents IS
    'Which of a run''s agents were on each step, from what its host reports: step_kind = ''step'' (a work step; for V1 runs any step that is no gate) disqualifies them and their descendants from reviewing; step_kind = ''gate'' (V2) preserves gate presence and parent links without conflating them with builders. V1 runs record the agents that worked during the step, V2 runs those that existed';

CREATE TABLE gate_passes (
    id             bigserial PRIMARY KEY,
    account_id     bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    run_id         uuid NOT NULL REFERENCES workflow_runs(id) ON DELETE CASCADE,
    step           integer NOT NULL CHECK (step >= 0),
    attestation_id bigint REFERENCES gate_attestations(id) ON DELETE CASCADE,
    unchecked      text NOT NULL DEFAULT '',
    passed_at      timestamptz NOT NULL,
    CHECK ((attestation_id IS NULL) = (unchecked <> ''))
);
CREATE INDEX gate_passes_run ON gate_passes (run_id, id);
CREATE INDEX gate_passes_account ON gate_passes (account_id, passed_at DESC);
CREATE INDEX gate_passes_attestation ON gate_passes (attestation_id) WHERE attestation_id IS NOT NULL;
COMMENT ON TABLE gate_passes IS 'Each time a V1 run with workflow_runs.gate_reviews left a gate forward, and the verdict that let it';
COMMENT ON COLUMN gate_passes.attestation_id IS 'the passing verdict it left on (gate_attestations), which may be from before the run reached the gate; NULL when none was asked for';
COMMENT ON COLUMN gate_passes.unchecked IS 'why no verdict was asked for (the setting was off, or the host''s client was too old to say what the work is); empty when attestation_id is set';
ALTER TABLE gate_passes ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON gate_passes FOR SELECT
    USING (account_id = (SELECT current_account_id()));

CREATE TABLE gate_review_settings (
    account_id bigint PRIMARY KEY REFERENCES accounts(id) ON DELETE CASCADE,
    enforced   boolean NOT NULL DEFAULT true,
    updated_by text NOT NULL DEFAULT '',
    updated_at timestamptz NOT NULL DEFAULT now()
);
COMMENT ON TABLE gate_review_settings IS 'An account''s choice whether its V1 runs'' gates need a recorded verdict. No row is the same as the default: they do';
COMMENT ON COLUMN gate_review_settings.enforced IS 'False: no V1 gate asks for a verdict, from the next move on, and runs created meanwhile never will. True again: runs created while it was on are held to it again';
ALTER TABLE gate_review_settings ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON gate_review_settings FOR SELECT
    USING (account_id = (SELECT current_account_id()));
