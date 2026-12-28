-- The checks of a commit that changes .intelligence/environment.yaml (README, Repository environments,
-- A commit that changes the file): the empty containers they run in, beside the tries. An addition with a
-- default: the server before this change runs on it.

ALTER TABLE run_environment_tries ADD COLUMN purpose text NOT NULL DEFAULT 'try' CHECK (purpose IN ('try', 'gate', 'land'));
COMMENT ON COLUMN run_environment_tries.purpose IS
    'try: intelligence environment try, the only kind that lets a commit be checked and landed; gate or land: the environment was started again for the checks of a commit with a passed try, and passed says that it started and they ran, not how they went (gate_attestations and repo_land_requests have that)';
