-- The secret broker reads for itself whether the merge queue may land and which release is being pushed
-- (internal/secretbroker/release_state.go), so it takes nobody's word for it. It gets only the columns
-- that say so, and may still write none of these tables.
GRANT SELECT (account_id, repo, mode, file_mode, stopped, updated_at, land_confirmed_at, land_confirmed_write, land_binding, land_seal)
    ON repo_queue_settings TO intelligence_secret_broker;
CREATE POLICY secret_broker_reads ON repo_queue_settings FOR SELECT TO intelligence_secret_broker USING (true);

GRANT SELECT (id, account_id, repo, state, host, base_sha, tip_sha, command_id, release_phase, release_epoch, release_lease, release_build)
    ON repo_merge_trains TO intelligence_secret_broker;
CREATE POLICY secret_broker_reads ON repo_merge_trains FOR SELECT TO intelligence_secret_broker USING (true);

-- It could read the whole of repo_land_leases, by the grant that let it see which run holds the land lease.
-- These are all the columns that it reads, for that and for a release; the row policy stays as it is.
REVOKE SELECT ON repo_land_leases FROM intelligence_secret_broker;
GRANT SELECT (id, account_id, repo, run_id, train_id, expires_at, released_at) ON repo_land_leases TO intelligence_secret_broker;
