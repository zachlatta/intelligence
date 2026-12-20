-- Bots (phase 1 of 4): persistent, specialized AI teammates an account owns. Each bot has its
-- identity, role, explicit foreground and background models, runtime, optional repository, PDW
-- capabilities and notification policy (bots); its own siloed files, kept in Postgres with an
-- append-only revision history (bot_files, bot_file_revisions); chat threads and messages
-- (bot_threads, bot_messages); serialized execution turns (bot_turns); and scheduled routines
-- with their firings (bot_routines, bot_routine_firings). Everything is written through /api/
-- routes (internal/bot, internal/web/bots.go) and read with SQL.

CREATE TABLE bots (
    id                        uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id                bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    slug                      text NOT NULL CHECK (slug ~ '^[a-z0-9][a-z0-9-]{0,47}$'),
    name                      text NOT NULL CHECK (length(name) BETWEEN 1 AND 200),
    role                      text NOT NULL DEFAULT '' CHECK (length(role) <= 2000),
    is_primary                boolean NOT NULL DEFAULT false,
    template                  text NOT NULL DEFAULT 'blank' CHECK (template IN ('blank', 'chief-of-staff', 'monitor')),
    status                    text NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'paused', 'archived')),
    provider                  text NOT NULL CHECK (provider <> ''),
    model                     text NOT NULL CHECK (model <> ''),
    thinking                  text NOT NULL DEFAULT '',
    bg_provider               text NOT NULL CHECK (bg_provider <> ''),
    bg_model                  text NOT NULL CHECK (bg_model <> ''),
    bg_thinking               text NOT NULL DEFAULT '',
    runtime                   text NOT NULL DEFAULT 'paseo' CHECK (runtime IN ('paseo', 'container')),
    host                      text NOT NULL DEFAULT '',
    repo                      text NOT NULL DEFAULT '',
    repo_url                  text NOT NULL DEFAULT '',
    pdw_capabilities          jsonb NOT NULL DEFAULT '["pdw_read", "skills_read"]'::jsonb
                                  CHECK (jsonb_typeof(pdw_capabilities) = 'array'),
    notify_policy             text NOT NULL DEFAULT 'important'
                                  CHECK (notify_policy IN ('all', 'important', 'urgent_only', 'none')),
    quiet_hours               jsonb NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(quiet_hours) = 'object'),
    created_by                text NOT NULL DEFAULT '',
    created_by_agent_token_id uuid REFERENCES agent_approval_tokens(id) ON DELETE SET NULL,
    created_at                timestamptz NOT NULL DEFAULT now(),
    updated_at                timestamptz NOT NULL DEFAULT now(),
    deleted_at                timestamptz,
    CHECK (deleted_at IS NULL OR status = 'archived')
);

CREATE UNIQUE INDEX bots_account_slug ON bots (account_id, slug) WHERE deleted_at IS NULL;
CREATE UNIQUE INDEX bots_account_primary ON bots (account_id) WHERE is_primary AND deleted_at IS NULL;
CREATE INDEX bots_account_created ON bots (account_id, created_at DESC);

