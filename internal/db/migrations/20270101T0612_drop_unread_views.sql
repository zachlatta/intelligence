-- No page, program, function or view that stays reads these 24 views. What each said is a query of the tables
-- and views that stay.
-- deploy: overlap (the server before this one reads none of them, and the drop locks only them)
-- schema-growth: views -24

DROP VIEW
    agent_days,
    bot_owner_starts_24h,
    bot_requests_set_for_later,
    bot_routine_audit_24h,
    bot_thread_status,
    bot_turn_audit_24h,
    devbox_spend_limit_status,
    ended_run_spend,
    gateway_attribution_totals,
    host_run_footprint,
    login_llm_usage_hourly,
    provider_modes,
    repository_open_runs,
    run_gateway_agent_usage,
    run_gateway_budgets,
    run_liveness,
    runtime_image_models,
    usage_totals,
    workflow_llm_usage,
    workflow_repository_memory,
    workflow_run_step_times,
    workflow_runs_unanswered,
    workflow_test_results,
    workspace_diff_files;

-- These comments named them.
COMMENT ON VIEW bot_status IS 'Each bot (deleted ones too: deleted_at) with its counts of files, living pages, threads, queued turns, routines and open goals, its newest message (when, its role, who wrote it and its first line with text) and finished turn, how many of its turns run now (active_turns) and one of them (active_turn_id, _status, _host, _agent_id: the main chat''s when it runs; bot_turns has each thread''s, by lane_id), its active/auditing/needs_input goal summary, how many goals wait for the owner (waiting_goals) and the one that asked last (waiting_goal_*, also while another goal runs), the names and tokens of its model groups (model_group, bg_model_group; NULL for a fixed model), and unread_count: its replies for the owner past the account''s read cursor (bot_unread_messages)';
COMMENT ON TABLE devbox_spend_limits IS 'The burst devbox spend limits an account''s owner saved on the Settings page: each set column replaces the server''s value in devbox_spend_limit_server (NULL keeps it)';
COMMENT ON COLUMN repository_limit_holds.repository IS 'The repository as repository_open_runs_at names it';
COMMENT ON FUNCTION repository_open_runs_at(timestamptz) IS 'Each repository''s open runs against how many it lands, as of a time. open_runs began and have neither landed nor ended, without those that wait for another run (runs_waiting_for_runs), those nothing has touched for three days and those the limit would have held until now. landed_runs landed in the last three days. run_limit is how many may be open before new work waits: what it lands in a day, at least 4, or NULL (no limit) when none landed in 14 days. Only runs of workflows with a land step count';
COMMENT ON COLUMN workflow_runs.liveness IS 'V2 container runs: the liveness state (run_liveness_at) the stall watchdog last saw; empty for V1 (paseo) runs';
COMMENT ON COLUMN workflow_runs.token_cap_tokens IS 'The token cap of a V2 run after someone raised it (POST /api/agent-token/runs/{id}/raise-cap); NULL: the one its gateway token was minted with (derived_credentials.cap_tokens)';
