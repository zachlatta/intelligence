-- The owner can end a burst devbox: its reconciler then moves the runs on it to the account's own hosts, as at
-- a cap, and wipes and returns it with delete_reason 'manual'. The server before this one leaves a box so asked
-- to its idle and hard limits.
ALTER TABLE devbox_instances ADD COLUMN end_requested_at timestamptz;

COMMENT ON COLUMN devbox_instances.end_requested_at IS 'When the owner asked to end the box: its runs move off it, then it is wiped and deleted (delete_reason manual); NULL when nobody asked';
