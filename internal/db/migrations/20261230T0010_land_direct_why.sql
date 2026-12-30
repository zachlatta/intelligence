-- Every landing is in one place: through the merge queue (handover), or the ordinary way with its reason.
-- The server before this one inserts rows without the column, and never reads it.
ALTER TABLE repo_land_requests ADD COLUMN direct_why text NOT NULL DEFAULT '';

COMMENT ON COLUMN repo_land_requests.direct_why IS 'Why this landing went the ordinary way and not through the merge queue ('''' for one handed over, and before this was kept). A V1 run''s own push has a row from when it is told to push (uncertain), which becomes landed when the push is seen';
