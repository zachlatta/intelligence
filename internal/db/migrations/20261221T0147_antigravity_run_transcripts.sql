-- Antigravity (agy) sessions in run_agent_transcripts (README, Run containers, Agent transcripts).
--
-- A run's host copies each agy session's full transcript out of the container (runner
-- copyAntigravityTranscripts) to a root of its own under its transcript directory, never the host's
-- own ~/.gemini: .intelligence/antigravity-sessions/intelligence-run-<run>-<session UUID>/
-- .system_generated/logs/transcript_full.jsonl, and reports it with the session's UUID as its
-- session_id. A row is kept only in exactly that shape, for its own run, so the path names the run
-- and the session and the (run, host, path) key keeps each session's copy once per host; and only an
-- Antigravity row is under that root, so no report of another provider takes its place. The
-- generated client_session is the UUID, as for Claude Code. Rows from before this change are Claude
-- Code's and Codex's, never under that root, and are kept as they are. Applying it again is safe.

ALTER TABLE run_agent_transcripts DROP CONSTRAINT IF EXISTS run_agent_transcripts_provider_check;
ALTER TABLE run_agent_transcripts ADD CONSTRAINT run_agent_transcripts_provider_check
    CHECK (provider IN ('claude', 'codex', 'antigravity'));

ALTER TABLE run_agent_transcripts DROP CONSTRAINT IF EXISTS run_agent_transcripts_antigravity_path;
ALTER TABLE run_agent_transcripts ADD CONSTRAINT run_agent_transcripts_antigravity_path CHECK (
    (provider = 'antigravity') = starts_with(path, '.intelligence/antigravity-sessions/')
    AND (provider <> 'antigravity' OR (
        session_id ~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
        AND path = '.intelligence/antigravity-sessions/intelligence-run-' || run_id::text || '-' || session_id
            || '/.system_generated/logs/transcript_full.jsonl')));

COMMENT ON TABLE run_agent_transcripts IS 'Each agent session file (Claude Code, Codex, Antigravity) a V2 run''s host copied out of its container into its transcript directory, where its agent session ingest reads them; copied at each checkpoint and before the container is removed. Guest-made evidence: it never names an agent';
COMMENT ON COLUMN run_agent_transcripts.provider IS 'claude, codex or antigravity';
COMMENT ON COLUMN run_agent_transcripts.path IS 'where the copy is on the host, relative to its transcript directory (the host user''s home by default): .claude/projects/intelligence-run-<run>-<project>/..., .codex/sessions/intelligence-run-<run>/... or .intelligence/antigravity-sessions/intelligence-run-<run>-<session UUID>/.system_generated/logs/transcript_full.jsonl';
COMMENT ON COLUMN run_agent_transcripts.session_id IS 'the file''s name without .jsonl: the Claude Code session id, or the Codex rollout name; for Antigravity, the session directory''s lower-case UUID';
