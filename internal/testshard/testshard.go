// Package testshard runs one shard of a go test command, so CI can spread the suite over jobs:
//
//	testshard 2/4 go test ./internal/web ./...
//
// Shards 1/4 to 4/4 together run each test once. Most packages go to one shard whole. The slowest
// (split) go to every shard, and there each shard runs its part of the tests, taken from the list the
// compiled test binary itself gives: a new test, package or build tag needs no change here. With
// go test's own -list, it lists the shard's tests instead.
//
// In CI, ubuntu:1/4 through ubuntu:4/4 leave the tests in alpineTests to the single alpine shard.
package testshard

import (
	"errors"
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

// Only these tests move off Ubuntu. The test stage has root and BusyBox, but no Docker daemon,
// checkout metadata or Bun. Keep exact names so new tests (including lint checks) cannot accidentally
// move there. Subtests always follow their parent.
var alpineTests = map[string][]string{
	"deploy/devbox": {
		"TestCheckOCRHEIC", "TestDiagnoseReadsTheJournalReadOnly", "TestDiagnoseFailsCleanly",
		"TestInstallInitramfsCheckReadsTheWholeListing", "TestInstallValidatesArgumentsBeforeTouchingDisks",
		"TestInstallConfigureRunnerAndUnit", "TestUploadDryRunAndEndpointRules",
		"TestUnlockHandsTheKeyToCryptrootUnlock", "TestUnlockReportsTheBoxStateWhenCryptrootUnlockFails",
		"TestUnlockOpensTheVolumeWhenCryptsetupIsGone", "TestUnlockReportsCryptsetupsOwnError",
		"TestUnlockLeavesAnEarlyBootToCryptrootUnlock",
	},
	"deploy/runtime": {
		"TestRuntimeEnvPointsTheCLIsAtTheGateway", "TestRuntimeEnvWithoutAGatewayChangesNothing",
		"TestRuntimeEnvRefusesBadValues", "TestRegistryLoginReadsTheTokenFromAPrivateFile",
	},
	// These exercise address discovery with a fake Docker CLI and real loopback listeners.
	"internal/dbtest": {
		"TestWithTestPostgresOneShotContainersKeepTheirAddress", "TestWithTestPostgresWarmContainerKeepsItsAddress",
		"TestWithTestPostgresWithoutItsOwnNetwork",
	},
	"internal/hostclient": {"TestPublicWorktreeGetsTheHostsHooks"},
	"internal/hygiene": {
		"TestGofmtCheckReadsWhatGitWouldCommit", "TestGofmtCheckFailsWhenItsToolsDo",
		"TestGofmtCheckWithoutGit", "TestGofmtCheckReadsAnyName", "TestSkipUnchangedSeesAnyName",
		"TestTheTestStageRunsEveryTestOrItsShard",
	},
	"internal/preflight": {"TestBusyBoxRejectsEveryOptionPreflightFlags", "TestBunFetchesWithWget"},
	"internal/runner": {
		"TestAttemptAliveScriptFailsClosedOnToolFailure", "TestNewCommandIDTerminatesPriorAttemptAndRespectsPIDSafety",
		"TestLandRebuildsConflictingBuiltFiles", "TestRunContainerAgentsFollowGatewayTokenRotation", "TestTrainGuardProbe",
	},
	"internal/sshaccess": {"TestWrapRunsTheCommandVerbatimUnderSh"},
	"internal/testcapacity": {
		"TestCapacitySharedAcrossUsers", "TestCPULimitForEachMachine", "TestWithTestCapacitySetsTheCPULimit",
		"TestWithTestPostgresWarmTmpfsSize",
	},
}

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
	if s == "alpine" {
		return shard{1, 1}, nil
	}
	s = strings.TrimPrefix(s, "ubuntu:")
	i, n, _ := strings.Cut(s, "/")
	index, err1 := strconv.Atoi(i)
	total, err2 := strconv.Atoi(n)
	if err1 != nil || err2 != nil || index < 1 || index > total || fmt.Sprintf("%d/%d", index, total) != s {
		return shard{}, fmt.Errorf("shard %q is not like 1/4", s)
	}
	return shard{index, total}, nil
}

// Main runs the command line: SHARD go test [flags] ./package... It replaces this process
// with go test, which runs each test binary through "testshard exec SHARD".
func Main(args []string) error {
	if len(args) > 2 && args[0] == "exec" {
		return runBinary(args[1], args[2:])
	}
	if len(args) < 4 || args[1] != "go" || args[2] != "test" {
		return errors.New("usage: testshard SHARD go test [flags] PACKAGES")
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
	mine := packagesFor(s, module, pkgs)
	if args[0] == "alpine" {
		// Show each pass and skip in the Docker build log, even on a green run.
		goFlags = append([]string{"-v"}, goFlags...)
		mine = slices.DeleteFunc(mine, func(pkg string) bool {
			return alpineTests[strings.TrimPrefix(pkg, module+"/")] == nil
		})
	}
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

// packagesFor returns the import paths shard s tests, slowest first.
func packagesFor(s shard, module string, pkgs []string) []string {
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
	dir, err := packageDir(wd)
	if err != nil {
		return err
	}
	deal := s.total > 1 && slices.Contains(split, dir)
	alpine := shardArg == "alpine"
	selected := alpineTests[dir]
	if alpine && len(selected) == 0 {
		return fmt.Errorf("no Alpine selection for %s", dir)
	}
	filter := alpine || strings.HasPrefix(shardArg, "ubuntu:") && len(selected) > 0
	if deal || filter {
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
		if filter {
			for _, name := range selected {
				if !slices.Contains(names, name) {
					return fmt.Errorf("%s: Alpine test %s is missing from the test binary", dir, name)
				}
			}
			names = slices.DeleteFunc(names, func(name string) bool {
				return slices.Contains(selected, name) != alpine
			})
		}
		mine := names
		if deal {
			mine = testsFor(s, names)
		}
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

// packageDir returns the package directory relative to the module root.
func packageDir(dir string) (string, error) {
	for root := dir; ; root = filepath.Dir(root) {
		if _, err := os.Stat(filepath.Join(root, "go.mod")); err == nil {
			rel, err := filepath.Rel(root, dir)
			return filepath.ToSlash(rel), err
		}
		if root == filepath.Dir(root) {
			return "", fmt.Errorf("no module root for %s", dir)
		}
	}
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
