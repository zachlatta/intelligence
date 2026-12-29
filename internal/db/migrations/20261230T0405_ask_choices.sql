-- The answers an agent offers with a question (`intelligence workflow ask --choice`), kept on the ask
-- event itself, so an answer bound to that event is bound to its choices too. The owner's card and
-- Needs you draw a button for each, and the server sends the text kept here, never one from the page.
--
-- It only adds: a server from before it writes no choices, and an ask without any has NULL.

ALTER TABLE workflow_run_events ADD COLUMN choices jsonb;
COMMENT ON COLUMN workflow_run_events.choices IS 'Of an ask: the answers the agent offered as data, in order, as [{"key", "text"}] (2 to 6; the text is what a tap on its button replies); NULL when it offered none, and for every other event';