COMMENT ON TABLE bots IS 'Bots: persistent, specialized AI teammates the account owns, each with its own siloed files, threads, turns and routines. Deleting one archives it (deleted_at); its history stays.';
COMMENT ON COLUMN bots.slug IS 'Short unique name among the account''s live bots (^[a-z0-9][a-z0-9-]{0,47}$); the bot''s address in URLs (/bots/<slug>) and the CLI';
COMMENT ON COLUMN bots.name IS 'Display name';
COMMENT ON COLUMN bots.role IS 'What the bot is for, in a sentence or two';
COMMENT ON COLUMN bots.is_primary IS 'The account''s primary bot (its chief of staff); at most one live bot per account';
COMMENT ON COLUMN bots.template IS 'Preset its starter files came from: blank, chief-of-staff or monitor';
COMMENT ON COLUMN bots.status IS 'active (takes turns), paused (keeps messages queued) or archived (deleted)';
COMMENT ON COLUMN bots.provider IS 'Foreground model provider for chat turns (claude, codex, ...)';
COMMENT ON COLUMN bots.model IS 'Foreground model for chat turns';
COMMENT ON COLUMN bots.thinking IS 'Foreground thinking level; empty for the model''s default';
COMMENT ON COLUMN bots.bg_provider IS 'Background model provider for routines and heartbeats';
COMMENT ON COLUMN bots.bg_model IS 'Background model for routines and heartbeats';
COMMENT ON COLUMN bots.bg_thinking IS 'Background thinking level; empty for the model''s default';
COMMENT ON COLUMN bots.runtime IS 'Where its turns run: paseo (an agent on an enrolled host, V1) or container (a V2 run container)';
COMMENT ON COLUMN bots.host IS 'Enrolled host its paseo turns prefer; empty for any';
COMMENT ON COLUMN bots.repo IS 'Attached code repository checkout (absolute path) its turns work in; empty for none';
COMMENT ON COLUMN bots.repo_url IS 'Attached repository as host/owner/name (github.com/owner/name); empty for none';
COMMENT ON COLUMN bots.pdw_capabilities IS 'JSON array of PDW capabilities its turns get; default ["pdw_read","skills_read"], so shared skills stay read-only';
COMMENT ON COLUMN bots.notify_policy IS 'Which notices from its turns reach the phone: all, important (default: normal and urgent), urgent_only or none';
COMMENT ON COLUMN bots.quiet_hours IS 'JSON {"start":"HH:MM","end":"HH:MM","tz":"<IANA zone>"}: normal notices are held back between start and end; {} for none';
COMMENT ON COLUMN bots.created_by IS 'Who made it: account:<username> (a browser) or agent-token:<token id>';
COMMENT ON COLUMN bots.created_by_agent_token_id IS 'Agent approval token an agent used to create this bot; NULL otherwise';
COMMENT ON COLUMN bots.deleted_at IS 'When it was deleted (archived); NULL while live';

ALTER TABLE bots ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON bots FOR SELECT
    USING (account_id = (SELECT current_account_id()));

