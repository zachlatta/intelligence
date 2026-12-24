-- Standing full PDW for V2 workflows (README "Secret broker", Standing PDW): the account's owner may
-- raise standing read-only PDW to full access, the same as a V1 run's agents have, from PDW settings
-- in a signed-in browser session. It is two columns of the one standing grant
-- (secret_grants.principal_kind 'v2_workflows'), whose access stays 'read': the grant means read, and
-- full_access_at adds full access for the runs created from then on whose workflow does not say read
-- or none. Clearing it returns them to read on their next request.
--
-- It is off until the owner confirms it: nothing here sets it, and the broker's role cannot. A
-- broker or server that predates it reads the same grant as read, so both keep running on this schema
-- and fail closed. Everything here adds or loosens.

ALTER TABLE secret_grants
    ADD COLUMN full_access_at timestamptz,
    ADD COLUMN full_access_by text NOT NULL DEFAULT '',
    ADD CONSTRAINT secret_grants_full_access
        CHECK ((full_access_at IS NULL) = (full_access_by = '') AND (full_access_at IS NULL OR principal_kind = 'v2_workflows'));

COMMENT ON COLUMN secret_grants.full_access_at IS
    'On the standing grant (principal_kind v2_workflows) only: the owner (full_access_by) raised it to full PDW access, the same as V1 runs, for V2 runs created from this time whose workflow does not name read or none; NULL: read only';

-- What the server admitted a run's container with, from the broker's answer. The broker gives standing
-- full access only to a run admitted with write, so one a server that predates full access admitted
-- (both columns unset) keeps read, as does one whose workflow names read.
ALTER TABLE secret_requests
    ADD COLUMN admitted_access text CHECK (admitted_access IN ('none', 'read', 'write')),
    ADD COLUMN admitted_awaiting boolean NOT NULL DEFAULT false;

COMMENT ON COLUMN secret_requests.admitted_access IS
    'PDW only: the access the run was last admitted with, as the secret broker answered (none: no grant, or denied), or will have once approved (admitted_awaiting); its orchestrator is told it, and standing full access needs it to be write; NULL: not recorded. The broker decides every request again';
COMMENT ON COLUMN secret_requests.admitted_awaiting IS
    'PDW only: when last admitted, the run was waiting for the owner''s approval of PDW for it, so it had no access yet (secret_approvals says what they decided)';

ALTER TABLE secret_policy_events DROP CONSTRAINT secret_policy_events_action_check;
ALTER TABLE secret_policy_events ADD CONSTRAINT secret_policy_events_action_check CHECK (action IN (
    'standing_read_enabled', 'standing_read_revoked', 'grant_superseded', 'grant_restored',
    'standing_full_enabled', 'standing_full_revoked'));

COMMENT ON TABLE secret_policy_events IS
    'Changes to the account''s PDW policy from PDW settings: standing read enabled or revoked, standing full access enabled or revoked, a workflow grant superseded by standing access or restored; who (actor), when (at) and scope';

COMMENT ON TABLE secret_broker_status IS
    'The secret broker that last served the account: its version, capabilities (standing_v2_read: it enforces standing read-only PDW; standing_v2_full: standing full access over it) and when it was last seen; a broker that predates this table writes nothing';

-- PDW settings reads this beside pdw_standing_read: one row per account with a pdw catalog entry.
CREATE VIEW pdw_standing_full WITH (security_invoker = true) AS
SELECT s.account_id,
       s.grant_id,
       CASE WHEN g.full_access_at IS NULL THEN 'off' ELSE 'on' END AS full_state,
       g.full_access_at,
       g.full_access_by,
       coalesce('standing_v2_full' = ANY (s.broker_capabilities) AND s.broker_seen_at > now() - interval '5 minutes', false) AS broker_enforces_full,
       -- What the owner reviewed: every grant and the policy (pdw_standing_read), and this setting.
       md5(s.review_token || '|' || coalesce(extract(epoch FROM g.full_access_at)::text, '-')) AS full_review_token,
       coalesce(own.names, '[]'::jsonb) AS read_workflows
