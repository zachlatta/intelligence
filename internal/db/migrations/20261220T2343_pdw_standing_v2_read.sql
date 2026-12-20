-- Standing read-only PDW for V2 workflows (README "Secret broker", Standing read-only PDW): the
-- account's owner chooses, from PDW settings in a signed-in browser session, that every V2
-- workflow's runs, the account's current and future workflows alike, read PDW through the
-- gateway's /pdw/ proxy with no further approval. It is one secret_grants row of the account's pdw
-- catalog entry with principal_kind 'v2_workflows' (principal 'all'), access read and approval none,
-- and it covers only:
--
-- - V2 runs (workflow_runs.runtime 'container') created at or after it was granted: a run that was
--   queued, waiting or running before it gets nothing from it, so pending and started runs keep the
--   approval they were asked for;
-- - runs no workflow, repository or account-wide grant decides for: every such grant is more
--   specific and keeps deciding, so a stricter grant stays effective;
-- - runs whose own per_run approval of PDW was never asked (an approval already asked of a run,
--   denied or pending, still decides for it);
-- - read: the broker forces read access, and PDW's write tools stay refused.
--
-- The owner may move selected read-only workflow grants to it in the same decision: such a grant
-- is superseded (superseded_at, superseded_by, superseded_for) and from then on decides only for
-- the runs created before superseded_at; runs created after follow the standing grant. Revoking the
-- standing grant revokes it at once (the next PDW request of every run it covered is refused) and
-- restores the grants it superseded, as they were.
--
-- A moved grant that is read-only keeps capping its workflow's later runs at read, whichever grant
-- then decides for them (a repository's, for a run in another repository or of a later version),
-- and a grant cannot be moved at all while a live repository grant allows writes.
--
-- A broker that predates this ignores both: it never matches principal_kind 'v2_workflows' and
-- reads a superseded grant as live, so every run keeps the per-run approval it had (fail closed)
-- until the broker that knows them is deployed. secret_policy_events records who changed it, when
-- and its scope.

ALTER TABLE secret_grants DROP CONSTRAINT secret_grants_principal_kind_check;
ALTER TABLE secret_grants ADD CONSTRAINT secret_grants_principal_kind_check
    CHECK (principal_kind IN ('workflow', 'repo', 'account_default', 'v2_workflows'));

ALTER TABLE secret_grants
    ADD COLUMN superseded_at  timestamptz,
    ADD COLUMN superseded_by  text NOT NULL DEFAULT '',
    ADD COLUMN superseded_for uuid REFERENCES secret_grants (id) ON DELETE CASCADE,
    ADD CONSTRAINT secret_grants_superseded
        CHECK ((superseded_at IS NULL) = (superseded_by = '') AND (superseded_at IS NULL) = (superseded_for IS NULL)),
    ADD CONSTRAINT secret_grants_superseded_workflow CHECK (superseded_at IS NULL OR principal_kind = 'workflow'),
    ADD CONSTRAINT secret_grants_v2_workflows_read CHECK (principal_kind <> 'v2_workflows'
        OR (principal = 'all' AND access = 'read' AND approval = 'none' AND (delivery IS NULL OR delivery = 'proxy')));

COMMENT ON COLUMN secret_grants.principal_kind IS
    'workflow, repo, account_default, or v2_workflows: standing read-only PDW for every V2 run of the account created at or after granted_at, below every other grant (PDW settings)';
COMMENT ON COLUMN secret_grants.superseded_at IS
    'Set when the owner moved this workflow grant to standing read-only PDW (superseded_for): it decides only for runs created before this time';

-- The broker tells a V2 run from a V1 one, and a run that started before the standing grant.
GRANT SELECT (created_at, runtime) ON workflow_runs TO intelligence_secret_broker;

-- Who changed the account's PDW policy, when and its scope. Written by the server's signed-in
-- browser routes only; the broker cannot write it.
CREATE TABLE secret_policy_events (
    id         bigserial PRIMARY KEY,
    account_id bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    at         timestamptz NOT NULL DEFAULT now(),
    actor      text NOT NULL CHECK (actor <> ''),
    action     text NOT NULL CHECK (action IN ('standing_read_enabled', 'standing_read_revoked', 'grant_superseded', 'grant_restored')),
    grant_id   uuid NOT NULL,
    scope      text NOT NULL CHECK (length(scope) <= 300),
    detail     jsonb NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(detail) = 'object')
);

