-- A V2 run that used up its token cap could only be canceled and started again. Its cap can be raised now: this
-- keeps the higher one for the tokens the run gets later. The server before this one mints them with the default.
ALTER TABLE workflow_runs ADD COLUMN token_cap_tokens bigint CHECK (token_cap_tokens > 0);

COMMENT ON COLUMN workflow_runs.token_cap_tokens IS 'The token cap of a V2 run after someone raised it (POST /api/agent-token/runs/{id}/raise-cap); NULL: the one its gateway token was minted with (run_gateway_budgets.cap_tokens)';
