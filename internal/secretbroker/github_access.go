package secretbroker

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Whether the account's GitHub App reaches a repository (docs/runtime-and-security.md,
// GitHub App engine). It asks GitHub with the App's own JWT only: no installation token is minted, and nothing
// is recorded.

// What GitHubAccess.Status says.
const (
	GitHubAllowed      = "allowed"      // the App is installed there and may read its contents
	GitHubDenied       = "denied"       // it is not, or may not: Reason, and SettingsURL to change it
	GitHubUnconfigured = "unconfigured" // this server has no usable App for the account
)

// GitHubAccess is what the App can reach of one repository. It never holds a token or a JWT.
type GitHubAccess struct {
	Repo   string `json:"repo"` // github.com/<owner>/<repo>
	Status string `json:"status"`
	// Reason is what is missing, in plain words ("" when allowed).
	Reason string `json:"reason"`
	// SettingsURL is GitHub's page where the owner gives the App the repository.
	SettingsURL string `json:"settings_url"`
}

// GitHubInstallationsPage is GitHub's own list of a person's App installations: the link when the App
// cannot name a closer page.
const GitHubInstallationsPage = "https://github.com/settings/installations"

// githubAccessTimeout bounds the whole check: a run's start waits on it.
const githubAccessTimeout = 10 * time.Second

// githubPage is raw when it is a page of github.com, else GitHubInstallationsPage: the link is shown to
// be clicked.
func githubPage(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host != "github.com" || u.User != nil {
		return GitHubInstallationsPage
	}
	return u.String()
}

// githubInstallation is an App installation as GitHub describes it.
type githubInstallation struct {
	ID          int64             `json:"id"`
	HTMLURL     string            `json:"html_url"`
	Permissions map[string]string `json:"permissions"`
	SuspendedAt *time.Time        `json:"suspended_at"`
}

// GitHubAccess says whether the account's GitHub App can reach repo (github.com/<owner>/<repo>).
// An error means GitHub or the broker could not say.
func (b *Broker) GitHubAccess(ctx context.Context, account int64, repo string) (GitHubAccess, error) {
	repo, ok := normalizeRepo(repo)
	if !ok || account <= 0 {
		return GitHubAccess{}, ErrBadRequest
	}
	unconfigured := func(why string) (GitHubAccess, error) {
		return GitHubAccess{Repo: repo, Status: GitHubUnconfigured, Reason: why, SettingsURL: GitHubInstallationsPage}, nil
	}
	if b.GitHub == nil {
		return unconfigured("The secret broker has no GitHub App (BROKER_GITHUB_APP_ID is unset).")
	}
	pemKey, err := b.Root(ctx, account, GitHubAppKeyRoot)
	if errors.Is(err, ErrNotFound) {
		return unconfigured("The secret broker holds no GitHub App key for this account (its sealed root " + GitHubAppKeyRoot + ").")
	}
	if err != nil {
		return GitHubAccess{}, err
	}
	key, err := parseGitHubAppKey([]byte(pemKey.Reveal()))
	if err != nil {
		return unconfigured("The GitHub App key the secret broker holds for this account is not usable.")
	}
	jwt, err := b.GitHub.jwt(key, b.now())
	if err != nil {
		return GitHubAccess{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, githubAccessTimeout)
	defer cancel()
	out := GitHubAccess{Repo: repo, Status: GitHubDenied}
	owner, name := githubOwnerName(repo)
	var inst githubInstallation
	status, err := b.GitHub.call(ctx, http.MethodGet, "/repos/"+url.PathEscape(owner)+"/"+url.PathEscape(name)+"/installation", jwt, nil, &inst)
	switch {
	case err != nil:
		return GitHubAccess{}, err
	case status == http.StatusUnauthorized:
		return unconfigured("GitHub does not accept the App id and key the secret broker holds for this account.")
	case status == http.StatusNotFound:
		return b.GitHub.missingAccess(ctx, jwt, out, owner)
	case status != http.StatusOK || inst.ID <= 0:
		return GitHubAccess{}, fmt.Errorf("%w: installation lookup for %s answered %d", ErrGitHub, repo, status)
	}
	out.SettingsURL = githubPage(inst.HTMLURL)
	switch {
	case inst.SuspendedAt != nil:
		out.Reason = "The GitHub App's installation on " + owner + " is suspended."
	case inst.Permissions["contents"] == "":
		out.Reason = "The GitHub App's installation on " + owner + " has no permission to read repository contents."
	default:
		out.Status = GitHubAllowed
	}
	return out, nil
}

// missingAccess completes out for a repository GitHub says the App is not installed on: the
// owner's installation leaves it out, or the owner has none.
func (a *GitHubApp) missingAccess(ctx context.Context, jwt string, out GitHubAccess, owner string) (GitHubAccess, error) {
	var inst githubInstallation
	status, err := a.call(ctx, http.MethodGet, "/users/"+url.PathEscape(owner)+"/installation", jwt, nil, &inst)
	switch {
	case err != nil:
		return GitHubAccess{}, err
	case status == http.StatusOK:
		out.Reason = "The GitHub App is installed on " + owner + ", but its installation does not include " + out.Repo + " (or there is no such repository)."
		out.SettingsURL = githubPage(inst.HTMLURL)
		return out, nil
	case status != http.StatusNotFound:
		return GitHubAccess{}, fmt.Errorf("%w: installation lookup for %s answered %d", ErrGitHub, owner, status)
	}
	out.Reason = "The GitHub App is not installed on " + owner + "."
	out.SettingsURL = GitHubInstallationsPage
	var app struct {
		HTMLURL string `json:"html_url"`
	}
	// Only the link depends on this one: without it the installations list still serves.
	if status, err := a.call(ctx, http.MethodGet, "/app", jwt, nil, &app); err == nil && status == http.StatusOK {
		if page := githubPage(app.HTMLURL); page != GitHubInstallationsPage {
			out.SettingsURL = strings.TrimSuffix(page, "/") + "/installations/new"
		}
	}
	return out, nil
}

type githubAccessJSON struct {
	AccountID int64  `json:"account_id"`
	Repo      string `json:"repo"`
}

// GitHubAccess is Broker.GitHubAccess over the socket; a broker from before it is ErrNotFound.
func (c *Client) GitHubAccess(ctx context.Context, account int64, repo string) (GitHubAccess, error) {
	var out GitHubAccess
	err := c.post(ctx, "/v1/github/access", githubAccessJSON{AccountID: account, Repo: repo}, &out)
	return out, err
}
