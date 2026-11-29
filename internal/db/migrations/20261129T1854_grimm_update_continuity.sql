-- Non-destructive updates for Grimm sessions:
-- - Track which manager prompt/CLI revision each manager epoch received so existing live sessions
--   receive a single "[Grimm update]" note after a deploy instead of needing /new.
-- - Track in-flight refresh_agent resume commands on grimm_managers so a parked/closed manager
--   resumes its same Paseo agent (and provider session) before falling back to a context rebuild.
-- - Track command_id and delivery_attempts on grimm_wakeups (and index worker-bound bus messages)
--   so failed or expired deliveries during a restart/deploy are retried reliably and delivered once.

ALTER TABLE grimm_sessions
    ADD COLUMN IF NOT EXISTS needs_context_rebuild boolean NOT NULL DEFAULT false,
    ADD COLUMN IF NOT EXISTS context_rebuild_reason text NOT NULL DEFAULT '';

ALTER TABLE grimm_managers
    ADD COLUMN IF NOT EXISTS prompt_hash text NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS prompt_version integer NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS resume_command_id uuid,
    ADD COLUMN IF NOT EXISTS resume_attempts integer NOT NULL DEFAULT 0;

ALTER TABLE grimm_workers
    ADD COLUMN IF NOT EXISTS resume_command_id uuid,
    ADD COLUMN IF NOT EXISTS resume_attempts integer NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS archive_reason text NOT NULL DEFAULT '';

ALTER TABLE grimm_wakeups
    ADD COLUMN IF NOT EXISTS command_id uuid,
    ADD COLUMN IF NOT EXISTS delivery_attempts integer NOT NULL DEFAULT 0;

CREATE INDEX IF NOT EXISTS grimm_wakeups_command
    ON grimm_wakeups (session_id, id)
    WHERE command_id IS NOT NULL AND NOT dropped;

CREATE INDEX IF NOT EXISTS grimm_messages_bus_command
    ON grimm_messages (session_id, id)
    WHERE channel = 'bus' AND command_id IS NOT NULL;