CREATE INDEX secret_policy_events_account ON secret_policy_events (account_id, at DESC);

COMMENT ON TABLE secret_policy_events IS
    'Changes to the account''s PDW policy from PDW settings: standing read enabled or revoked, a workflow grant superseded by it or restored; who (actor), when (at) and scope';

ALTER TABLE secret_policy_events ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON secret_policy_events FOR SELECT USING (account_id = (SELECT current_account_id()));

-- What the running secret broker enforces, as it reports it: each broker that knows standing read
-- writes, for every account with a pdw catalog entry, its version, its capabilities and when it
-- was last seen (at most every minute, from its sweep). A broker that predates it writes nothing,
-- so PDW settings never shows standing read as enforced on its word alone.
CREATE TABLE secret_broker_status (
    account_id   bigint PRIMARY KEY REFERENCES accounts(id) ON DELETE CASCADE,
    version      text NOT NULL DEFAULT '' CHECK (length(version) <= 200),
    capabilities text[] NOT NULL DEFAULT '{}',
    started_at   timestamptz NOT NULL,
    seen_at      timestamptz NOT NULL
);

COMMENT ON TABLE secret_broker_status IS
    'The secret broker that last served the account: its version, capabilities (standing_v2_read: it enforces standing read-only PDW) and when it was last seen; a broker that predates this table writes nothing';

ALTER TABLE secret_broker_status ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON secret_broker_status FOR SELECT USING (account_id = (SELECT current_account_id()));
GRANT SELECT, INSERT, UPDATE ON secret_broker_status TO intelligence_secret_broker;
CREATE POLICY secret_broker_reads ON secret_broker_status FOR SELECT TO intelligence_secret_broker USING (true);
CREATE POLICY secret_broker_reports ON secret_broker_status FOR INSERT TO intelligence_secret_broker WITH CHECK (true);
CREATE POLICY secret_broker_rereports ON secret_broker_status FOR UPDATE TO intelligence_secret_broker USING (true) WITH CHECK (true);

-- PDW settings reads this: one row per account with a pdw catalog entry.
CREATE VIEW pdw_standing_read WITH (security_invoker = true) AS
SELECT c.account_id,
       c.id AS catalog_id,
       c.name AS catalog_name,
       ca.approval AS catalog_approval,
       CASE WHEN s.id IS NULL THEN 'off' ELSE 'on' END AS state,
       s.id AS grant_id,
       s.granted_by,
       s.granted_at,
       CASE
           WHEN ca.approval = 'per_use' THEN 'catalog_per_use'
           WHEN coalesce(acct.n, 0) > 0 THEN 'account_grant'
           ELSE ''
       END AS blocked_reason,
       coalesce(acct.grants, '[]'::jsonb) AS account_grants,
       coalesce(ex.grants, '[]'::jsonb) AS exceptions,
       coalesce(sup.grants, '[]'::jsonb) AS superseded,
       tok.token AS review_token,
       (iss.updated_at IS NOT NULL) AS issuer_sealed,
       iss.updated_at AS issuer_sealed_at,
       kids.last_at AS last_child_minted_at,
       coalesce(kids.n, 0) AS children_since_issuer,
       coalesce(reach.unasserted, '[]'::jsonb) AS unasserted_workflows,
       bs.version AS broker_version,
       bs.capabilities AS broker_capabilities,
       bs.seen_at AS broker_seen_at,
       coalesce('standing_v2_read' = ANY (bs.capabilities) AND bs.seen_at > now() - interval '5 minutes', false) AS broker_enforces_standing,
       coalesce(wr.n, 0) AS repo_write_grants
