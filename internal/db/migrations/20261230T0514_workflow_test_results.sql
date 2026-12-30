CREATE TABLE workflow_test_attempts (
    account_id bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    run_id uuid REFERENCES workflow_runs(id) ON DELETE CASCADE,
    train_id uuid REFERENCES repo_merge_trains(id) ON DELETE CASCADE,
    -- The request can leave this train and join another after the check.
    train_requests bigint[] CHECK (cardinality(train_requests) BETWEEN 1 AND 6),
    step integer,
    generation integer,
    source text NOT NULL CHECK (source IN ('agent','gate','land','train')),
    attempt uuid NOT NULL,
    recorded_at timestamptz NOT NULL DEFAULT now(),
    checks jsonb CHECK (jsonb_typeof(checks) = 'array' AND jsonb_array_length(checks) BETWEEN 1 AND 256),
    CHECK ((source = 'train') = (train_id IS NOT NULL) AND (source = 'train') = (run_id IS NULL)
           AND (step IS NULL) = (run_id IS NULL) AND (source = 'agent') = (generation IS NOT NULL)),
    UNIQUE NULLS NOT DISTINCT (run_id, source, attempt)
);
CREATE INDEX workflow_test_attempts_recent ON workflow_test_attempts(account_id,recorded_at DESC);
CREATE INDEX workflow_test_attempts_train ON workflow_test_attempts(train_id) WHERE train_id IS NOT NULL;
ALTER TABLE workflow_test_attempts ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON workflow_test_attempts FOR SELECT USING (account_id = (SELECT current_account_id()));
COMMENT ON TABLE workflow_test_attempts IS 'Diagnostic observations only. One per runner command or guest Go invocation. NULL checks means started without a final report.';

CREATE VIEW workflow_test_results WITH (security_invoker=true) AS
SELECT a.account_id, coalesce(a.run_id,i.run_id) AS run_id, coalesce(a.step,i.step) AS step,
       a.source, a.attempt, a.train_id, a.recorded_at, c.n AS check_no,
       coalesce((c.v->>'try')::int, CASE WHEN a.source <> 'land' THEN 1 END) AS try_no, c.v->>'check' AS check_key,
       c.v->>'verdict' AS check_result, coalesce(c.v->>'state','missing') AS coverage,
       t.n AS test_no, t.v->>'key' AS test_key,
       coalesce(t.v->>'result',c.v->>'state','missing') AS result,
       CASE WHEN t.v->>'result'='fail' THEN 'test_failed'
            WHEN t.v IS NULL THEN CASE c.v->>'verdict'
              WHEN 'fail' THEN 'check_failed' WHEN 'timeout' THEN 'timeout' WHEN 'error' THEN 'runner_error'
            END END AS reason
FROM workflow_test_attempts a
LEFT JOIN repo_land_requests i ON i.id=ANY(a.train_requests) AND i.account_id=a.account_id
LEFT JOIN LATERAL jsonb_array_elements(a.checks) WITH ORDINALITY c(v,n) ON true
LEFT JOIN LATERAL jsonb_array_elements(c.v->'tests') WITH ORDINALITY t(v,n) ON true
WHERE a.run_id IS NOT NULL OR i.step IS NOT NULL;
COMMENT ON VIEW workflow_test_results IS 'V2 diagnostics, zero-based step at dispatch, check status separate from test coverage. Train rows describe shared work. Test key is SHA-256 of Go package path, slash and top-level test name.';
