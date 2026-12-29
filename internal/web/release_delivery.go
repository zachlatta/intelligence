package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// What the server reads for a run whose release stopped after it landed (workflow.DeliveryReads).

const (
	githubJSON = "application/vnd.github+json"
	// maxGitHubAnswer is the largest answer about a repository that is read.
	maxGitHubAnswer = 8 << 20
	// maxHistoryPages, of 100 commits each, is how far the branch may be past a delivery to be read.
	maxHistoryPages = 10
)

func (a *app) deliveryReads(g PublicGitHub) workflow.DeliveryReads {
	return workflow.DeliveryReads{
		Branch: g.Delivery,
		Tip:    g.Tip,
		CI: func(repo string) func(context.Context, string, string) (hostclient.TrainObservation, error) {
			return hostclient.ReleaseChecks(hostclient.ReleaseCheckOptions{Repo: repo, API: g.API, HTTP: g.HTTP, Now: a.cfg.Now})
		},
		Live: a.liveCommit,
	}
}

// liveCommit is the commit this server runs, as its /healthz says, while its database answers. The server
// that a request comes to is the one that is live. It knows no other deployment's health.
func (a *app) liveCommit(ctx context.Context, health string) (string, error) {
	if health != runner.SelfDeployURL {
		return "", errors.New("not this server's health")
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if err := a.cfg.DB.Ping(ctx); err != nil {
		return "", errors.New("database unreachable")
	}
	return a.cfg.Version, nil
}

// Tip reads where repo's branch is, its default one for "", and whether it has commit
// (workflow.DeliveryReads). GitHub's answer can be a minute and a half old.
func (g PublicGitHub) Tip(ctx context.Context, repo, branch, commit string) (workflow.BranchTip, error) {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	if branch == "" {
		var about struct {
			DefaultBranch string `json:"default_branch"`
		}
		status, data, err := g.get(ctx, repo, "", githubJSON, maxGitHubAnswer)
		if err != nil || status != http.StatusOK || json.Unmarshal(data, &about) != nil || !runner.ValidBranch(about.DefaultBranch) {
			return workflow.BranchTip{}, errGitHubRead
		}
		branch = about.DefaultBranch
	}
	tip, has, err := g.branchHas(ctx, repo, branch, commit)
	return workflow.BranchTip{Branch: branch, Tip: tip, Contains: has}, err
}

// Delivery reads what repo's branch has of the delivered range base..commit (workflow.DeliveryReads). All
// of it is of one tip. Anything cut short is an error.
func (g PublicGitHub) Delivery(ctx context.Context, repo, branch, base, commit string) (workflow.BranchReading, error) {
	fail := func() (workflow.BranchReading, error) { return workflow.BranchReading{}, errGitHubRead }
	tip, has, err := g.branchHas(ctx, repo, branch, commit)
	if err != nil {
		return fail()
	}
	r := workflow.BranchReading{Tip: tip, Contains: has}
	if !has {
		return r, nil
	}
	if r.Own, err = g.commitsBetween(ctx, repo, base, commit); err != nil {
		return fail()
	}
	if tip == commit {
		return r, nil
	}
	if r.Since, err = g.commitsBetween(ctx, repo, commit, tip); err != nil {
		return fail()
	}
	for at, files := range map[string]*map[string]string{base: &r.Before, commit: &r.After, tip: &r.Now} {
		if *files, err = g.files(ctx, repo, at); err != nil {
			return fail()
		}
	}
	return r, nil
}

// commitsBetween is every commit in to's history and not in from's, which has to be in to's.
func (g PublicGitHub) commitsBetween(ctx context.Context, repo, from, to string) ([]workflow.BranchCommit, error) {
	type named struct {
		SHA string `json:"sha"`
	}
	var all []workflow.BranchCommit
	seen := map[string]bool{}
	for page := 1; page <= maxHistoryPages; page++ {
		var b struct {
			Status    string `json:"status"`
			Total     int    `json:"total_commits"`
			MergeBase named  `json:"merge_base_commit"`
			Commits   []struct {
				SHA     string  `json:"sha"`
				Parents []named `json:"parents"`
				Commit  struct {
					Message string `json:"message"`
				} `json:"commit"`
			} `json:"commits"`
		}
		status, data, err := g.get(ctx, repo, fmt.Sprintf("/compare/%s...%s?per_page=100&page=%d", from, to, page), githubJSON, maxGitHubAnswer)
		if err != nil || status != http.StatusOK || json.Unmarshal(data, &b) != nil || b.Status != "ahead" || b.MergeBase.SHA != from {
			return nil, errGitHubRead
		}
		for _, c := range b.Commits {
			if !commitName(c.SHA) || seen[c.SHA] || len(c.Parents) == 0 {
				return nil, errGitHubRead
			}
			seen[c.SHA] = true
			commit := workflow.BranchCommit{SHA: c.SHA, Message: c.Commit.Message}
			for _, p := range c.Parents {
				commit.Parents = append(commit.Parents, p.SHA)
			}
			all = append(all, commit)
		}
		switch {
		case len(all) == b.Total && slices.ContainsFunc(all, func(c workflow.BranchCommit) bool { return c.SHA == to }):
			return all, nil
		case len(all) >= b.Total || len(b.Commits) == 0:
			return nil, errGitHubRead
		}
	}
	return nil, errGitHubRead
}

// files is the mode and content id of each file at commit.
func (g PublicGitHub) files(ctx context.Context, repo, commit string) (map[string]string, error) {
	var b struct {
		Truncated *bool `json:"truncated"`
		Tree      []struct {
			Path string `json:"path"`
			Mode string `json:"mode"`
			Type string `json:"type"`
			SHA  string `json:"sha"`
		} `json:"tree"`
	}
	status, data, err := g.get(ctx, repo, "/git/trees/"+commit+"?recursive=1", githubJSON, maxGitHubAnswer)
	if err != nil || status != http.StatusOK || json.Unmarshal(data, &b) != nil || b.Truncated == nil || *b.Truncated || len(b.Tree) == 0 {
		return nil, errGitHubRead
	}
	files := map[string]string{}
	for _, f := range b.Tree {
		if f.Type != "tree" {
			files[f.Path] = f.Mode + " " + f.SHA
		}
	}
	return files, nil
}