-- A bot's files: its own and no other bot's. Paths are relative (SOUL.md, AGENTS.md, USER.md,
-- MEMORY.md, memory/YYYY-MM-DD.md, a SKILL.md per skill of its own, pages/<slug>.md, state/<name>.json).
CREATE TABLE bot_files (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id   bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    bot_id       uuid NOT NULL REFERENCES bots(id) ON DELETE CASCADE,
    path         text NOT NULL CHECK (path <> '' AND octet_length(path) <= 512 AND left(path, 1) <> '/'
                     AND right(path, 1) <> '/' AND strpos(path, '//') = 0 AND strpos(path, '\') = 0
                     AND path !~ '(^|/)\.\.?(/|$)' AND path !~ '[[:cntrl:]]'),
    content      text NOT NULL CHECK (octet_length(content) <= 262144),
    size_bytes   integer GENERATED ALWAYS AS (octet_length(content)) STORED,
    sha256       text NOT NULL CHECK (sha256 ~ '^[0-9a-f]{64}$'),
    origin_class text NOT NULL CHECK (origin_class IN ('owner', 'bot', 'routine', 'external_untrusted', 'system')),
    revision     integer NOT NULL DEFAULT 1 CHECK (revision > 0),
    updated_by   text NOT NULL DEFAULT '',
    created_at   timestamptz NOT NULL DEFAULT now(),
    updated_at   timestamptz NOT NULL DEFAULT now(),
    UNIQUE (bot_id, path)
);

CREATE INDEX bot_files_account ON bot_files (account_id, bot_id);
CREATE INDEX bot_files_fts ON bot_files USING gin (to_tsvector('english'::regconfig, path || ' ' || content));

COMMENT ON TABLE bot_files IS 'Each bot''s own files (SOUL.md, AGENTS.md, USER.md, MEMORY.md, memory/YYYY-MM-DD.md, a SKILL.md per skill of its own, pages/<slug>.md, state/*.json), siloed per bot: a turn reads and writes only its own bot''s. Full-text search: to_tsvector(''english'', path || '' '' || content). History: bot_file_revisions.';
COMMENT ON COLUMN bot_files.path IS 'Relative path; never absolute, never with . or .. segments, backslashes or control characters; at most 512 bytes';
COMMENT ON COLUMN bot_files.content IS 'UTF-8 text, at most 256 KiB';
COMMENT ON COLUMN bot_files.size_bytes IS 'Content size in bytes';
COMMENT ON COLUMN bot_files.sha256 IS 'SHA-256 (hex) of the content';
COMMENT ON COLUMN bot_files.origin_class IS 'Provenance of the current content: owner (the account in a browser), bot (a chat turn), routine (a routine or heartbeat turn), external_untrusted (another agent through an agent approval token) or system (a template)';
COMMENT ON COLUMN bot_files.revision IS 'Revision number, 1 for the first write; bot_file_revisions has each';
COMMENT ON COLUMN bot_files.updated_by IS 'Who wrote the current content: account:<username>, agent-token:<id>, turn:<id> or template:<name>';

ALTER TABLE bot_files ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON bot_files FOR SELECT
    USING (account_id = (SELECT current_account_id()));

CREATE TABLE bot_file_revisions (
    id           bigserial PRIMARY KEY,
    account_id   bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    bot_id       uuid NOT NULL REFERENCES bots(id) ON DELETE CASCADE,
    file_id      uuid NOT NULL,
    path         text NOT NULL,
    revision     integer NOT NULL CHECK (revision > 0),
    op           text NOT NULL CHECK (op IN ('write', 'delete')),
    content      text NOT NULL DEFAULT '' CHECK (octet_length(content) <= 262144),
    sha256       text NOT NULL DEFAULT '',
    size_bytes   integer NOT NULL DEFAULT 0,
    origin_class text NOT NULL CHECK (origin_class IN ('owner', 'bot', 'routine', 'external_untrusted', 'system')),
    actor        text NOT NULL DEFAULT '',
    turn_id      uuid,
    at           timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX bot_file_revisions_file ON bot_file_revisions (bot_id, path, revision DESC);
CREATE INDEX bot_file_revisions_account ON bot_file_revisions (account_id, at DESC);

COMMENT ON TABLE bot_file_revisions IS 'Append-only history of every write and delete of a bot''s files: the content written (empty for a delete), its SHA-256, provenance and who wrote it. A trigger refuses updates, deletes and truncation except the cascade of a deleted account or bot.';
COMMENT ON COLUMN bot_file_revisions.file_id IS 'bot_files.id the revision belongs to (kept after the file is deleted)';
COMMENT ON COLUMN bot_file_revisions.op IS 'write or delete';
COMMENT ON COLUMN bot_file_revisions.origin_class IS 'Provenance: owner, bot, routine, external_untrusted or system (as bot_files.origin_class)';
COMMENT ON COLUMN bot_file_revisions.actor IS 'Who made it: account:<username>, agent-token:<id>, turn:<id> or template:<name>';
COMMENT ON COLUMN bot_file_revisions.turn_id IS 'bot_turns.id of the turn that made it; NULL otherwise';

ALTER TABLE bot_file_revisions ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON bot_file_revisions FOR SELECT
    USING (account_id = (SELECT current_account_id()));

CREATE FUNCTION bot_file_revisions_append_only() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    -- Deleting an account or a bot row deletes its history with it (ON DELETE CASCADE runs after
    -- the parent row is gone); nothing else removes or changes a revision.
    IF TG_OP = 'DELETE' AND (NOT EXISTS (SELECT 1 FROM accounts WHERE id = OLD.account_id)
                             OR NOT EXISTS (SELECT 1 FROM bots WHERE id = OLD.bot_id)) THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION 'bot_file_revisions is append-only: % refused', TG_OP;
END
$$;

CREATE TRIGGER bot_file_revisions_append_only
    BEFORE UPDATE OR DELETE ON bot_file_revisions
    FOR EACH ROW EXECUTE FUNCTION bot_file_revisions_append_only();

CREATE TRIGGER bot_file_revisions_no_truncate
    BEFORE TRUNCATE ON bot_file_revisions
    FOR EACH STATEMENT EXECUTE FUNCTION bot_file_revisions_append_only();

CREATE TABLE bot_threads (
    id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id      bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    bot_id          uuid NOT NULL REFERENCES bots(id) ON DELETE CASCADE,
    title           text NOT NULL DEFAULT '' CHECK (length(title) <= 200),
    is_default      boolean NOT NULL DEFAULT false,
    created_by      text NOT NULL DEFAULT '',
    created_at      timestamptz NOT NULL DEFAULT now(),
    last_message_at timestamptz,
    archived_at     timestamptz
);

CREATE UNIQUE INDEX bot_threads_one_default ON bot_threads (bot_id) WHERE is_default;
CREATE INDEX bot_threads_bot ON bot_threads (bot_id, created_at DESC);
CREATE INDEX bot_threads_account ON bot_threads (account_id);

COMMENT ON TABLE bot_threads IS 'A bot''s persistent chat threads; every bot has one default thread, made with it';
COMMENT ON COLUMN bot_threads.is_default IS 'The bot''s default thread, where messages without a thread go';
COMMENT ON COLUMN bot_threads.last_message_at IS 'When the newest message was posted';

ALTER TABLE bot_threads ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON bot_threads FOR SELECT
    USING (account_id = (SELECT current_account_id()));

CREATE TABLE bot_turns (
    id                 uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id         bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    bot_id             uuid NOT NULL REFERENCES bots(id) ON DELETE CASCADE,
    thread_id          uuid NOT NULL REFERENCES bot_threads(id) ON DELETE CASCADE,
    kind               text NOT NULL CHECK (kind IN ('message', 'routine', 'heartbeat')),
    model_class        text NOT NULL DEFAULT 'foreground' CHECK (model_class IN ('foreground', 'background')),
    trigger_message_id bigint,
    routine_id         uuid,
    status             text NOT NULL DEFAULT 'queued'
                           CHECK (status IN ('queued', 'starting', 'running', 'succeeded', 'failed', 'canceled')),
    outcome            text NOT NULL DEFAULT ''
                           CHECK (outcome IN ('', 'replied', 'no_change', 'notified', 'done', 'failed', 'canceled')),
    replied            boolean NOT NULL DEFAULT false,
    notify_count       integer NOT NULL DEFAULT 0,
    host               text NOT NULL DEFAULT '',
    agent_id           text NOT NULL DEFAULT '',
    summary            text NOT NULL DEFAULT '',
    error              text NOT NULL DEFAULT '',
    created_by         text NOT NULL DEFAULT '',
    canceled_by        text NOT NULL DEFAULT '',
    created_at         timestamptz NOT NULL DEFAULT now(),
    started_at         timestamptz,
    running_at         timestamptz,
    finished_at        timestamptz,
    CHECK ((status IN ('succeeded', 'failed', 'canceled')) = (finished_at IS NOT NULL)),
    CHECK (status = 'queued' OR status = 'canceled' OR host <> '')
);

-- Turns of one bot run one at a time: at most one starting or running.
CREATE UNIQUE INDEX bot_turns_one_active ON bot_turns (bot_id) WHERE status IN ('starting', 'running');
CREATE INDEX bot_turns_queue ON bot_turns (bot_id, created_at) WHERE status = 'queued';
CREATE INDEX bot_turns_account ON bot_turns (account_id, created_at DESC);
CREATE INDEX bot_turns_routine ON bot_turns (routine_id, created_at DESC) WHERE routine_id IS NOT NULL;

COMMENT ON TABLE bot_turns IS 'Each execution turn of a bot: queued when a message is posted or a routine fires, then starting, running and succeeded, failed or canceled. A bot''s turns are serialized: at most one is starting or running.';
COMMENT ON COLUMN bot_turns.kind IS 'message (answer the thread''s new messages), routine (a routine fired) or heartbeat';
COMMENT ON COLUMN bot_turns.model_class IS 'Which of the bot''s models it runs on: foreground (provider/model/thinking) or background (bg_provider/bg_model/bg_thinking)';
COMMENT ON COLUMN bot_turns.trigger_message_id IS 'bot_messages.id of the message that queued it; NULL for routines';
COMMENT ON COLUMN bot_turns.routine_id IS 'bot_routines.id of the routine that fired it; NULL otherwise';
COMMENT ON COLUMN bot_turns.status IS 'queued, starting (a host took it), running, succeeded, failed or canceled';
COMMENT ON COLUMN bot_turns.outcome IS 'What it did: replied (posted to its thread), no_change (a quiet routine), notified, done, failed or canceled; empty while it runs';
COMMENT ON COLUMN bot_turns.replied IS 'It posted at least one reply to its thread';
COMMENT ON COLUMN bot_turns.notify_count IS 'Notices it sent (bot_alert notification_events)';
COMMENT ON COLUMN bot_turns.host IS 'Enrolled host running it; only that host''s key acts for the turn';
COMMENT ON COLUMN bot_turns.agent_id IS 'Paseo agent running it, when known';

ALTER TABLE bot_turns ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON bot_turns FOR SELECT
    USING (account_id = (SELECT current_account_id()));

CREATE TABLE bot_messages (
    id           bigserial PRIMARY KEY,
    account_id   bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    bot_id       uuid NOT NULL REFERENCES bots(id) ON DELETE CASCADE,
    thread_id    uuid NOT NULL REFERENCES bot_threads(id) ON DELETE CASCADE,
    role         text NOT NULL CHECK (role IN ('user', 'bot', 'system')),
    origin_class text NOT NULL CHECK (origin_class IN ('owner', 'bot', 'routine', 'external_untrusted', 'system')),
    author       text NOT NULL DEFAULT '',
    body         text NOT NULL CHECK (body <> '' AND octet_length(body) <= 262144),
    turn_id      uuid REFERENCES bot_turns(id) ON DELETE SET NULL,
    created_at   timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX bot_messages_thread ON bot_messages (thread_id, id);
CREATE INDEX bot_messages_account ON bot_messages (account_id, created_at DESC);

COMMENT ON TABLE bot_messages IS 'Messages in bots'' threads, in order (id): the owner''s and agents'' (role user) and the bot''s replies (role bot)';
COMMENT ON COLUMN bot_messages.role IS 'user (to the bot), bot (its reply) or system';
COMMENT ON COLUMN bot_messages.origin_class IS 'Provenance: owner (a browser), external_untrusted (another agent through an agent approval token), bot, routine or system';
COMMENT ON COLUMN bot_messages.author IS 'account:<username>, agent-token:<id> or turn:<id>';
COMMENT ON COLUMN bot_messages.turn_id IS 'For a user message, the turn it queued; for a reply, the turn that posted it';

ALTER TABLE bot_messages ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON bot_messages FOR SELECT
    USING (account_id = (SELECT current_account_id()));

ALTER TABLE bot_turns
    ADD CONSTRAINT bot_turns_trigger_message FOREIGN KEY (trigger_message_id) REFERENCES bot_messages(id) ON DELETE SET NULL;

CREATE TABLE bot_routines (
    id                        uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id                bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    bot_id                    uuid NOT NULL REFERENCES bots(id) ON DELETE CASCADE,
    name                      text NOT NULL CHECK (length(name) BETWEEN 1 AND 200),
    instructions              text NOT NULL CHECK (instructions <> '' AND octet_length(instructions) <= 65536),
    cron                      text,
    every_seconds             integer CHECK (every_seconds IS NULL OR every_seconds >= 60),
    run_at                    timestamptz,
    tz                        text NOT NULL DEFAULT 'UTC',
    gate_command              text NOT NULL DEFAULT '' CHECK (octet_length(gate_command) <= 4096),
    isolated_session          boolean NOT NULL DEFAULT false,
    overlap_policy            text NOT NULL DEFAULT 'skip' CHECK (overlap_policy IN ('skip', 'queue')),
    model_class               text NOT NULL DEFAULT 'background' CHECK (model_class IN ('foreground', 'background')),
    max_consecutive_failures  integer NOT NULL DEFAULT 3 CHECK (max_consecutive_failures BETWEEN 0 AND 100),
    consecutive_failures      integer NOT NULL DEFAULT 0 CHECK (consecutive_failures >= 0),
    status                    text NOT NULL DEFAULT 'active'
                                  CHECK (status IN ('pending_approval', 'active', 'paused', 'ended')),
    status_reason             text NOT NULL DEFAULT '',
    next_at                   timestamptz,
    last_fired_at             timestamptz,
    created_by                text NOT NULL DEFAULT '',
    created_by_agent_token_id uuid REFERENCES agent_approval_tokens(id) ON DELETE SET NULL,
    approved_by               text NOT NULL DEFAULT '',
    approved_at               timestamptz,
    created_at                timestamptz NOT NULL DEFAULT now(),
    updated_at                timestamptz NOT NULL DEFAULT now(),
    CHECK ((cron IS NOT NULL)::int + (every_seconds IS NOT NULL)::int + (run_at IS NOT NULL)::int = 1)
);

CREATE INDEX bot_routines_bot ON bot_routines (bot_id, created_at);
CREATE INDEX bot_routines_due ON bot_routines (next_at) WHERE status = 'active';
CREATE INDEX bot_routines_account ON bot_routines (account_id);

ALTER TABLE bot_turns
    ADD CONSTRAINT bot_turns_routine FOREIGN KEY (routine_id) REFERENCES bot_routines(id) ON DELETE SET NULL;

COMMENT ON TABLE bot_routines IS 'A bot''s routines: instructions it runs on a cadence (cron in tz, every N seconds, or once at run_at), optionally gated by a command. One an agent made through an agent approval token waits for the owner''s approval (pending_approval).';
COMMENT ON COLUMN bot_routines.instructions IS 'What the bot does when it fires';
COMMENT ON COLUMN bot_routines.cron IS 'Five-field cron expression (or @daily, ...) in tz; exactly one of cron, every_seconds and run_at is set';
COMMENT ON COLUMN bot_routines.every_seconds IS 'Interval in seconds (at least 60)';
COMMENT ON COLUMN bot_routines.run_at IS 'The one time it fires';
COMMENT ON COLUMN bot_routines.tz IS 'IANA time zone the cron expression is read in';
COMMENT ON COLUMN bot_routines.gate_command IS 'Shell command the turn runs first; a nonzero exit skips the routine quietly; empty for none';
COMMENT ON COLUMN bot_routines.isolated_session IS 'Run in a fresh session of its own instead of the bot''s ongoing one';
COMMENT ON COLUMN bot_routines.overlap_policy IS 'What a slot does while an earlier turn of the routine is unfinished: skip it or queue another';
COMMENT ON COLUMN bot_routines.model_class IS 'Which of the bot''s models its turns run on: background (default) or foreground';
COMMENT ON COLUMN bot_routines.max_consecutive_failures IS 'Failed turns in a row after which it pauses itself; 0 never';
COMMENT ON COLUMN bot_routines.consecutive_failures IS 'Failed turns in a row now';
COMMENT ON COLUMN bot_routines.status IS 'pending_approval (made by an agent, waiting on the owner), active, paused or ended (a one-time routine that fired)';
COMMENT ON COLUMN bot_routines.status_reason IS 'Why it is paused or ended, when it did so itself';
COMMENT ON COLUMN bot_routines.next_at IS 'Its next slot, while active';

ALTER TABLE bot_routines ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON bot_routines FOR SELECT
    USING (account_id = (SELECT current_account_id()));

CREATE TABLE bot_routine_firings (
    id         bigserial PRIMARY KEY,
    account_id bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    bot_id     uuid NOT NULL REFERENCES bots(id) ON DELETE CASCADE,
    routine_id uuid NOT NULL REFERENCES bot_routines(id) ON DELETE CASCADE,
    kind       text NOT NULL CHECK (kind IN ('scheduled', 'manual')),
    slot       timestamptz,
    status     text NOT NULL CHECK (status IN ('fired', 'skipped')),
    reason     text NOT NULL DEFAULT '',
    turn_id    uuid REFERENCES bot_turns(id) ON DELETE SET NULL,
    fired_by   text NOT NULL DEFAULT '',
    at         timestamptz NOT NULL DEFAULT now(),
    CHECK (kind = 'manual' OR slot IS NOT NULL),
    CHECK (status = 'fired' OR turn_id IS NULL)
);

CREATE UNIQUE INDEX bot_routine_firings_slot ON bot_routine_firings (routine_id, slot) WHERE kind = 'scheduled';
CREATE INDEX bot_routine_firings_routine ON bot_routine_firings (routine_id, at DESC);
CREATE INDEX bot_routine_firings_account ON bot_routine_firings (account_id, at DESC);

COMMENT ON TABLE bot_routine_firings IS 'Each time a routine fired (queuing a turn) or skipped a slot, scheduled or run by hand; at most one row per scheduled slot';
COMMENT ON COLUMN bot_routine_firings.kind IS 'scheduled (a slot of its cadence) or manual (run now)';
COMMENT ON COLUMN bot_routine_firings.slot IS 'The scheduled slot; NULL for a manual run';
COMMENT ON COLUMN bot_routine_firings.status IS 'fired (queued turn_id) or skipped (reason says why: an earlier turn unfinished, bot paused)';
COMMENT ON COLUMN bot_routine_firings.fired_by IS 'scheduler, account:<username> or agent-token:<id>';

ALTER TABLE bot_routine_firings ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON bot_routine_firings FOR SELECT
    USING (account_id = (SELECT current_account_id()));

-- Agent approval token uses on bots name the bot.
ALTER TABLE agent_approval_token_uses
    ADD COLUMN bot_id uuid REFERENCES bots(id) ON DELETE SET NULL;
COMMENT ON COLUMN agent_approval_token_uses.bot_id IS 'Bot the use touched (bot_create, bot_file_put, bot_file_delete, bot_routine_create, bot_message, bot_thread, bot_routine_run, bot_turn_cancel); NULL otherwise';

CREATE VIEW bot_status WITH (security_invoker = true) AS
SELECT b.id,
       b.account_id,
       b.slug,
       b.name,
       b.role,
       b.is_primary,
       b.template,
       b.status,
       b.provider,
       b.model,
       b.thinking,
       b.bg_provider,
       b.bg_model,
       b.bg_thinking,
       b.runtime,
       b.host,
       b.repo,
       b.repo_url,
       b.pdw_capabilities,
       b.notify_policy,
       b.quiet_hours,
       b.created_by,
       b.created_by_agent_token_id,
       b.created_at,
       b.updated_at,
       b.deleted_at,
       (SELECT count(*) FROM bot_files f WHERE f.bot_id = b.id) AS files,
       (SELECT count(*) FROM bot_threads th WHERE th.bot_id = b.id AND th.archived_at IS NULL) AS threads,
       (SELECT max(th.last_message_at) FROM bot_threads th WHERE th.bot_id = b.id) AS last_message_at,
       (SELECT count(*) FROM bot_turns t WHERE t.bot_id = b.id AND t.status = 'queued') AS queued_turns,
       a.id AS active_turn_id,
       a.status AS active_turn_status,
       a.host AS active_turn_host,
       (SELECT max(t.finished_at) FROM bot_turns t WHERE t.bot_id = b.id) AS last_turn_finished_at,
       (SELECT count(*) FROM bot_routines r WHERE r.bot_id = b.id AND r.status = 'active') AS active_routines,
       (SELECT count(*) FROM bot_routines r WHERE r.bot_id = b.id AND r.status = 'pending_approval') AS pending_routines
FROM bots b
LEFT JOIN LATERAL (
    SELECT t.id, t.status, t.host FROM bot_turns t
    WHERE t.bot_id = b.id AND t.status IN ('starting', 'running')
    LIMIT 1
) a ON true;

COMMENT ON VIEW bot_status IS 'Each bot (deleted ones too: deleted_at) with its counts of files, threads, queued turns and routines, its newest message and finished turn, and its active turn (active_turn_id, _status, _host)';

CREATE VIEW bot_routine_status WITH (security_invoker = true) AS
SELECT r.id,
       r.account_id,
       r.bot_id,
       b.slug AS bot_slug,
       r.name,
       r.instructions,
       r.cron,
       r.every_seconds,
       r.run_at,
       r.tz,
       r.gate_command,
       r.isolated_session,
       r.overlap_policy,
       r.model_class,
       r.max_consecutive_failures,
       r.consecutive_failures,
       r.status,
       r.status_reason,
       r.next_at,
       r.last_fired_at,
       r.created_by,
       r.created_by_agent_token_id,
       r.approved_by,
       r.approved_at,
       r.created_at,
       r.updated_at,
       f.at AS last_firing_at,
       f.status AS last_firing_status,
       f.reason AS last_firing_reason,
       f.turn_id AS last_turn_id,
       t.status AS last_turn_status,
       t.outcome AS last_turn_outcome,
       (SELECT count(*) FROM bot_routine_firings x WHERE x.routine_id = r.id AND x.status = 'fired') AS fired,
       (SELECT count(*) FROM bot_routine_firings x WHERE x.routine_id = r.id AND x.status = 'skipped') AS skipped
FROM bot_routines r
JOIN bots b ON b.id = r.bot_id
LEFT JOIN LATERAL (
    SELECT x.at, x.status, x.reason, x.turn_id FROM bot_routine_firings x
    WHERE x.routine_id = r.id ORDER BY x.at DESC, x.id DESC LIMIT 1
) f ON true
LEFT JOIN bot_turns t ON t.id = f.turn_id;

COMMENT ON VIEW bot_routine_status IS 'Each bot routine with its bot''s slug, its newest firing (and that turn''s status and outcome) and its counts of fired and skipped slots';