FROM pdw_standing_read s
LEFT JOIN secret_grants g ON g.id = s.grant_id
LEFT JOIN LATERAL (
    SELECT jsonb_agg(w.name ORDER BY w.name) AS names
    FROM workflows w JOIN workflow_versions v ON v.workflow_id = w.id AND v.version = w.version
    WHERE w.account_id = s.account_id AND w.deleted_at IS NULL
      AND v.definition ->> 'runtime' IN ('v2', 'container') AND v.definition ->> 'pdw' = 'read'
) own ON true;

COMMENT ON VIEW pdw_standing_full IS
    'Standing full PDW access for the account''s V2 workflows (PDW settings): full_state (on or off), who turned it on (full_access_by) and when (full_access_at: it covers runs created from then on), broker_enforces_full (a secret broker that enforces it reported in the last 5 minutes; until one does, runs get read), full_review_token (what turning it on must name) and read_workflows (the V2 workflows that name read themselves and keep it)';

-- workflow_pdw_access counts standing full access in effective_access, only while a broker that
-- enforces it reports, and says it is saved (standing_full). Otherwise as it was.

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
           -- Where standing access decides, a workflow that names no pdw and one whose grant was
           -- moved to it get what it gives, full access included; no other grant raises a default.
           WHEN d.declared = 'read' AND NOT (d.by_default AND gov.kind = 'standing') THEN 'read'
           WHEN g.superseded_at IS NOT NULL AND g.access = 'read' AND gov.kind <> 'standing' THEN 'read' -- a moved grant keeps its read cap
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
       (st.id IS NOT NULL) AS standing_read,
       coalesce(st.saved_full, false) AS standing_full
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
    -- enforced_full: only while a broker that knows full access reports; an older one gives read.
    SELECT sg.id, sg.delivery, sg.full_access_at IS NOT NULL AS saved_full,
           sg.full_access_at IS NOT NULL AND EXISTS (SELECT 1 FROM pdw_standing_full f WHERE f.grant_id = sg.id AND f.broker_enforces_full) AS enforced_full
    FROM secret_grants sg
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
    -- account's, else standing access (V2 only: read, or write with full access; no further
    -- approval unless the catalog asks for every use). Each is what a run would get under it (access,
    -- approval never below the catalog's but for standing access, delivery). Only repository grants
    -- can tie: several names of one repository may each have a grant, and the broker takes whichever
    -- it reads first, so where they differ in a term that term is NULL here and coverage_ambiguous
    -- says so.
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
            SELECT 'standing', 0, CASE WHEN st.enforced_full AND c.approval <> 'per_use' THEN 'write' ELSE 'read' END, 'none', st.delivery WHERE st.id IS NOT NULL AND d.v2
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
    'Each workflow''s PDW access through the secret broker (V2): state (not_v2, setup_needed = no PDW catalog entry yet, none, granted, expired), declared_access (what its runs ask for: read by default for a V2 workflow that names no pdw, declared_by_default; empty when it opts out with pdw none, or for a V1 workflow), its own grant (access, approval, delivery, expiry, who granted it, grant_superseded_at when it was moved to standing read and decides only for runs created before), fixed_repo, broader_grants (live account-wide grants and grants of its fixed project''s repository, or of any repository without one; never changed by the workflow''s), covered_by (the grant that decides for a run that starts now as the broker picks it: workflow, then repo, then account, then standing for standing PDW; none), runs_get_pdw, coverage_ambiguous, effective_access, effective_approval (per_run: a run starts, but its PDW requests are refused until the owner approves PDW for it), effective_delivery, each NULL where the deciding grants differ, pending_approvals (the approvals its runs wait on that the owner can still decide), standing_read (the account has standing PDW for V2 workflows on) and standing_full (it is saved as full access; effective_access is write through it only while a secret broker that enforces it reports)';
