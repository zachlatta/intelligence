package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// repoChange is the change checked out in dir, nil when dir is in no checkout with origin's branch.
func repoChange(ctx context.Context, dir string) *workflow.SignoffChange {
	top := gitTop(ctx, dir)
	if top == "" {
		return nil
	}
	head, base, patch, err := runner.WorktreeChange(ctx, os.Environ(), top)
	if err != nil {
		return nil
	}
	return &workflow.SignoffChange{Head: head, Base: base, Patch: patch}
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
	if verdict, _ := c.Verdict(); verdict == runner.LandRuleLand && c.Tested {
		handOverSigned(ctx, run, a, getenv, stderr, client)
	}
	return &c, nil
}

// checksCLI is `intelligence workflow checks`: the repository's checks, run in the worktree before the
// sign-off, with a pass recorded for land (runner.CheckWorktree). It asks the server nothing.
func checksCLI(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("intelligence workflow checks", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	test := fs.String("test", "", "a required test command to run alongside the repository's checks")
	err := fs.Parse(args)
	if err == nil && fs.NArg() > 0 {
		err = fmt.Errorf("checks takes no argument %q", fs.Arg(0))
	}
	if err != nil {
		fmt.Fprintf(stderr, "%v\n\n%s\n", err, CLIUsage)
		return 2
	}
	if agentSock(getenv) != "" {
		fmt.Fprintln(stderr, "checks is for a V1 run: a V2 run's gates and its land service run its checks")
		return 1
	}
	top := gitTop(ctx, getenv("PWD"))
	if top == "" {
		fmt.Fprintln(stderr, "checks runs in the run's worktree: a git checkout with an origin")
		return 1
	}
	c, err := runner.CheckWorktree(ctx, os.Environ(), top, *test, stderr)
	switch {
	case err != nil:
		fmt.Fprintf(stderr, "No pass recorded: %v\n", err)
		return 1
	case !c.Tested:
		fmt.Fprintf(stderr, "No pass recorded: the checks failed at %s: %s\n", shortSha(c.Head), c.Failed)
		return 1
	}
	fmt.Fprintf(stdout, "Checks at %s on %s: %s. While its files stay as they are, intelligence workflow land in this checkout runs only the public checks again.\n", shortSha(c.Head), shortSha(c.Base), c.Checks)
	return 0
}

// runActionBody adds the text and any approval hold or escalation check to the action's fields.
func (c cancelFlags) runActionBody(text, hold, check string) any {
	return struct {
		cancelFlags
		Text  string `json:"text"`
		Hold  string `json:"hold,omitempty"`
		Check string `json:"check,omitempty"`
	}{c, text, hold, check}
}

func shortSha(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}
