-- Repository secrets (docs/runtime-and-security.md, Repository secrets) and the built-in "Set up a
-- repository" workflow. Everything here is an addition: three read-only views and one column. No
-- view holds or reveals a value, and nothing changes a grant, a request or the secret broker's role.
--
-- repository_secret_requests: each secret a repository's .intelligence/environment.yaml asks for,
-- from the file its newest V2 run pinned (declared) and from what its runs asked the broker
-- (secret_requests, source repo), with the reason the file gives and where the catalog stands.
--
-- proxy_secret_repo_access: each static catalog entry with each GitHub repository the account's V2
-- runs worked in or a repository grant names: that repository's own grant, the other live grants
-- that also reach it, and review_digest, which the grant route checks again in its transaction, so
-- a stale review grants nothing.
--
-- run_repository_secrets: what one run's pinned file asks for and where each stands for that run.

CREATE VIEW repository_secret_requests WITH (security_invoker = true) AS
WITH newest AS (
    SELECT DISTINCT ON (r.account_id, lower(r.repo_url))
           r.account_id, lower(r.repo_url) AS repo, e.run_id, e.pinned_at, e.definition
    FROM run_environments e JOIN workflow_runs r ON r.id = e.run_id
    WHERE r.repo_url IS NOT NULL
    ORDER BY r.account_id, lower(r.repo_url), e.pinned_at DESC, e.run_id
), declared AS (
    SELECT n.account_id, n.repo, s.v ->> 'name' AS name, s.v ->> 'why' AS why, n.run_id, n.pinned_at
    FROM newest n
    CROSS JOIN LATERAL jsonb_array_elements(
        CASE WHEN jsonb_typeof(n.definition -> 'secrets') = 'array' THEN n.definition -> 'secrets' ELSE '[]'::jsonb END) s(v)
), asked AS (
    SELECT DISTINCT ON (r.account_id, lower(r.repo_url), q.name)
           r.account_id, lower(r.repo_url) AS repo, q.name, q.why, q.run_id, q.requested_at
    FROM secret_requests q JOIN workflow_runs r ON r.id = q.run_id
    WHERE q.source = 'repo' AND r.repo_url IS NOT NULL
    ORDER BY r.account_id, lower(r.repo_url), q.name, q.requested_at DESC, q.id DESC
), wanted AS (
    SELECT account_id, repo, name, coalesce(d.why, a.why) AS why, d.name IS NOT NULL AS declared,
           coalesce(d.run_id, a.run_id) AS last_run_id, greatest(d.pinned_at, a.requested_at) AS last_asked_at
    FROM declared d FULL JOIN asked a USING (account_id, repo, name)
)
SELECT w.account_id, w.repo, w.name, w.why, w.declared, w.last_run_id, w.last_asked_at,
       c.id AS catalog_id,
       CASE WHEN c.id IS NULL THEN 'not_registered' WHEN pol.eligible THEN 'eligible' ELSE 'ineligible' END AS catalog_status,
       CASE WHEN c.id IS NULL OR pol.eligible THEN NULL
            ELSE coalesce(pol.ineligible_reason, 'it is not a static Vaultwarden secret') END AS ineligible_reason
FROM wanted w
LEFT JOIN secret_catalog c ON c.account_id = w.account_id AND c.name = w.name
LEFT JOIN proxy_secret_policy pol ON pol.catalog_id = c.id;

COMMENT ON VIEW repository_secret_requests IS
    'Each secret a GitHub repository''s .intelligence/environment.yaml asks for, by name and reason, never a value: declared (the file its newest V2 run pinned still lists it), the last run that had it, and catalog_status (eligible, ineligible with ineligible_reason, or not_registered). A request grants nothing.';

CREATE VIEW proxy_secret_repo_access WITH (security_invoker = true) AS
WITH repos AS (
    SELECT account_id, lower(repo_url) AS repo FROM workflow_runs WHERE repo_url IS NOT NULL
    UNION
    SELECT account_id, principal FROM secret_grants
    WHERE principal_kind = 'repo' AND revoked_at IS NULL AND principal ~ '^github\.com/[a-z0-9][a-z0-9-]*/[a-z0-9._-]+$'
)
SELECT c.id AS catalog_id,
       c.account_id,
       c.name AS catalog_name,
       r.repo,
       coalesce(q.declared, false) AS declared,
       q.why,
       pol.eligible,
       pol.approval AS catalog_approval,
       g.id AS grant_id,
       g.approval AS grant_approval,
       g.delivery AS grant_delivery,
       g.expires_at AS grant_expires_at,
       g.granted_by AS grant_granted_by,
       g.granted_at AS grant_granted_at,
       CASE
           WHEN g.id IS NULL THEN 'none'
           WHEN g.live AND (g.expires_at IS NULL OR coalesce(g.delivery, 'proxy') <> 'proxy') THEN 'broader'
           WHEN g.live THEN 'granted'
           ELSE 'expired'
       END AS state,
       coalesce(o.grants, '[]'::jsonb) AS other_grants,
       md5(jsonb_build_array(
           c.id, c.name, c.vault_item_id, c.field, c.kind, c.delivery_default, c.proxy_rule, c.sensitivity,
           c.approval, c.max_lease::text, c.updated_at,
           r.repo, q.declared, q.why,
           g.id, g.approval, g.delivery, g.expires_at, g.live,
           coalesce(o.grants, '[]'::jsonb))::text) AS review_digest
