-- What a bot's turn left in its folder that could not be saved to bot_files, and its files that come near
-- the most one may have: its next turn is told of each, once.
CREATE TABLE bot_unsaved_files (
    id           bigserial PRIMARY KEY,
    account_id   bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    bot_id       uuid NOT NULL REFERENCES bots(id) ON DELETE CASCADE,
    turn_id      uuid REFERENCES bot_turns(id) ON DELETE SET NULL,
    path         text NOT NULL CHECK (path <> '' AND octet_length(path) <= 512),
    reason       text NOT NULL CHECK (reason IN ('too_large', 'binary', 'not_utf8', 'collect_full', 'symlink', 'not_regular', 'unreadable', 'too_many', 'near_limit')),
    size_bytes   bigint NOT NULL DEFAULT 0 CHECK (size_bytes >= 0),
    sha256       text NOT NULL DEFAULT '',
    more         integer NOT NULL DEFAULT 0 CHECK (more >= 0),
    host         text NOT NULL DEFAULT '',
    kept_path    text NOT NULL DEFAULT '' CHECK (octet_length(kept_path) <= 1024),
    in_place     boolean NOT NULL DEFAULT false,
    created_at   timestamptz NOT NULL DEFAULT now(),
    told_turn_id uuid REFERENCES bot_turns(id) ON DELETE SET NULL,
    resolved_at  timestamptz
);

-- One open record of a file, a reason and the place it is kept: the same again is not told again.
CREATE UNIQUE INDEX bot_unsaved_files_open ON bot_unsaved_files (bot_id, path, reason, kept_path) WHERE resolved_at IS NULL;
CREATE INDEX bot_unsaved_files_bot ON bot_unsaved_files (bot_id, created_at DESC);
CREATE INDEX bot_unsaved_files_account ON bot_unsaved_files (account_id, created_at DESC);
CREATE INDEX bot_unsaved_files_turn ON bot_unsaved_files (turn_id);
CREATE INDEX bot_unsaved_files_told ON bot_unsaved_files (told_turn_id);

COMMENT ON TABLE bot_unsaved_files IS 'Files a bot''s turn left in its folder that could not be saved to bot_files, each with why and where its content is kept, and (near_limit) saved files of 200 KiB or more, near the 256 KiB a file may have. The bot''s next turn, in any thread, is told of each once.';
COMMENT ON COLUMN bot_unsaved_files.turn_id IS 'The turn that left it (near_limit: whose save brought the file there); NULL when no turn did';
COMMENT ON COLUMN bot_unsaved_files.path IS 'The file''s path among the bot''s files (too_many: the first of them)';
COMMENT ON COLUMN bot_unsaved_files.reason IS 'too_large (over 256 KiB), binary (a NUL byte), not_utf8, collect_full (past the 8 MiB a turn''s end saves), symlink (one that leads out of the bot''s folder), not_regular, unreadable, too_many (past the files beside its SKILL.md files that a folder syncs) or near_limit (saved, but from 200 KiB)';
COMMENT ON COLUMN bot_unsaved_files.size_bytes IS 'The file''s size in bytes';
COMMENT ON COLUMN bot_unsaved_files.sha256 IS 'SHA-256 (hex) of the content that was not saved (symlink: of where it leads); empty when it could not be read';
COMMENT ON COLUMN bot_unsaved_files.more IS 'too_many: how many more files than the one at path';
COMMENT ON COLUMN bot_unsaved_files.host IS 'The host the content is on';
COMMENT ON COLUMN bot_unsaved_files.kept_path IS 'Where the whole content is on that host (in a container turn''s: in the bot''s next container there); empty when there is none, and for near_limit';
COMMENT ON COLUMN bot_unsaved_files.in_place IS 'kept_path is the file itself, in the folder of turn_id''s turn, not a copy';
COMMENT ON COLUMN bot_unsaved_files.told_turn_id IS 'The turn that was told; NULL until one is. One that failed or was canceled does not count: the next is told again';
COMMENT ON COLUMN bot_unsaved_files.resolved_at IS 'When the file was saved after the bot was told, or deleted; for one in place also when it changed (a newer row has it) or was gone from its folder; near_limit: when it was under 200 KiB again. NULL while open';

ALTER TABLE bot_unsaved_files ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON bot_unsaved_files FOR SELECT
    USING (account_id = (SELECT current_account_id()));

-- The files that are near the limit already: their bots are told at their next turn.
INSERT INTO bot_unsaved_files (account_id, bot_id, path, reason, size_bytes, sha256)
SELECT f.account_id, f.bot_id, f.path, 'near_limit', f.size_bytes, f.sha256
FROM bot_files f JOIN bots b ON b.id = f.bot_id
WHERE b.deleted_at IS NULL AND f.size_bytes >= 204800 AND f.path NOT LIKE 'conflicts/%';
