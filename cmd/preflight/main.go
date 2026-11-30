// Command preflight runs internal/preflight's checks on the branch's outgoing commits and its
// working tree (`make preflight`), or, as a commit hook (.githooks), the private check on what a
// commit is about to record.
//
//	preflight [-base origin/main] [-fetch=false]
//	preflight -hook pre-commit
//	preflight -hook commit-msg <message file>
//
// Private strings, besides the hygiene rules: this host's own name, the account's host names the
// host client writes to ~/.config/intelligence/fleet-hosts, and each line of the file
// PREFLIGHT_PRIVATE_STRINGS names (default ~/.config/intelligence/private-strings), a person's own.
// Blank lines and lines starting with # are skipped, and so are host names too short or too
// generic to be anyone's in particular (distinctive).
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
	fetch := flag.Bool("fetch", true, "fetch the base first (never as a hook)")
	flag.Parse()

	top, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		fmt.Fprintln(os.Stderr, "preflight: not in a git repository")
		os.Exit(2)
	}
	o := preflight.Options{Root: strings.TrimSpace(string(top)), Base: *base, Private: privateStrings(os.Getenv, os.Hostname), NoFetch: !*fetch}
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

// fleetHostsFile is hostclient.FleetHostsFileName (a test checks), named here so the commit
// hooks' build does not compile the host client.
const fleetHostsFile = "fleet-hosts"

// privateStrings are this host's name, the account's host names the host client keeps in
// ~/.config/intelligence/fleet-hosts, and the lines of the private strings file.
func privateStrings(getenv func(string) string, hostname func() (string, error)) []string {
	var out []string
	if h, err := hostname(); err == nil {
		h, _, _ = strings.Cut(strings.ToLower(h), ".")
		if distinctive(h) {
			out = append(out, h)
		}
	}
	dir := filepath.Join(getenv("HOME"), ".config", "intelligence")
	for _, h := range readLines(filepath.Join(dir, fleetHostsFile)) {
		if distinctive(h) {
			out = append(out, h)
		}
	}
	file := getenv("PREFLIGHT_PRIVATE_STRINGS")
	if file == "" {
		file = filepath.Join(dir, "private-strings")
	}
	// a person's own strings are kept as written: they chose them
	return append(out, readLines(file)...)
}

// genericHostNames are machines' default hostnames: no one's in particular.
var genericHostNames = map[string]bool{"localhost": true, "ubuntu": true, "debian": true, "raspberrypi": true}

// distinctive reports whether a host name is worth flagging: one too short or too generic to be
// anyone's in particular would flag ordinary words in every commit.
func distinctive(h string) bool {
	return len(h) >= 4 && !genericHostNames[strings.ToLower(h)]
}

// readLines are f's lines but blank ones and # comments; nothing for a file that is not there.
func readLines(file string) []string {
	f, err := os.Open(file)
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if l := strings.TrimSpace(sc.Text()); l != "" && !strings.HasPrefix(l, "#") {
			out = append(out, l)
		}
	}
	return out
}
