-- A burst devbox sends its agents' sessions to PDW while it lives, and the last of them before its
-- disk is wiped (internal/devbox/sessionupload.go). Columns only, each with a default or NULL, so
-- the image before this one runs on them unchanged.

ALTER TABLE devbox_instances
    ADD COLUMN final_upload_started_at timestamptz,
    ADD COLUMN pdw_upload_running      boolean,
    ADD COLUMN pdw_upload_last_pass_at timestamptz,
    ADD COLUMN pdw_upload_problem      text NOT NULL DEFAULT '';

COMMENT ON COLUMN devbox_instances.final_upload_started_at IS 'when teardown began waiting for the box''s last session upload; its result is in devbox_instance_events; NULL: none was asked for';
COMMENT ON COLUMN devbox_instances.pdw_upload_running IS 'whether the box last reported its PDW session uploader running; NULL: never reported';
COMMENT ON COLUMN devbox_instances.pdw_upload_last_pass_at IS 'when the box''s PDW session uploader last finished a pass (up to five minutes of them) without a failure, as the box reports it; NULL: not yet';
COMMENT ON COLUMN devbox_instances.pdw_upload_problem IS 'what is wrong with a ready box''s session uploads (not running, or no successful pass for 15 minutes); '''' when nothing is, or boxes are given no upload key';
