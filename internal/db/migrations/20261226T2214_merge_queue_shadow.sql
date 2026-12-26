-- The merge queue in shadow mode (README, Merge queue): trains of signed changes are planned and shown,
-- and nothing is pushed.
--
-- Everything here is new: no existing table, view or function changes, so the version before this one
-- runs on it as before. The land service's own tables (its requests and leases) are left alone; the
-- queue neither reads its order from them nor writes to them.

CREATE TABLE repo_queue_settings (
    account_id       bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    repo             text NOT NULL CHECK (repo ~ '^[a-z0-9.-]+/[a-z0-9-]{1,39}/[a-z0-9._-]{1,100}$'),
    mode             text NOT NULL DEFAULT 'shadow' CHECK (mode IN ('off', 'shadow', 'land')),
    stopped          boolean NOT NULL DEFAULT false,
    stopped_reason   text NOT NULL DEFAULT '',
    stopped_by       text NOT NULL DEFAULT '',
    stopped_at       timestamptz,
    stop_bot_slugs    text[] NOT NULL DEFAULT '{}',
    reorder_bot_slugs text[] NOT NULL DEFAULT '{}',
    updated_by       text NOT NULL DEFAULT '',
    updated_at       timestamptz NOT NULL DEFAULT now(),
    file_mode        text NOT NULL DEFAULT '' CHECK (file_mode IN ('', 'none', 'off', 'shadow', 'land')),
    file_error       text NOT NULL DEFAULT '',
    planned_inputs   text NOT NULL DEFAULT '',
    planned_base     text NOT NULL DEFAULT '',
    planned_at       timestamptz,
    plan_after       timestamptz,
    plan_error       text NOT NULL DEFAULT '',
    created_at       timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (account_id, repo),
    CHECK (stopped = (stopped_at IS NOT NULL))
);
COMMENT ON TABLE repo_queue_settings IS 'Each repository with a merge queue: the account''s settings for it, and when its trains were last planned. A row comes with the first signed change handed over from a repository whose .intelligence/queue.txt turns the queue on, or with a V2 run''s first sign-off, to read whether that file is there';
COMMENT ON COLUMN repo_queue_settings.repo IS 'The repository as the land service names it: github.com/<owner>/<repo>, lower case';
COMMENT ON COLUMN repo_queue_settings.mode IS 'The account''s choice. The lower of it and file_mode is in effect: off, or shadow (trains are planned and shown, nothing is pushed). land plans as shadow does: no version lands trains yet';
COMMENT ON COLUMN repo_queue_settings.stopped IS 'Whether the queue is stopped: no new train is planned until it is started again';
COMMENT ON COLUMN repo_queue_settings.stop_bot_slugs IS 'The bots that may stop and start the queue, beside the owner. Only the owner changes it; empty until they do';
COMMENT ON COLUMN repo_queue_settings.reorder_bot_slugs IS 'The bots that may put a change first, beside the owner. Only the owner changes it; empty until they do. Stopping gives no right to reorder, nor the other way round';
COMMENT ON COLUMN repo_queue_settings.file_mode IS 'The mode of .intelligence/queue.txt on the base branch, as last read; '''' before that, and none when it has no such file: such a repository has no queue';
COMMENT ON COLUMN repo_queue_settings.file_error IS 'Why that file could not be read as one; the queue is off meanwhile';
COMMENT ON COLUMN repo_queue_settings.planned_inputs IS 'A checksum of the changes and their order the last plan was made from';
COMMENT ON COLUMN repo_queue_settings.planned_base IS 'The base branch''s commit the last plan was made on';
COMMENT ON COLUMN repo_queue_settings.plan_after IS 'The last plan failed (plan_error), or some of its changes'' commits did not come: it is not made again before this time';
COMMENT ON COLUMN repo_queue_settings.plan_error IS 'Why the last plan could not be made; '''' when it was';

