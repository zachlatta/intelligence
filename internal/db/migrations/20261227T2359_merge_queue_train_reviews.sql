-- The second review of a change in a release: the verdict of a fresh checker on the exact assembled
-- commit. A rebuilt release has another tip, and needs another review.
--
-- train_id has no foreign key, like repo_land_requests.train_id: its check would lock the release's row
-- while the review holds the run's, the opposite order of the release service.
CREATE TABLE repo_train_reviews (
    train_id    uuid NOT NULL,
    run_id      uuid NOT NULL REFERENCES workflow_runs(id) ON DELETE CASCADE,
    account_id  bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    tip         text NOT NULL CHECK (tip ~ '^[0-9a-f]{40}([0-9a-f]{24})?$'),
    verdict     text NOT NULL CHECK (verdict IN ('pass', 'fail')),
    summary     text NOT NULL DEFAULT '',
    reviewer_id text NOT NULL CHECK (reviewer_id <> ''),
    at          timestamptz NOT NULL,
    PRIMARY KEY (train_id, run_id, tip)
);
CREATE INDEX repo_train_reviews_run ON repo_train_reviews (run_id);
CREATE INDEX repo_train_reviews_account ON repo_train_reviews (account_id, at DESC);

COMMENT ON TABLE repo_train_reviews IS 'The second review of each change that needed one in a release: one verdict for each assembled commit. A later failure replaces a pass, never the other way';
COMMENT ON COLUMN repo_train_reviews.train_id IS 'repo_merge_trains.id of the release';
COMMENT ON COLUMN repo_train_reviews.tip IS 'The release''s last commit as reviewed (repo_merge_trains.tip_sha): the verdict counts for no other';
COMMENT ON COLUMN repo_train_reviews.reviewer_id IS 'The Paseo agent that recorded it: shown making the call by its own Paseo timeline, and never the run''s orchestrator nor an agent from before the request';

ALTER TABLE repo_train_reviews ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON repo_train_reviews FOR SELECT USING (account_id = (SELECT current_account_id()));

ALTER TABLE repo_merge_train_items
    ADD COLUMN review_asked_at timestamptz,
    ADD COLUMN review_request uuid,
    ADD COLUMN review_known_agents text[] NOT NULL DEFAULT '{}';
COMMENT ON COLUMN repo_merge_train_items.review_asked_at IS 'When the change''s orchestrator was sent the request for its second review (repo_train_reviews), once for each assembly; NULL: not yet, or none is needed. No verdict is taken before it';
COMMENT ON COLUMN repo_merge_train_items.review_request IS 'The id of that request, new for each: the checker''s first message and its call both have it, which shows that it was started, and gave its verdict, for this request';
COMMENT ON COLUMN repo_merge_train_items.review_known_agents IS 'The agents the server knew the run''s host to have at review_asked_at: none of them, nor an agent one of them starts, may give the review';

ALTER TABLE repo_merge_trains ADD COLUMN healthy_at timestamptz;
COMMENT ON COLUMN repo_merge_trains.healthy_at IS 'Since when the release''s commit is known to run, healthy, in deployment; NULL before that, and again when another version answers there';
COMMENT ON COLUMN repo_merge_trains.release_until IS 'Deadline of the current worker claim, reservation or push response window. With no command_id: when to ask the host again, as its test line was busy';

-- The commit a V1 run passed each gate at. A V2 run's gates have gate_attestations.
CREATE TABLE workflow_run_gate_heads (
    event_id   bigint PRIMARY KEY REFERENCES workflow_run_events(id) ON DELETE CASCADE,
    run_id     uuid NOT NULL REFERENCES workflow_runs(id) ON DELETE CASCADE,
    account_id bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    step       integer NOT NULL CHECK (step >= 0),
    sha        text NOT NULL CHECK (sha ~ '^[0-9a-f]{40}([0-9a-f]{24})?$')
);
CREATE INDEX workflow_run_gate_heads_run ON workflow_run_gate_heads (run_id, step);
CREATE INDEX workflow_run_gate_heads_account ON workflow_run_gate_heads (account_id);
COMMENT ON TABLE workflow_run_gate_heads IS 'The commit a V1 run''s checkout was at, with nothing uncommitted, as it passed a gate step. No row: the move brought none, and proves no commit to a release';
COMMENT ON COLUMN workflow_run_gate_heads.event_id IS 'The move out of the gate (workflow_run_events.id, kind next)';
ALTER TABLE workflow_run_gate_heads ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON workflow_run_gate_heads FOR SELECT USING (account_id = (SELECT current_account_id()));
