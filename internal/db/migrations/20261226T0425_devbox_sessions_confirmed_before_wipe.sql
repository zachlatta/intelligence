-- A burst devbox is wiped early only once PDW has confirmed its agents' sessions; until then the last
-- upload is tried again while the box has time, and its owner is told once (internal/devbox/sessionupload.go).
-- Columns only, each with a default or NULL, so the image before this one runs on them unchanged.

ALTER TABLE devbox_instances
    ADD COLUMN session_files         integer,
    ADD COLUMN session_files_at      timestamptz,
    ADD COLUMN ran_agent_at          timestamptz,
    ADD COLUMN final_upload_lead_min integer NOT NULL DEFAULT 0,
    ADD COLUMN final_upload_retry_at timestamptz,
    ADD COLUMN sessions_confirmed_at timestamptz,
    ADD COLUMN session_notice_at     timestamptz;

COMMENT ON COLUMN devbox_instances.session_files IS 'how many agent session files the box last said it has, in its lease sync (every minute); NULL: it has not said';
COMMENT ON COLUMN devbox_instances.session_files_at IS 'when it said so';
COMMENT ON COLUMN devbox_instances.ran_agent_at IS 'when the server first saw, once the box was ready, that an agent had run on it: an agent of its own records, or session files the box reported (one started by hand over SSH). NULL: none seen, which does not show that none ran';
COMMENT ON COLUMN devbox_instances.final_upload_lead_min IS 'how many minutes before the wipe has to start its hard-end teardown begins, to leave room to try the last session upload again; 0 when boxes are given no upload key';
COMMENT ON COLUMN devbox_instances.final_upload_retry_at IS 'when the last session upload is tried again; NULL: a try is under way, or none has failed. The tries are its devbox_upload_sessions commands since final_upload_started_at';
COMMENT ON COLUMN devbox_instances.sessions_confirmed_at IS 'when the box''s last session upload was confirmed: PDW had accepted every line pdw read from every session file on the box. NULL on a wiped box with ran_agent_at: not confirmed, and pdw_upload_problem says why';
COMMENT ON COLUMN devbox_instances.session_notice_at IS 'when its owner was told, once, that the box''s sessions are not confirmed in PDW';
COMMENT ON COLUMN devbox_instances.pdw_upload_problem IS 'what is wrong with the box''s session uploads: on a ready box, not running or no successful pass for 15 minutes; from its teardown on, why its sessions are not confirmed. '''' when nothing is';
