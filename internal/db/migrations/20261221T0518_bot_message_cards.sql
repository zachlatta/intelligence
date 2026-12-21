-- Bots (phase 4 of 4): structured message cards attached to bot replies. A card is either an
-- MCP App (kind 'mcp_app', such as ui://intelligence/review for a workflow proposal, sign-off,
-- schedule or agent token request, or a generic MCP App result from PDW) or a Living Page preview
-- (kind 'page', for a bot's pages/*.md file). Presigned embedURLs are NEVER stored here: they are
-- minted freshly on read for the authenticated owner viewing /bots/{slug}.

CREATE TABLE bot_message_cards (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id   bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    bot_id       uuid NOT NULL REFERENCES bots(id) ON DELETE CASCADE,
    thread_id    uuid NOT NULL REFERENCES bot_threads(id) ON DELETE CASCADE,
    message_id   bigint REFERENCES bot_messages(id) ON DELETE CASCADE,
    turn_id      uuid REFERENCES bot_turns(id) ON DELETE CASCADE,
    kind         text NOT NULL CHECK (kind IN ('mcp_app', 'page')),
    title        text NOT NULL DEFAULT '' CHECK (length(title) <= 300),
    resource_uri text NOT NULL DEFAULT '' CHECK (length(resource_uri) <= 500),
    tool_name    text NOT NULL DEFAULT '' CHECK (length(tool_name) <= 200),
    payload      jsonb NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(payload) = 'object'),
    created_at   timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX bot_message_cards_message ON bot_message_cards (message_id);
CREATE INDEX bot_message_cards_turn_pending ON bot_message_cards (turn_id) WHERE message_id IS NULL;

COMMENT ON TABLE bot_message_cards IS 'Structured inline cards attached to a bot''s chat messages: MCP App cards (kind mcp_app, e.g. ui://intelligence/review) and Living Page preview cards (kind page). Presigned embedURLs are never stored here; they are minted on read for the signed-in owner.';
COMMENT ON COLUMN bot_message_cards.id IS 'Card identifier';
COMMENT ON COLUMN bot_message_cards.account_id IS 'Owning account';
COMMENT ON COLUMN bot_message_cards.bot_id IS 'Bot whose message carries this card';
COMMENT ON COLUMN bot_message_cards.thread_id IS 'Thread the card belongs to';
COMMENT ON COLUMN bot_message_cards.message_id IS 'Bot message the card is attached to; NULL only while staged during a turn before its reply is posted';
COMMENT ON COLUMN bot_message_cards.turn_id IS 'Bot turn that attached or auto-detected this card';
COMMENT ON COLUMN bot_message_cards.kind IS 'mcp_app (inline MCP App host frame) or page (Living Page preview card)';
COMMENT ON COLUMN bot_message_cards.title IS 'Short display title for the card';
COMMENT ON COLUMN bot_message_cards.resource_uri IS 'MCP App resource URI (for example ui://intelligence/review) when kind = mcp_app; empty for page cards';
COMMENT ON COLUMN bot_message_cards.tool_name IS 'MCP tool name whose result the card renders (for example show_proposal); empty for page cards';
COMMENT ON COLUMN bot_message_cards.payload IS 'Structured card metadata (targetKind/targetId, toolResult, or page path/excerpt/url); never holds presigned embedURLs';
COMMENT ON COLUMN bot_message_cards.created_at IS 'When the card was attached';

ALTER TABLE bot_message_cards ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON bot_message_cards FOR SELECT
    USING (account_id = (SELECT current_account_id()));
