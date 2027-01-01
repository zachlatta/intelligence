-- A V1 run created under the rule for gate verdicts is held to it, and no setting turns that off. gate_review_settings was
-- that setting, and no account ever had a row in it.
-- deploy: overlap (the release before this one took out all that read or wrote the table)
-- schema-growth: tables -1, columns -4

-- Should an account have a row after all, this stops and drops nothing.
DO $$
DECLARE
    had bigint;
BEGIN
    SELECT count(*) INTO had FROM gate_review_settings;
    IF had > 0 THEN
        RAISE EXCEPTION 'gate_review_settings has % row(s), and this would lose what they say. Nothing was dropped', had;
    END IF;
END
$$;
DROP TABLE gate_review_settings;

COMMENT ON COLUMN workflow_runs.gate_reviews IS
    'V1 runs: whether leaving a gate needs a recorded verdict (gate_attestations, kind review) on its exact work. Set at creation; false for runs from before the rule and for V2 runs, whose gates always need one';
COMMENT ON COLUMN gate_passes.unchecked IS
    'why no verdict was asked for (the host''s client was too old to say what the work is); empty when attestation_id is set';
