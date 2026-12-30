-- The runner in a run's container starts its Paseo daemon again when that is gone. These say how often, and that it gave
-- up. The server before this one leaves them at their defaults.
ALTER TABLE run_containers ADD COLUMN daemon_restarts integer NOT NULL DEFAULT 0, ADD COLUMN daemon_gone boolean NOT NULL DEFAULT false;

COMMENT ON COLUMN run_containers.daemon_restarts IS 'How often the Paseo daemon of this container, and every agent with it, ended and was started again; each is a container event of the run';
COMMENT ON COLUMN run_containers.daemon_gone IS 'The daemon ended once more than it is started again within an hour: nothing in the container answers any longer';