FROM secret_catalog c
LEFT JOIN secret_broker_roots iss ON iss.account_id = c.account_id AND iss.name = 'pdw_issuer'
LEFT JOIN secret_broker_status bs ON bs.account_id = c.account_id
-- Only the current issuer's children: one sealed before it (a replaced issuer) is not its reach.
LEFT JOIN LATERAL (
    SELECT count(*) AS n, max(dc.minted_at) AS last_at FROM derived_credentials dc
    WHERE dc.account_id = c.account_id AND dc.kind = 'pdw_token' AND dc.minted_at >= iss.updated_at
) kids ON true
LEFT JOIN LATERAL (
    -- Workflows the current issuer minted a child for without asserting the workflow (PDW does
    -- not let it): their runs read as plain agent tokens. Others are known only when they ask.
    SELECT jsonb_agg(DISTINCT coalesce(w.name, r.workflow_id::text)) AS unasserted
    FROM secret_events e
    JOIN workflow_runs r ON r.id = e.run_id
    LEFT JOIN workflows w ON w.id = r.workflow_id
    WHERE e.account_id = c.account_id AND e.kind = 'mint' AND e.secret_name = c.name AND e.at >= iss.updated_at
      AND e.detail LIKE '%no principal (the issuer may not assert%'
) reach ON true
LEFT JOIN LATERAL (
    SELECT count(*) AS n FROM secret_grants sg
    WHERE sg.catalog_id = c.id AND sg.principal_kind = 'repo' AND sg.revoked_at IS NULL
      AND coalesce(sg.access, 'write') <> 'read' AND (sg.expires_at IS NULL OR sg.expires_at > now())
) wr ON true
CROSS JOIN LATERAL (
    SELECT coalesce(c.approval, CASE c.sensitivity WHEN 'low' THEN 'none' WHEN 'spend' THEN 'per_use' ELSE 'per_run' END) AS approval
) ca
LEFT JOIN LATERAL (
    SELECT sg.id, sg.granted_by, sg.granted_at FROM secret_grants sg
    WHERE sg.catalog_id = c.id AND sg.principal_kind = 'v2_workflows' AND sg.revoked_at IS NULL
      AND (sg.expires_at IS NULL OR sg.expires_at > now())
) s ON true
LEFT JOIN LATERAL (
    SELECT count(*) AS n,
           jsonb_agg(jsonb_build_object('id', sg.id, 'access', coalesce(sg.access, 'write'), 'approval', sg.approval,
               'expires_at', sg.expires_at, 'granted_by', sg.granted_by)) AS grants
    FROM secret_grants sg
    WHERE sg.catalog_id = c.id AND sg.principal_kind = 'account_default' AND sg.revoked_at IS NULL
      AND (sg.expires_at IS NULL OR sg.expires_at > now())
) acct ON true
LEFT JOIN LATERAL (
    -- Every live workflow or repository grant that still decides for its runs (none superseded):
    -- each stays effective. selectable: a read-only grant of a V2 workflow the owner may move to
    -- standing read in the same decision; reason: why another may not be.
    SELECT jsonb_agg(jsonb_build_object(
               'id', sg.id, 'principal_kind', sg.principal_kind, 'principal', sg.principal,
               'workflow_name', w.name, 'access', coalesce(sg.access, 'write'), 'approval', sg.approval,
               'effective_approval', CASE WHEN (CASE sg.approval WHEN 'none' THEN 0 WHEN 'per_run' THEN 1 WHEN 'per_use' THEN 2 END)
                                              > (CASE ca.approval WHEN 'none' THEN 0 WHEN 'per_run' THEN 1 ELSE 2 END)
                                         THEN sg.approval ELSE ca.approval END,
               'delivery', sg.delivery, 'expires_at', sg.expires_at, 'granted_by', sg.granted_by, 'granted_at', sg.granted_at,
               'selectable', x.reason = '', 'reason', x.reason)
               ORDER BY sg.principal_kind DESC, w.name, sg.principal) AS grants
    FROM secret_grants sg
    LEFT JOIN workflows w ON sg.principal_kind = 'workflow' AND w.id::text = sg.principal AND w.account_id = sg.account_id AND w.deleted_at IS NULL
    LEFT JOIN workflow_versions v ON v.workflow_id = w.id AND v.version = w.version
    CROSS JOIN LATERAL (
        SELECT CASE
                   WHEN sg.principal_kind = 'repo' THEN 'a repository grant covers every run in that repository, V1 and V2: change it on its own'
                   WHEN w.id IS NULL THEN 'its workflow no longer exists'
                   WHEN coalesce(v.definition ->> 'runtime', '') NOT IN ('v2', 'container') THEN 'not a V2 workflow'
                   WHEN coalesce(sg.access, 'write') <> 'read' THEN 'it allows writes: revoke it on its own first'
                   WHEN sg.delivery IS NOT NULL AND sg.delivery <> 'proxy' THEN 'its delivery is not proxy'
                   WHEN sg.approval = 'per_use' THEN 'it asks for approval of every use'
                   WHEN EXISTS (SELECT 1 FROM secret_grants rw WHERE rw.catalog_id = c.id AND rw.principal_kind = 'repo'
                                  AND rw.revoked_at IS NULL AND coalesce(rw.access, 'write') <> 'read'
                                  AND (rw.expires_at IS NULL OR rw.expires_at > now()))
                       THEN 'a repository grant allows writes and could decide for its runs once moved: make it read-only or revoke it first'
                   ELSE ''
               END AS reason
    ) x
    WHERE sg.catalog_id = c.id AND sg.principal_kind IN ('workflow', 'repo') AND sg.revoked_at IS NULL
      AND sg.superseded_at IS NULL AND (sg.expires_at IS NULL OR sg.expires_at > now())
) ex ON true
LEFT JOIN LATERAL (
    -- The workflow grants moved to standing read: each decides only for runs created before
    -- superseded_at, and comes back as it was when standing read is revoked.
    SELECT jsonb_agg(jsonb_build_object(
               'id', sg.id, 'principal', sg.principal, 'workflow_name', w.name, 'access', coalesce(sg.access, 'write'),
               'approval', sg.approval, 'expires_at', sg.expires_at, 'superseded_at', sg.superseded_at,
               'superseded_by', sg.superseded_by)
               ORDER BY w.name, sg.principal) AS grants
    FROM secret_grants sg
    LEFT JOIN workflows w ON w.id::text = sg.principal AND w.account_id = sg.account_id
    WHERE sg.catalog_id = c.id AND sg.superseded_at IS NOT NULL AND sg.revoked_at IS NULL
) sup ON true
CROSS JOIN LATERAL (
    -- What the owner reviewed: the catalog's policy and every grant not revoked, with its terms.
    -- Enabling refuses a decision made on any other (stale).
    SELECT md5(coalesce(c.approval, '-') || '|' || c.sensitivity || '|' || coalesce(string_agg(concat_ws(',',
               sg.id::text, sg.principal_kind, sg.principal, coalesce(sg.access, '-'), coalesce(sg.approval, '-'),
               coalesce(sg.delivery, '-'), coalesce(extract(epoch FROM sg.expires_at)::text, '-'),
               coalesce(extract(epoch FROM sg.superseded_at)::text, '-')), ';' ORDER BY sg.id), '')) AS token
    FROM secret_grants sg
    WHERE sg.catalog_id = c.id AND sg.revoked_at IS NULL
) tok
WHERE c.engine = 'pdw';

