-- Grimm bus threads and per-reader read cursors:
-- - grimm_messages.reply_to: parent bus message id for threaded replies
-- - grimm_bus_reads: per-reader last-read bus message id in a session

ALTER TABLE grimm_messages
    ADD COLUMN reply_to bigint REFERENCES grimm_messages(id) ON DELETE SET NULL,
    ADD CONSTRAINT grimm_messages_reply_to_bus CHECK (reply_to IS NULL OR channel = 'bus');

COMMENT ON COLUMN grimm_messages.reply_to IS 'Parent bus message id when this bus post is a reply in a thread';

CREATE INDEX grimm_messages_reply_to
    ON grimm_messages (session_id, reply_to, id)
    WHERE channel = 'bus' AND reply_to IS NOT NULL;

CREATE TABLE grimm_bus_reads (
    session_id uuid NOT NULL REFERENCES grimm_sessions(id) ON DELETE CASCADE,
    account_id bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    reader     text NOT NULL CHECK (reader <> ''),
    last_id    bigint NOT NULL DEFAULT 0 CHECK (last_id >= 0),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (session_id, reader)
);

COMMENT ON TABLE grimm_bus_reads IS 'Per-reader read cursor on the Grimm session bus (reader is grimm or a worker name)';
COMMENT ON COLUMN grimm_bus_reads.reader IS 'Agent reading the bus: grimm for the manager, or a worker name';
COMMENT ON COLUMN grimm_bus_reads.last_id IS 'Highest bus grimm_messages.id this reader has read';

ALTER TABLE grimm_bus_reads ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON grimm_bus_reads FOR SELECT
    USING (account_id = current_account_id());
