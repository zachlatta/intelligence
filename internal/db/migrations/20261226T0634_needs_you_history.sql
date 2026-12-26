CREATE TABLE public.needs_you_history (
    account_id bigint NOT NULL REFERENCES public.accounts(id) ON DELETE CASCADE,
    kind text NOT NULL CHECK (kind IN ('goal','decision','proposal','permission','run','failed','topic')),
    id uuid NOT NULL,
    revision bigint NOT NULL CHECK (revision >= 0),
    member_ids uuid[] NOT NULL DEFAULT '{}',
    shown_at timestamptz NOT NULL,
    phone_told boolean NOT NULL DEFAULT false,
    closed_at timestamptz,
    closed_by text CHECK (closed_by IN ('owner','bot','state')),
    close_reason text CHECK (close_reason IN
        ('decided','answered','dismissed','retried','withdrawn','replaced','expired',
         'stale','ended','canceled','revised','archived','superseded')),
    PRIMARY KEY (account_id, kind, id, revision),
    CHECK ((closed_at IS NULL) = (closed_by IS NULL)),
    CHECK ((closed_at IS NULL) = (close_reason IS NULL)),
    CHECK (closed_at >= shown_at)
);
ALTER TABLE public.needs_you_history ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON public.needs_you_history FOR SELECT
    USING (account_id = (SELECT current_account_id()));
CREATE INDEX needs_you_history_open ON public.needs_you_history (account_id, kind, id)
    WHERE closed_at IS NULL;
CREATE INDEX needs_you_history_closed ON public.needs_you_history (account_id, closed_at)
    WHERE closed_at IS NOT NULL;
CREATE VIEW public.needs_you_weekly WITH (security_invoker = true) AS
SELECT account_id, date_trunc('week', closed_at AT TIME ZONE 'UTC')::date AS week_start,
       count(*) FILTER (WHERE closed_by IN ('bot','state')) AS closed_without_owner
FROM public.needs_you_history
WHERE closed_at IS NOT NULL
GROUP BY 1, 2;
COMMENT ON TABLE public.needs_you_history IS 'First visible presentation or issued phone notice and final outcome of a card. No message content.';
COMMENT ON COLUMN public.needs_you_history.account_id IS 'Account that received the card.';
COMMENT ON COLUMN public.needs_you_history.kind IS 'Source kind in needs_you.';
COMMENT ON COLUMN public.needs_you_history.id IS 'Original card or group lead.';
COMMENT ON COLUMN public.needs_you_history.revision IS 'Proposal revision, run ask or goal question event ID, otherwise zero.';
COMMENT ON COLUMN public.needs_you_history.member_ids IS 'Source IDs seen together on this card, including previous leads.';
COMMENT ON COLUMN public.needs_you_history.shown_at IS 'Earliest presentation or phone issue time.';
COMMENT ON COLUMN public.needs_you_history.phone_told IS 'A phone notice was issued. Delivery is not assumed.';
COMMENT ON COLUMN public.needs_you_history.closed_at IS 'Source closure time, no earlier than presentation.';
COMMENT ON COLUMN public.needs_you_history.closed_by IS 'Owner, delegated actor or automatic state change.';
COMMENT ON COLUMN public.needs_you_history.close_reason IS 'Outcome code. Withdrawal explanations stay at source.';
COMMENT ON VIEW public.needs_you_weekly IS 'Cards closed without owner action by Monday UTC week of closure.';
