-- The normal outcome scan is a fixed recent window. Older work comes
-- only from live requests.
CREATE INDEX bot_request_recent_ends ON workflow_runs (finished_at, id)
    WHERE status IN ('succeeded','failed','canceled');