FROM secret_catalog c
JOIN proxy_secret_policy pol ON pol.catalog_id = c.id
JOIN repos r ON r.account_id = c.account_id
LEFT JOIN repository_secret_requests q ON q.account_id = c.account_id AND q.repo = r.repo AND q.name = c.name
LEFT JOIN LATERAL (
    SELECT sg.*, (sg.expires_at IS NULL OR sg.expires_at > now()) AS live
    FROM secret_grants sg
    WHERE sg.catalog_id = c.id AND sg.principal_kind = 'repo' AND sg.principal = r.repo AND sg.revoked_at IS NULL
) g ON true
LEFT JOIN LATERAL (
    -- The other live grants that reach the repository's runs: the account's, and those of the
    -- repository under its other names (its clone URL and its last element), as the broker matches.
    SELECT jsonb_agg(jsonb_build_object(
               'id', sg.id, 'principal_kind', sg.principal_kind, 'principal', sg.principal,
               'approval', sg.approval, 'delivery', sg.delivery, 'expires_at', sg.expires_at)
               ORDER BY sg.principal_kind DESC, sg.principal, sg.id) AS grants
    FROM secret_grants sg
    WHERE sg.catalog_id = c.id AND sg.revoked_at IS NULL AND (sg.expires_at IS NULL OR sg.expires_at > now())
      AND (sg.principal_kind = 'account_default'
           OR (sg.principal_kind = 'repo' AND sg.principal <> r.repo
               AND lower(sg.principal) IN ('https://' || r.repo, regexp_replace(r.repo, '^.*/', ''))))
) o ON true
WHERE c.engine = 'static';

COMMENT ON VIEW proxy_secret_repo_access IS
    'Each static secret catalog entry with each GitHub repository (github.com/<owner>/<repo>) the account''s V2 runs worked in or a repository grant names: declared and why (what its environment.yaml asks for), its own grant (state none, granted, expired, or broader: no expiry or a pinned delivery other than proxy), other_grants (live account-wide grants, and repository grants under its other names), and review_digest (every term a review shows, checked again when the owner confirms a grant). A workflow''s own grant still decides for that workflow''s runs.';

CREATE VIEW run_repository_secrets WITH (security_invoker = true) AS
SELECT e.run_id,
       e.account_id,
       lower(r.repo_url) AS repo,
       s.position,
       s.v ->> 'name' AS name,
       s.v ->> 'why' AS why,
       EXISTS (SELECT 1 FROM secret_requests q WHERE q.run_id = e.run_id AND q.name = s.v ->> 'name') AS requested,
       c.id AS catalog_id,
       CASE
           WHEN c.id IS NULL THEN 'not_registered'
           -- Match pickGrant before checking delivery. An unpinned grant uses
           -- the repository's requested proxy delivery. No row means no grant.
           WHEN c.engine = 'static' AND (
               SELECT coalesce(sg.delivery, 'proxy') FROM secret_grants sg
               WHERE sg.catalog_id = c.id AND sg.revoked_at IS NULL AND (sg.expires_at IS NULL OR sg.expires_at > now())
                 AND (sg.superseded_at IS NULL OR r.created_at < sg.superseded_at)
                 AND (sg.principal_kind = 'account_default'
                      OR (sg.principal_kind = 'workflow' AND sg.principal = r.workflow_id::text)
                      OR (sg.principal_kind = 'repo' AND sg.principal IN (
                          rtrim(r.repo, '/'), regexp_replace(rtrim(r.repo, '/'), '^.*/', ''), lower(r.repo_url))))
               -- Match grant.beforeRepoAlias within a rank. A pin into the
               -- container blocks a repository request under every alias.
               ORDER BY CASE sg.principal_kind WHEN 'workflow' THEN 1 WHEN 'repo' THEN 2 ELSE 3 END,
                        (coalesce(sg.delivery, 'proxy') <> 'proxy') DESC,
                        CASE sg.approval WHEN 'per_use' THEN 2 WHEN 'per_run' THEN 1 ELSE 0 END DESC,
                        sg.principal COLLATE "C", sg.id
               LIMIT 1
           ) = 'proxy' THEN 'granted'
           ELSE 'ungranted'
       END AS state
FROM run_environments e
JOIN workflow_runs r ON r.id = e.run_id
CROSS JOIN LATERAL jsonb_array_elements(
    CASE WHEN jsonb_typeof(e.definition -> 'secrets') = 'array' THEN e.definition -> 'secrets' ELSE '[]'::jsonb END)
    WITH ORDINALITY s(v, position)
LEFT JOIN secret_catalog c ON c.account_id = e.account_id AND c.name = s.v ->> 'name';

COMMENT ON VIEW run_repository_secrets IS
    'Each secret the environment.yaml a run pinned asks for, by name and reason, never a value. Requested means the run asked the broker. State is not_registered, ungranted or granted. A static entry is granted when its most specific live grant (workflow, then repository, then account) allows proxy delivery. Approval may still be pending.';

-- Which of the workflows Intelligence comes with a workflow is ('' for one of the account's own).
-- It stays when the owner renames or edits the workflow, and when they delete it, so a deleted one
-- is not made again.
ALTER TABLE workflows ADD COLUMN builtin text NOT NULL DEFAULT '' CHECK (builtin IN ('', 'repository_setup'));
CREATE UNIQUE INDEX workflows_builtin ON workflows (account_id, builtin) WHERE builtin <> '';
COMMENT ON COLUMN workflows.builtin IS
    'repository_setup for the built-in Set up a repository workflow, whose runs start only when the GitHub App reaches their repository; empty for any other';
