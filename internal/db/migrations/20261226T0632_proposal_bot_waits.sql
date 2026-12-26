CREATE TABLE public.workflow_proposal_routes (
    account_id bigint NOT NULL REFERENCES public.accounts(id) ON DELETE CASCADE,
    proposal_id uuid NOT NULL REFERENCES public.workflow_proposals(id) ON DELETE CASCADE,
    revision integer NOT NULL CHECK (revision > 0),
    first_filed_at timestamptz NOT NULL,
    owner_need text NOT NULL DEFAULT '' CHECK (owner_need IN
        ('','money','access','message','destructive','security','other')),
    bot_id uuid REFERENCES public.bots(id) ON DELETE SET NULL,
    session_id uuid REFERENCES public.agent_approval_tokens(id) ON DELETE SET NULL,
    woken_at timestamptz,
    wake_message_id bigint,
    released_at timestamptz,
    pass_reason text CHECK (btrim(pass_reason) <> '' AND octet_length(pass_reason) <= 500),
    PRIMARY KEY (proposal_id, revision),
    CHECK (pass_reason IS NULL OR released_at IS NOT NULL),
    CHECK ((woken_at IS NULL) = (wake_message_id IS NULL))
);
COMMENT ON TABLE public.workflow_proposal_routes IS
    'Review assignment at filing, one per run proposal revision.';
COMMENT ON COLUMN public.workflow_proposal_routes.first_filed_at IS
    'Original filing time across edits and replacements. Starts the two-hour wait.';
COMMENT ON COLUMN public.workflow_proposal_routes.owner_need IS
    'Owner-only category supplied by the filer, inherited by later revisions.';
COMMENT ON COLUMN public.workflow_proposal_routes.session_id IS
    'Live approval session selected for this revision.';
COMMENT ON COLUMN public.workflow_proposal_routes.wake_message_id IS
    'Message for the single decision wake, if issued.';
COMMENT ON COLUMN public.workflow_proposal_routes.released_at IS
    'Time the assignment was handed back to the owner.';
COMMENT ON COLUMN public.workflow_proposal_routes.pass_reason IS
    'Reason given to the owner when the assigned bot passes.';
ALTER TABLE public.workflow_proposal_routes ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON public.workflow_proposal_routes FOR SELECT
    USING (account_id = (SELECT current_account_id()));
CREATE INDEX workflow_proposal_routes_waiting
    ON public.workflow_proposal_routes (account_id, first_filed_at)
    WHERE bot_id IS NOT NULL AND released_at IS NULL;
CREATE VIEW public.workflow_proposal_bot_waits WITH (security_invoker = true) AS
SELECT d.account_id, d.proposal_id, d.revision, d.bot_id,
       d.first_filed_at + interval '2 hours' AS due_at
FROM public.workflow_proposal_routes d
JOIN public.bots b ON b.id = d.bot_id AND b.account_id = d.account_id
JOIN public.agent_approval_token_status t ON t.id = d.session_id
    AND t.account_id = d.account_id AND t.bot_id = d.bot_id
JOIN public.workflow_proposals p ON p.id = d.proposal_id
    AND p.account_id = d.account_id AND p.revision = d.revision
WHERE p.operation = 'run' AND p.status = 'pending' AND p.expires_at > now()
  AND p.secret_slots = '[]'::jsonb
  AND NOT EXISTS (
      SELECT 1 FROM public.hosts h
      WHERE h.name = coalesce(nullif(p.host, ''), p.before_state->'definition'->>'host')
        AND h.ephemeral
  )
  AND d.released_at IS NULL AND d.owner_need = ''
  AND b.status = 'active' AND b.deleted_at IS NULL AND t.active
  AND now() < d.first_filed_at + interval '2 hours';
ALTER VIEW public.needs_you RENAME TO needs_you_candidates;
CREATE VIEW public.needs_you WITH (security_invoker = true) AS
SELECT n.* FROM public.needs_you_candidates n
WHERE NOT EXISTS (
    SELECT 1 FROM public.workflow_proposal_bot_waits w
    WHERE n.kind = 'proposal' AND w.account_id = n.account_id
      AND w.proposal_id = n.id AND w.revision = n.revision
);