CREATE TABLE repo_queue_events (
    id         bigserial PRIMARY KEY,
    account_id bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    repo       text NOT NULL,
    at         timestamptz NOT NULL,
    kind       text NOT NULL CHECK (kind IN ('settings', 'stopped', 'started', 'taken_out', 'put_back', 'put_first', 'planned', 'dropped')),
    actor      text NOT NULL DEFAULT '',
    run_id     uuid REFERENCES workflow_runs(id) ON DELETE CASCADE,
    train_id   uuid,
    text       text NOT NULL DEFAULT ''
);
CREATE INDEX repo_queue_events_repo ON repo_queue_events (account_id, repo, id DESC);
COMMENT ON TABLE repo_queue_events IS 'What happened to a repository''s merge queue: who changed its settings, stopped or started it, took a change out or put one first, and each new plan';
COMMENT ON COLUMN repo_queue_events.actor IS 'account:<username> for the owner in a browser, bot:<slug> for a bot, '''' for Intelligence itself';

CREATE TABLE repo_change_bundles (
    id                uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id        bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    run_id            uuid NOT NULL REFERENCES workflow_runs(id) ON DELETE CASCADE,
    repo              text NOT NULL,
    host              text NOT NULL,
    head              text NOT NULL CHECK (head ~ '^[0-9a-f]{40}([0-9a-f]{24})?$'),
    base              text NOT NULL CHECK (base ~ '^[0-9a-f]{40}([0-9a-f]{24})?$'),
    object_key        text NOT NULL,
    size_bytes        bigint NOT NULL CHECK (size_bytes > 0),
    sha256            text NOT NULL CHECK (sha256 ~ '^[0-9a-f]{64}$'),
    created_at        timestamptz NOT NULL,
    upload_expires_at timestamptz NOT NULL,
    uploaded_at       timestamptz,
    expires_at        timestamptz NOT NULL,
    deleted_at        timestamptz,
    deleted_why       text NOT NULL DEFAULT '' CHECK (deleted_why IN ('', 'expired', 'not_uploaded', 'run_ended', 'superseded')),
    CHECK ((deleted_at IS NULL) = (deleted_why = ''))
);
CREATE INDEX repo_change_bundles_run ON repo_change_bundles (run_id, created_at DESC);
CREATE INDEX repo_change_bundles_kept ON repo_change_bundles (expires_at) WHERE deleted_at IS NULL;
COMMENT ON TABLE repo_change_bundles IS 'The commits of V1 runs'' changes as they asked for their sign-off, each a Git bundle in private object storage, so that the merge queue can plan them on another machine. Never the contents or a URL';
COMMENT ON COLUMN repo_change_bundles.object_key IS 'Its name in object storage, which alone opens nothing';
COMMENT ON COLUMN repo_change_bundles.upload_expires_at IS 'Until when its one upload URL worked';
COMMENT ON COLUMN repo_change_bundles.uploaded_at IS 'When the host said that it was uploaded, and it was there at its size; NULL: not (yet), and no plan reads it';
COMMENT ON COLUMN repo_change_bundles.expires_at IS 'When it is deleted at the latest';
COMMENT ON COLUMN repo_change_bundles.deleted_at IS 'When it was deleted from object storage; NULL while it is kept';
COMMENT ON COLUMN repo_change_bundles.deleted_why IS 'expired (expires_at passed), not_uploaded (never finished), run_ended (its run finished, failed or was canceled) or superseded (the run handed over a newer one)';

CREATE TABLE repo_queue_items (
    run_id         uuid PRIMARY KEY REFERENCES workflow_runs(id) ON DELETE CASCADE,
    account_id     bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    repo           text NOT NULL,
    solo_why       text NOT NULL DEFAULT '',
    removed_at     timestamptz,
    removed_by     text NOT NULL DEFAULT '',
    removed_why    text NOT NULL DEFAULT '',
    priority_rank  bigint,
    prioritized_by text NOT NULL DEFAULT '',
    prioritized_at timestamptz,
    change_id      bigint,
    sha            text NOT NULL DEFAULT '',
    signed_at      timestamptz,
    state          text NOT NULL DEFAULT 'unsigned' CHECK (state IN
        ('ready', 'train', 'later', 'unsigned', 'held', 'taken_out', 'no_bundle', 'edited', 'conflict', 'changed', 'schema', 'on_main', 'left')),
    why            text NOT NULL DEFAULT '',
    files          text[] NOT NULL DEFAULT '{}',
    conflicts_with uuid[] NOT NULL DEFAULT '{}',
    alone_why      text NOT NULL DEFAULT '',
    updated_at     timestamptz NOT NULL
);
CREATE INDEX repo_queue_items_repo ON repo_queue_items (account_id, repo) WHERE state <> 'left';
COMMENT ON TABLE repo_queue_items IS 'Each run whose change is, or was, in a repository''s merge queue: what its owner and the queue''s own bots said of it, and where it stands';
COMMENT ON COLUMN repo_queue_items.solo_why IS 'Why its owner wants it in a train of its own (ask --solo), from its latest ask for a sign-off; '''' when they do not';
COMMENT ON COLUMN repo_queue_items.removed_at IS 'When its owner took it out of the queue; NULL while it is in';
COMMENT ON COLUMN repo_queue_items.priority_rank IS 'Lower goes first, before every change without one; NULL: in the order the changes were signed';
COMMENT ON COLUMN repo_queue_items.change_id IS 'The approval it stands on (signoff_changes.id)';
COMMENT ON COLUMN repo_queue_items.sha IS 'The signed commit';
COMMENT ON COLUMN repo_queue_items.state IS 'ready (signed, and to be planned), train (in a planned train), later (it waits for one after the next), unsigned (no approval stands), held (approved, and waiting for another run), taken_out, no_bundle (its commits did not come, or not whole), edited (what came is not what was signed), conflict (in files), changed (rebased, it is not the signed change), schema (the live version cannot run on its migrations), on_main (nothing of it is left to land) or left (it landed, ended or belongs to no queue any more)';
COMMENT ON COLUMN repo_queue_items.conflicts_with IS 'conflict: the runs before it in the train that it conflicts with; empty when that is the base branch';
COMMENT ON COLUMN repo_queue_items.alone_why IS 'Why it goes in a train of its own, as last planned: its owner''s reason, a solo path, rows its migration deletes, or a conflict in taking it back';

