-- A new server whose migrations wait for a database dump (pg_dump) says so here, while the one before
-- it goes on answering. /queue and a run's deploy verification show it.
CREATE TABLE deploy_waits (
    server  text NOT NULL,
    version text NOT NULL,
    status  text NOT NULL CHECK (status IN ('waiting', 'over', 'gave_up', 'stopped')),
    detail  text NOT NULL,
    since   timestamptz NOT NULL DEFAULT now(),
    until   timestamptz NOT NULL,
    seen_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (server, version)
);

COMMENT ON TABLE deploy_waits IS 'Each new server whose migrations had to wait for a database dump (pg_dump) to end. The server before it answers meanwhile';
COMMENT ON COLUMN deploy_waits.server IS 'the new server''s host name: its container, which keeps the name, and so its time limit, when it is started again';
COMMENT ON COLUMN deploy_waits.version IS 'the commit it runs';
COMMENT ON COLUMN deploy_waits.status IS 'waiting (only while seen_at is fresh), over (the dump ended), gave_up (until passed) or stopped (the server was told to stop as it waited)';
COMMENT ON COLUMN deploy_waits.detail IS 'the status in words';
COMMENT ON COLUMN deploy_waits.until IS 'when it gives up';
COMMENT ON COLUMN deploy_waits.seen_at IS 'when the server last wrote here; every few seconds while it waits';

ALTER TABLE deploy_waits ENABLE ROW LEVEL SECURITY;
CREATE POLICY every_account ON deploy_waits FOR SELECT USING (true);
