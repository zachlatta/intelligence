-- The live check before a bot asks the owner (README, Bots: Check before asking). A row is one thing that a turn's
-- check read from what holds it, just then. It is evidence that the read was made, never a permission: nothing that
-- decides who may act reads these tables. A server from before this uses neither.
CREATE TABLE bot_ask_checks (
    id         uuid NOT NULL,
    item       integer NOT NULL,
    account_id bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    bot_id     uuid NOT NULL REFERENCES bots(id) ON DELETE CASCADE,
    turn_id    uuid NOT NULL REFERENCES bot_turns(id) ON DELETE CASCADE,
    ask        text NOT NULL,
    kind       text NOT NULL CHECK (kind IN ('words', 'request', 'access', 'queue', 'filing')),
    target     text NOT NULL,
    wanted     jsonb NOT NULL DEFAULT '{}',
    outcome    text NOT NULL CHECK (outcome IN ('ask', 'done', 'pending', 'refused', 'bot', 'over', 'unreadable')),
    state      text NOT NULL,
    revision   text NOT NULL,
    scope      text NOT NULL DEFAULT '',
    source     text NOT NULL,
    checked_at timestamptz NOT NULL,
    PRIMARY KEY (id, item)
);
CREATE INDEX bot_ask_checks_turn ON bot_ask_checks (turn_id, checked_at);
CREATE INDEX bot_ask_checks_target ON bot_ask_checks (account_id, kind, target);
COMMENT ON TABLE bot_ask_checks IS 'What a bot''s turn read, live, before it asked the owner something: one row for each thing, the rows of one check with one id. Evidence of a read, never a permission';
COMMENT ON COLUMN bot_ask_checks.ask IS 'What the turn is about to ask: a notice''s title, a topic, a goal''s id or what it files';
COMMENT ON COLUMN bot_ask_checks.kind IS 'words (the owner''s own newest messages and rules), request (a proposal, permission or run), access (the bot''s agent session), queue (a repository''s merge queue mode) or filing (a new proposal)';
COMMENT ON COLUMN bot_ask_checks.wanted IS 'What the bot wants of the target, to read it again before the question goes out';
COMMENT ON COLUMN bot_ask_checks.outcome IS 'ask (the owner is needed for it), done (so already, or covered by a grant), pending (they are asked already), refused (they said no, and nothing since), bot (a bot decides it), over (it ended without them) or unreadable';
COMMENT ON COLUMN bot_ask_checks.state IS 'What the read found, in the server''s words, without credentials or anyone''s messages';
COMMENT ON COLUMN bot_ask_checks.revision IS 'What the target was at: another one now means that it changed since';
COMMENT ON COLUMN bot_ask_checks.source IS 'The relations it was read from';

CREATE TABLE bot_ask_log (
    id         bigserial PRIMARY KEY,
    account_id bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    bot_id     uuid NOT NULL REFERENCES bots(id) ON DELETE CASCADE,
    turn_id    uuid REFERENCES bot_turns(id) ON DELETE SET NULL,
    check_id   uuid,
    path       text NOT NULL,
    verdict    text NOT NULL CHECK (verdict IN ('asked', 'sent_back', 'suppressed', 'blocked', 'unchecked', 'urgent', 'closed')),
    why        text NOT NULL DEFAULT '',
    at         timestamptz NOT NULL
);
CREATE INDEX bot_ask_log_bot ON bot_ask_log (bot_id, id DESC);
CREATE INDEX bot_ask_log_turn ON bot_ask_log (turn_id);
COMMENT ON TABLE bot_ask_log IS 'What became of each question that a bot was about to put to the owner, once its check was looked at. Never the question''s text';
COMMENT ON COLUMN bot_ask_log.path IS 'The way it was asked: notice, topic, session, proposal, escalate, goal or queued (one that waited behind another)';
COMMENT ON COLUMN bot_ask_log.verdict IS 'asked; sent_back (no fresh check of this turn; check_id is the one it was given); suppressed (nothing to ask); blocked (something could not be read, so nothing was asked: to be tried again); unchecked (a bot with its legacy prompt, let through); urgent (never held); closed (settled elsewhere before or after it was shown)';

ALTER TABLE bot_owner_posts
    ADD COLUMN check_id         uuid,
    ADD COLUMN unreadable_since timestamptz,
    ADD COLUMN blocked_at       timestamptz;
COMMENT ON COLUMN bot_owner_posts.unreadable_since IS 'Since when what a question that waits rests on could not be read, so that it is not shown; NULL while it can be';
COMMENT ON COLUMN bot_owner_posts.blocked_at IS 'When a question that waits counted as blocked, as it could not be read for too long, and what asked was told. It is read again all the same, and holds up no other question';
COMMENT ON COLUMN bot_owner_posts.check_id IS 'The check that the question rests on (bot_ask_checks.id); NULL when it had none';

ALTER TABLE bot_ask_checks ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON bot_ask_checks FOR SELECT USING (account_id = (SELECT current_account_id()));
ALTER TABLE bot_ask_log ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON bot_ask_log FOR SELECT USING (account_id = (SELECT current_account_id()));
