-- An order that the provider refused, or whose listing was sold, is placed again by itself within its approval. This
-- says which failed boxes bought nothing and may be ordered again. The server before this one leaves it NULL.
ALTER TABLE devbox_instances ADD COLUMN not_sold_at timestamptz;

COMMENT ON COLUMN devbox_instances.not_sold_at IS 'When this failed box''s provider would not sell it a server (refused, or sold out), so nothing was ordered: for three hours after the approval of its proposal another box takes its place by itself. NULL for any other, and once one has';
