package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// savedWorkCLI is `intelligence workflow saved-work --run <id> --out <file>`: on the home host of a
// run that stopped on its way off a burst devbox, it writes the git bundle Intelligence keeps of
// the run's branch (workflow/handover.go) to a new file.
func savedWorkCLI(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer, client *http.Client) int {
	fs := flag.NewFlagSet("intelligence workflow saved-work", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	run := fs.String("run", "", "")
	out := fs.String("out", "", "")
	if err := fs.Parse(args); err != nil || *run == "" || *out == "" || fs.NArg() > 0 {
		fmt.Fprintf(stderr, "saved-work needs --run <id> and --out <file>\n\n%s\n", CLIUsage)
		return 2
	}
	if err := fetchSavedWork(ctx, *run, *out, getenv, stdout, client); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

func fetchSavedWork(ctx context.Context, run, out string, getenv func(string) string, stdout io.Writer, client *http.Client) error {
	server, key, err := hostConfig(getenv)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(server, "/")+"/api/workflow-runs/"+url.PathEscape(run)+"/handover", nil)
	if err != nil {
		return err
	}
	setHostKey(req, key)
	res, err := HostClient(getenv, client).Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		var answer struct {
			Message string `json:"message"`
		}
		b, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
		_ = json.Unmarshal(b, &answer)
		return fmt.Errorf("%s (%s)", answer.Message, res.Status)
	}
	branch, head := res.Header.Get(workflow.HandoverBranchHeader), res.Header.Get(workflow.HandoverHeadHeader)
	if res.ContentLength == 0 {
		fmt.Fprintf(stdout, "Branch %s had nothing beyond commit %s of the default branch: there is no bundle.\n", branch, head)
		return nil
	}
	f, err := os.OpenFile(out, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	err = errors.Join(hostclient.CopyHandover(f, res.Body, res.ContentLength, res.Header.Get(workflow.HandoverSumHeader)), f.Close())
	if err != nil {
		return errors.Join(err, os.Remove(out))
	}
	fmt.Fprintf(stdout, "Saved branch %s at commit %s to %s. In a clone of its repository, with the default branch fetched:\n\n"+
		"  git fetch %s refs/heads/%s:refs/heads/%s\n", branch, head, out, out, branch, branch)
	return nil
}
