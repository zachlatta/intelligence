-- Go-driven 3-step V2 coding workflow state machine (zero LLM orchestrator tokens).
-- Persists every phase transition, retry/send-back count, prior review blockers, non-blocking
-- follow-ups, per-step token caps, and active host command for restart durability.
CREATE TABLE workflow_direct_runs (
    run_id                 uuid PRIMARY KEY REFERENCES workflow_runs(id) ON DELETE CASCADE,
    account_id             bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    phase                  text NOT NULL CHECK (phase IN ('pending', 'building', 'checking', 'reviewing', 'signoff_reading', 'parked_signoff', 'pushing', 'succeeded', 'failed')),
    builder_agent_id       text NOT NULL DEFAULT '',
    reviewer_agent_id      text NOT NULL DEFAULT '',
    head_sha               text NOT NULL DEFAULT '',
    base_sha               text NOT NULL DEFAULT '',
    check_retries          integer NOT NULL DEFAULT 0 CHECK (check_retries >= 0),
    max_check_retries      integer NOT NULL DEFAULT 3 CHECK (max_check_retries BETWEEN 1 AND 3),
    review_round           integer NOT NULL DEFAULT 0 CHECK (review_round >= 0),
    review_sendbacks       integer NOT NULL DEFAULT 0 CHECK (review_sendbacks >= 0),
    max_review_sendbacks   integer NOT NULL DEFAULT 2 CHECK (max_review_sendbacks BETWEEN 1 AND 2),
    prior_blockers         jsonb NOT NULL DEFAULT '[]'::jsonb CHECK (jsonb_typeof(prior_blockers) = 'array'),
    followups              jsonb NOT NULL DEFAULT '[]'::jsonb CHECK (jsonb_typeof(followups) = 'array'),
    last_check_output      text NOT NULL DEFAULT '',
    last_review_summary    text NOT NULL DEFAULT '',
    build_token_cap        bigint NOT NULL DEFAULT 40000000 CHECK (build_token_cap > 0),
    review_token_cap       bigint NOT NULL DEFAULT 15000000 CHECK (review_token_cap > 0),
    build_tokens_baseline  bigint NOT NULL DEFAULT 0 CHECK (build_tokens_baseline >= 0),
    review_tokens_baseline bigint NOT NULL DEFAULT 0 CHECK (review_tokens_baseline >= 0),
    active_command_id      uuid REFERENCES commands(id) ON DELETE SET NULL,
    error                  text NOT NULL DEFAULT '',
    created_at             timestamptz NOT NULL DEFAULT now(),
    updated_at             timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX workflow_direct_runs_active_idx
    ON workflow_direct_runs (account_id, phase)
    WHERE phase NOT IN ('succeeded', 'failed');

CREATE INDEX workflow_direct_runs_cmd_idx
    ON workflow_direct_runs (active_command_id)
    WHERE active_command_id IS NOT NULL;

COMMENT ON TABLE workflow_direct_runs IS 'Durable Go state machine for direct (orchestrator-free) V2 coding workflow runs.';
COMMENT ON COLUMN workflow_direct_runs.phase IS 'Current state machine phase: pending, building, checking, reviewing, signoff_reading, parked_signoff, pushing, succeeded, or failed.';
COMMENT ON COLUMN workflow_direct_runs.builder_agent_id IS 'Container Paseo agent ID of the Builder, reused across check-failure retries and review send-backs.';
COMMENT ON COLUMN workflow_direct_runs.reviewer_agent_id IS 'Container Paseo agent ID of the latest fresh independent Reviewer (never equal to builder_agent_id).';
COMMENT ON COLUMN workflow_direct_runs.prior_blockers IS 'JSON array of blocking findings from the most recent failed review round, checked exclusively on re-review alongside regressions.';
COMMENT ON COLUMN workflow_direct_runs.followups IS 'JSON array of non-blocking nits reported by the Reviewer.';
COMMENT ON COLUMN workflow_direct_runs.active_command_id IS 'Host command currently driving the active phase, reconciled across server restarts.';

ALTER TABLE workflow_direct_runs ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON workflow_direct_runs FOR SELECT USING (account_id = (SELECT current_account_id()));

CREATE TABLE workflow_direct_transitions (
    id         bigserial PRIMARY KEY,
    run_id     uuid NOT NULL REFERENCES workflow_runs(id) ON DELETE CASCADE,
    account_id bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    from_phase text NOT NULL,
    to_phase   text NOT NULL,
    reason     text NOT NULL DEFAULT '',
    head_sha   text NOT NULL DEFAULT '',
    attempt    integer NOT NULL DEFAULT 0,
    at         timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX workflow_direct_transitions_run_idx
    ON workflow_direct_transitions (run_id, id);

COMMENT ON TABLE workflow_direct_transitions IS 'Append-only audit trail of every state transition in a direct V2 coding workflow run.';

ALTER TABLE workflow_direct_transitions ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON workflow_direct_transitions FOR SELECT USING (account_id = (SELECT current_account_id()));
