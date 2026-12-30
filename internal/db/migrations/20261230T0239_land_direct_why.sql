-- Every landing is in one place: through the merge queue (handover), or the ordinary way with its reason.
-- The server before this one inserts rows without the column, and never reads it.
ALTER TABLE repo_land_requests ADD COLUMN direct_why text NOT NULL DEFAULT '';

COMMENT ON COLUMN repo_land_requests.direct_why IS 'Why this landing went the ordinary way and not through the merge queue ('''' for one handed over, and before this was kept). A V1 run''s own push has a row from when it is told to push (uncertain), which becomes landed when the push is seen';
COMMENT ON TABLE repo_land_requests IS 'Every landing and ask to land, of V1 and V2 runs: changes handed to the merge queue (handover), V2 runs'' requests to the land service and its reverts, and V1 runs'' own pushes. direct_why says why one did not go through the queue';
COMMENT ON COLUMN repo_land_requests.handover IS 'The landing visit, signed change, bundle and authority that the merge queue took the change with, as the run landed. NULL for a landing that goes around the queue';
COMMENT ON TABLE workflow_run_gate_heads IS 'The commit a V1 run''s checkout was at, with nothing uncommitted, as it passed a gate step. No row: the move brought none. A record only: a release asks that the gate was passed, at whatever commit';
