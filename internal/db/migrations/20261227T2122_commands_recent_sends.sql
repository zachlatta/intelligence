-- A report taken before a send finished cannot show the resulting turn, so the queue looks for
-- the newest one on each host. Alone in its migration: building it blocks writes to commands, and
-- must not also wait for a lock on workflow_runs that a writer of both holds.
CREATE INDEX commands_recent_sends ON commands(host, finished_at)
    WHERE kind IN ('send_message', 'continue_email') AND finished_at IS NOT NULL;
