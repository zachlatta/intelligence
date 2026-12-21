-- Pure native MCP Apps (io.modelcontextprotocol/ui, protocol 2026-01-26) in Bot Chat:
-- replaces the custom bot_message_cards table (which mixed custom Living Page cards and bespoke
-- CLI cards) with standard MCP App tool-call invocations captured from bot turns.
-- Presigned embedURLs are NEVER stored here: they are minted freshly on read for the signed-in
-- owner viewing /bots/{slug}.

DROP TABLE IF EXISTS bot_message_cards;

CREATE TABLE bot_mcp_app_invocations (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id   bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    bot_id       uuid NOT NULL REFERENCES bots(id) ON DELETE CASCADE,
    thread_id    uuid NOT NULL REFERENCES bot_threads(id) ON DELETE CASCADE,
    message_id   bigint REFERENCES bot_messages(id) ON DELETE CASCADE,
    turn_id      uuid REFERENCES bot_turns(id) ON DELETE CASCADE,
    server       text NOT NULL DEFAULT '' CHECK (length(server) <= 100),
    resource_uri text NOT NULL CHECK (resource_uri LIKE 'ui://%' AND length(resource_uri) <= 500),
    tool_name    text NOT NULL DEFAULT '' CHECK (length(tool_name) <= 200),
    tool_result  jsonb NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(tool_result) = 'object'),
    created_at   timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX bot_mcp_app_invocations_message ON bot_mcp_app_invocations (message_id);
CREATE INDEX bot_mcp_app_invocations_turn_pending ON bot_mcp_app_invocations (turn_id) WHERE message_id IS NULL;

COMMENT ON TABLE bot_mcp_app_invocations IS 'Standard MCP App (io.modelcontextprotocol/ui) tool invocations captured from a bot''s turns and rendered inline on its chat messages. Presigned embedURLs are never stored here; they are minted freshly on read for the signed-in owner.';
COMMENT ON COLUMN bot_mcp_app_invocations.id IS 'Invocation identifier';
COMMENT ON COLUMN bot_mcp_app_invocations.account_id IS 'Owning account';
COMMENT ON COLUMN bot_mcp_app_invocations.bot_id IS 'Bot whose turn invoked the MCP App tool';
COMMENT ON COLUMN bot_mcp_app_invocations.thread_id IS 'Thread the message belongs to';
COMMENT ON COLUMN bot_mcp_app_invocations.message_id IS 'Bot message the MCP App renders under; NULL only while staged before the reply is posted';
COMMENT ON COLUMN bot_mcp_app_invocations.turn_id IS 'Bot turn whose transcript captured this MCP App tool invocation';
COMMENT ON COLUMN bot_mcp_app_invocations.server IS 'MCP server name that owns resource_uri (for example intelligence or pdw)';
COMMENT ON COLUMN bot_mcp_app_invocations.resource_uri IS 'Standard MCP App ui:// resource URI advertised by the tool definition or result';
COMMENT ON COLUMN bot_mcp_app_invocations.tool_name IS 'MCP tool name that produced tool_result (for example show_proposal or propose_mutation)';
COMMENT ON COLUMN bot_mcp_app_invocations.tool_result IS 'Sanitized structured tool result (presigned embedURLs stripped before storage)';
COMMENT ON COLUMN bot_mcp_app_invocations.created_at IS 'When the invocation was recorded';

ALTER TABLE bot_mcp_app_invocations ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON bot_mcp_app_invocations FOR SELECT
    USING (account_id = (SELECT current_account_id()));
