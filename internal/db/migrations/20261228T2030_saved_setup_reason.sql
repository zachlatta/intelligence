-- Both fields are optional. Earlier servers keep pinning and reading the same rows.
ALTER TABLE run_environments
    ADD COLUMN setup_build_reason text,
    ADD COLUMN setup_build_id uuid;

COMMENT ON COLUMN run_environments.setup_build_reason IS
    'The latest reason this run did not get a saved setup made. Cleared when one starts or is available';
COMMENT ON COLUMN run_environments.setup_build_id IS
    'Only the finish of this saved_setup_builds row may still change the reason';

-- The scheduler, gateway and host can all end a build. The first transition
-- wins, even when the host never sends a finish or sends it much later.
CREATE FUNCTION record_saved_setup_result() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    UPDATE run_environments SET setup_build_id = NULL,
        setup_build_reason = CASE NEW.result
            WHEN 'saved' THEN NULL
            WHEN 'yielded' THEN 'a run needed the room'
            WHEN 'interrupted' THEN 'the host stopped making it'
            WHEN 'failed' THEN CASE WHEN NEW.error LIKE '%was stopped at its limit, %'
                THEN 'the setup reached its time limit'
                ELSE 'the setup or check failed or its files could not be saved' END
            WHEN 'error' THEN CASE WHEN NEW.error = 'it got no gateway token'
                THEN 'the host got no gateway token'
                ELSE 'the host could not save it' END
        END
    WHERE run_id = NEW.run_id AND setup_build_id = NEW.id;
    RETURN NEW;
END
$$;

CREATE TRIGGER saved_setup_result
    AFTER UPDATE OF result ON saved_setup_builds
    FOR EACH ROW WHEN (OLD.result = 'running' AND NEW.result <> 'running')
    EXECUTE FUNCTION record_saved_setup_result();
