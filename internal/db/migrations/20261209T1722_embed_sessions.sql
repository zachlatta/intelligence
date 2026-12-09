-- Distinguish main browser sessions (SameSite=Lax) from framed MCP App embed sessions
-- (SameSite=None; Partitioned, scoped to /embed/). Neither can be accepted in place of the other.
ALTER TABLE sessions
    ADD COLUMN IF NOT EXISTS kind text NOT NULL DEFAULT 'browser'
    CHECK (kind IN ('browser', 'embed'));
