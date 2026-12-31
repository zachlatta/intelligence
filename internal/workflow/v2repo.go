package workflow

import (
	"context"
	"net/url"
	"path"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"
)

// A V2 run's repository has one identity everywhere it is named: a run proposal's repo, the
// caller's explicit repository, a fixed project, the finder's choice, the container's clone and
// the secret broker's authorization. Each form a caller may use (an https URL, with or without
// .git, a GitHub ssh remote, github.com/<owner>/<repo>, or a directory a host of the account
// reports with a GitHub origin) comes to the https URL the container clones (workflow_runs.repo)
// and, for GitHub, the canonical github.com/<owner>/<repo> (workflow_runs.repo_url), which is
// what the broker's github_app engine compares a container's request with. A V1 run keeps its
// host directory in repo and no repo_url.

// githubOwnerRE and githubRepoRE are workflow_runs.repo_url's check (and the broker's).
var (
	githubOwnerRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}$`)
	githubRepoRE  = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)
)

// v2RepoURL is raw as the https URL a V2 run container clones, and whether raw names a
// repository one can clone at all. A GitHub repository always comes out as
// https://github.com/<owner>/<repo>, whatever form raw had; another https forge's URL and a file
// URL (tests and local mirrors) keep theirs, less a trailing slash and .git.
func v2RepoURL(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if m := githubSSH.FindStringSubmatch(s); m != nil {
		s = "https://github.com/" + m[1]
	} else if strings.HasPrefix(strings.ToLower(s), "github.com/") {
		s = "https://" + s
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", false
	}
	if u.Scheme == "https" {
		u.Host = strings.ToLower(u.Host)
		u.Path = strings.TrimSuffix(strings.TrimSuffix(u.Path, "/"), ".git")
		u.RawPath = ""
	}
	s = u.String()
	if !v2Repo(s) {
		return "", false
	}
	if u.Scheme == "https" && u.Host == "github.com" && canonicalRepo(s) == "" {
		return "", false // not a name GitHub (or repo_url's check) takes
	}
	return s, true
}

// canonicalRepo is a GitHub clone URL's github.com/<owner>/<repo>, lower-cased as the broker
// compares it, or "" when clone is not a GitHub repository.
func canonicalRepo(clone string) string {
	u, err := url.Parse(clone)
	if err != nil || u.Scheme != "https" || !strings.EqualFold(u.Host, "github.com") || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return ""
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) != 2 {
		return ""
	}
	owner, repo := parts[0], strings.TrimSuffix(parts[1], ".git")
	if !githubOwnerRE.MatchString(owner) || !githubRepoRE.MatchString(repo) || repo == "." || repo == ".." {
		return ""
	}
	return strings.ToLower("github.com/" + owner + "/" + repo)
}

// repoURLColumn is canonicalRepo(clone) for workflow_runs.repo_url: NULL when it has none.
func repoURLColumn(clone string) any {
	if c := canonicalRepo(clone); c != "" {
		return c
	}
	return nil
}

// resolveV2Repo is the clone URL of the repository raw names for a V2 run of account: raw itself
// in any form v2RepoURL takes, or an absolute directory one of the account's hosts reports, by its
// GitHub origin (what V1 proposals and agents name). It refuses anything else with the reason.
func resolveV2Repo(ctx context.Context, q repoQuerier, account int64, raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if clone, ok := v2RepoURL(raw); ok {
		return clone, nil
	}
	if !path.IsAbs(raw) {
		return "", bad("a V2 run's repository is its https URL (https://github.com/<owner>/<repo>), not %s", raw)
	}
	rows, err := q.Query(ctx, `SELECT DISTINCT r.origin_url FROM host_repositories r JOIN host_keys k ON k.host = r.host
		WHERE k.account_id = $1 AND r.directory = $2 AND r.origin_url <> '' ORDER BY 1`, account, raw)
	if err != nil {
		return "", err
	}
	origins, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return "", err
	}
	seen := map[string]bool{}
	var clones []string
	for _, o := range origins {
		if clone, ok := v2RepoURL(o); ok && strings.HasPrefix(clone, "https://") && !seen[clone] {
			seen[clone] = true
			clones = append(clones, clone)
		}
	}
	switch len(clones) {
	case 1:
		return clones[0], nil
	case 0:
		return "", bad("a V2 run's repository is its https URL (https://github.com/<owner>/<repo>): no host of this account's reports %s with an https or GitHub origin", raw)
	}
	return "", bad("%s has different origins on this account's hosts (%s): name the repository's https URL", raw, strings.Join(clones, ", "))
}

var ownerRepoRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]*/[A-Za-z0-9._-]+$`)

// NamedRepository is the clone URL of the GitHub repository a person names for a container: in any form
// a V2 run's may be named, as <owner>/<repo>, or by its last name alone when exactly one repository that
// the account's hosts report has it. It refuses anything else with the reason (a Refusal).
func NamedRepository(ctx context.Context, q pgx.Tx, account int64, raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if ownerRepoRE.MatchString(raw) {
		raw = "github.com/" + raw
	}
	if clone, ok := v2RepoURL(raw); ok || path.IsAbs(raw) {
		if !ok {
			var err error
			if clone, err = resolveV2Repo(ctx, q, account, raw); err != nil {
				return "", err
			}
		}
		if canonicalRepo(clone) == "" {
			return "", bad("%s is not a GitHub repository", raw)
		}
		return clone, nil
	}
	if !githubRepoRE.MatchString(raw) {
		return "", bad("%q names no GitHub repository: want <owner>/<repo>", raw)
	}
	reported, err := containerRepos(ctx, q, account)
	if err != nil {
		return "", err
	}
	var found []string
	for _, r := range reported {
		_, clone, _ := strings.Cut(r, " ")
		if canonicalRepo(clone) != "" && strings.EqualFold(path.Base(clone), strings.TrimSuffix(raw, ".git")) {
			found = append(found, clone)
		}
	}
	switch len(found) {
	case 1:
		return found[0], nil
	case 0:
		return "", bad("no host of this account reports a repository called %s: name it as <owner>/<repo>", raw)
	}
	return "", bad("%s could be any of %s: name one", raw, strings.Join(found, ", "))
}
