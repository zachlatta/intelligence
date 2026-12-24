package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"

	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/workflow"
)

var environmentUsage = fmt.Sprintf("usage: intelligence environment check [file]    check a repository's environment file (default %s) and print what a V2 run would start\n"+
	"       intelligence environment try [commit]    in a V2 run: start a commit of the checkout (default HEAD) for real, in an empty container beside the run\n", runner.EnvironmentFile)

// runEnvironment is `intelligence environment check|try` (README, Repository environments). It
// returns the exit code.
func runEnvironment(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	if len(args) >= 1 && len(args) <= 2 && (len(args) == 1 || !strings.HasPrefix(args[1], "-")) {
		arg := ""
		if len(args) == 2 {
			arg = args[1]
		}
		switch args[0] {
		case "check":
			return checkEnvironment(arg, stdout, stderr)
		case "try":
			return tryEnvironment(ctx, arg, getenv, stdout, stderr)
		}
	}
	_, _ = fmt.Fprint(stderr, environmentUsage)
	return 2
}

// checkEnvironment checks file ("" for the usual one) offline and prints what a V2 run would start
// with: 1 for a file that is missing or not valid.
func checkEnvironment(file string, stdout, stderr io.Writer) int {
	if file == "" {
		file = runner.EnvironmentFile
	}
	src, err := os.ReadFile(file)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "intelligence environment check: "+err.Error())
		return 1
	}
	e, err := runner.ParseEnvironment(src)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "intelligence environment check: %s: %v\n", file, err)
		return 1
	}
	_, _ = fmt.Fprintf(stdout, "%s is valid. A V2 run that starts from a commit with it gets:\n\n%s", file, e.Plan())
	return 0
}

// tryEnvironment has the run's host start commit rev as a V2 run would, up to its check, and prints
// what happens: 0 when it passed, 1 when it failed, 3 when it could not be tried now.
func tryEnvironment(ctx context.Context, rev string, getenv func(string) string, stdout, stderr io.Writer) int {
	cannot := func(err error) int {
		_, _ = fmt.Fprintln(stderr, "intelligence environment try: "+err.Error())
		return 3
	}
	if strings.TrimSpace(getenv(runner.EnvAgentSock)) == "" {
		return cannot(errors.New("this works only inside a V2 run's container, whose host starts the try"))
	}
	if rev == "" {
		rev = "HEAD"
	}
	commit, err := exec.CommandContext(ctx, "git", "rev-parse", "--verify", "--quiet", "--end-of-options", rev+"^{commit}").Output()
	if err != nil {
		return cannot(fmt.Errorf("%s is not a commit here: run it in the run's checkout", rev))
	}
	if dirty, err := exec.CommandContext(ctx, "git", "status", "--porcelain", "--", ":/"+runner.EnvironmentFile).Output(); err == nil && len(dirty) > 0 {
		_, _ = fmt.Fprintf(stderr, "Note: %s has uncommitted changes. Only what is committed is tried.\n", runner.EnvironmentFile)
	}
	body, _ := json.Marshal(map[string]string{"commit": strings.TrimSpace(string(commit))})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://intelligence-agent-sock"+runner.TryRoute, bytes.NewReader(body))
	if err != nil {
		return cannot(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := workflow.HostClient(getenv, nil).Do(req)
	if err != nil {
		return cannot(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Message string `json:"message"`
		}
		_ = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&e)
		if e.Message == "" {
			e.Message = "the host answered " + resp.Status
		}
		return cannot(errors.New(e.Message))
	}
	for dec := json.NewDecoder(resp.Body); ; {
		var u runner.TryUpdate
		if err := dec.Decode(&u); err != nil {
			return cannot(errors.New("the host's answer was cut off. The try goes on: run the same command again to follow it, or to see how it ended"))
		}
		if u.Line != "" {
			_, _ = fmt.Fprintln(stdout, u.Line)
		}
		if u.Result != nil {
			return printTry(*u.Result, stdout)
		}
	}
}

func printTry(r runner.TryResult, stdout io.Writer) int {
	short := r.Commit[:min(12, len(r.Commit))]
	switch r.Result {
	case runner.TryPassed:
		_, _ = fmt.Fprintf(stdout, "PASSED: %s starts with its environment ready. This run may land %s as it is at that commit.\n", short, runner.EnvironmentFile)
		return 0
	case runner.TryFailed:
		_, _ = fmt.Fprintf(stdout, "FAILED: %s\n\nFix it, commit, and try again.\n", r.Error)
		return 1
	}
	_, _ = fmt.Fprintf(stdout, "NOT TRIED (%s): %s\n", r.Result, r.Error)
	return 3
}
