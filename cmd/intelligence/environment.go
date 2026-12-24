package main

import (
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/zachlatta/intelligence/internal/runner"
)

// runEnvironment is `intelligence environment check [file]`: it checks a repository's environment
// file (README, Repository environments) offline and prints what a V2 run would start with. It
// returns the exit code: 1 for a file that is missing or not valid.
func runEnvironment(args []string, stdout, stderr io.Writer) int {
	if len(args) < 1 || len(args) > 2 || args[0] != "check" || (len(args) == 2 && strings.HasPrefix(args[1], "-")) {
		_, _ = fmt.Fprintf(stderr, "usage: intelligence environment check [file]    check a repository's environment file (default %s) and print what a V2 run would start\n", runner.EnvironmentFile)
		return 2
	}
	file := runner.EnvironmentFile
	if len(args) == 2 {
		file = args[1]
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
