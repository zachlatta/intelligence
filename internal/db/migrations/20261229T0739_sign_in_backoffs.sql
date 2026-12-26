-- Failed sign-ins, counted per client address, per account and per both, so each next attempt waits longer
-- (docs/architecture.md, Accounts and host keys). Only new rows in a new table: the previous server neither reads
-- nor writes it.
CREATE TABLE sign_in_backoffs (
    subject            text PRIMARY KEY CHECK (subject ~ '^(address|account|unknown):'),
    account_id         bigint REFERENCES accounts(id) ON DELETE CASCADE,
    failures           integer NOT NULL CHECK (failures >= 0),
    last_failed_at     timestamptz NOT NULL,
    retry_at           timestamptz NOT NULL,
    turn_at            timestamptz,
    signed_in_at       timestamptz,
    next_turn_at       timestamptz,
    next_turn_failures integer NOT NULL DEFAULT 0 CHECK (next_turn_failures >= 0),
    CHECK ((account_id IS NOT NULL) = (subject LIKE 'account:%'))
);
CREATE INDEX sign_in_backoffs_account ON sign_in_backoffs (account_id) WHERE account_id IS NOT NULL;
CREATE INDEX sign_in_backoffs_last_failed ON sign_in_backoffs (last_failed_at);

COMMENT ON TABLE sign_in_backoffs IS 'How many sign-ins failed lately at a client address, for an account, and at an address for an account, and until when the next attempt is refused. An account reads its own rows; those of addresses alone and of usernames nobody has are on no account, so none reads them. Rows with no attempt for a day, no turn to come and no sign-in to remember are deleted';
COMMENT ON COLUMN sign_in_backoffs.subject IS 'address:<IP address, or the /64 of a public IPv6 one>, account:<id>, or unknown:<keyed hash of a username nobody has>, never what was typed; an account or unknown followed by an address counts what that address failed at on it';
COMMENT ON COLUMN sign_in_backoffs.failures IS 'attempts that failed, or whose password is being checked now; a success clears its address, and that address''s failures on its account';
COMMENT ON COLUMN sign_in_backoffs.retry_at IS 'attempts before this are refused (429) with no password checked; a refused one does not move it';
COMMENT ON COLUMN sign_in_backoffs.last_failed_at IS 'the last attempt counted, or when the row was made; one that succeeded is taken back from failures only';
COMMENT ON COLUMN sign_in_backoffs.turn_at IS 'of an address on an account: when it may try although the account waits, given when it is told to wait and good for two minutes; NULL when it has none';
COMMENT ON COLUMN sign_in_backoffs.signed_in_at IS 'of an address on an account: when the account last signed in from there. For a year after, its turns do not queue behind others';
COMMENT ON COLUMN sign_in_backoffs.next_turn_at IS 'of an account (or unknown username): when the next address to queue has its turn, one wait after the last turn given';
COMMENT ON COLUMN sign_in_backoffs.next_turn_failures IS 'of an account: its failures by next_turn_at if every turn given fails, which the wait between turns grows with';

ALTER TABLE sign_in_backoffs ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON sign_in_backoffs FOR SELECT
    USING (account_id = (SELECT current_account_id()));
