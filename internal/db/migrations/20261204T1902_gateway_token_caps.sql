-- Gateway token caps and the gateway kill switch (V2; nothing in V1 mints a gateway token).
--
-- Each igt_ gateway token (derived_credentials kind gateway) carries a token cap: the most tokens
-- (input, cache write, cache read and output, as gateway_requests counts them) its scope may use
-- through the gateway. A token derived from a run's root is capped for the whole run (every
-- gateway request of the run counts); a host-scoped token or a Grimm session's is capped for
-- itself. The cap is set when the token is minted: the one asked for, else three times the median
-- of the workflow's succeeded runs (workflow_token_baselines, once it has three), else the
-- server's configured default. A request over the cap is refused with intelligence_budget_exceeded
-- and the gateway signals once (gateway_budget_events): a V2 run goes to waiting_budget, a
-- host-scoped or session token raises an alert, and the server sends one push for either.
--
-- POST /api/workflow-runs/{id}/gateway/revoke revokes a run's gateway tokens and records it in
-- gateway_revocations; no new gateway token is minted for that run after it.

ALTER TABLE derived_credentials
    ADD COLUMN cap_tokens bigint CHECK (cap_tokens > 0),
    ADD COLUMN cap_source text NOT NULL DEFAULT '' CHECK (
        cap_source IN ('', 'requested', 'workflow_median', 'default')),
    ADD COLUMN cap_exceeded_at timestamptz;

COMMENT ON COLUMN derived_credentials.cap_tokens IS
    'Gateway: the most tokens (input + cache write + cache read + output) its scope may use through the gateway: the whole run for a run''s token, the token itself for a host-scoped or session token. NULL: no cap (tokens minted before caps)';
COMMENT ON COLUMN derived_credentials.cap_source IS
    'Where cap_tokens came from: requested (the minting call), workflow_median (3 x the workflow''s median tokens per succeeded run) or default (the server''s configured cap)';
COMMENT ON COLUMN derived_credentials.cap_exceeded_at IS
    'When the gateway first refused a request of this token for being over its cap';

