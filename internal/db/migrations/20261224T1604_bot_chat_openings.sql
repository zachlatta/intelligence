-- How long each opening of a bot's chat took in the browser (internal/timing, POST
-- /api/bot-chat-openings): a page loaded at the chat, or a switch to it inside the app, which
-- page_loads does not see.
--
-- Fixed words and milliseconds only: which bot or thread it was, and anything of the chat, is
-- never sent. Rows older than 30 days are pruned (timing.Retention). Additive: a server from
-- before it neither reads nor writes any of this.

CREATE TABLE bot_chat_openings (
    id         bigint PRIMARY KEY GENERATED ALWAYS AS IDENTITY,
    at         timestamptz NOT NULL,
    account_id bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    opened     text NOT NULL CHECK (opened IN ('load', 'switch')),
    source     text NOT NULL CHECK (source IN ('memory', 'saved', 'stream')),
    outcome    text NOT NULL CHECK (outcome IN ('ready', 'left', 'hidden', 'failed')),
    shown_ms   double precision CHECK (shown_ms >= 0),
    ready_ms   double precision CHECK (ready_ms >= 0),
    ended_ms   double precision CHECK (ended_ms >= 0),
    -- the live chat got ready, or the opening ended before it did
    CHECK (CASE WHEN outcome = 'ready' THEN shown_ms IS NOT NULL AND ready_ms IS NOT NULL AND ended_ms IS NULL
                ELSE ready_ms IS NULL AND ended_ms IS NOT NULL END)
);
COMMENT ON TABLE bot_chat_openings IS 'how long each opening of a bot chat took in the browser, from the tap; kept 30 days';
COMMENT ON COLUMN bot_chat_openings.at IS 'when the browser''s report of it came';
COMMENT ON COLUMN bot_chat_openings.opened IS 'load: a page loaded at the chat, timed from the navigation''s start; switch: inside the app, timed from the tap, key press or back/forward event';
COMMENT ON COLUMN bot_chat_openings.source IS 'what the chat shows first: memory (seen this visit), saved (this device''s saved copy) or stream (nothing until the live stream has sent it)';
COMMENT ON COLUMN bot_chat_openings.outcome IS 'ready: the live chat got ready; before that, left: the reader went to another chat or page, or closed this one, hidden: the page was hidden, failed: the stream could not be reached three times in a row';
COMMENT ON COLUMN bot_chat_openings.shown_ms IS 'until messages, or an empty chat''s empty state, were painted; NULL: they never were';
COMMENT ON COLUMN bot_chat_openings.ready_ms IS 'until the live chat was painted; NULL: it never was';
COMMENT ON COLUMN bot_chat_openings.ended_ms IS 'the time waited when it ended before the live chat was ready; NULL: it did not';

CREATE INDEX bot_chat_openings_at ON bot_chat_openings (at);
CREATE INDEX bot_chat_openings_account_at ON bot_chat_openings (account_id, at);

ALTER TABLE bot_chat_openings ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON bot_chat_openings FOR SELECT
    USING (account_id = (SELECT current_account_id()));

-- One that ended early counts with the time waited, so slow ones do not vanish: its real time was longer.
CREATE VIEW bot_chat_opening_times WITH (security_invoker = true) AS
SELECT account_id, opened, source, count(*) AS openings,
    count(*) FILTER (WHERE shown_ms IS NULL) AS never_shown,
    percentile_cont(0.5) WITHIN GROUP (ORDER BY coalesce(shown_ms, ended_ms)) AS shown_p50_ms,
    percentile_cont(0.95) WITHIN GROUP (ORDER BY coalesce(shown_ms, ended_ms)) AS shown_p95_ms,
    count(*) FILTER (WHERE ready_ms IS NULL) AS never_ready,
    percentile_cont(0.5) WITHIN GROUP (ORDER BY coalesce(ready_ms, ended_ms)) AS ready_p50_ms,
    percentile_cont(0.95) WITHIN GROUP (ORDER BY coalesce(ready_ms, ended_ms)) AS ready_p95_ms
FROM bot_chat_openings
GROUP BY account_id, opened, source;

COMMENT ON VIEW bot_chat_opening_times IS 'bot_chat_openings of the last 30 days by how the chat was opened and what it showed first: how many, and the median and p95 until messages were on screen and until the live chat was ready';