CREATE TABLE repo_merge_trains (
    id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id      bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    repo            text NOT NULL,
    mode            text NOT NULL CHECK (mode IN ('shadow', 'land')),
    state           text NOT NULL CHECK (state IN ('assembling', 'planned', 'superseded', 'dropped', 'failed')),
    position        integer NOT NULL DEFAULT 1 CHECK (position IN (1, 2)),
    parent_train_id uuid REFERENCES repo_merge_trains(id) ON DELETE SET NULL,
    base_sha        text NOT NULL DEFAULT '',
    tip_sha         text NOT NULL DEFAULT '',
    solo_why        text NOT NULL DEFAULT '',
    host            text NOT NULL DEFAULT '',
    command_id      uuid,
    inputs          text NOT NULL DEFAULT '',
    why             text NOT NULL DEFAULT '',
    created_at      timestamptz NOT NULL,
    planned_at      timestamptz,
    ended_at        timestamptz,
    CHECK ((state IN ('assembling', 'planned')) = (ended_at IS NULL))
);
CREATE UNIQUE INDEX repo_merge_trains_one_assembling ON repo_merge_trains (account_id, repo) WHERE state = 'assembling';
CREATE UNIQUE INDEX repo_merge_trains_one_planned ON repo_merge_trains (account_id, repo, position) WHERE state = 'planned';
CREATE INDEX repo_merge_trains_command ON repo_merge_trains (command_id) WHERE state = 'assembling';
CREATE INDEX repo_merge_trains_ended ON repo_merge_trains (ended_at) WHERE ended_at IS NOT NULL;
COMMENT ON TABLE repo_merge_trains IS 'The trains a repository''s merge queue put together: signed changes, one after the other on the base branch. In shadow mode a train ends at planned: it is shown, and never pushed. Those that ended are kept 14 days';
COMMENT ON COLUMN repo_merge_trains.state IS 'assembling (a host puts it together), planned (the current plan), superseded (a newer plan replaced it), dropped (the queue was turned off) or failed (it could not be put together; why says so)';
COMMENT ON COLUMN repo_merge_trains.position IS '1 the current train; 2 the next, put together on top of it';
COMMENT ON COLUMN repo_merge_trains.base_sha IS 'The commit it is on: the base branch''s, or for the next train the current one''s last';
COMMENT ON COLUMN repo_merge_trains.tip_sha IS 'Its last commit, which only the host that put it together has';
COMMENT ON COLUMN repo_merge_trains.solo_why IS 'Why its one change goes alone; '''' for a train any change may share';
COMMENT ON COLUMN repo_merge_trains.inputs IS 'A checksum of the changes and their order it was planned from';

CREATE TABLE repo_merge_train_items (
    train_id            uuid NOT NULL REFERENCES repo_merge_trains(id) ON DELETE CASCADE,
    run_id              uuid NOT NULL REFERENCES workflow_runs(id) ON DELETE CASCADE,
    account_id          bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    place               integer NOT NULL CHECK (place > 0),
    sha                 text NOT NULL,
    base_sha            text NOT NULL,
    tip_sha             text NOT NULL,
    commits             integer NOT NULL CHECK (commits > 0),
    needs_second_review boolean NOT NULL DEFAULT false,
    review_why          text NOT NULL DEFAULT '',
    migrations          jsonb NOT NULL DEFAULT '[]' CHECK (jsonb_typeof(migrations) = 'array'),
    PRIMARY KEY (train_id, run_id),
    UNIQUE (train_id, place)
);
CREATE INDEX repo_merge_train_items_run ON repo_merge_train_items (run_id);
COMMENT ON TABLE repo_merge_train_items IS 'The changes of each train, in order, each with its own commits';
COMMENT ON COLUMN repo_merge_train_items.sha IS 'The signed commit';
COMMENT ON COLUMN repo_merge_train_items.base_sha IS 'The commit before the change''s own in the train; tip_sha is its last';
COMMENT ON COLUMN repo_merge_train_items.needs_second_review IS 'Whether the review gate runs once more before it lands, for the reason in review_why: the rule a run lands under by itself (land_checks). Its sign-off stays';
COMMENT ON COLUMN repo_merge_train_items.migrations IS 'Its migrations that got a new time, to run after the base branch''s newest: [{"from", "to"}]';

CREATE TABLE repo_merge_train_steps (
    id         bigserial PRIMARY KEY,
    train_id   uuid NOT NULL REFERENCES repo_merge_trains(id) ON DELETE CASCADE,
    account_id bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    kind       text NOT NULL,
    ok         boolean NOT NULL,
    detail     text NOT NULL DEFAULT '',
    at         timestamptz NOT NULL
);
CREATE INDEX repo_merge_train_steps_train ON repo_merge_train_steps (train_id, id);
COMMENT ON TABLE repo_merge_train_steps IS 'What was done to put a train together: fetch, commits (they came whole, as signed), assemble, migrations and take_back (each change comes out again without a conflict)';

ALTER TABLE repo_queue_settings ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON repo_queue_settings FOR SELECT USING (account_id = (SELECT current_account_id()));
ALTER TABLE repo_queue_events ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON repo_queue_events FOR SELECT USING (account_id = (SELECT current_account_id()));
ALTER TABLE repo_change_bundles ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON repo_change_bundles FOR SELECT USING (account_id = (SELECT current_account_id()));
ALTER TABLE repo_queue_items ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON repo_queue_items FOR SELECT USING (account_id = (SELECT current_account_id()));
ALTER TABLE repo_merge_trains ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON repo_merge_trains FOR SELECT USING (account_id = (SELECT current_account_id()));
ALTER TABLE repo_merge_train_items ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON repo_merge_train_items FOR SELECT USING (account_id = (SELECT current_account_id()));
ALTER TABLE repo_merge_train_steps ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON repo_merge_train_steps FOR SELECT USING (account_id = (SELECT current_account_id()));

CREATE VIEW repo_merge_queue WITH (security_invoker = true) AS
SELECT i.account_id,
       i.repo,
       i.run_id,
       coalesce(nullif(btrim(r.task_summary), ''), r.title) AS title,
       r.runtime,
       r.owner_bot_slug,
       i.sha,
       i.signed_at,
       i.state,
       i.why,
       i.files,
       i.conflicts_with,
       i.alone_why,
       i.priority_rank,
       i.prioritized_by,
       i.removed_by,
       i.removed_why,
       t.position AS train,
       t.id AS train_id,
       c.place,
       c.commits,
       coalesce(c.needs_second_review, false) AS needs_second_review,
       coalesce(c.review_why, '') AS review_why,
       coalesce(c.migrations, '[]') AS migrations,
       i.updated_at
FROM repo_queue_items i
JOIN workflow_runs r ON r.id = i.run_id
LEFT JOIN (repo_merge_train_items c JOIN repo_merge_trains t ON t.id = c.train_id AND t.state = 'planned') ON c.run_id = i.run_id AND c.sha = i.sha AND i.state = 'train'
WHERE i.state <> 'left';
COMMENT ON VIEW repo_merge_queue IS 'Each change in a repository''s merge queue now: the planned train it is in (train 1 the current one, 2 the next; place its place there), or its state and why it stays out. The queue''s page (/queue) reads it';