-- The gateway sums a host-scoped or session token's use by credential on every request it checks
-- against the cap (a run's token sums by run_id, already indexed).
CREATE INDEX gateway_requests_credential ON gateway_requests (credential_id) WHERE credential_id IS NOT NULL;

-- A V2 run the gateway stopped for its token cap waits here until its cap is raised or it is
-- canceled (doc 04 §2.3 a). Only container runs ever enter it.
ALTER TABLE workflow_runs DROP CONSTRAINT workflow_runs_status_check;
ALTER TABLE workflow_runs ADD CONSTRAINT workflow_runs_status_check CHECK (
    status IN (
        'waiting_dependency',
        'dependency_blocked',
        'queued',
        'finding_project',
        'starting',
        'running',
        'waiting',
        'waiting_budget',
        'stalled',
        'succeeded',
        'failed',
        'canceled'
    )
);

-- The gateway's signal that a scope went over its cap: one row per run and cap, or per token for
-- a host-scoped or session token. action says what the gateway did: waiting_budget (a V2 run it
-- moved to that status) or alert (anything else). The server sends one push for each row and
-- stamps notified_at (or notify_error).
CREATE TABLE gateway_budget_events (
    id             bigserial PRIMARY KEY,
    account_id     bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    credential_id  uuid NOT NULL REFERENCES derived_credentials(id) ON DELETE CASCADE,
    run_id         uuid REFERENCES workflow_runs(id) ON DELETE CASCADE,
    host           text NOT NULL DEFAULT '',
    provider       text NOT NULL DEFAULT '',
    action         text NOT NULL CHECK (action IN ('waiting_budget', 'alert')),
    used_tokens    bigint NOT NULL CHECK (used_tokens >= 0),
    cap_tokens     bigint NOT NULL CHECK (cap_tokens > 0),
    at             timestamptz NOT NULL DEFAULT now(),
    notified_at    timestamptz,
    notify_error   text NOT NULL DEFAULT ''
);

CREATE UNIQUE INDEX gateway_budget_events_run_cap ON gateway_budget_events (run_id, cap_tokens) WHERE run_id IS NOT NULL;
CREATE UNIQUE INDEX gateway_budget_events_credential ON gateway_budget_events (credential_id) WHERE run_id IS NULL;
CREATE INDEX gateway_budget_events_unnotified ON gateway_budget_events (at) WHERE notified_at IS NULL;
CREATE INDEX gateway_budget_events_account_at ON gateway_budget_events (account_id, at DESC);

COMMENT ON TABLE gateway_budget_events IS
    'Each time a run (or a host-scoped or session gateway token) went over its token cap: usage, cap, what the gateway did (waiting_budget or alert) and when the server pushed it';

ALTER TABLE gateway_budget_events ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON gateway_budget_events FOR SELECT
    USING (account_id = (SELECT current_account_id()));

-- Each use of the run page's gateway kill switch: which run, soft (in-flight streams finish) or
-- hard (they are cut), how many live gateway tokens it revoked.
CREATE TABLE gateway_revocations (
    id          bigserial PRIMARY KEY,
    account_id  bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    run_id      uuid NOT NULL REFERENCES workflow_runs(id) ON DELETE CASCADE,
    hard        boolean NOT NULL,
    credentials integer NOT NULL CHECK (credentials >= 0),
    revoked_at  timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX gateway_revocations_run ON gateway_revocations (run_id, revoked_at);

COMMENT ON TABLE gateway_revocations IS
    'Each revocation of a run''s gateway tokens (POST /api/workflow-runs/{id}/gateway/revoke): soft or hard, and how many live tokens it ended; no new gateway token is minted for the run after one';

ALTER TABLE gateway_revocations ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON gateway_revocations FOR SELECT
    USING (account_id = (SELECT current_account_id()));

-- Tokens per run through the gateway, for each workflow: the median over its succeeded runs and
-- the default cap a new run's gateway token gets (3 x the median), once there are three such runs.
CREATE VIEW workflow_token_baselines WITH (security_invoker = true) AS
WITH per_run AS (
    SELECT g.account_id, g.run_id,
           sum(g.input_tokens + g.cache_write_tokens + g.cache_read_tokens + g.output_tokens)::bigint AS tokens
    FROM gateway_requests g
    WHERE g.run_id IS NOT NULL
    GROUP BY g.account_id, g.run_id
)
SELECT r.account_id,
       r.workflow_id,
       count(*)::bigint AS runs,
       percentile_cont(0.5) WITHIN GROUP (ORDER BY p.tokens)::bigint AS median_tokens,
       CASE WHEN count(*) >= 3 THEN (percentile_cont(0.5) WITHIN GROUP (ORDER BY p.tokens) * 3)::bigint END AS default_cap_tokens
FROM per_run p
JOIN workflow_runs r ON r.id = p.run_id
WHERE r.status = 'succeeded'
GROUP BY r.account_id, r.workflow_id;

COMMENT ON VIEW workflow_token_baselines IS
    'Each workflow''s gateway tokens per succeeded run: how many runs, the median, and the default cap for a new run (3 x the median, NULL under three runs) (security_invoker: account rows only)';

-- Each gateway token's use against its cap. A run's token counts the whole run's gateway use; a
-- host-scoped or session token counts its own.
CREATE VIEW gateway_token_budgets WITH (security_invoker = true) AS
SELECT d.id AS credential_id,
       d.account_id,
       rc.run_id,
       rc.grimm_session_id,
       d.host,
       CASE WHEN rc.run_id IS NOT NULL THEN 'run' ELSE 'credential' END AS scope,
       d.cap_tokens,
       d.cap_source,
       u.tokens AS used_tokens,
       CASE WHEN d.cap_tokens IS NOT NULL THEN greatest(d.cap_tokens - u.tokens, 0) END AS remaining_tokens,
       CASE WHEN d.cap_tokens IS NOT NULL THEN round(u.tokens::numeric / d.cap_tokens, 4) END AS used_fraction,
       coalesce(u.tokens >= d.cap_tokens, false) AS over_cap,
       d.cap_exceeded_at,
       d.minted_at,
       d.expires_at,
       d.revoked_at
FROM derived_credentials d
LEFT JOIN run_credentials rc ON rc.id = d.run_credential_id
CROSS JOIN LATERAL (
    SELECT coalesce(sum(g.input_tokens + g.cache_write_tokens + g.cache_read_tokens + g.output_tokens), 0)::bigint AS tokens
    FROM gateway_requests g
    WHERE CASE WHEN rc.run_id IS NOT NULL THEN g.run_id = rc.run_id ELSE g.credential_id = d.id END
) u
WHERE d.kind = 'gateway';

COMMENT ON VIEW gateway_token_budgets IS
    'Each gateway token''s token use against its cap: scope (run: the whole run counts; credential: the token alone), cap and where it came from, used, remaining, over_cap, when it was first refused (security_invoker: account rows only)';

-- Each run's gateway use against its cap, as the run page shows it: the cap of its newest gateway
-- token, the run's tokens through the gateway, and whether its gateway access was revoked.
CREATE VIEW run_gateway_budgets WITH (security_invoker = true) AS
SELECT r.account_id,
       r.id AS run_id,
       r.status,
       latest.credential_id,
       latest.cap_tokens,
       latest.cap_source,
       latest.used_tokens,
       latest.remaining_tokens,
       latest.used_fraction,
       latest.over_cap,
       latest.cap_exceeded_at,
       (SELECT count(*) FROM gateway_token_budgets b WHERE b.run_id = r.id AND b.revoked_at IS NULL)::integer AS live_credentials,
       rev.revoked_at AS gateway_revoked_at,
       rev.hard AS gateway_revoked_hard
FROM workflow_runs r
JOIN LATERAL (
    SELECT b.* FROM gateway_token_budgets b WHERE b.run_id = r.id ORDER BY b.minted_at DESC LIMIT 1
) latest ON true
LEFT JOIN LATERAL (
    SELECT v.revoked_at, v.hard FROM gateway_revocations v WHERE v.run_id = r.id ORDER BY v.revoked_at DESC LIMIT 1
) rev ON true;

COMMENT ON VIEW run_gateway_budgets IS
    'Each V2 run''s gateway token use against the cap of its newest gateway token, its live gateway tokens, and its newest gateway revocation (security_invoker: account rows only)';

COMMENT ON COLUMN notification_events.kind IS 'Notification category: grimm_reply, grimm_proposal, grimm_ask, grimm_run_failed, workflow_ask, workflow_failed, gateway_budget (test: retired test events)';
