// Command preflight runs internal/preflight's checks on the branch's outgoing commits and its
// working tree (`make preflight`), or, as a commit hook (.githooks), the private check on what a
// commit is about to record.
//
//	preflight [-base origin/main] [-fetch=false]
//	preflight -hook pre-commit
//	preflight -hook commit-msg <message file>
//
// Private strings, besides the hygiene rules (preflight.Options.LoadPrivate): this host's own name;
// what the host client writes to ~/.config/intelligence from the server (the account's host names in
// fleet-hosts, its private repositories in private-repos, and its recent runs, proposals and
// sessions in recent-ids); and each line of the file PREFLIGHT_PRIVATE_STRINGS names (default
// ~/.config/intelligence/private-strings), a person's own. Blank lines and lines starting with #
// are skipped, and so are host names too short or too generic to be anyone's in particular.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/preflight"
)

func main() {
	start := time.Now()
	base := flag.String("base", "origin/main", "what the branch is pushed onto")
	hook := flag.String("hook", "", "run as a git hook: pre-commit or commit-msg")
	fetch := flag.Bool("fetch", true, "fetch the base first (never as a hook)")
	flag.Parse()

	top, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		fmt.Fprintln(os.Stderr, "preflight: not in a git repository")
		os.Exit(2)
	}
	o := preflight.Options{Root: strings.TrimSpace(string(top)), Base: *base, NoFetch: !*fetch,
		AtGate: os.Getenv("INTELLIGENCE_GATE_CHECK") != "" && os.Getenv("INTELLIGENCE_LAND_RANGE") == ""}
	o.LoadPrivate(os.Getenv, os.Hostname)
	ctx := context.Background()
	var results []preflight.Result
	if *hook != "" {
		results, err = preflight.Hook(ctx, o, *hook, flag.Arg(0))
	} else {
		results, err = preflight.Run(ctx, o)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "preflight:", err)
		os.Exit(2)
	}
	if *hook != "" {
		failed := false
		for _, r := range results {
			failed = failed || r.Status == preflight.Fail
		}
		if !failed {
			return // a commit hook says nothing when all is well
		}
		fmt.Fprintf(os.Stderr, "preflight (%s hook): this commit would publish something private.\n", *hook)
		preflight.Write(os.Stderr, results)
		os.Exit(1)
	}
	fmt.Printf("preflight: %s..HEAD and the working tree\n", *base)
	failed := preflight.Write(os.Stdout, results)
	elapsed := time.Since(start).Round(10 * time.Millisecond)
	if failed {
		fmt.Printf("preflight: failed in %s\n", elapsed)
		os.Exit(1)
	}
	fmt.Printf("preflight: passed in %s\n", elapsed)
}
