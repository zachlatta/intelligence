-- The landing place: which one run of a repository is next to land (README, Test capacity).
--
-- Several approved runs can sit at their land step together, held or waiting for another. The test
-- command on a host (scripts/with-test-capacity) runs the next one's full suite before the others,
-- and reads here which one that is. The server gives the place, from what it knows of the runs
-- (internal/workflow/landing_place.go): no run can take it by saying so.

CREATE TABLE landing_places (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id   bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    repo         text NOT NULL,
    run_id       uuid NOT NULL REFERENCES workflow_runs(id) ON DELETE CASCADE,
    held_at      timestamptz NOT NULL,
    expires_at   timestamptz NOT NULL,
    released_at  timestamptz,
    released_why text NOT NULL DEFAULT ''
        CHECK (released_why IN ('', 'landed', 'gave_up', 'ended', 'quiet')),
    CHECK (expires_at > held_at),
    CHECK ((released_at IS NULL) = (released_why = ''))
);

CREATE UNIQUE INDEX landing_places_one_live ON landing_places (account_id, repo) WHERE released_at IS NULL;
CREATE INDEX landing_places_run ON landing_places (run_id);

COMMENT ON TABLE landing_places IS
    'The run of each repository that is next to land, whose full test suite goes first on its host: at most one unreleased row per repository, over at expires_at even before it is released';
COMMENT ON COLUMN landing_places.repo IS 'The repository: host/owner/name in lower case, or path:<host>:<directory> for a checkout with no such origin';
COMMENT ON COLUMN landing_places.expires_at IS 'When the place runs out by itself: 45 minutes after the run''s last move or status report';
COMMENT ON COLUMN landing_places.released_why IS
    'landed (it reported its push); gave_up (it left the land step, was held, has no standing approval any more, or waits on another run); ended (finished, failed or canceled); quiet (stalled, or no sign of life until expires_at)';

ALTER TABLE landing_places ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON landing_places FOR SELECT USING (account_id = (SELECT current_account_id()));

-- The checkouts the landing runs' suites run in: each run's workspace, and wherever its agents
-- work, but never the repository's shared main checkout, which every run could use.
CREATE VIEW landing_place_directories WITH (security_invoker = true) AS
SELECT p.account_id, p.repo, p.run_id, r.title, r.host, d.directory, p.held_at, p.expires_at
FROM landing_places p
JOIN workflow_runs r ON r.id = p.run_id
JOIN LATERAL (
    SELECT w.directory FROM workspaces w WHERE w.host = r.host AND w.id = r.workspace_id
    UNION
    SELECT a.cwd FROM workflow_run_agents m JOIN agents a ON a.host = m.host AND a.id = m.agent_id WHERE m.run_id = r.id
) d ON d.directory NOT IN ('', r.repo)
WHERE p.released_at IS NULL AND p.expires_at > now();

COMMENT ON VIEW landing_place_directories IS
    'The checkouts of the runs that hold a landing place now: a full test suite started in one of them goes ahead of every waiting suite on its host';
