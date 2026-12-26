-- What a slow page load waited for (internal/timing; README, http_requests and page_loads).
--
-- Every column is nullable and has no default or check: adding them rewrites and scans nothing,
-- and a server from before this migration goes on writing both tables. Both tables keep their
-- row-level security policies, which cover the new columns.

ALTER TABLE http_requests ADD COLUMN response_id text;
COMMENT ON COLUMN http_requests.response_id IS 'random id a page''s response carried; joins page_loads.response_id. NULL for anything but a page';

ALTER TABLE page_loads
    ADD COLUMN response_id  text,
    ADD COLUMN protocol     text,
    ADD COLUMN device       text,
    ADD COLUMN stream_bytes bigint,
    ADD COLUMN probes       jsonb,
    ADD COLUMN host_pings   jsonb;
COMMENT ON COLUMN page_loads.response_id IS 'id of the response the page came from: http_requests.response_id. NULL when this server did not send it to this browser, or no longer remembers it';
COMMENT ON COLUMN page_loads.protocol IS 'protocol of the browser''s connection, such as h2 or http/1.1';
COMMENT ON COLUMN page_loads.device IS 'browser and device, such as Chrome on Mac; never the raw user agent';
COMMENT ON COLUMN page_loads.stream_bytes IS 'bytes written to this browser''s live streams from the page''s request to its first byte';
COMMENT ON COLUMN page_loads.probes IS 'what the page before asked while this one loaded: [{sentMs, backMs, serverAtMs}], from this page''s start on the browser''s clock, and Unix ms on the server''s; backMs null: no answer came';
COMMENT ON COLUMN page_loads.host_pings IS 'round trip in ms of a ping to each connected host as the page''s handler ended; null: no answer by the report';
