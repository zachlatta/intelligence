-- The agents' session files a V2 run's host copied out of its container (README, Run containers):
-- one row per file, updated at each later copy.
CREATE TABLE run_agent_transcripts (
    run_id     uuid NOT NULL REFERENCES workflow_runs(id) ON DELETE CASCADE,
    account_id bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    host       text NOT NULL CHECK (host <> ''),
    path       text NOT NULL CHECK (path <> '' AND path !~ '(^|/)\.\.(/|$)' AND left(path, 1) <> '/'),
    provider   text NOT NULL CHECK (provider IN ('claude', 'codex')),
    session_id text NOT NULL DEFAULT '',
    bytes      bigint NOT NULL CHECK (bytes >= 0),
    sha256     text NOT NULL CHECK (sha256 ~ '^[0-9a-f]{64}$'),
    command_id text NOT NULL DEFAULT '',
    first_copied_at timestamptz NOT NULL,
    copied_at  timestamptz NOT NULL,
    PRIMARY KEY (run_id, host, path)
);

CREATE INDEX run_agent_transcripts_account ON run_agent_transcripts (account_id, copied_at DESC);

COMMENT ON TABLE run_agent_transcripts IS 'Each agent session file (Claude Code, Codex) a V2 run''s host copied out of its container into the host''s own session directories, where its agent session ingest reads them; copied at each checkpoint and before the container is removed';
COMMENT ON COLUMN run_agent_transcripts.path IS 'where the copy is on the host, relative to its transcript directory (the host user''s home by default): .claude/projects/intelligence-run-<run>-<project>/... or .codex/sessions/intelligence-run-<run>/...';
COMMENT ON COLUMN run_agent_transcripts.session_id IS 'the file''s name without .jsonl: the Claude Code session id, or the Codex rollout name';
COMMENT ON COLUMN run_agent_transcripts.bytes IS 'the size of the latest copy';
COMMENT ON COLUMN run_agent_transcripts.sha256 IS 'the SHA-256 of the latest copy';
COMMENT ON COLUMN run_agent_transcripts.command_id IS 'the run_container_checkpoint or run_container_remove command that made the latest copy';

ALTER TABLE run_agent_transcripts ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON run_agent_transcripts FOR SELECT
    USING (account_id = (SELECT current_account_id()));
