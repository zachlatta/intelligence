-- A limit on the open runs of one repository (README, The run queue, Open runs per repository). A
-- repository lands its runs one at a time: with more open on it than it lands, each one that lands
-- makes the others rebase and test again. The limit delays only new work that agents launch.
--
-- The rule is here, once: internal/repolimit asks it for the V1 queue, the V2 pool scheduler and the
-- burst devbox detector, and repository_open_runs shows it. Until the server's switch is on
-- (WORKFLOW_QUEUE_REPOSITORY_LIMIT), it only records in repository_limit_holds what it would do.
-- Zero-downtime: new functions, a table, a view and an index.

-- A git remote as one name, however it is written (https, ssh, scp-like), without its credentials:
-- owner/name on GitHub, host/path elsewhere, or '' for one that is no remote (a folder).
CREATE FUNCTION git_remote_name(remote text) RETURNS text
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
    SELECT coalesce(nullif(github_repository(remote), ''),
        regexp_replace(
            substring(regexp_replace(lower(btrim(remote)), '(\.git)?/*$', '')
                FROM '^(?:(?:https?|ssh|git)://(?:[^/@]*@)?|[^/@:]+@)([a-z0-9.-]+(?::[0-9]+/|[:/])/*[^/].*)$'),
            '^([a-z0-9.-]+)(?::[0-9]+/|[:/])/*', '\1/'),
        '')
$$;
COMMENT ON FUNCTION git_remote_name(text) IS 'The repository a git remote names, however it is written: owner/name on GitHub, host/path elsewhere, or an empty string for no remote';

-- The name of the repository a run works on: that of its folder's origin, so checkouts on several
-- hosts are one repository; of its own URL (a V2 run); or else its host and folder.
CREATE FUNCTION repository_name(p_host text, p_repo text, p_origin text) RETURNS text
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
    SELECT coalesce(nullif(git_remote_name(p_origin), ''), nullif(git_remote_name(p_repo), ''),
        CASE WHEN p_repo LIKE '%://%' THEN p_repo ELSE p_host || ':' || p_repo END)
$$;
COMMENT ON FUNCTION repository_name(text, text, text) IS 'The repository a run on p_host in p_repo works on, given the folder''s origin (host_repositories.origin_url): owner/name on GitHub, host/path for another remote, else host:folder';

-- The first land step of a workflow definition, counted from 0; NULL when it has none.
CREATE FUNCTION workflow_land_step(p_definition jsonb) RETURNS integer
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
    SELECT min(s.i)::int - 1 FROM jsonb_array_elements(p_definition->'steps') WITH ORDINALITY s(step, i)
    WHERE s.step->>'id' = 'land' OR s.step->>'id' LIKE 'land-%'
$$;
COMMENT ON FUNCTION workflow_land_step(jsonb) IS 'The first land step (id land, or land-...) of a workflow definition, counted from 0 as workflow_runs.step is; NULL for a workflow with none, whose runs land nothing';

-- Whether nothing of a run has begun but, at most, finding its project. A V2 run begins when it is
-- placed: its finder already has a container on a host, which stays the run's.
CREATE FUNCTION workflow_run_unbegun(r workflow_runs) RETURNS boolean
LANGUAGE sql STABLE AS $$
    SELECT r.status IN ('queued', 'finding_project', 'waiting_dependency', 'dependency_blocked')
        AND r.orchestrator_id = '' AND r.workspace_id = '' AND r.step = 0
        AND r.resume_queued_at IS NULL AND r.start_retry_at IS NULL
        AND NOT EXISTS (SELECT 1 FROM workflow_run_host_moves m WHERE m.run_id = r.id AND m.kind = 'reschedule')
        AND NOT EXISTS (SELECT 1 FROM run_placements p WHERE p.run_id = r.id AND p.placed_at IS NOT NULL)
$$;
COMMENT ON FUNCTION workflow_run_unbegun(workflow_runs) IS 'Whether nothing of the run has begun but, at most, finding its project; a V2 run has begun once it was placed on a host';

-- What a run carries that must not wait: '' for ordinary work. Its brief says so on a line of its own
-- ("Carries: release train", "Carries: rollback" or "Carries: live fix"), or its title or summary does
-- in words. Words may let through a run that is none of these, which costs less than holding one that is.
CREATE FUNCTION workflow_run_carries(p_title text, p_summary text, p_input text) RETURNS text
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
    SELECT coalesce(
        lower(substring(p_input FROM '(?in)^[ \t]*carries:[ \t]*(release train|rollback|live fix)[ \t]*\r?$')),
        CASE
            WHEN w ~* '\m(release|merge|landing)[ -]trains?\M|\mtrain [0-9]+\M' THEN 'release train'
            WHEN w ~* '\m(roll(s|ed|ing)?[ -]?back|reverts?|reverted|reverting)\M' THEN 'rollback'
            WHEN w ~* '\m(hot[ -]?fix|outage|incident)\M|\m(site|server|app|page|service|production|prod) (is |are )?(down|broken)\M|\mbroken (live|in prod(uction)?|on prod(uction)?)\M|\mlive fix\M|\m(production|prod|live) (is |are )?(down|broken)\M' THEN 'live fix'
        END, '')
    FROM (SELECT concat_ws(E'\n', p_title, p_summary) AS w) x
