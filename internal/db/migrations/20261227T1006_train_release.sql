-- Names are for display. No existing name becomes a grant.
ALTER TABLE repo_queue_settings
    ADD COLUMN stop_bot_ids text[] NOT NULL DEFAULT '{}',
    ADD COLUMN reorder_bot_ids text[] NOT NULL DEFAULT '{}';

-- A train uses the existing single-live-lease index. No run matches its
-- lease in the gateway or the broker. Old inserts still require a run.
ALTER TABLE repo_land_leases
    ADD COLUMN train_id uuid,
    ADD COLUMN worker_run_id uuid REFERENCES workflow_runs(id) ON DELETE CASCADE,
    ADD COLUMN worker_base text,
    ADD COLUMN worker_head text,
    ADD COLUMN release_lane text,
    ALTER COLUMN run_id DROP NOT NULL,
    ADD CONSTRAINT one_land_holder CHECK (num_nonnulls(run_id, train_id, worker_run_id) = 1);

-- A worktree reservation never supplies a broker run_id. Its matching
-- delivery report and observed branch, not a timeout, release the fence.
CREATE UNIQUE INDEX repo_land_lane_one_live ON repo_land_leases(account_id, release_lane)
    WHERE release_lane IS NOT NULL AND released_at IS NULL;

-- A handed-over request is already owned by the land service (landing),
-- never a waiting single-run push, including on a server rollback.
ALTER TABLE repo_land_requests
    ADD COLUMN handover jsonb,
    ADD COLUMN train_id uuid;

ALTER TABLE repo_merge_trains
    DROP CONSTRAINT repo_merge_trains_state_check,
    DROP CONSTRAINT repo_merge_trains_check,
    ADD CONSTRAINT repo_merge_trains_state_check CHECK
        (state IN ('assembling','planned','superseded','dropped','failed') OR (state='releasing' AND mode='land')),
    ADD CONSTRAINT repo_merge_trains_check CHECK
        ((state IN ('assembling','planned','releasing')) = (ended_at IS NULL)),
    ADD COLUMN release_phase text,
    ADD COLUMN release_epoch uuid,
    ADD COLUMN release_until timestamptz,
    ADD COLUMN release_build jsonb,
    ADD COLUMN release_proof jsonb,
    ADD COLUMN release_lane text,
    ADD COLUMN release_attempt integer NOT NULL DEFAULT 1,
    ADD COLUMN watch_since timestamptz,
    ADD COLUMN watch_last timestamptz,
    ADD COLUMN release_samples jsonb,
    ADD COLUMN release_lease uuid;

CREATE UNIQUE INDEX repo_merge_train_preparing ON repo_merge_trains(account_id, repo)
    WHERE state='releasing' AND release_phase IN ('assembling','testing','checking','triage','ready');
CREATE UNIQUE INDEX repo_merge_train_lane ON repo_merge_trains(account_id, release_lane)
    WHERE state='releasing' AND release_phase IN ('reserved','pushing','uncertain','deploying','watching','stopped');
COMMENT ON COLUMN repo_merge_trains.release_phase IS 'Progress of an explicitly handed-over release. NULL for shadow plans. The reason is in why and each attempt in repo_merge_train_steps';
COMMENT ON COLUMN repo_land_requests.handover IS 'Landing step, approval, bundle and authority generation accepted on the explicit land move. NULL for ordinary land requests';
