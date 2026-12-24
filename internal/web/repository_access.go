package web

import (
	"context"
	"log"
	"net/http"

	"github.com/zachlatta/intelligence/internal/secretbroker"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// GitHubAccess says whether an account's GitHub App reaches a repository
// (secretbroker.Client.GitHubAccess, the broker's /v1/github/access). It gives no token.
type GitHubAccess interface {
	GitHubAccess(ctx context.Context, account int64, repo string) (secretbroker.GitHubAccess, error)
}

// githubInstallationsPage is GitHub's list of App installations, for a server with no App to ask.
const githubInstallationsPage = "https://github.com/settings/installations"

// repositoryAccess is whether account's GitHub App reaches repo (github.com/<owner>/<repo>).
func (a *app) repositoryAccess(ctx context.Context, account int64, repo string) (secretbroker.GitHubAccess, error) {
	if a.cfg.GitHubAccess == nil {
		return secretbroker.GitHubAccess{Repo: repo, Status: secretbroker.GitHubUnconfigured, SettingsURL: githubInstallationsPage,
			Reason: "This server has no secret broker (BROKER_SOCKET is unset), so it has no GitHub App."}, nil
	}
	return a.cfg.GitHubAccess.GitHubAccess(ctx, account, repo)
}

// errRepositoryUnchecked is what a person is told when GitHub or the broker did not answer; the
// cause is in the server's log.
const errRepositoryUnchecked = "Could not ask GitHub whether the App can reach this repository. Try again in a minute."

// repositoryAccessRoute is GET /api/repository-access?repo=github.com/<owner>/<repo> from a signed-in
// session: 200 {"repo", "status": allowed|denied|unconfigured, "reason", "settings_url"}. It asks
// GitHub and changes nothing; 400 for what is not a GitHub repository, 502 when GitHub or the
// secret broker did not answer.
func (a *app) repositoryAccessRoute(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		repo := workflow.CanonicalRepository(r.URL.Query().Get("repo"))
		if repo == "" {
			apiError(w, http.StatusBadRequest, "repo: a GitHub repository, like github.com/example/demo")
			return
		}
		out, err := a.repositoryAccess(r.Context(), v.acct.ID, repo)
		if err != nil {
			log.Printf("GitHub App access to %s: %v", repo, err)
			apiError(w, http.StatusBadGateway, errRepositoryUnchecked)
			return
		}
		writeJSON(w, out)
	}
}

// requireRepositoryAccess is the workflow engine's RepositoryAccess: nil when the App reaches repo,
// else a refusal in plain words with the page where the owner can change it.
func (a *app) requireRepositoryAccess(ctx context.Context, account int64, repo string) error {
	out, err := a.repositoryAccess(ctx, account, repo)
	if err != nil {
		log.Printf("GitHub App access to %s: %v", repo, err)
		return &workflow.Refusal{Msg: "The setup did not start. " + errRepositoryUnchecked}
	}
	switch out.Status {
	case secretbroker.GitHubAllowed:
		return nil
	case secretbroker.GitHubUnconfigured:
		return &workflow.Refusal{Msg: "The setup of " + repo + " did not start: no GitHub App is set up to reach it. " + out.Reason +
			" App installations are at " + out.SettingsURL}
	}
	return &workflow.Refusal{Msg: "The setup of " + repo + " did not start: the GitHub App cannot reach it. " + out.Reason +
		" Add the repository here, then start again: " + out.SettingsURL}
}
