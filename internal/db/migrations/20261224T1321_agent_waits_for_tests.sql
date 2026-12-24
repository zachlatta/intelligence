-- Whether a command of the agent was waiting for the host's full-suite lock at the minute's last
-- walk, read by the host from the line itself (internal/testcapacity), not from what the agent
-- says. A run in that line keeps no room for a peak of its own: one suite runs at a time
-- (internal/workflow/queue.go). Hosts that do not send it leave it false.
ALTER TABLE agent_minutes ADD COLUMN waits_for_tests boolean NOT NULL DEFAULT false;
