-- A burst devbox's agent session files on their way to a permanent host, whose own session ingest reads
-- them: the box sends each file, whole, with its host key, and one permanent host collects and confirms
-- it. Additions only: the server version before this one never reads or writes any of it.

CREATE TABLE burst_session_collectors (
    host       text PRIMARY KEY REFERENCES hosts (name) ON UPDATE CASCADE ON DELETE CASCADE,
    account_id bigint NOT NULL REFERENCES accounts (id) ON DELETE CASCADE,
    asked_at   timestamptz NOT NULL
);
CREATE INDEX burst_session_collectors_account ON burst_session_collectors (account_id);

COMMENT ON TABLE burst_session_collectors IS 'The permanent hosts that collect the agent session files of the account''s burst hosts, and when each last asked for some (to within half a minute)';

CREATE TABLE burst_session_homes (
    instance_id uuid PRIMARY KEY REFERENCES devbox_instances (id) ON DELETE CASCADE,
    account_id  bigint NOT NULL REFERENCES accounts (id) ON DELETE CASCADE,
    host        text NOT NULL,
    since       timestamptz NOT NULL
);

COMMENT ON TABLE burst_session_homes IS 'The one permanent host that a burst host''s new session files go to; another takes over only when it is gone or has not asked for five minutes. A file that a host has fetched stays its own: burst_session_copies.host';

CREATE TABLE burst_session_copies (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id   bigint NOT NULL REFERENCES accounts (id) ON DELETE CASCADE,
    instance_id  uuid NOT NULL REFERENCES devbox_instances (id) ON DELETE CASCADE,
    kind         text NOT NULL CHECK (kind IN ('claude', 'codex', 'antigravity', 'pi')),
    path         text NOT NULL,
    bytes        bigint NOT NULL CHECK (bytes > 0),
    sha256       text NOT NULL,
    started_at   timestamptz NOT NULL,
    stored_at    timestamptz,
    collected_at timestamptz,
    host         text NOT NULL DEFAULT ''
);
CREATE INDEX burst_session_copies_file ON burst_session_copies (instance_id, kind, path);
CREATE INDEX burst_session_copies_open ON burst_session_copies (account_id, stored_at) WHERE collected_at IS NULL;

COMMENT ON TABLE burst_session_copies IS 'Agent session files of burst hosts: for each file its newest collected copy, and a newer one still on its way; contents are only in burst_session_chunks, sealed, until collected';
COMMENT ON COLUMN burst_session_copies.path IS 'The file''s name within its kind: under the kind''s session directory, for codex the rollout''s name, for antigravity the session id';
COMMENT ON COLUMN burst_session_copies.stored_at IS 'When the whole copy was here and checked; NULL while it uploads';
COMMENT ON COLUMN burst_session_copies.collected_at IS 'When the permanent host confirmed that it has the file on disk; the copy''s contents were deleted here then';
COMMENT ON COLUMN burst_session_copies.host IS 'The permanent host that fetched the file, or an earlier copy of it: later ones go to that host only, so no two hosts have the same session. Empty until one does';

CREATE TABLE burst_session_lists (
    instance_id uuid PRIMARY KEY REFERENCES devbox_instances (id) ON DELETE CASCADE,
    account_id  bigint NOT NULL REFERENCES accounts (id) ON DELETE CASCADE,
    listed_at   timestamptz NOT NULL,
    files       jsonb NOT NULL,
    others      integer NOT NULL CHECK (others >= 0),
    never       integer NOT NULL CHECK (never BETWEEN 0 AND others),
    counted     integer NOT NULL CHECK (counted >= 0)
);

COMMENT ON TABLE burst_session_lists IS 'The agent session files that a burst host last said it has (files: kind, path, bytes and sha256 of each, and never: no try can save it; others: how many more it cannot name, never: of these, how many no try can save; counted: how many session files it counted then, as it does every minute; listed_at: when it looked), against which its copies are counted before its wipe';

-- A copy in pieces of up to 1 MiB, each compressed and sealed with the server's key (AES-256-GCM, bound to
-- its copy and place): every host key of an account can read its rows by SQL.
CREATE TABLE burst_session_chunks (
    copy_id    uuid NOT NULL REFERENCES burst_session_copies (id) ON DELETE CASCADE,
    seq        integer NOT NULL CHECK (seq >= 0),
    account_id bigint NOT NULL REFERENCES accounts (id) ON DELETE CASCADE,
    sealed     bytea NOT NULL,
    PRIMARY KEY (copy_id, seq)
);
ALTER TABLE burst_session_chunks ALTER COLUMN sealed SET STORAGE EXTERNAL;

COMMENT ON TABLE burst_session_chunks IS 'The contents of burst hosts'' session files on their way, in order, each piece sealed with the server''s key; deleted once a permanent host has the file';

ALTER TABLE burst_session_collectors ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON burst_session_collectors FOR SELECT USING (account_id = (SELECT current_account_id()));
ALTER TABLE burst_session_homes ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON burst_session_homes FOR SELECT USING (account_id = (SELECT current_account_id()));
ALTER TABLE burst_session_copies ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON burst_session_copies FOR SELECT USING (account_id = (SELECT current_account_id()));
ALTER TABLE burst_session_lists ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON burst_session_lists FOR SELECT USING (account_id = (SELECT current_account_id()));
ALTER TABLE burst_session_chunks ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON burst_session_chunks FOR SELECT USING (account_id = (SELECT current_account_id()));
