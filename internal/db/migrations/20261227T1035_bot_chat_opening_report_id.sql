-- One opening of a chat is one row, also when the browser never heard that its report arrived and
-- sent it again. The id is random, made in the browser for that report alone: it says nothing of
-- which chat was opened. Additive: rows from before, and reports of an older page, have none, and
-- a server from before it inserts without one.
ALTER TABLE bot_chat_openings ADD COLUMN report_id uuid;
CREATE UNIQUE INDEX bot_chat_openings_report ON bot_chat_openings (account_id, report_id);

COMMENT ON COLUMN bot_chat_openings.report_id IS 'random id of the browser''s report, the same when it is sent again, so that is stored once; it says nothing of the chat; NULL for older reports';
