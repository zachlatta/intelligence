-- Provisioning survives a server restart. Provider.Create runs for minutes in one server process,
-- and every deploy replaces that process, so the row now records what another process needs to go
-- on: what was quoted, which order was placed, and a lease that says a Create is running.
--
-- create_lease_until is renewed every few seconds by the process running Create. NULL: no Create
-- is owed (it finished, or the row is older than this migration). In the past, on a box still
-- provisioning or bootstrapping: its process is gone, and the reconciler claims the row under a
-- new create_token and resumes it (internal/devbox/create.go).

ALTER TABLE devbox_instances
    ADD COLUMN spec_json          jsonb,
    ADD COLUMN provider_order_id  text NOT NULL DEFAULT '',
    ADD COLUMN create_token       uuid,
    ADD COLUMN create_lease_until timestamptz,
    ADD COLUMN create_resumes     int NOT NULL DEFAULT 0,
    ADD COLUMN order_adopted_at   timestamptz;

COMMENT ON COLUMN devbox_instances.spec_json IS 'the approved listing and limits Create orders from (devbox.Spec); NULL on rows older than the column';
COMMENT ON COLUMN devbox_instances.provider_order_id IS 'the provider''s order (Robot transaction) id, recorded as soon as the order is placed; '''' before';
COMMENT ON COLUMN devbox_instances.create_token IS 'identifies the Create that owns the box; a resume takes over with a new one';
COMMENT ON COLUMN devbox_instances.create_lease_until IS 'renewed while a server process runs Create; past: interrupted, to be resumed; NULL: none owed';
COMMENT ON COLUMN devbox_instances.create_resumes IS 'how many times provisioning was resumed after its server process ended';
COMMENT ON COLUMN devbox_instances.order_adopted_at IS 'when the orphan sweep found that the order had delivered its server after the box was given up on; cleared once that server is cancelled, since its number is reused';
