ALTER TABLE public.notification_events
    ADD COLUMN card_kind text CHECK (card_kind IN
        ('goal','decision','proposal','permission','run','failed','topic')),
    ADD COLUMN card_id uuid,
    ADD COLUMN card_revision bigint CHECK (card_revision >= 0),
    ADD COLUMN card_post_id uuid,
    ADD COLUMN card_closed_at timestamptz,
    ADD CONSTRAINT notification_card_identity CHECK (
        (card_kind IS NULL) = (card_id IS NULL) AND
        (card_kind IS NULL) = (card_revision IS NULL)
    );
CREATE INDEX notification_events_open_card
    ON public.notification_events (account_id, card_kind, card_id, card_revision)
    WHERE card_id IS NOT NULL AND card_closed_at IS NULL;
ALTER TABLE public.signoff_digests ADD COLUMN closed_at timestamptz;
ALTER TABLE public.push_subscriptions ADD COLUMN supports_card_close boolean;
ALTER TABLE public.bot_owner_posts ADD COLUMN withdraw_reason text
    CHECK (btrim(withdraw_reason) <> '' AND octet_length(withdraw_reason) <= 500);

COMMENT ON COLUMN public.notification_events.card_kind IS 'Kind of owner question behind this notice. NULL for ordinary notices.';
COMMENT ON COLUMN public.notification_events.card_id IS 'Source of the question, scoped to the account and kind.';
COMMENT ON COLUMN public.notification_events.card_revision IS 'Proposal revision or event at the ask. Zero for a single-use id.';
COMMENT ON COLUMN public.notification_events.card_post_id IS 'Exact decision post that sent the notice, if any.';
COMMENT ON COLUMN public.notification_events.card_closed_at IS 'When the question stopped waiting, independent of chat reads.';
COMMENT ON COLUMN public.signoff_digests.closed_at IS 'When none of the original sign-off asks still waited.';
COMMENT ON COLUMN public.push_subscriptions.supports_card_close IS 'The active service worker confirmed it handles card close packets.';
COMMENT ON COLUMN public.bot_owner_posts.withdraw_reason IS 'Optional reason the bot gave for taking back a post.';
