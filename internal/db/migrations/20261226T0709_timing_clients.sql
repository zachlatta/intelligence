-- A previous server still inserts without a client. Leave its reports and
-- existing rows unclassified, so they do not skew either client's timings.
ALTER TABLE bot_chat_openings ADD COLUMN client text CHECK (client IN ('app', 'browser'));
ALTER TABLE page_loads ADD COLUMN client text CHECK (client IN ('app', 'browser'));

COMMENT ON COLUMN bot_chat_openings.client IS 'app for the Android app, browser for other browsers, NULL for older reports';
COMMENT ON COLUMN page_loads.client IS 'app for the Android app, browser for other browsers, NULL for older reports';

CREATE OR REPLACE VIEW bot_chat_opening_times WITH (security_invoker = true) AS
SELECT account_id, opened, source, count(*) AS openings,
    count(*) FILTER (WHERE shown_ms IS NULL) AS never_shown,
    percentile_cont(0.5) WITHIN GROUP (ORDER BY coalesce(shown_ms, ended_ms)) AS shown_p50_ms,
    percentile_cont(0.95) WITHIN GROUP (ORDER BY coalesce(shown_ms, ended_ms)) AS shown_p95_ms,
    count(*) FILTER (WHERE ready_ms IS NULL) AS never_ready,
    percentile_cont(0.5) WITHIN GROUP (ORDER BY coalesce(ready_ms, ended_ms)) AS ready_p50_ms,
    percentile_cont(0.95) WITHIN GROUP (ORDER BY coalesce(ready_ms, ended_ms)) AS ready_p95_ms,
    client
FROM bot_chat_openings
GROUP BY account_id, opened, source, client;

COMMENT ON VIEW bot_chat_opening_times IS 'bot chat openings over 30 days by client, opening and source, with median and p95 times until messages showed and the live chat was ready';
