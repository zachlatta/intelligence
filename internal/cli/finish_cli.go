package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// The CLI's side of finishing (workflow/finish.go): what it reads in a V1 run's workspace.

// repoFinish reads the run's own commits against its base branch: for a move that ends it (ifLast:
// only at its last step), its answer about them, and its live check. nil when there is nothing to
// say: the move does not end the run, or it is a V2 run, whose checkout the host reads.
func repoFinish(ctx context.Context, run string, ifLast bool, getenv func(string) string, client *http.Client) *workflow.FinishReport {
	if agentSock(getenv) != "" || !uuidRe.MatchString(run) {
		return nil
	}
	fail := func(what string, err any) *workflow.FinishReport {
		return &workflow.FinishReport{Error: strings.TrimSpace(fmt.Sprintf("%s: %v", what, err))}
	}
	var out, errb strings.Builder
	if SQLCLI(ctx, "sql", []string{"--json", `SELECT json_build_object('created', r.created_at, 'branch', r.branch, 'repo', r.repo,
		'directory', coalesce(w.directory, ''),
		'before', coalesce((SELECT json_agg(DISTINCT c) FROM run_handovers h, unnest(h.made_commits) c WHERE h.run_id = r.id AND h.collected_at IS NOT NULL), '[]'),
		'last', r.step >= jsonb_array_length(v.definition->'steps') - 1)::text
		FROM workflow_runs r JOIN workflow_versions v USING (workflow_id, version)
		LEFT JOIN recorded_workspaces w ON w.host = r.host AND w.id = r.workspace_id WHERE r.id = '` + run + `'`},
		getenv, strings.NewReader(""), &out, &errb, client) != 0 {
		return fail("reading the run", errb.String())
	}
	var res sqlAnswer
	if err := json.Unmarshal([]byte(out.String()), &res); err != nil {
		return fail("reading the run", err)
	}
	if len(res.Rows) == 0 || len(res.Rows[0]) == 0 {
		return nil // the server says there is no such run
	}
	var at struct {
		Created                 time.Time
		Branch, Repo, Directory string
		Before                  []string // made on a devbox the run has left (workflow/handover.go)
		Last                    bool
	}
	row, _ := res.Rows[0][0].(string)
	if err := json.Unmarshal([]byte(row), &at); err != nil {
		return fail("reading the run", err)
	}
	if ifLast && !at.Last || at.Repo == "" {
		return nil
	}
	top, found, err := workspaceTop(ctx, at.Directory, at.Repo, at.Branch, getenv("PWD"))
	if err != nil {
		return fail("reading the run's workspace", err)
	}
	if !found {
		return &workflow.FinishReport{NoCode: true}
	}
	u, err := runner.ReadUnlanded(ctx, os.Environ(), top, at.Branch, fetchOrigin(ctx, top), at.Created, at.Before...)
	if err != nil {
		return fail("reading the run's commits", err)
	}
	return &workflow.FinishReport{Unlanded: u, NoCode: u.Head == ""}
}

// workspaceTop is the checkout a run works in: its workspace's, or for one the host has not reported,
// the checkout of its branch at pwd. found is false when neither the workspace nor the run's
// repository is a Git checkout. A workspace that is gone, or no longer the checkout it was, is an
// error: it says nothing of the commits it had.
func workspaceTop(ctx context.Context, dir, repo, branch, pwd string) (top string, found bool, err error) {
	if dir == "" {
		if top, found, err = checkoutTop(ctx, pwd); err != nil || !found ||
			exec.CommandContext(ctx, "git", "-C", top, "show-ref", "--verify", "--quiet", "refs/heads/"+branch).Run() != nil {
			return "", false, errors.New("the host has not reported it yet, and this directory is not a checkout of the run's branch")
		}
		return top, true, nil
	}
	if top, found, err = checkoutTop(ctx, dir); err != nil || found {
		return top, found, err
	}
	if _, repoFound, err := checkoutTop(ctx, repo); err != nil || repoFound {
		return "", false, errors.New("its directory is no longer a Git checkout")
	}
	return "", false, nil
}

// checkoutTop is the top of the checkout dir is in; found is false when dir is there and in none.
func checkoutTop(ctx context.Context, dir string) (top string, found bool, err error) {
	if _, err := os.ReadDir(dir); err != nil {
		return "", false, errors.New("its directory cannot be read")
	}
	cmd := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "--show-toplevel")
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	var errb strings.Builder
	cmd.Stderr = &errb
	out, err := cmd.Output()
	switch {
	case err == nil:
		return strings.TrimSpace(string(out)), true, nil
	case strings.Contains(errb.String(), "not a git repository (or any"):
		return "", false, nil
	}
	return "", false, fmt.Errorf("git: %s", strings.TrimSpace(errb.String()))
}

// fetchOrigin updates origin's default branch in top and returns its name, as the checkout or else
// origin has it (main when neither says). A fetch that fails leaves the last one: what follows reads what it can.
func fetchOrigin(ctx context.Context, top string) string {
	branch := "main"
	fctx, cancel := context.WithTimeout(ctx, baseFetchTimeout)
	defer cancel()
	if ref, err := exec.CommandContext(ctx, "git", "-C", top, "symbolic-ref", "--quiet", "refs/remotes/origin/HEAD").Output(); err == nil {
		if b := strings.TrimPrefix(strings.TrimSpace(string(ref)), "refs/remotes/origin/"); runner.ValidBranch(b) {
			branch = b
		}
	} else if out, err := exec.CommandContext(fctx, "git", "-C", top, "ls-remote", "--symref", "origin", "HEAD").Output(); err == nil {
		ref, _, _ := strings.Cut(string(out), "\t")
		if b, ok := strings.CutPrefix(ref, "ref: refs/heads/"); ok && runner.ValidBranch(b) {
			branch = b
		}
	}
	_ = exec.CommandContext(fctx, "git", "-C", top, "fetch", "--quiet", "--no-tags", "origin",
		"+refs/heads/"+branch+":refs/remotes/origin/"+branch).Run()
	return branch
}

// cleanHead is the commit of the checkout at dir, "" when something in it is uncommitted or it is none.
func cleanHead(ctx context.Context, dir string) string {
	top := gitTop(ctx, dir)
	if top == "" {
		return ""
	}
	git := func(args ...string) (string, bool) {
		out, err := exec.CommandContext(ctx, "git", append([]string{"--no-optional-locks", "-C", top}, args...)...).Output()
		return strings.TrimSpace(string(out)), err == nil
	}
	head, ok := git("rev-parse", "--verify", "HEAD")
	if !ok || !commitRe.MatchString(head) {
		return ""
	}
	if status, ok := git("status", "--porcelain", "--untracked-files=all"); !ok || status != "" {
		return ""
	}
	if again, ok := git("rev-parse", "--verify", "HEAD"); !ok || again != head {
		return ""
	}
	return head
}
