-- About you: what the owner's bots know about them (README, Bots: About you). bot_owner_rules keeps
-- the text and every version of it, as before. The primary bot now keeps it up to date as the owner
-- talks, so each version says why it was made, in which turn, and which of the owner's messages it
-- rests on. Everything here only adds: an older server goes on reading and writing the same rows.

ALTER TABLE bot_owner_rule_revisions
    ADD COLUMN reason text NOT NULL DEFAULT '',
    ADD COLUMN turn_id uuid REFERENCES bot_turns(id) ON DELETE SET NULL,
    ADD COLUMN evidence_message_id bigint REFERENCES bot_messages(id) ON DELETE SET NULL;

CREATE INDEX bot_owner_rule_revisions_turn ON bot_owner_rule_revisions (turn_id) WHERE turn_id IS NOT NULL;
CREATE INDEX bot_owner_rule_revisions_evidence ON bot_owner_rule_revisions (evidence_message_id) WHERE evidence_message_id IS NOT NULL;

COMMENT ON TABLE bot_owner_rules IS 'About you: what every bot of the account knows about its owner and how they want bots to work (UTF-8, up to 16 KiB; its first 4,000 characters are in each bot''s prompt, but for bots.legacy_prompt). The owner edits it on /bots, and the primary bot as they talk';
COMMENT ON COLUMN bot_owner_rules.content IS 'The text; empty leaves the section out of the prompts';
COMMENT ON COLUMN bot_owner_rules.updated_by IS 'Who wrote it last: account:<username>, or bot:<slug> for the primary bot';
COMMENT ON TABLE bot_owner_rule_revisions IS 'Every version of About you (bot_owner_rules), append-only: a revert adds one too';
COMMENT ON COLUMN bot_owner_rule_revisions.actor IS 'Who wrote it: account:<username>, or bot:<slug> for the primary bot';
COMMENT ON COLUMN bot_owner_rule_revisions.reason IS 'Why, in a few words: the primary bot''s, or what was reverted; empty for the owner''s own edits';
COMMENT ON COLUMN bot_owner_rule_revisions.turn_id IS 'The primary bot''s turn that wrote it; NULL for the owner''s own edits';
COMMENT ON COLUMN bot_owner_rule_revisions.evidence_message_id IS 'The owner''s own message (bot_messages.id) that a primary bot''s update rests on, checked by the server';

CREATE TABLE bot_owner_profile_notes (
    id               bigserial PRIMARY KEY,
    account_id       bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    bot_id           uuid NOT NULL REFERENCES bots(id) ON DELETE CASCADE,
    turn_id          uuid REFERENCES bot_turns(id) ON DELETE SET NULL,
    owner_message_id bigint NOT NULL REFERENCES bot_messages(id) ON DELETE CASCADE,
    text             text NOT NULL CHECK (text <> ''),
    status           text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'added', 'dismissed')),
    created_at       timestamptz NOT NULL DEFAULT now(),
    closed_at        timestamptz,
    closed_turn_id   uuid REFERENCES bot_turns(id) ON DELETE SET NULL,
    CHECK ((status = 'pending') = (closed_at IS NULL))
);

CREATE UNIQUE INDEX bot_owner_profile_notes_once ON bot_owner_profile_notes (account_id, owner_message_id, md5(text)) WHERE status = 'pending';
CREATE INDEX bot_owner_profile_notes_account ON bot_owner_profile_notes (account_id, status, id);
CREATE INDEX bot_owner_profile_notes_bot ON bot_owner_profile_notes (bot_id);
CREATE INDEX bot_owner_profile_notes_message ON bot_owner_profile_notes (owner_message_id);
CREATE INDEX bot_owner_profile_notes_turn ON bot_owner_profile_notes (turn_id) WHERE turn_id IS NOT NULL;
CREATE INDEX bot_owner_profile_notes_closed_turn ON bot_owner_profile_notes (closed_turn_id) WHERE closed_turn_id IS NOT NULL;

COMMENT ON TABLE bot_owner_profile_notes IS 'What the owner told another bot that belongs in About you (bot_owner_rules), passed on to the primary bot, which adds it or dismisses it in a later turn. It wakes nobody';
COMMENT ON COLUMN bot_owner_profile_notes.id IS 'The note''s number, as intelligence bot profile append|write --note names it';
COMMENT ON COLUMN bot_owner_profile_notes.account_id IS 'The account whose owner said it';
COMMENT ON COLUMN bot_owner_profile_notes.bot_id IS 'The bot that passed it on';
COMMENT ON COLUMN bot_owner_profile_notes.turn_id IS 'The turn it passed it on in';
COMMENT ON COLUMN bot_owner_profile_notes.owner_message_id IS 'The owner''s own message to that bot (bot_messages.id) that it rests on, checked by the server';
COMMENT ON COLUMN bot_owner_profile_notes.text IS 'What the bot says the owner wants every bot to know, on one line';
COMMENT ON COLUMN bot_owner_profile_notes.status IS 'pending, added (the primary bot put it in About you, or it was there already) or dismissed (it did not belong there)';
COMMENT ON COLUMN bot_owner_profile_notes.created_at IS 'When it was passed on';
COMMENT ON COLUMN bot_owner_profile_notes.closed_at IS 'When the primary bot added or dismissed it';
COMMENT ON COLUMN bot_owner_profile_notes.closed_turn_id IS 'The primary bot''s turn that added or dismissed it';

ALTER TABLE bot_owner_profile_notes ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON bot_owner_profile_notes FOR SELECT
    USING (account_id = (SELECT current_account_id()));
