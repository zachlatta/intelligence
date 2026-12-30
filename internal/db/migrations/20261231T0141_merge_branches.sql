-- V2 runs push a branch of their own, merge/<target branch>/<run>, to Intelligence's Git proxy, and are over. The queue
-- merges those branches into their target one at a time (docs/workflows.md, Merging pushed branches).
--
-- A merge under way is a row of repo_merge_trains in a state of its own, merging, so its container has the login, the
-- lease and the receipts a release's has, and nothing that looks for a release (state releasing) sees it.
-- deploy: overlap (the checks only grow in the statement that replaces them, the new columns are nullable or have a default, and the old version starts and reads no row in the new states)

ALTER TABLE workflow_runs ADD COLUMN merge_target text NOT NULL DEFAULT '';
COMMENT ON COLUMN workflow_runs.merge_target IS 'The branch a V2 run''s work merges into, as its container was first made with it, while the gateway takes pushes; it never changes after. '''' otherwise: the run lands with the land service, or is a V1 run';

ALTER TABLE workflow_runs ADD COLUMN land_service_sha text NOT NULL DEFAULT '';
COMMENT ON COLUMN workflow_runs.land_service_sha IS 'The pushed commit that the queue does not take because it changes the environment file or a GitHub workflow: the one commit that a run with a merge_target may land with the land service';

ALTER TABLE gateway_heartbeats ADD COLUMN takes_pushes boolean NOT NULL DEFAULT false;
COMMENT ON COLUMN gateway_heartbeats.takes_pushes IS 'This gateway takes what V2 runs push. Only runs whose container was made while every live gateway did are told to push; an older gateway leaves it false';

CREATE TABLE merge_branches (
    id           bigserial PRIMARY KEY,
    account_id   bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    run_id       uuid NOT NULL REFERENCES workflow_runs(id) ON DELETE CASCADE,
    repo         text NOT NULL CHECK (repo ~ '^[a-z0-9.-]+/[a-z0-9-]{1,39}/[a-z0-9._-]{1,100}$'),
    target       text NOT NULL CHECK (target <> ''),
    sha          text NOT NULL CHECK (sha ~ '^[0-9a-f]{40}([0-9a-f]{24})?$'),
    title        text NOT NULL,
    state        text NOT NULL DEFAULT 'waiting' CHECK (state IN ('waiting', 'merging', 'agent', 'merged', 'live', 'stuck', 'replaced', 'removed')),
    detail       text NOT NULL DEFAULT '',
    files        text[] NOT NULL DEFAULT '{}',
    decisions    bigint NOT NULL DEFAULT 0,
    reviews      bigint NOT NULL DEFAULT 0,
    carried_by   bigint REFERENCES merge_branches(id) ON DELETE SET NULL,
    train_id     uuid,
    tries        integer NOT NULL DEFAULT 0 CHECK (tries >= 0),
    next_try     timestamptz,
    moves        integer NOT NULL DEFAULT 0 CHECK (moves >= 0),
    asked_at     timestamptz NOT NULL,
    pushed_at    timestamptz NOT NULL,
    started_at   timestamptz,
    base_sha     text NOT NULL DEFAULT '',
    merged_sha   text NOT NULL DEFAULT '',
    merged_at    timestamptz,
    deploy_url   text NOT NULL DEFAULT '',
    deploy_seconds integer NOT NULL DEFAULT 0 CHECK (deploy_seconds >= 0),
    deploy_until timestamptz,
    deploy_tries integer NOT NULL DEFAULT 0 CHECK (deploy_tries >= 0),
    live_at      timestamptz,
    told         text NOT NULL DEFAULT '',
    updated_at   timestamptz NOT NULL,
    CHECK ((state IN ('merged', 'live')) <= (merged_at IS NOT NULL AND merged_sha <> '')),
    CHECK ((state = 'live') = (live_at IS NOT NULL))
);
CREATE UNIQUE INDEX merge_branches_one_open ON merge_branches (run_id) WHERE state IN ('waiting', 'merging', 'agent', 'stuck');
CREATE INDEX merge_branches_line ON merge_branches (account_id, repo, target, id) WHERE state IN ('waiting', 'merging', 'agent', 'stuck', 'merged');
CREATE INDEX merge_branches_run ON merge_branches (run_id, id DESC);
CREATE INDEX merge_branches_merged ON merge_branches (account_id, repo, merged_sha) WHERE merged_sha <> '';
CREATE INDEX merge_branches_carried ON merge_branches (carried_by) WHERE carried_by IS NOT NULL;
COMMENT ON TABLE merge_branches IS 'Each branch a V2 run pushed to be merged, and what became of it: one row for each original run, with when and as what it merged and when it was live, also when one branch carried several';
COMMENT ON COLUMN merge_branches.sha IS 'The commit that was pushed: the one the run''s reviews and sign-off are of';
COMMENT ON COLUMN merge_branches.state IS 'waiting (in line), merging, agent (an agent works on it: carried_by is what it pushes), merged (on the target, its deploy not seen yet), live, stuck (it needs somebody: detail says why), replaced (its run pushed a newer commit) or removed (taken out by the owner, or its run was canceled)';
COMMENT ON COLUMN merge_branches.decisions IS 'The run''s newest sign-off decision when it was accepted: a later one that is no approval takes it out of line';
COMMENT ON COLUMN merge_branches.reviews IS 'The run''s newest review when it was accepted: a later one that does not pass takes it out of line';
COMMENT ON COLUMN merge_branches.carried_by IS 'The branch that merges this one with others, or with a conflict resolved; its merge is this one''s too';
COMMENT ON COLUMN merge_branches.moves IS 'How often its merge was ready, or nearly, and the target had moved or was busy. It costs no try, and somebody is told once it happens often';
COMMENT ON COLUMN merge_branches.asked_at IS 'Its place in the repository''s one line of landings: when it was pushed, or when its last merge ended without landing it';
COMMENT ON COLUMN merge_branches.next_try IS 'Not merged again before this, after a try that came to no result; the branches behind it go on';
COMMENT ON COLUMN merge_branches.merged_sha IS 'The merge commit on the target that has it';
COMMENT ON COLUMN merge_branches.live_at IS 'When the deploy was seen to run it; the merge''s time for a repository that declares no deploy to look at';
COMMENT ON COLUMN merge_branches.told IS 'The outcome whoever asked was last told: live, stuck, not_live or moving (the target keeps moving under it)';

CREATE TABLE merge_bundles (
    branch_id  bigint PRIMARY KEY REFERENCES merge_branches(id) ON DELETE CASCADE,
    account_id bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    sha256     text NOT NULL CHECK (sha256 ~ '^[0-9a-f]{64}$'),
    bytes      bigint NOT NULL CHECK (bytes > 0),
    sealed     bytea NOT NULL
);
COMMENT ON TABLE merge_bundles IS 'The commits of a branch that is not merged yet, as a sealed Git bundle: the private Git server''s own copy, deleted once the branch is merged, replaced or removed';

CREATE TABLE merge_switch (
    account_id bigint PRIMARY KEY REFERENCES accounts(id) ON DELETE CASCADE,
    stopped    boolean NOT NULL,
    why        text NOT NULL DEFAULT '',
    by_name    text NOT NULL DEFAULT '',
    at         timestamptz NOT NULL
);
COMMENT ON TABLE merge_switch IS 'The one switch for all merging. No row: on. While it is stopped nothing merges, and pushed branches wait in line';

CREATE TABLE merge_targets (
    account_id bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    repo       text NOT NULL,
    branch     text NOT NULL,
    head_sha   text NOT NULL,
    read_at    timestamptz NOT NULL,
    next_read  timestamptz NOT NULL,
    problem    text NOT NULL DEFAULT '',
    told_at    timestamptz,
    PRIMARY KEY (account_id, repo, branch)
);
COMMENT ON TABLE merge_targets IS 'Each branch the queue merges into, and up to which commit its history was matched with the merge records';
COMMENT ON COLUMN merge_targets.told_at IS 'When the owner was told, once, that a commit got on it without the queue';

CREATE TABLE merge_strays (
    account_id bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    repo       text NOT NULL,
    branch     text NOT NULL,
    sha        text NOT NULL,
    title      text NOT NULL DEFAULT '',
    committed_at timestamptz,
    seen_at    timestamptz NOT NULL,
    PRIMARY KEY (account_id, repo, branch, sha)
);
COMMENT ON TABLE merge_strays IS 'Commits on a target branch with no merge record: somebody or something pushed them without the queue. They stop nothing';

ALTER TABLE repo_merge_trains
    ADD COLUMN merge_branch_id bigint REFERENCES merge_branches(id) ON DELETE CASCADE,
    DROP CONSTRAINT repo_merge_trains_state_check,
    DROP CONSTRAINT repo_merge_trains_check,
    DROP CONSTRAINT repo_merge_trains_phase_check,
    ADD CONSTRAINT repo_merge_trains_state_check CHECK
        (state IN ('assembling','planned','superseded','dropped','failed') OR (state='releasing' AND mode='land')
         OR (state IN ('merging','merged','unmerged') AND merge_branch_id IS NOT NULL)),
    ADD CONSTRAINT repo_merge_trains_check CHECK
        ((state IN ('assembling','planned','releasing','merging')) = (ended_at IS NULL)),
    ADD CONSTRAINT repo_merge_trains_phase_check CHECK (
        (merge_branch_id IS NOT NULL AND (state <> 'merging') = (release_phase IS NULL)
            AND (release_phase IS NULL OR release_phase IN ('checking','pushing','uncertain','watching'))) OR
        (merge_branch_id IS NULL AND (
        (release_phase IS NULL AND state <> 'releasing') OR
        (release_phase IS NOT NULL AND mode = 'land' AND (
            (state = 'releasing' AND release_phase IN
                ('assembling','testing','checking','triage','ready','reserved','pushing',
                 'uncertain','deploying','watching','stopped')) OR
            (state = 'superseded' AND release_phase = 'closed') OR
            (state = 'failed' AND release_phase IN ('blocked','restarted'))
        ))))
    );
CREATE UNIQUE INDEX repo_merge_trains_one_merge ON repo_merge_trains (account_id, repo)
    WHERE state = 'merging' AND release_phase <> 'watching';
CREATE INDEX repo_merge_trains_merge ON repo_merge_trains (merge_branch_id) WHERE merge_branch_id IS NOT NULL;
COMMENT ON COLUMN repo_merge_trains.merge_branch_id IS 'The pushed branch (merge_branches) this container merges, or whose deploy it looks at (release_phase watching); NULL for a train of the older queue';

ALTER TABLE merge_branches ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON merge_branches FOR SELECT USING (account_id = (SELECT current_account_id()));
ALTER TABLE merge_bundles ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON merge_bundles FOR SELECT USING (account_id = (SELECT current_account_id()));
ALTER TABLE merge_switch ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON merge_switch FOR SELECT USING (account_id = (SELECT current_account_id()));
ALTER TABLE merge_targets ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON merge_targets FOR SELECT USING (account_id = (SELECT current_account_id()));
ALTER TABLE merge_strays ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON merge_strays FOR SELECT USING (account_id = (SELECT current_account_id()));

-- The secret broker gives a merge's container a GitHub login while it merges and the switch is on.
GRANT SELECT (merge_branch_id) ON repo_merge_trains TO intelligence_secret_broker;
GRANT SELECT (account_id, stopped) ON merge_switch TO intelligence_secret_broker;
CREATE POLICY secret_broker_reads ON merge_switch FOR SELECT TO intelligence_secret_broker USING (true);

-- A run that waits for another starts once that run's branch has merged, not as soon as it was pushed.
CREATE OR REPLACE VIEW workflow_run_dependency_status WITH (security_invoker = true) AS
SELECT d.id,
       d.account_id,
       d.run_id,
       d.depends_on_run_id,
       d.depends_on_proposal_id,
       coalesce(d.depends_on_run_id, p.started_run_id) AS resolved_run_id,
       d.condition,
       d.overridden_at,
       d.created_at,
       CASE WHEN coalesce(d.depends_on_run_id, p.started_run_id) IS NOT NULL THEN 'run' ELSE 'proposal' END AS target_kind,
       coalesce(tr.status, p.effective_status, '') AS target_status,
       coalesce(nullif(tr.task_summary, ''), nullif(p.summary, ''), nullif(tr.title, ''), '') AS target_title,
       coalesce(tw.name, pw.name, p.before_state->>'name', '') AS target_workflow_name,
       coalesce(tr.host, nullif(p.host, ''), p.before_state->'definition'->>'host', '') AS target_host,
       coalesce(tr.repo, '') AS target_repo,
       CASE
           WHEN d.overridden_at IS NOT NULL THEN 'overridden'
           WHEN tr.id IS NOT NULL THEN
               CASE
                   WHEN tr.status = 'succeeded' THEN
                       CASE coalesce((SELECT m.state FROM merge_branches m WHERE m.run_id = tr.id AND m.state <> 'replaced' ORDER BY m.id DESC LIMIT 1), 'live')
                           WHEN 'merged' THEN 'satisfied'
                           WHEN 'live' THEN 'satisfied'
                           WHEN 'removed' THEN CASE WHEN d.condition = 'on_any_finish' THEN 'satisfied' ELSE 'blocked' END
                           WHEN 'stuck' THEN CASE WHEN d.condition = 'on_any_finish' THEN 'satisfied' ELSE 'waiting' END
                           ELSE 'waiting'
                       END
                   WHEN tr.status IN ('failed', 'canceled') THEN
                       CASE WHEN d.condition = 'on_any_finish' THEN 'satisfied' ELSE 'blocked' END
                   ELSE 'waiting'
               END
           WHEN p.id IS NOT NULL THEN
               CASE
                   WHEN p.effective_status IN ('rejected', 'withdrawn', 'expired', 'stale') THEN
                       CASE WHEN d.condition = 'on_any_finish' THEN 'satisfied' ELSE 'blocked' END
                   ELSE 'waiting'
               END
           ELSE 'blocked'
       END AS state
FROM workflow_run_dependencies d
LEFT JOIN workflow_proposal_status p ON p.id = d.depends_on_proposal_id
LEFT JOIN workflow_runs tr ON tr.id = coalesce(d.depends_on_run_id, p.started_run_id)
LEFT JOIN workflows tw ON tw.id = tr.workflow_id
LEFT JOIN workflows pw ON pw.id = p.workflow_id;
