-- A bot is woken when a run of its own used up its token cap: it can raise the cap, and nobody else is there to.
-- deploy: overlap (the check only allows one more word, and the old version writes none but its own)
ALTER TABLE bot_run_wakes DROP CONSTRAINT bot_run_wakes_kind_check;
ALTER TABLE bot_run_wakes ADD CONSTRAINT bot_run_wakes_kind_check CHECK (kind IN ('ask', 'stalled', 'ended', 'budget')) NOT VALID;
COMMENT ON COLUMN bot_run_wakes.event_id IS 'What it was of that kind: the ask or stalled event (workflow_run_events.id), the use of the whole cap (gateway_budget_events.id), or for an end the run''s finished_at in microseconds since 1970';
