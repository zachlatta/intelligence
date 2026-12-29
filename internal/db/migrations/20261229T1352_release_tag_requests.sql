-- Approvals of a gateway release tag at a commit that already landed (README, Release tags), and what
-- became of each. Apart from signoff_changes on purpose: an approval to land a branch is never one to
-- publish a tag, nor the reverse. Only adds: a server from before this neither reads nor writes it.
CREATE TABLE release_tag_requests (
    id                bigserial PRIMARY KEY,
    account_id        bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    run_id            uuid NOT NULL REFERENCES workflow_runs(id) ON DELETE CASCADE,
    step              integer NOT NULL CHECK (step >= 0),
    ask_event_id      bigint NOT NULL UNIQUE REFERENCES workflow_run_events(id) ON DELETE CASCADE,
    repo              text NOT NULL CHECK (repo ~ '^[a-z0-9.-]+/[a-z0-9-]{1,39}/[a-z0-9._-]{1,100}$'),
    tag               text NOT NULL CHECK (tag ~ '^gateway-v[1-9][0-9]{0,8}$'),
    target_sha        text NOT NULL CHECK (target_sha ~ '^[0-9a-f]{40}$'),
    reviewed_main     text NOT NULL CHECK (reviewed_main ~ '^[0-9a-f]{40}$'),
    reviewed_live     text NOT NULL CHECK (reviewed_live ~ '^[0-9a-f]{40}$'),
    intervening       text[] NOT NULL DEFAULT '{}',
    landing_run_id    uuid NOT NULL,
    state             text NOT NULL DEFAULT 'requested' CHECK (state IN
        ('requested', 'approved', 'dispatched', 'published', 'rejected', 'not_sent', 'mismatch', 'unknown')),
    created_at        timestamptz NOT NULL,
    approved_at       timestamptz,
    approved_event_id bigint,
    dispatched_at     timestamptz,
    dispatch_agent_id text NOT NULL DEFAULT '',
    tag_object        text NOT NULL DEFAULT '' CHECK (tag_object = '' OR tag_object ~ '^[0-9a-f]{40}$'),
    evidence          jsonb CHECK (jsonb_typeof(evidence) = 'object'),
    remote_object     text NOT NULL DEFAULT '' CHECK (remote_object = '' OR remote_object ~ '^[0-9a-f]{40}$'),
    remote_target     text NOT NULL DEFAULT '' CHECK (remote_target = '' OR remote_target ~ '^[0-9a-f]{40}$'),
    detail            text NOT NULL DEFAULT '',
    finished_at       timestamptz,
    CHECK ((state = 'requested') = (approved_at IS NULL)),
    CHECK ((approved_at IS NULL) = (approved_event_id IS NULL)),
    CHECK ((state IN ('requested', 'approved')) = (dispatched_at IS NULL)),
    CHECK ((dispatched_at IS NULL) = (tag_object = '')),
    CHECK ((dispatched_at IS NULL) = (evidence IS NULL)),
    CHECK ((state IN ('requested', 'approved', 'dispatched')) = (finished_at IS NULL)),
    CHECK (tag_object <> target_sha),
    CHECK (state <> 'published' OR (remote_object = tag_object AND remote_target = target_sha))
);
CREATE INDEX release_tag_requests_run ON release_tag_requests (run_id, id DESC);
-- A name whose push may have arrived is never pushed again, by this run or another.
CREATE UNIQUE INDEX release_tag_requests_used ON release_tag_requests (account_id, repo, tag)
    WHERE state IN ('dispatched', 'published', 'mismatch', 'unknown');

COMMENT ON TABLE release_tag_requests IS 'Each ask to publish one annotated gateway release tag at a commit that already landed: what was reviewed, its single-use approval, the one push it allowed and the receipt read back from the remote';
COMMENT ON COLUMN release_tag_requests.ask_event_id IS 'The sign-off ask that showed the tag. The approval counts only while that ask is the run''s latest and its approval stands (land_approvals)';
COMMENT ON COLUMN release_tag_requests.repo IS 'The canonical repository the tag goes to; no other one';
COMMENT ON COLUMN release_tag_requests.reviewed_main IS 'The remote main''s commit that was reviewed: a main that moved since needs a new approval';
COMMENT ON COLUMN release_tag_requests.reviewed_live IS 'The commit the healthy server ran at the review';
COMMENT ON COLUMN release_tag_requests.intervening IS 'Every commit of reviewed_main that target_sha does not have, each named by whoever asked';
COMMENT ON COLUMN release_tag_requests.landing_run_id IS 'The run whose recorded, checked landing put target_sha on main';
COMMENT ON COLUMN release_tag_requests.state IS 'requested; approved (may be used once); dispatched (used: one push was allowed, and its result is not recorded); published (the remote has tag_object, peeled to target_sha); rejected (the remote refused the push); not_sent (the last look before the push found a difference); mismatch (the remote has another object there, left as it is); unknown (the push may have arrived). Nothing goes back to approved';
COMMENT ON COLUMN release_tag_requests.evidence IS 'What the host read before the push was allowed: main, live, the commits between, the CI checks that passed on target_sha and the one ref of the dry run';
COMMENT ON COLUMN release_tag_requests.tag_object IS 'The annotated tag object that the one push names; '''' before it was allowed';
COMMENT ON COLUMN release_tag_requests.remote_target IS 'The commit the remote''s tag peels to; '''' when it has none or a lightweight one';

ALTER TABLE release_tag_requests ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON release_tag_requests FOR SELECT
    USING (account_id = (SELECT current_account_id()));
