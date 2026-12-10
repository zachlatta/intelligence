-- The workflow map (workflow_graph_nodes, workflow_graph_edges) updates the moment a run, a
-- proposal or a dependency between them changes: each change announces the topic 'wfmap' on the
-- registry's 'fleet' channel, and GET /api/workflow-map/stream wakes the map, which reads the
-- views again with read-only SQL. The payload is the topic alone, never any state. Postgres folds
-- identical notifications in one transaction into one.

CREATE FUNCTION workflow_map_notify() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    PERFORM pg_notify('fleet', 'wfmap');
    RETURN NULL;
END
$$;

CREATE TRIGGER workflow_runs_map_notify
    AFTER INSERT OR UPDATE OR DELETE ON workflow_runs
    FOR EACH ROW EXECUTE FUNCTION workflow_map_notify();

CREATE TRIGGER workflow_proposals_map_notify
    AFTER INSERT OR UPDATE OR DELETE ON workflow_proposals
    FOR EACH ROW EXECUTE FUNCTION workflow_map_notify();

CREATE TRIGGER workflow_run_dependencies_map_notify
    AFTER INSERT OR UPDATE OR DELETE ON workflow_run_dependencies
    FOR EACH ROW EXECUTE FUNCTION workflow_map_notify();

CREATE TRIGGER workflow_proposal_dependencies_map_notify
    AFTER INSERT OR UPDATE OR DELETE ON workflow_proposal_dependencies
    FOR EACH ROW EXECUTE FUNCTION workflow_map_notify();
