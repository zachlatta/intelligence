// Package testshard runs one shard of a go test command, so CI can spread the suite over jobs:
//
//	testshard 2/4 go test -race ./internal/web ./...
//
// Shards 1/4 to 4/4 together run each test once. Most packages go to one shard whole. The slowest
// (split) go to every shard, and there each shard runs its part of the tests, taken from the list the
// compiled test binary itself gives: a new test, package or build tag needs no change here. With
// go test's own -list, it lists the shard's tests instead.
package testshard

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

// split names the packages too slow for one shard, by directory.
var split = []string{"internal/web", "internal/bot"}

// weights is about how many seconds each slow package's tests take on CI; any other counts as 1.
// They only balance the shards: a wrong one costs time, never a test.
var weights = map[string]int{
	"internal/web": 400, "internal/bot": 380, "internal/runner": 130, "internal/db": 130,
	"internal/devbox": 50, "internal/dbtest": 45, "internal/testshard": 40, "internal/secretbroker": 35,
	"internal/preflight": 25, "internal/schedule": 20, "internal/hostclient": 18, "internal/gateway": 18,
	"internal/redact": 12, "internal/fleet": 12, "deploy/devbox": 10, "internal/testcapacity": 10,
	"internal/hygiene": 6, "internal/hostwatch": 6, "internal/scheduler": 5, "internal/workflow": 5,
	"internal/paseo": 5, "internal/subbroker": 5, "internal/sshaccess": 5, "internal/accounts": 5,
}

type shard struct{ index, total int } // index counts from 1

func parseShard(s string) (shard, error) {
	i, n, _ := strings.Cut(s, "/")
	index, err1 := strconv.Atoi(i)
	total, err2 := strconv.Atoi(n)
	if err1 != nil || err2 != nil || index < 1 || index > total || fmt.Sprintf("%d/%d", index, total) != s {
		return shard{}, fmt.Errorf("shard %q is not like 1/4", s)
	}
	return shard{index, total}, nil
}

// Main runs the command line: [-first N] SHARD go test [flags] ./package... It replaces this process
// with go test, which runs each test binary through "testshard exec SHARD".
func Main(args []string) error {
	if len(args) > 2 && args[0] == "exec" {
		return runBinary(args[1], args[2:])
	}
	flags := flag.NewFlagSet("testshard", flag.ContinueOnError)
	first := flags.Int("first", 0, "seconds of other work the first shard has")
	if err := flags.Parse(args); err != nil {
		return err
	}
	args = flags.Args()
	if len(args) < 4 || args[1] != "go" || args[2] != "test" {
		return errors.New("usage: testshard [-first N] SHARD go test [flags] PACKAGES")
	}
	s, err := parseShard(args[0])
	if err != nil {
		return err
	}
	goFlags := args[3:]
	at := slices.IndexFunc(goFlags, func(a string) bool { return strings.HasPrefix(a, "./") })
	if at < 0 {
		return errors.New("no packages: each starts with ./, after the flags")
	}
	goFlags, patterns := goFlags[:at], goFlags[at:]
	list := []string{"list", "-f", "{{.Module.Path}} {{.ImportPath}}"}
	for _, f := range goFlags {
		name, _, _ := strings.Cut(strings.TrimLeft(f, "-"), "=")
		switch name {
		case "run", "skip", "exec":
			return fmt.Errorf("go test's -%s does not go with a shard", name)
		case "tags":
			list = append(list, f)
		}
	}
	cmd := exec.Command("go", append(list, patterns...)...)
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("go list: %w", err)
	}
	var module string
	var pkgs []string
	for line := range strings.Lines(string(out)) {
		var pkg string
		module, pkg, _ = strings.Cut(strings.TrimSpace(line), " ")
		pkgs = append(pkgs, pkg)
	}
	mine := packagesFor(s, module, pkgs, *first)
	if len(mine) == 0 {
		return fmt.Errorf("shard %s has no packages", args[0])
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	goBin, err := exec.LookPath("go")
	if err != nil {
		return err
	}
	command := append([]string{"go", "test", "-exec='" + self + "' exec " + args[0]}, goFlags...)
	fmt.Fprintf(os.Stderr, "testshard %s: %d of %d packages\n", args[0], len(mine), len(pkgs))
	env := slices.DeleteFunc(os.Environ(), func(v string) bool { return strings.HasPrefix(v, "TEST_SHARD=") })
	return syscall.Exec(goBin, append(command, mine...), env)
}

