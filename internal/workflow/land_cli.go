package workflow

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/zachlatta/intelligence/internal/runner"
)

// repoChange is the change checked out in dir, nil when dir is in no checkout with origin's branch.
func repoChange(ctx context.Context, dir string) *SignoffChange {
	top := gitTop(ctx, dir)
	if top == "" {
		return nil
	}
	head, base, patch, err := runner.WorktreeChange(ctx, os.Environ(), top)
	if err != nil {
		return nil
	}
	return &SignoffChange{Head: head, Base: base, Patch: patch}
}

// repoLandCheck rebases and checks the commit in the run's worktree against the approval the run
// lands on (runner.LandWorktree, with test for a repository that declares no checks); nil when the
// run has none to compare with, which the server says.
func repoLandCheck(ctx context.Context, run, test string, getenv func(string) string, stderr io.Writer, client *http.Client) (*runner.LandCheck, error) {
	if !uuidRe.MatchString(run) {
		return nil, fmt.Errorf("%q is not a run's id", run)
	}
	var out, errb bytes.Buffer
	if SQLCLI(ctx, "sql", []string{"--json", `SELECT json_build_object('sha', sha, 'base', base, 'patch', patch, 'reviewed', reviewed_sha)::text
		FROM land_approvals WHERE run_id = '` + run + `' AND sha <> ''`}, getenv, strings.NewReader(""), &out, &errb, client) != 0 {
		return nil, fmt.Errorf("reading the run's approval: %s", strings.TrimSpace(errb.String()))
	}
	var res sqlAnswer
	if err := json.Unmarshal(out.Bytes(), &res); err != nil {
		return nil, fmt.Errorf("reading the run's approval: %w", err)
	}
	if len(res.Rows) == 0 || len(res.Rows[0]) == 0 {
		return nil, nil
	}
	var a runner.LandApproval
	row, _ := res.Rows[0][0].(string)
	if err := json.Unmarshal([]byte(row), &a); err != nil {
		return nil, fmt.Errorf("reading the run's approval: %w", err)
	}
	top := gitTop(ctx, getenv("PWD"))
	if top == "" {
		return nil, errors.New("land runs in the run's worktree: a git checkout with an origin")
	}
	c, err := runner.LandWorktree(ctx, os.Environ(), top, test, a, stderr)
	if err != nil {
		return nil, err
	}
	return &c, nil
}

// runActionBody is the body of an action on a run: its text, and an approval's hold.
func runActionBody(text, hold string) map[string]string {
	body := map[string]string{"text": text}
	if hold != "" {
		body["hold"] = hold
	}
	return body
}
