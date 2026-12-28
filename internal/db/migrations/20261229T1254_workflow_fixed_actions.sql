-- Fixed actions (docs/workflows.md#fixed-actions): one retry of a failed CI job, or one reviewed edit of a
-- shared skill, as a workflow run that starts no agent. The run and its record are made before anything is
-- sent, and the record outlives the switch that turns the shortcut off. Zero-downtime: new tables, and a
-- column with a constant default.
ALTER TABLE workflow_runs ADD COLUMN fixed_action text NOT NULL DEFAULT '';
COMMENT ON COLUMN workflow_runs.fixed_action IS 'The kind of fixed action this run is (workflow_fixed_actions.kind): it starts no agent and takes no place on its host. Empty for every other run';

CREATE TABLE workflow_fixed_actions (
    run_id         uuid PRIMARY KEY REFERENCES workflow_runs(id) ON DELETE CASCADE,
    account_id     bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    kind           text NOT NULL CHECK (kind IN ('ci_retry', 'skill_edit')),
    dedupe_key     text NOT NULL CHECK (dedupe_key <> ''),
    holds          boolean NOT NULL DEFAULT true,
    request        jsonb NOT NULL,
    reason         text NOT NULL CHECK (reason <> ''),
    bot_id         uuid REFERENCES bots(id) ON DELETE SET NULL,
    bot_turn_id    uuid,
    agent_token_id uuid REFERENCES agent_approval_tokens(id) ON DELETE SET NULL,
    granted_token_id uuid REFERENCES agent_approval_tokens(id) ON DELETE SET NULL,
    host           text NOT NULL,
    state          text NOT NULL DEFAULT 'checking' CHECK (state IN ('checking', 'granted', 'ended')),
    outcome        text NOT NULL DEFAULT '' CHECK (outcome IN ('', 'succeeded', 'failed', 'unchanged', 'refused', 'unknown')),
    summary        text NOT NULL DEFAULT '',
    receipt        jsonb NOT NULL DEFAULT '{}',
    command_id     uuid,
    looks          integer NOT NULL DEFAULT 0,
    next_look_at   timestamptz,
    requested_at   timestamptz NOT NULL,
    granted_at     timestamptz,
    dispatched_at  timestamptz,
    follow_until   timestamptz,
    ended_at       timestamptz,
    CHECK ((state = 'ended') = (outcome <> '') AND (state = 'ended') = (ended_at IS NOT NULL)),
    CHECK (state <> 'granted' OR granted_at IS NOT NULL)
);
CREATE UNIQUE INDEX workflow_fixed_actions_once ON workflow_fixed_actions (account_id, dedupe_key) WHERE holds;
CREATE INDEX workflow_fixed_actions_open ON workflow_fixed_actions (run_id) WHERE state <> 'ended';
CREATE INDEX workflow_fixed_actions_account ON workflow_fixed_actions (account_id, requested_at DESC);
CREATE INDEX workflow_fixed_actions_command ON workflow_fixed_actions (command_id) WHERE state <> 'ended';

COMMENT ON TABLE workflow_fixed_actions IS 'Each fixed action a bot asked for, one a run: who asked, in which turn, for what and why, when it was let act, what the provider answered and how it ended';
COMMENT ON COLUMN workflow_fixed_actions.dedupe_key IS 'What it acts on: the failed job of one attempt, or the skill, its base version and the exact edit';
COMMENT ON COLUMN workflow_fixed_actions.holds IS 'The same request is answered with this run and starts no other: while it is open, and for good once it was let act. False for one that ended with nothing sent';
COMMENT ON COLUMN workflow_fixed_actions.request IS 'The typed request, as it was checked. It is refused when it holds what looks like a secret';
COMMENT ON COLUMN workflow_fixed_actions.bot_turn_id IS 'The bot turn that asked (bot_turns.id)';
COMMENT ON COLUMN workflow_fixed_actions.agent_token_id IS 'The bot''s agent session that allowed the request';
COMMENT ON COLUMN workflow_fixed_actions.granted_token_id IS 'The bot''s agent session as it was let act: the authority is checked again then';
COMMENT ON COLUMN workflow_fixed_actions.state IS 'checking: nothing may be sent yet; granted: the host was let act, once, and what came of it is looked up; ended';
COMMENT ON COLUMN workflow_fixed_actions.outcome IS 'succeeded; failed; unchanged (nothing to change, nothing sent); refused (nothing sent); unknown (something may have been sent, and it is not sent again)';
COMMENT ON COLUMN workflow_fixed_actions.receipt IS 'What the provider said: request id, HTTP status, the resulting attempt, the jobs that ran in it, or the version saved. Never a credential';
COMMENT ON COLUMN workflow_fixed_actions.command_id IS 'The newest host command (commands.id). NULL while the next look waits for next_look_at';
COMMENT ON COLUMN workflow_fixed_actions.looks IS 'How many host commands have looked for what came of it';
COMMENT ON COLUMN workflow_fixed_actions.dispatched_at IS 'When the provider is known to have taken it; NULL when its answer was lost';
COMMENT ON COLUMN workflow_fixed_actions.follow_until IS 'When it is given up as unknown if nothing is settled';

ALTER TABLE workflow_fixed_actions ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON workflow_fixed_actions FOR SELECT USING (account_id = (SELECT current_account_id()));

CREATE TABLE skill_maintainers (
    account_id bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    skill      text NOT NULL CHECK (skill ~ '^[a-z0-9][a-z0-9._-]{0,99}$'),
    bot_id     uuid NOT NULL REFERENCES bots(id) ON DELETE CASCADE,
    created_at timestamptz NOT NULL,
    PRIMARY KEY (account_id, skill, bot_id)
);
CREATE INDEX skill_maintainers_bot ON skill_maintainers (bot_id);
COMMENT ON TABLE skill_maintainers IS 'Which bots may edit which shared skills with a fixed action. Only the owner, or an agent token the owner let edit bots, adds one; a skill with none takes no such edit';
ALTER TABLE skill_maintainers ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON skill_maintainers FOR SELECT USING (account_id = (SELECT current_account_id()));
