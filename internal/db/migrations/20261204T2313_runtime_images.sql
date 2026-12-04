-- V2 runtime images: builds of intelligence-runtime (Dockerfile.runner) pushed to the registry,
-- keyed by digest, each with the provider model catalog its own Paseo daemon listed at build
-- time. A V2 run's models are a property of the image it runs (run_containers.image_digest, later),
-- not of whatever daemon a host happens to run. The image builder publishes a row with
-- `intelligence runtime-image publish` (POST /api/runtime-images); rows are never edited.
CREATE TABLE runtime_images (
    digest            text PRIMARY KEY CHECK (digest ~ '^sha256:[0-9a-f]{64}$'),
    image             text NOT NULL,
    image_ref         text NOT NULL UNIQUE,
    version           text NOT NULL,
    source_commit     text NOT NULL,
    platform          text NOT NULL,
    versions          jsonb NOT NULL,
    gateway_ca_sha256 text NOT NULL CHECK (gateway_ca_sha256 ~ '^[0-9a-f]{64}$'),
    catalog           jsonb NOT NULL,
    catalog_captured_at timestamptz NOT NULL,
    manifest          jsonb NOT NULL,
    published_by      text NOT NULL,
    published_at      timestamptz NOT NULL
);

COMMENT ON TABLE runtime_images IS 'V2 run container images (intelligence-runtime) by registry digest, with the provider model catalog captured from each at build time';
COMMENT ON COLUMN runtime_images.digest IS 'the registry manifest digest (sha256:...) hosts pull by';
COMMENT ON COLUMN runtime_images.image IS 'the registry repository, a private GHCR package by default';
COMMENT ON COLUMN runtime_images.image_ref IS 'image@digest';
COMMENT ON COLUMN runtime_images.version IS 'the build''s version: <apt snapshot date>-<commit>[-dirty][-v<versions hash>]';
COMMENT ON COLUMN runtime_images.versions IS 'every pin the image was built from (the versions.env burst hosts'' image shares): CLAUDE_VERSION, CODEX_VERSION, PASEO_VERSION, ...';
COMMENT ON COLUMN runtime_images.gateway_ca_sha256 IS 'sha256 of the DER of the gateway interception CA certificate the image trusts';
COMMENT ON COLUMN runtime_images.catalog IS 'the providers the image''s Paseo daemon listed, in the hosts.providers shape ([{"name","available","models":[{"id","thinking",...}],...}])';
COMMENT ON COLUMN runtime_images.manifest IS 'the build''s whole manifest.json';
COMMENT ON COLUMN runtime_images.published_by IS 'the host that published it (RUNTIME_IMAGE_PUBLISHERS)';

ALTER TABLE runtime_images ENABLE ROW LEVEL SECURITY;
CREATE POLICY every_account ON runtime_images FOR SELECT USING (true);

-- One row per model of each image's catalog, with provider_models' columns, so a check that a
-- run's model and thinking level are in its image reads like the host check does.
CREATE VIEW runtime_image_models AS
SELECT i.digest,
       p ->> 'name' AS provider,
       coalesce((p ->> 'available')::boolean, false) AS available,
       m.position::int AS position,
       m.model ->> 'id' AS id,
       coalesce(m.model ->> 'label', '') AS label,
       coalesce(m.model ->> 'description', '') AS description,
       coalesce((m.model ->> 'default')::boolean, false) AS is_default,
       coalesce(ARRAY(SELECT jsonb_array_elements_text(m.model -> 'thinking')), '{}') AS thinking,
       coalesce(m.model ->> 'defaultThinking', '') AS default_thinking
FROM runtime_images i
CROSS JOIN LATERAL jsonb_array_elements(i.catalog) p
CROSS JOIN LATERAL jsonb_array_elements(coalesce(p -> 'models', '[]')) WITH ORDINALITY AS m (model, position);
ALTER VIEW runtime_image_models SET (security_invoker = true);
COMMENT ON VIEW runtime_image_models IS 'each runtime image''s providers'' models, as its Paseo daemon listed them at build time (provider_models'' columns, by digest)';
