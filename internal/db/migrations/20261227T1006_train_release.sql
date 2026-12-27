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
    ADD COLUMN release_lease uuid,
    ADD CONSTRAINT repo_merge_trains_phase_check CHECK (
        (release_phase IS NULL AND state <> 'releasing') OR
        (release_phase IS NOT NULL AND mode = 'land' AND (
            (state = 'releasing' AND release_phase IN
                ('assembling','testing','checking','triage','ready','reserved','pushing',
                 'uncertain','deploying','watching','stopped')) OR
            (state = 'superseded' AND release_phase = 'closed') OR
            (state = 'failed' AND release_phase IN ('blocked','restarted'))
        ))
    );

CREATE INDEX repo_land_requests_train ON repo_land_requests(train_id) WHERE train_id IS NOT NULL;
CREATE INDEX repo_land_leases_train ON repo_land_leases(train_id) WHERE train_id IS NOT NULL;

CREATE UNIQUE INDEX repo_merge_train_preparing ON repo_merge_trains(account_id, repo)
    WHERE state='releasing' AND release_phase IN ('assembling','testing','checking','triage','ready');
CREATE UNIQUE INDEX repo_merge_train_lane ON repo_merge_trains(account_id, release_lane)
    WHERE state='releasing' AND release_phase IN ('reserved','pushing','uncertain','deploying','watching','stopped');

COMMENT ON COLUMN repo_queue_settings.mode IS 'Account limit on the base branch mode. Land also needs an enabled server binding and explicit handovers';
COMMENT ON COLUMN repo_queue_settings.stopped IS 'Stops new plans and releases. A push already sent still needs observation';
COMMENT ON COLUMN repo_queue_settings.stop_bot_slugs IS 'Display names of the bots selected for stop and start. Names alone grant no rights';
COMMENT ON COLUMN repo_queue_settings.reorder_bot_slugs IS 'Display names of the bots selected to reorder. Names alone grant no rights';
COMMENT ON COLUMN repo_queue_settings.stop_bot_ids IS 'Stable IDs of bots the owner permits to stop and start this queue';
COMMENT ON COLUMN repo_queue_settings.reorder_bot_ids IS 'Stable IDs of bots the owner permits to reorder this queue, independently of stop rights';

COMMENT ON TABLE repo_land_leases IS 'Exclusive repository reservations for container runs, worktrees and release trains. An unreleased reservation can fence a lane past expiry';
COMMENT ON COLUMN repo_land_leases.run_id IS 'Container run eligible for broker push access during the lease. NULL for worktrees and trains';
COMMENT ON COLUMN repo_land_leases.train_id IS 'Release train holding the lane through push and verification';
COMMENT ON COLUMN repo_land_leases.worker_run_id IS 'Run authorized to push from a worktree under this reservation';
COMMENT ON COLUMN repo_land_leases.worker_base IS 'Observed branch commit used to reserve a worktree push';
COMMENT ON COLUMN repo_land_leases.worker_head IS 'Worktree commit expected in the delivery report';
COMMENT ON COLUMN repo_land_leases.release_lane IS 'Shared destination fenced across repositories in this account. NULL for unbound leases';

COMMENT ON TABLE repo_land_requests IS 'Ordinary land and revert requests and explicit handovers to the release service';
COMMENT ON COLUMN repo_land_requests.status IS 'waiting for a lease, landing (including a handover awaiting assembly or verification), landed, conflict, checks_failed, public_failed, review_needed, patch_changed, failed (including verification failure after push), equivalent, uncertain or canceled';
COMMENT ON COLUMN repo_land_requests.detail IS 'Current wait, outcome or failure reason, including post-push verification';
COMMENT ON COLUMN repo_land_requests.handover IS 'Landing visit, signed change, bundle and authority accepted on the explicit train request. NULL for ordinary land requests';
COMMENT ON COLUMN repo_land_requests.train_id IS 'Train assigned to this request. NULL while awaiting assembly or reassignment and for ordinary land requests';

COMMENT ON TABLE repo_merge_trains IS 'Ordered signed changes assembled on the base branch for shadow planning or explicit release';
COMMENT ON COLUMN repo_merge_trains.state IS 'assembling or planned for a shadow plan, releasing for active releases and held lanes, superseded for replaced plans or completed releases, dropped for discarded plans, failed for errors or restarts';
COMMENT ON COLUMN repo_merge_trains.tip_sha IS 'Final commit assembled on the planning host, also the expected branch commit for a release';
COMMENT ON COLUMN repo_merge_trains.release_phase IS 'Release step or final outcome. NULL for shadow plans. See why and repo_merge_train_steps for details';
COMMENT ON COLUMN repo_merge_trains.release_epoch IS 'Worker claim that must still match when a check or triage result arrives';
COMMENT ON COLUMN repo_merge_trains.release_until IS 'Deadline of the current worker claim, reservation or push response window';
COMMENT ON COLUMN repo_merge_trains.release_build IS 'Assembled members, exact commit range and pinned rules used to check and push it';
COMMENT ON COLUMN repo_merge_trains.release_proof IS 'Results of the required checks for the exact assembled range';
COMMENT ON COLUMN repo_merge_trains.release_lane IS 'Shared destination in this account reserved for push and observation';
COMMENT ON COLUMN repo_merge_trains.release_attempt IS 'Check attempt number, starting at one and incremented on retry';
COMMENT ON COLUMN repo_merge_trains.watch_since IS 'Beginning of the current uninterrupted window of successful observations';
COMMENT ON COLUMN repo_merge_trains.watch_last IS 'Time the release service last recorded post-push observations';
COMMENT ON COLUMN repo_merge_trains.release_samples IS 'Per-check commit, result and observation time for deployment and watch recovery';
COMMENT ON COLUMN repo_merge_trains.release_lease IS 'Repository lease reserved for this train before dispatch';
