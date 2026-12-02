-- Row-level security reads the account once per query, not once per row.
--
-- current_account_id() is SECURITY DEFINER, so Postgres never inlines it: a policy that compares a
-- column to it calls it, and reads accounts, for every row it filters. Counting production's 28,201
-- workflow_run_events as an account took 86 ms that way and 3.9 ms with the call in a scalar
-- subquery, which Postgres evaluates once (an InitPlan) and can use as an index key
-- (2026-12-01). Every page and every /api/sql query reads through these policies.
--
-- Same rows, same rule: (SELECT current_account_id()) is the same value for the whole query, as
-- the STABLE function already promised. Policies are rewritten in place (ALTER POLICY keeps each
-- one's name, table, command and roles). Later policies must be written this way too:
-- internal/db TestPoliciesReadTheAccountOncePerQuery fails on a bare call.

DO $$
DECLARE
    p record;
BEGIN
    FOR p IN
        SELECT tablename, policyname, qual, with_check
        FROM pg_policies
        WHERE schemaname = 'public'
          AND (qual LIKE '%current_account_id()%' OR with_check LIKE '%current_account_id()%')
    LOOP
        IF p.qual IS NOT NULL THEN
            EXECUTE format('ALTER POLICY %I ON public.%I USING (%s)', p.policyname, p.tablename,
                replace(p.qual, 'current_account_id()', '(SELECT current_account_id())'));
        END IF;
        IF p.with_check IS NOT NULL THEN
            EXECUTE format('ALTER POLICY %I ON public.%I WITH CHECK (%s)', p.policyname, p.tablename,
                replace(p.with_check, 'current_account_id()', '(SELECT current_account_id())'));
        END IF;
    END LOOP;
END $$;

-- The one view that reads the account itself. Same columns, so CREATE OR REPLACE keeps it.
CREATE OR REPLACE VIEW whats_new_unseen WITH (security_invoker = true) AS
SELECT w.*
FROM whats_new w
WHERE NOT EXISTS (SELECT 1 FROM whats_new_seen s WHERE s.entry_id = w.id AND s.account_id = (SELECT current_account_id()));
COMMENT ON VIEW whats_new_unseen IS 'What''s New entries the reading account has not seen';
