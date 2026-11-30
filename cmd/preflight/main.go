// Command preflight runs internal/preflight's checks on the branch's outgoing commits and its
// working tree (`make preflight`), or, as a commit hook (.githooks), the private check on what a
// commit is about to record.
//
//	preflight [-base origin/main]
//	preflight -hook pre-commit
//	preflight -hook commit-msg <message file>
//
// Private strings, besides the hygiene rules: this host's own name, and each line of the file
// PREFLIGHT_PRIVATE_STRINGS names (default ~/.config/intelligence/private-strings), such as other
// hosts' names. Blank lines and lines starting with # are skipped.
package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/preflight"
)

func main() {
	start := time.Now()
	base := flag.String("base", "origin/main", "what the branch is pushed onto")
	hook := flag.String("hook", "", "run as a git hook: pre-commit or commit-msg")
	flag.Parse()

	top, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		fmt.Fprintln(os.Stderr, "preflight: not in a git repository")
		os.Exit(2)
	}
	o := preflight.Options{Root: strings.TrimSpace(string(top)), Base: *base, Private: privateStrings()}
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

// privateStrings are this host's name and the lines of the private strings file.
func privateStrings() []string {
	var out []string
	if h, err := os.Hostname(); err == nil {
		h, _, _ = strings.Cut(strings.ToLower(h), ".")
		// A name too short or too generic to be anyone's in particular would flag ordinary words.
		if len(h) >= 4 && h != "localhost" {
			out = append(out, h)
		}
	}
	file := os.Getenv("PREFLIGHT_PRIVATE_STRINGS")
	if file == "" {
		dir, err := os.UserConfigDir()
		if err != nil {
			return out
		}
		file = filepath.Join(dir, "intelligence", "private-strings")
	}
	f, err := os.Open(file)
	if err != nil {
		return out
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if l := strings.TrimSpace(sc.Text()); l != "" && !strings.HasPrefix(l, "#") {
			out = append(out, l)
		}
	}
	return out
}
