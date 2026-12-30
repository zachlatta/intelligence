package secretbroker

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// The container that merges a pushed branch gets a GitHub login for its repository with no setup of it, a write one
// only under its lease, and none once the switch is off or the merge is over.
func TestMergeContainerGetsALoginOnlyWhileItMerges(t *testing.T) {
	t.Parallel()
	f, _ := githubSetup(t)
	const repo = "github.com/acme/app"
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := f.d.Owner.Exec(t.Context(), q, args...); err != nil {
			t.Fatal(err)
		}
	}
	var branch int64
	if err := f.d.Owner.QueryRow(t.Context(), `INSERT INTO merge_branches (account_id, run_id, repo, target, sha, title, state, pushed_at, asked_at, updated_at)
		VALUES (1, $1, $2, 'main', $3, 'Add a page', 'merging', now(), now(), now()) RETURNING id`, f.run, repo, strings.Repeat("b", 40)).Scan(&branch); err != nil {
		t.Fatal(err)
	}
	var train string
	if err := f.d.Owner.QueryRow(t.Context(), `INSERT INTO repo_merge_trains (account_id, repo, mode, state, host, runtime, release_phase, merge_branch_id, created_at)
		VALUES (1, $1, 'land', 'merging', 'host-a', 'container', 'checking', $2, now()) RETURNING id::text`, repo, branch).Scan(&train); err != nil {
		t.Fatal(err)
	}
	root, _ := f.mintTrain(t, 1, train, "host-a", "it-1")
	tok := f.gateway(t, root, "it-1", "git", "land")
	get := func(repo, profile string) error {
		_, err := f.b.GitHubProxy(t.Context(), GitHubProxyRequest{GatewayToken: tok, Host: "host-a", Repo: repo, Profile: profile})
		return err
	}
	refused := func(what string, err error) {
		t.Helper()
		var denied *DeniedError
		if !errors.As(err, &denied) && !errors.Is(err, ErrUnauthorized) {
			t.Fatalf("%s: %v", what, err)
		}
	}
	if err := get(repo, "read"); err != nil {
		t.Fatalf("reading its repository: %v", err)
	}
	refused("another repository", get("github.com/acme/other", "read"))
	refused("a push without the lease", get(repo, "land"))
	f.trainLandLease(t, 1, repo, train, 10*time.Minute)
	if err := get(repo, "land"); err != nil {
		t.Fatalf("a push under its lease: %v", err)
	}
	exec(`INSERT INTO merge_switch (account_id, stopped, at) VALUES (1, true, now())`)
	refused("with the switch off, a push", get(repo, "land"))
	refused("with the switch off, a read", get(repo, "read"))
	exec(`UPDATE merge_switch SET stopped = false`)
	if err := get(repo, "land"); err != nil {
		t.Fatalf("with the switch on again: %v", err)
	}
	exec(`UPDATE repo_merge_trains SET state = 'merged', release_phase = NULL, ended_at = now() WHERE id = $1`, train)
	refused("after its merge", get(repo, "read"))
}

func TestCheckRepoReadsABranchsHistory(t *testing.T) {
	t.Parallel()
	gh := newCheckRepoFakeGitHub(t)
	f := setup(t)
	f.b.GitHub = gh.app(t)
	if err := f.b.PutRoot(ctx, 1, GitHubAppKeyRoot, gh.keyPEM()); err != nil {
		t.Fatal(err)
	}
	tip, before := strings.Repeat("a", 40), strings.Repeat("9", 40)
	gh.history = []map[string]any{
		{"sha": tip, "commit": map[string]any{"message": "Newest\n\nBody", "committer": map[string]any{"date": "2026-01-02T03:04:05Z"}}, "parents": []map[string]string{{"sha": before}}},
		{"sha": before, "commit": map[string]any{"message": "Before"}},
	}
	gh.rules = nil // a branch without protection has a history too
	got, err := f.b.GitHubCheckRepo(t.Context(), GitHubCheckRepoRequest{AccountID: 1, Repo: "github.com/acme/private-repo", History: true})
	if err != nil || !got.OK || got.Branch != "main" || got.BaseSHA != tip || len(got.History) != 2 || !got.Revoked {
		t.Fatalf("history: %+v %v", got, err)
	}
	if c := got.History[0]; c.Title != "Newest" || len(c.Parents) != 1 || c.Parents[0] != before || c.CommittedAt.Year() != 2026 {
		t.Fatalf("newest: %+v", c)
	}
	gh.history = gh.history[1:] // the branch moved between the two answers
	if got, err := f.b.GitHubCheckRepo(t.Context(), GitHubCheckRepoRequest{AccountID: 1, Repo: "github.com/acme/private-repo", History: true}); err != nil || got.OK || len(got.History) != 0 {
		t.Fatalf("a history of another commit: %+v %v", got, err)
	}
}
