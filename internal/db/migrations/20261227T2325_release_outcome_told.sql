-- The outcome of a handed-over change its run was last told of ('' while there is none): what the
-- queue still has to say survives a restart. Older servers never read or write it.
ALTER TABLE repo_land_requests ADD COLUMN release_told text NOT NULL DEFAULT '';

-- How many release steps that this change was in reached no verdict. It stays with the handover over the
-- releases it is in; at the cap the queue stops.
ALTER TABLE repo_land_requests ADD COLUMN release_tries integer NOT NULL DEFAULT 0;

CREATE INDEX repo_land_requests_untold ON repo_land_requests (account_id, repo, id)
    WHERE handover IS NOT NULL AND (status <> 'landing' OR landed_sha <> '')
      AND release_told <> CASE WHEN status = 'landing' THEN 'delivered' ELSE status END;
