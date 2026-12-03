-- Each git repository's visibility as its host reports it (hosts.projects[].visibility): 'public',
-- 'private', or '' when the host does not know (not on GitHub, or GitHub did not answer). The
-- server sends the account's private repositories to its hosts, whose commit hooks in public
-- repositories refuse their names.
CREATE OR REPLACE VIEW host_repositories WITH (security_invoker = true) AS
SELECT host, directory, project, max(origin_url) AS origin_url, max(visibility) AS visibility
FROM (
    SELECT h.name AS host,
           p ->> 'directory' AS directory,
           p ->> 'name' AS project,
           coalesce(p ->> 'originUrl', '') AS origin_url,
           coalesce(p ->> 'visibility', '') AS visibility
    FROM hosts h
    CROSS JOIN LATERAL jsonb_array_elements(h.projects) p
    WHERE p ->> 'kind' = 'git' AND coalesce(p ->> 'directory', '') <> ''
    UNION ALL
    SELECT host, project_root AS directory, project, '' AS origin_url, '' AS visibility
    FROM workspaces
    WHERE project_root <> '' AND kind <> 'directory'
) r
GROUP BY host, directory, project;

COMMENT ON VIEW host_repositories IS 'Each git repository a host reports, with its origin URL and visibility (public, private, or empty when unknown)';
