package workflow

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

// A V2 workflow whose map takes its routes from a Git outline (project.treeSource) is checked as
// a V1 one is: before the run is made, Intelligence reads the outline at the input's
// outline_commit_sha on a host with its checkout (read_git_file, which refuses a commit off
// origin's default branch or an outline that changed since), verifies the input's contract_tree
// against it and walks it to one route. The run's repository is that route's, pinned on the run
// (workflow_runs.repo and repo_url) before the pool scheduler places it. The outline, its
// checkout and the host that read it never reach the run's container: the container clones the
// pinned repository only, and its credentials are those of any V2 run of that repository.

// v2OutlineHost is the host that reads a V2 workflow's outline for a run: the host the caller
// chose, or the workflow's, when it reports the outline's checkout; else the account's host that
// does, connected ones first, by name. With none, a named host is returned for the caller's
// check to say why (not reported, or not ready); with no name either, it is refused.
func v2OutlineHost(ctx context.Context, q repoQuerier, account int64, d Definition, chosen string) (string, error) {
	named := d.Host
	if chosen != "" {
		named = chosen
	}
	if named == HostAuto {
		named = ""
	}
	dir := d.Project.TreeSource.Directory
	if named != "" {
		var owns, reports bool
		if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM host_keys WHERE host = $1 AND account_id = $2),
			EXISTS (SELECT 1 FROM host_repositories WHERE host = $1 AND directory = $3)`, named, account, dir).Scan(&owns, &reports); err != nil {
			return "", err
		}
		if !owns {
			return "", bad("host %s is not one of this account's hosts", named)
		}
		if reports {
			return named, nil
		}
	}
	var host string
	err := q.QueryRow(ctx, `SELECT k.host FROM host_keys k
		JOIN host_repositories r ON r.host = k.host AND r.directory = $2
		LEFT JOIN host_status s ON s.name = k.host
		WHERE k.account_id = $1
		ORDER BY coalesce(s.online AND s.connected, false) DESC, k.host LIMIT 1`, account, dir).Scan(&host)
	switch {
	case errors.Is(err, pgx.ErrNoRows) && named != "":
		return named, nil
	case errors.Is(err, pgx.ErrNoRows):
		return "", bad("no host of this account's reports the treeSource repository %s: the outline is read there before a V2 run starts", dir)
	case err != nil:
		return "", err
	}
	return host, nil
}

// verifiedV2Route is a V2 treeSource map's route for input, from the outline verified on a host
// before the transaction (vt, from prepareVerifiedTree or verifiedTree): refused when there is
// none, or it is not this workflow's outline.
func verifiedV2Route(d Definition, input string, vt *verifiedTreeData) (ProjectRoute, error) {
	ts := d.Project.TreeSource
	if vt == nil || vt.dir != ts.Directory || vt.path != ts.Path {
		return ProjectRoute{}, bad("verified Git outline is required for mapped workflow treeSource")
	}
	return resolveRoute(d.Project.Routes, ts, input, vt.content, vt.commit, true)
}