// packagesFor returns the import paths shard s tests, slowest first. first is other work, in
// seconds, that the first shard has.
func packagesFor(s shard, module string, pkgs []string, first int) []string {
	dir := func(pkg string) string { return strings.TrimPrefix(pkg, module+"/") }
	weight := func(pkg string) int { return max(1, weights[dir(pkg)]) }
	pkgs = slices.Clone(pkgs)
	slices.SortFunc(pkgs, func(a, b string) int {
		if d := weight(b) - weight(a); d != 0 {
			return d
		}
		return strings.Compare(a, b)
	})
	loads := make([]int, s.total)
	loads[0] = first
	var mine []string
	for _, pkg := range slices.Compact(pkgs) {
		if slices.Contains(split, dir(pkg)) {
			mine = append(mine, pkg)
			continue
		}
		least := slices.Index(loads, slices.Min(loads))
		loads[least] += weight(pkg)
		if least == s.index-1 {
			mine = append(mine, pkg)
		}
	}
	return mine
}

// runBinary is what go test runs for each package, in the package's directory: command is its test
// binary and flags. A package that is not split runs as it would have.
func runBinary(shardArg string, command []string) error {
	s, err := parseShard(shardArg)
	if err != nil {
		return err
	}
	wd, err := os.Getwd()
	if err != nil {
		return err
	}
	if s.total > 1 && isSplit(wd) {
		list := exec.Command(command[0], "-test.list=.")
		list.Stderr = os.Stderr
		out, err := list.Output()
		if err != nil {
			return fmt.Errorf("list the tests of %s: %w", wd, err)
		}
		names, err := parseTests(string(out))
		if err != nil {
			return fmt.Errorf("list the tests of %s: %w", wd, err)
		}
		mine := testsFor(s, names)
		if slices.ContainsFunc(command, func(a string) bool { return strings.HasPrefix(a, "-test.list=") }) {
			for _, name := range mine {
				fmt.Println(name)
			}
			return nil
		}
		command = append(command, "-test.run=^("+strings.Join(mine, "|")+")$")
	}
	return syscall.Exec(command[0], command, os.Environ())
}

// isSplit reports whether dir is a split package's directory, under the module's.
func isSplit(dir string) bool {
	return slices.ContainsFunc(split, func(p string) bool {
		root, ok := strings.CutSuffix(filepath.ToSlash(dir), "/"+p)
		if !ok {
			return false
		}
		_, err := os.Stat(filepath.Join(root, "go.mod"))
		return err == nil
	})
}

var testName = regexp.MustCompile(`^(Test|Benchmark|Fuzz|Example)[\pL\pN_]*$`)

// parseTests reads a test binary's list. A line it does not know could hide a test, so it fails.
func parseTests(out string) ([]string, error) {
	names := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	seen := map[string]bool{}
	for _, name := range names {
		if !testName.MatchString(name) || seen[name] {
			return nil, fmt.Errorf("unexpected line %q", name)
		}
		seen[name] = true
	}
	return names, nil
}

// testsFor deals names out in the order they are declared, so a file's tests, often alike in cost,
// spread over the shards.
func testsFor(s shard, names []string) []string {
	var mine []string
	for i, name := range names {
		if i%s.total == s.index-1 {
			mine = append(mine, name)
		}
	}
	return mine
}