$$;
COMMENT ON FUNCTION workflow_run_carries(text, text, text) IS 'What the run carries that a repository''s limit never holds: release train, rollback or live fix, from a line of its brief ("Carries: rollback") or the words of its title or summary; empty for ordinary work';

-- Whether a repository's limit may delay the run at all: only work an agent launched. A run the
-- account's owner started or whose proposal they approved has no agent token; one they started by hand
-- or that has immediate priority never waits either, nor one whose blocked dependency they overrode
-- (Start anyway, which keeps its place in the queue: it is not started_by_hand), nor a scheduled one, nor
-- one that carries a train, a rollback or a live fix, nor one that a live run waits on, which could then
-- never go on.
CREATE FUNCTION workflow_run_may_be_held(r workflow_runs) RETURNS boolean
LANGUAGE sql STABLE AS $$
    SELECT r.agent_token_id IS NOT NULL AND NOT r.started_by_hand AND r.priority <> 'immediate' AND r.schedule_id IS NULL
        AND workflow_run_carries(r.title, r.task_summary, r.input) = ''
        AND NOT EXISTS (SELECT 1 FROM workflow_run_dependencies d WHERE d.run_id = r.id AND d.overridden_at IS NOT NULL)
        AND NOT EXISTS (SELECT 1 FROM workflow_runs w WHERE w.account_id = r.account_id AND w.finished_at IS NULL
            AND lower(btrim(w.activity_waiting_on)) = r.id::text)
        AND NOT EXISTS (SELECT 1 FROM signoff_changes c WHERE c.hold_run_id = r.id AND c.hold_state = 'waiting')
$$;
COMMENT ON FUNCTION workflow_run_may_be_held(workflow_runs) IS 'Whether a repository''s limit may delay the run before it begins: work an agent launched, not started by hand or anyway, immediate, scheduled, carrying a train, a rollback or a live fix, or waited on by a live run';

-- Whether a live run waits for another run (its approval is held for one, or it says it waits on a live
-- one): it does nothing until that run is done, so it must not take the place that run needs to start.
CREATE FUNCTION workflow_run_waits_for_run(r workflow_runs) RETURNS boolean
LANGUAGE sql STABLE AS $$
    SELECT EXISTS (SELECT 1 FROM signoff_changes c WHERE c.run_id = r.id AND c.hold_state = 'waiting')
        OR EXISTS (SELECT 1 FROM workflow_runs w WHERE w.account_id = r.account_id AND w.id <> r.id AND w.finished_at IS NULL
            AND w.id = CASE WHEN lower(btrim(r.activity_waiting_on)) ~ '^[0-9a-f]{8}-([0-9a-f]{4}-){3}[0-9a-f]{12}$' THEN btrim(r.activity_waiting_on)::uuid END)
$$;
COMMENT ON FUNCTION workflow_run_waits_for_run(workflow_runs) IS 'Whether the run waits for another run: its sign-off is approved and held for one, or it says it waits on a live one';

CREATE TABLE repository_limit_holds (
    id             bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    account_id     bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    run_id         uuid NOT NULL REFERENCES workflow_runs(id) ON DELETE CASCADE,
    repository     text NOT NULL,
    enforced       boolean NOT NULL,
    reason         text NOT NULL,
    open_runs      integer NOT NULL,
    run_limit      integer NOT NULL,
    held_at        timestamptz NOT NULL,
    released_at    timestamptz,
    release_reason text NOT NULL DEFAULT '' CHECK (release_reason IN ('', 'room', 'exempt', 'started', 'switched')),
    CHECK ((released_at IS NULL) = (release_reason = ''))
);
CREATE UNIQUE INDEX repository_limit_holds_open ON repository_limit_holds (run_id) WHERE released_at IS NULL;
CREATE INDEX repository_limit_holds_account ON repository_limit_holds (account_id, held_at DESC);
ALTER TABLE repository_limit_holds ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_holds ON repository_limit_holds FOR SELECT USING (account_id = (SELECT current_account_id()));
COMMENT ON TABLE repository_limit_holds IS 'Each new run that its repository''s limit on open runs held (enforced), or would have held had the server''s switch been on (not enforced: the run started all the same), from when and until when';
COMMENT ON COLUMN repository_limit_holds.repository IS 'The repository as repository_open_runs names it';
COMMENT ON COLUMN repository_limit_holds.enforced IS 'true: the run waited; false: only a record of what the limit would have done';
COMMENT ON COLUMN repository_limit_holds.reason IS 'What the run was, or would have been, told it waits for';
COMMENT ON COLUMN repository_limit_holds.open_runs IS 'Open runs on the repository when it was held';
COMMENT ON COLUMN repository_limit_holds.run_limit IS 'The limit then';
COMMENT ON COLUMN repository_limit_holds.held_at IS 'When it was first held; not enforced: when it started, and would have waited instead';
COMMENT ON COLUMN repository_limit_holds.released_at IS 'When the limit let it go, or would have; NULL while it holds';
COMMENT ON COLUMN repository_limit_holds.release_reason IS 'room (a run landed or ended), exempt (it may no longer be held: started by hand, or a live run waits on it), started (it started or ended), switched (the switch was turned)';