COMMENT ON VIEW pdw_standing_read IS
    'Standing read-only PDW for the account''s V2 workflows (PDW settings): state (on or off) and who granted it when; catalog_approval (the account''s PDW policy, unchanged); blocked_reason (account_grant: an account-wide PDW grant already decides for every run; catalog_per_use); exceptions (live workflow and repository grants that keep deciding for their runs, with selectable and reason); superseded (workflow grants moved to it); review_token (what an enable decision must name); issuer_sealed and last_child_minted_at';

-- workflow_pdw_access counts the standing grant (covered_by standing, below every other grant, for
-- runs that start now) and a superseded workflow grant as not deciding for runs that start now.
CREATE OR REPLACE VIEW workflow_pdw_access WITH (security_invoker = true) AS
SELECT w.id AS workflow_id,
       w.account_id,
       w.name AS workflow_name,
       d.v2,
       d.declared AS declared_access,
       rp.clone AS fixed_repo,
       coalesce(c.name, '') AS catalog_name,
       c.approval AS catalog_approval,
       c.delivery_default AS catalog_delivery,
       g.id AS grant_id,
       CASE WHEN g.id IS NOT NULL THEN coalesce(g.access, 'write') END AS grant_access,
       g.approval AS grant_approval,
       g.delivery AS grant_delivery,
       g.expires_at AS grant_expires_at,
       g.granted_by AS grant_granted_by,
       g.granted_at AS grant_granted_at,
       CASE
           WHEN NOT d.v2 THEN 'not_v2'
           WHEN c.id IS NULL THEN 'setup_needed'
           WHEN g.id IS NULL THEN 'none'
           WHEN g.live THEN 'granted'
           ELSE 'expired'
       END AS state,
       CASE
           WHEN gov.kind IS NOT NULL THEN gov.kind
           WHEN rp.names IS NULL AND b.repo_grants > 0 THEN 'repo'
           ELSE 'none'
       END AS covered_by,
       coalesce(b.grants, '[]'::jsonb) AS broader_grants,
       e.runs_get_pdw,
       (gov.n > 1 AND (gov.access IS NULL OR gov.approval IS NULL OR gov.delivery IS NULL)) AS coverage_ambiguous,
       CASE
           WHEN NOT e.runs_get_pdw THEN 'none'
           WHEN d.declared = 'read' THEN 'read'
           WHEN g.superseded_at IS NOT NULL AND g.access = 'read' THEN 'read' -- a moved grant keeps its read cap
           ELSE gov.access -- NULL: the matching grants differ (coverage_ambiguous)
       END AS effective_access,
       CASE
           WHEN c.id IS NULL THEN NULL
           WHEN gov.n = 0 THEN c.approval
           ELSE gov.approval -- NULL: the matching grants differ (coverage_ambiguous)
       END AS effective_approval,
       CASE WHEN e.runs_get_pdw THEN gov.delivery END AS effective_delivery,
       coalesce(p.pending, 0) AS pending_approvals,
       d.by_default AS declared_by_default,
       g.superseded_at AS grant_superseded_at,
       (st.id IS NOT NULL) AS standing_read
