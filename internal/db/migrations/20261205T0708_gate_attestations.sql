-- Gate attestations for V2 workflow runs (doc 04 §2.3 b; README, V2 workflow runs). Nothing in V1
-- writes these.
--
-- gate_attestations is what a V2 run's gates rest on, per commit: each mechanical check the runner
-- ran at a commit (kind check, from .intelligence/gates.yaml, run by the host in the run's
-- container on a scratch checkout of that commit, never by an agent) and each review verdict a
-- reviewing agent recorded at a commit (kind review). A run leaves a gate step only with every
-- required check passing at its current HEAD and a passing review there by an agent that did not
-- work on its build steps; a new commit has none of either.
--
-- workflow_run_step_agents is which of a V2 run's agents existed when the run left each of its
-- work steps, as the host read them from the run's Paseo daemon: those agents, and the agents they
-- started, may not review the work.

CREATE TABLE gate_attestations (
    id          bigserial PRIMARY KEY,
    account_id  bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    run_id      uuid NOT NULL REFERENCES workflow_runs(id) ON DELETE CASCADE,
    step        integer NOT NULL CHECK (step >= 0),
    sha         text NOT NULL CHECK (sha ~ '^[0-9a-f]{40}([0-9a-f]{24})?$'),
    kind        text NOT NULL CHECK (kind IN ('check', 'review')),
    check_name  text NOT NULL CHECK (check_name <> ''),
    result      text NOT NULL CHECK (result IN ('pass', 'fail', 'timeout', 'skipped', 'error')),
    required    boolean NOT NULL DEFAULT true,
    command     text NOT NULL DEFAULT '',
    source      text NOT NULL DEFAULT '',
    agent_id    text NOT NULL DEFAULT '',
    exit_code   integer,
    duration_ms bigint CHECK (duration_ms IS NULL OR duration_ms >= 0),
    log_tail    text NOT NULL DEFAULT '',
    command_id  uuid,
    created_at  timestamptz NOT NULL DEFAULT now(),
    CHECK ((kind = 'check') = (command_id IS NOT NULL)),
    CHECK (kind = 'check' OR agent_id <> '')
);

CREATE UNIQUE INDEX gate_attestations_command_check ON gate_attestations (command_id, check_name) WHERE command_id IS NOT NULL;
CREATE INDEX gate_attestations_run_sha ON gate_attestations (run_id, sha, kind, id DESC);
CREATE INDEX gate_attestations_account ON gate_attestations (account_id, created_at DESC);

COMMENT ON TABLE gate_attestations IS 'V2 runs'' gate attestations: each mechanical check the runner ran at a commit (kind check) and each review verdict recorded at one (kind review)';
COMMENT ON COLUMN gate_attestations.step IS 'the gate step it was for (check: the step whose move asked for it)';
COMMENT ON COLUMN gate_attestations.sha IS 'the commit it attests: a new commit has none';
COMMENT ON COLUMN gate_attestations.check_name IS 'check: the check''s name in .intelligence/gates.yaml (runner when the runner could not run them, none when the repository declares none); review: review';
COMMENT ON COLUMN gate_attestations.result IS 'pass, fail, timeout (stopped at its timeout), skipped (an earlier required check failed) or error (could not run)';
COMMENT ON COLUMN gate_attestations.required IS 'check: whether its failure fails the gate (required: false in gates.yaml only reports it)';
COMMENT ON COLUMN gate_attestations.command IS 'check: the shell command it ran';
COMMENT ON COLUMN gate_attestations.source IS 'check: where the checks came from: .intelligence/gates.yaml, AGENTS.md (its make test) or none';
COMMENT ON COLUMN gate_attestations.agent_id IS 'review: the Paseo agent that recorded the verdict';
COMMENT ON COLUMN gate_attestations.log_tail IS 'check: the tail of its output (run tokens redacted); review: the reviewer''s summary';
COMMENT ON COLUMN gate_attestations.command_id IS 'check: the run_container_gate command that ran it';

ALTER TABLE gate_attestations ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON gate_attestations FOR SELECT
    USING (account_id = (SELECT current_account_id()));

CREATE TABLE workflow_run_step_agents (
    run_id      uuid NOT NULL REFERENCES workflow_runs(id) ON DELETE CASCADE,
    account_id  bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    step        integer NOT NULL CHECK (step >= 0),
    agent_id    text NOT NULL CHECK (agent_id <> ''),
    parent_id   text NOT NULL DEFAULT '',
    recorded_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (run_id, step, agent_id)
);

CREATE INDEX workflow_run_step_agents_account ON workflow_run_step_agents (account_id, recorded_at DESC);

COMMENT ON TABLE workflow_run_step_agents IS 'Which of a V2 run''s agents existed when it left each work step (from its Paseo daemon, read by the host): none of them, nor an agent one of them started, may review the work';
COMMENT ON COLUMN workflow_run_step_agents.parent_id IS 'the agent that started it, if any';

ALTER TABLE workflow_run_step_agents ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON workflow_run_step_agents FOR SELECT
    USING (account_id = (SELECT current_account_id()));

-- A run's gate checks at a commit, found by the commit (the move out of a gate step asks).
CREATE INDEX commands_run_container_gate ON commands ((args->>'runId'), (args->>'sha'), created_at DESC)
    WHERE kind = 'run_container_gate';
