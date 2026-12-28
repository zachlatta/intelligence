-- Production rebuilds as fixed actions (docs/workflows.md#production-rebuilds): one retry of a failed
-- deployment, only with a clearance that the app's clearing bot recorded for exactly that release, commit and failed
-- deployment. Zero-downtime: new tables, a wider check and a nullable column.
ALTER TABLE workflow_fixed_actions
    DROP CONSTRAINT workflow_fixed_actions_kind_check,
    ADD CONSTRAINT workflow_fixed_actions_kind_check CHECK (kind IN ('ci_retry', 'skill_edit', 'production_retry')),
    ADD COLUMN live_at timestamptz;
COMMENT ON COLUMN workflow_fixed_actions.live_at IS 'production_retry: when the rebuilt commit was first seen live and healthy. The watch runs from then';

CREATE TABLE production_apps (
    account_id     bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    name           text NOT NULL CHECK (name ~ '^[a-z0-9][a-z0-9._-]{0,99}$'),
    provider_id    text NOT NULL CHECK (provider_id ~ '^[a-z0-9]{20,32}$'),
    repo           text NOT NULL,
    branch         text NOT NULL,
    health_url     text NOT NULL,
    claim          text NOT NULL CHECK (claim <> ''),
    watch_minutes  integer NOT NULL CHECK (watch_minutes BETWEEN 1 AND 240),
    clearer_bot_id uuid NOT NULL REFERENCES bots(id) ON DELETE CASCADE,
    updated_at     timestamptz NOT NULL,
    PRIMARY KEY (account_id, name)
);
CREATE INDEX production_apps_clearer ON production_apps (clearer_bot_id);
COMMENT ON TABLE production_apps IS 'The apps whose failed deployment a fixed action may build again, once. Only the owner, or an agent token the owner let edit bots, adds one';
COMMENT ON COLUMN production_apps.provider_id IS 'The app''s id at the deployment provider';
COMMENT ON COLUMN production_apps.health_url IS 'Answers JSON with status and version, the live commit';
COMMENT ON COLUMN production_apps.claim IS 'The deploy claim (workflow_run_claims.deliverable) that everything that deploys the app holds';
COMMENT ON COLUMN production_apps.clearer_bot_id IS 'The one bot whose clearance lets a rebuild go. It cannot ask for one itself';
ALTER TABLE production_apps ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON production_apps FOR SELECT USING (account_id = (SELECT current_account_id()));

CREATE TABLE production_clearances (
    id                   uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id           bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    app                  text NOT NULL,
    release              text NOT NULL CHECK (release <> ''),
    commit_sha           text NOT NULL CHECK (commit_sha ~ '^[0-9a-f]{40}$'),
    deployment           text NOT NULL CHECK (deployment ~ '^[a-z0-9]{20,32}$'),
    release_owner_bot_id uuid NOT NULL REFERENCES bots(id) ON DELETE CASCADE,
    cleared_by_bot_id    uuid NOT NULL REFERENCES bots(id) ON DELETE CASCADE,
    cleared_in_turn      uuid NOT NULL,
    reason               text NOT NULL CHECK (reason <> ''),
    cleared_at           timestamptz NOT NULL,
    expires_at           timestamptz NOT NULL,
    withdrawn_at         timestamptz,
    used_by_run          uuid REFERENCES workflow_runs(id) ON DELETE SET NULL,
    used_at              timestamptz
);
CREATE UNIQUE INDEX production_clearances_one ON production_clearances (account_id, app, commit_sha) WHERE withdrawn_at IS NULL;
CREATE INDEX production_clearances_account ON production_clearances (account_id, cleared_at DESC);
COMMENT ON TABLE production_clearances IS 'Each word that one failed deployment may be built again, once: of which release, commit and deployment, for which bot, by which bot and in which turn';
COMMENT ON COLUMN production_clearances.release IS 'The approved release, as its approver names it (such as the run that landed it)';
COMMENT ON COLUMN production_clearances.release_owner_bot_id IS 'The bot that may ask for the rebuild, and gets the outcome back';
COMMENT ON COLUMN production_clearances.used_at IS 'When a run was let act on it. It then counts for no other, whatever came of that';
ALTER TABLE production_clearances ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON production_clearances FOR SELECT USING (account_id = (SELECT current_account_id()));