-- Counted under a host's queue lock, so by index: both what landed lately and whether an open run has landed.
CREATE INDEX workflow_run_events_landings ON workflow_run_events (at, run_id) WHERE kind IN ('landed', 'landed_by', 'nothing_to_land');

-- Each repository's open runs against what it lands, at a time. Only runs of workflows with a land step
-- count, on both sides.
CREATE FUNCTION repository_open_runs_at(p_now timestamptz)
RETURNS TABLE (account_id bigint, repository text, open_runs integer, runs_waiting_for_runs integer, landed_runs integer, run_limit integer)
LANGUAGE sql STABLE AS $$
    WITH origin AS MATERIALIZED (
        SELECT h.host, h.directory, max(h.origin_url) AS url FROM host_repositories h GROUP BY 1, 2
    ), live AS (
        SELECT r.id, true AS live FROM workflow_runs r WHERE r.finished_at IS NULL AND r.status NOT IN ('succeeded', 'failed', 'canceled')
    ), landed AS (
        SELECT e.run_id AS id, max(e.at) AS at FROM workflow_run_events e
        WHERE e.kind IN ('landed', 'landed_by') AND e.at > p_now - interval '14 days' AND e.at <= p_now GROUP BY 1
    ), run AS (
        SELECT r.account_id, repository_name(r.host, r.repo, coalesce(o.url, '')) AS repository, landed.at AS landed_at,
               -- began, and has neither landed nor ended
               coalesce(live.live, false) AND NOT workflow_run_unbegun(r) AND r.updated_at > p_now - interval '3 days'
                   AND NOT EXISTS (SELECT 1 FROM workflow_run_events e WHERE e.run_id = r.id AND e.kind IN ('landed', 'landed_by', 'nothing_to_land'))
                   AND NOT EXISTS (SELECT 1 FROM repository_limit_holds h WHERE h.run_id = r.id AND h.released_at IS NULL AND NOT h.enforced) AS open,
               coalesce(live.live, false) AND workflow_run_waits_for_run(r) AS waits
        FROM live FULL JOIN landed USING (id)
        JOIN workflow_runs r USING (id)
        JOIN workflow_versions v ON v.workflow_id = r.workflow_id AND v.version = r.version
        LEFT JOIN origin o ON o.host = r.host AND o.directory = r.repo
        WHERE r.repo <> '' AND workflow_land_step(v.definition) IS NOT NULL
    )
    SELECT run.account_id, run.repository,
           (count(*) FILTER (WHERE run.open AND NOT run.waits))::int,
           (count(*) FILTER (WHERE run.open AND run.waits))::int,
           (count(*) FILTER (WHERE run.landed_at > p_now - interval '3 days'))::int,
           CASE WHEN count(run.landed_at) > 0 THEN greatest(4, ceil(count(*) FILTER (WHERE run.landed_at > p_now - interval '3 days') / 3.0)::int) END
    FROM run GROUP BY 1, 2
$$;
COMMENT ON FUNCTION repository_open_runs_at(timestamptz) IS 'repository_open_runs as of a time, which the queue asks with its own clock';

CREATE VIEW repository_open_runs WITH (security_invoker = true) AS
SELECT account_id, repository, open_runs, runs_waiting_for_runs, landed_runs, run_limit, coalesce(open_runs >= run_limit, false) AS full
FROM repository_open_runs_at(now());
COMMENT ON VIEW repository_open_runs IS 'Each repository''s open runs against how many it lands. While full is true, new runs that agents launch on it wait, or with the server''s switch off are only recorded (repository_limit_holds). Only runs of workflows with a land step count; a repository with none open or landed lately has no row';
COMMENT ON COLUMN repository_open_runs.repository IS 'owner/name on GitHub, host/path for another remote, else host:folder';
COMMENT ON COLUMN repository_open_runs.open_runs IS 'Runs that began and have neither landed nor ended, except those that wait for another run, those nothing has touched for three days, and those the limit would have held until now';
COMMENT ON COLUMN repository_open_runs.runs_waiting_for_runs IS 'Open runs left out of open_runs because they wait for another run (held at their sign-off for it, or saying so)';
COMMENT ON COLUMN repository_open_runs.landed_runs IS 'Runs that landed on it in the last three days, themselves or carried by another run';
COMMENT ON COLUMN repository_open_runs.run_limit IS 'How many may be open before new work waits: the runs it lands in a day, over the last three, at least 4; NULL (no limit) when none has landed in 14 days';
COMMENT ON COLUMN repository_open_runs.full IS 'Whether open_runs has reached run_limit';
