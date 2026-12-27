-- Each time a new server had the running one step aside for a migration marked `-- deploy: restart`,
-- written before it does. A container that failed is started again and again by its restart policy: it
-- finds its own row here, and leaves the running server alone.
CREATE TABLE deploy_restarts (
    id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    server     text NOT NULL,
    version    text NOT NULL,
    migrations text[] NOT NULL,
    at         timestamptz NOT NULL DEFAULT now()
);

COMMENT ON TABLE deploy_restarts IS 'Each time a new server had the running one stop answering, for a migration that may not run beside it. One row per server and version is all it gets while another server answers';
COMMENT ON COLUMN deploy_restarts.server IS 'the new server''s host name: its container, which keeps the name when it is started again, and a new deploy does not have';
COMMENT ON COLUMN deploy_restarts.version IS 'the commit it runs';
COMMENT ON COLUMN deploy_restarts.migrations IS 'the migrations marked `-- deploy: restart` that it was to apply';

ALTER TABLE deploy_restarts ENABLE ROW LEVEL SECURITY;
CREATE POLICY every_account ON deploy_restarts FOR SELECT USING (true);