FROM workflows w
JOIN workflow_versions v ON v.workflow_id = w.id AND v.version = w.version
CROSS JOIN LATERAL (
    SELECT x.v2,
           -- What its runs ask for (workflow.Definition.EffectivePDW): read when it names no pdw.
           CASE WHEN NOT x.v2 OR x.pdw = 'none' THEN ''
                WHEN x.pdw = '' THEN 'read'
                ELSE x.pdw END AS declared,
           (x.v2 AND x.pdw = '') AS by_default,
           CASE WHEN v.definition -> 'project' ->> 'mode' = 'fixed'
                THEN nullif(btrim(coalesce(v.definition -> 'project' ->> 'directory', '')), '') END AS dir
    FROM (SELECT coalesce(v.definition ->> 'runtime', '') IN ('v2', 'container') AS v2,
                 coalesce(v.definition ->> 'pdw', '') AS pdw) x
) d
-- The fixed project's names, as workflow.v2RepoURL and canonicalRepo make them.
CROSS JOIN LATERAL (
    SELECT regexp_match(d.dir, '^(?:https://github\.com/|github\.com/|git@github\.com:|ssh://git@github\.com/)([A-Za-z0-9][A-Za-z0-9-]*)/([A-Za-z0-9._-]+?)(?:\.git)?/*$', 'i') AS m
) gh
CROSS JOIN LATERAL (
    SELECT x.clone,
           CASE WHEN x.clone IS NULL THEN NULL
                WHEN gh.m IS NOT NULL THEN ARRAY[x.clone, gh.m[2], lower('github.com/' || gh.m[1] || '/' || gh.m[2])]
                ELSE ARRAY[x.clone, regexp_replace(x.clone, '^.*/', '')] END AS names
    FROM (SELECT CASE WHEN d.dir IS NULL THEN NULL
                      WHEN gh.m IS NOT NULL THEN 'https://github.com/' || gh.m[1] || '/' || gh.m[2]
                      ELSE regexp_replace(regexp_replace(d.dir, '/+$', ''), '\.git$', '') END AS clone) x
) rp
LEFT JOIN LATERAL (
    -- The catalog's approval, or its sensitivity's default (low none, high per_run, spend per_use).
    SELECT sc.id, sc.name, sc.delivery_default, x.approval,
           CASE x.approval WHEN 'none' THEN 0 WHEN 'per_run' THEN 1 ELSE 2 END AS rank
    FROM secret_catalog sc
    CROSS JOIN LATERAL (
        SELECT coalesce(sc.approval, CASE sc.sensitivity WHEN 'low' THEN 'none' WHEN 'spend' THEN 'per_use' ELSE 'per_run' END) AS approval
    ) x
    WHERE sc.account_id = w.account_id AND sc.engine = 'pdw'
) c ON true
LEFT JOIN LATERAL (
    SELECT sg.*, (sg.expires_at IS NULL OR sg.expires_at > now()) AS live
    FROM secret_grants sg
    WHERE sg.catalog_id = c.id AND sg.principal_kind = 'workflow' AND sg.principal = w.id::text AND sg.revoked_at IS NULL
) g ON true
LEFT JOIN LATERAL (
    SELECT sg.id, sg.delivery FROM secret_grants sg
    WHERE sg.catalog_id = c.id AND sg.principal_kind = 'v2_workflows' AND sg.revoked_at IS NULL
      AND (sg.expires_at IS NULL OR sg.expires_at > now())
) st ON true
LEFT JOIN LATERAL (
    -- The live broader grants that reach the workflow's runs: the account's, and its fixed
    -- project's repository's (with no fixed project, every repository grant may).
    SELECT jsonb_agg(jsonb_build_object(
               'id', sg.id, 'principal_kind', sg.principal_kind, 'principal', sg.principal,
               'access', coalesce(sg.access, 'write'), 'approval', sg.approval, 'delivery', sg.delivery,
               'expires_at', sg.expires_at)
               ORDER BY sg.principal_kind DESC, sg.principal) AS grants,
           count(*) FILTER (WHERE sg.principal_kind = 'repo') AS repo_grants
    FROM secret_grants sg
    WHERE sg.catalog_id = c.id AND sg.principal_kind IN ('account_default', 'repo') AND sg.revoked_at IS NULL
      AND (sg.expires_at IS NULL OR sg.expires_at > now())
      AND (sg.principal_kind = 'account_default' OR rp.names IS NULL OR sg.principal = ANY (rp.names))
) b ON true
LEFT JOIN LATERAL (
    -- The grants that decide for a run of the workflow that starts now, as the broker picks them:
    -- its own while live and not superseded, else its fixed project's repository's, else the
    -- account's, else standing read (V2 only: read, no further approval unless the catalog asks
    -- for every use). Each is what a run would get under it (access, approval never below the
    -- catalog's but for standing read, delivery). Only repository grants can tie: several names of
    -- one repository may each have a grant, and the broker takes whichever it reads first, so
    -- where they differ in a term that term is NULL here and coverage_ambiguous says so.
    SELECT min(t.kind) AS kind, count(*) AS n,
           CASE WHEN count(DISTINCT t.access) = 1 THEN min(t.access) END AS access,
           CASE WHEN count(DISTINCT t.approval) = 1 THEN min(t.approval) END AS approval,
           CASE WHEN count(DISTINCT t.delivery) = 1 THEN min(t.delivery) END AS delivery
    FROM (
        SELECT o.kind, o.pri, max(o.pri) OVER () AS top, coalesce(o.access, 'write') AS access,
               CASE WHEN o.kind = 'standing' THEN CASE WHEN c.approval = 'per_use' THEN 'per_use' ELSE 'none' END
                    WHEN (CASE o.approval WHEN 'none' THEN 0 WHEN 'per_run' THEN 1 WHEN 'per_use' THEN 2 END) > c.rank
                    THEN o.approval ELSE c.approval END AS approval,
               coalesce(o.delivery, c.delivery_default) AS delivery
        FROM (
            SELECT 'workflow' AS kind, 3 AS pri, g.access, g.approval, g.delivery WHERE g.live AND g.superseded_at IS NULL
            UNION ALL
            SELECT 'repo', 2, sg.access, sg.approval, sg.delivery FROM secret_grants sg
            WHERE rp.names IS NOT NULL AND sg.catalog_id = c.id AND sg.principal_kind = 'repo' AND sg.revoked_at IS NULL
              AND (sg.expires_at IS NULL OR sg.expires_at > now()) AND sg.principal = ANY (rp.names)
            UNION ALL
            SELECT 'account', 1, sg.access, sg.approval, sg.delivery FROM secret_grants sg
            WHERE sg.catalog_id = c.id AND sg.principal_kind = 'account_default' AND sg.revoked_at IS NULL
              AND (sg.expires_at IS NULL OR sg.expires_at > now())
            UNION ALL
            SELECT 'standing', 0, 'read', 'none', st.delivery WHERE st.id IS NOT NULL AND d.v2
        ) o
    ) t
    WHERE t.pri = t.top
) gov ON true
CROSS JOIN LATERAL (
    SELECT (d.v2 AND d.declared IN ('read', 'write') AND c.id IS NOT NULL AND gov.kind IS NOT NULL) AS runs_get_pdw
) e
LEFT JOIN LATERAL (
    SELECT count(*) AS pending
    FROM secret_approval_status sa
    WHERE sa.catalog_id = c.id AND sa.actionable AND sa.workflow_id = w.id
) p ON true
WHERE w.deleted_at IS NULL;

COMMENT ON VIEW workflow_pdw_access IS
    'Each workflow''s PDW access through the secret broker (V2): state (not_v2, setup_needed = no PDW catalog entry yet, none, granted, expired), declared_access (what its runs ask for: read by default for a V2 workflow that names no pdw, declared_by_default; empty when it opts out with pdw none, or for a V1 workflow), its own grant (access, approval, delivery, expiry, who granted it, grant_superseded_at when it was moved to standing read and decides only for runs created before), fixed_repo, broader_grants (live account-wide grants and grants of its fixed project''s repository, or of any repository without one; never changed by the workflow''s), covered_by (the grant that decides for a run that starts now as the broker picks it: workflow, then repo, then account, then standing for standing read-only PDW; none), runs_get_pdw, coverage_ambiguous, effective_access, effective_approval (per_run: a run starts, but its PDW requests are refused until the owner approves PDW for it), effective_delivery, each NULL where the deciding grants differ, pending_approvals (the approvals its runs wait on that the owner can still decide) and standing_read (the account has standing read-only PDW for V2 workflows on)';
