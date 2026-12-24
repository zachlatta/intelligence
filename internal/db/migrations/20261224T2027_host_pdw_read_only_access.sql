-- Read-only PDW for hosts (internal/pdwtokens, internal/web/host_pdw.go). host_pdw_tokens now holds
-- children of a delegated PDW issuer, which PDW cannot make read-only, so the server keeps each one
-- and the host gets a key of its own to the server's read-only PDW route instead. Only the key's
-- SHA-256 is here.
ALTER TABLE host_pdw_tokens
    ADD COLUMN access_hash bytea,
    ADD COLUMN last_used_at timestamptz;
CREATE UNIQUE INDEX host_pdw_tokens_access ON host_pdw_tokens (access_hash);

COMMENT ON COLUMN host_pdw_tokens.access_hash IS 'SHA-256 of the key the host holds, which opens only the read-only PDW route of this server while the row is live; NULL on a row from before that route';
COMMENT ON COLUMN host_pdw_tokens.last_used_at IS 'When the host last reached PDW with this token, to the minute; NULL when it never has';
COMMENT ON COLUMN host_pdw_tokens.sealed IS 'The PDW token itself, sealed; only the server uses it and no host is sent it';
