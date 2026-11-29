-- Stop losing Grimm worker results (session c2ae77fe: a worker whose agent took 69 s to start was
-- marked gone 21 ms after worker_started, and its bus result wakeup was then dropped).

ALTER TABLE grimm_workers
    ADD COLUMN seen_at timestamptz,
    ADD COLUMN gone_at timestamptz;

COMMENT ON COLUMN grimm_workers.seen_at IS 'When its agent was last known alive (it started, or it posted on the bus); the gone check waits from the later of this and turn_at';
COMMENT ON COLUMN grimm_workers.gone_at IS 'When the supervisor marked it archived because its agent vanished from a connected host (not archived by the manager)';

ALTER TABLE grimm_wakeups
    ADD COLUMN kind text NOT NULL DEFAULT '';

COMMENT ON COLUMN grimm_wakeups.kind IS 'The bus kind for news from a bus post (chat, handoff, question, result, blocker); result, question and blocker are never dropped';
