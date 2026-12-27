//go:build lint

package hygiene

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The image build type-checks internal/web in its typecheck stage, and scripts/typecheck.mjs runs
// every tsconfig*.json project at the repository root. A project the stage does not copy fails
// only when the image builds, so every one must be copied there.
func TestDockerTypecheckStageCopiesEveryTSConfig(t *testing.T) {
	t.Parallel()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	configs, err := filepath.Glob(filepath.Join(root, "tsconfig*.json"))
	if err != nil || len(configs) == 0 {
		t.Fatalf("no tsconfig*.json at the repository root (%v)", err)
	}
	dockerfile, err := os.ReadFile(filepath.Join(root, "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	stage := regexp.MustCompile(`(?ms)^FROM \S+ AS typecheck$(.*?)^FROM `).FindSubmatch(dockerfile)
	if stage == nil {
		t.Fatal("Dockerfile has no typecheck stage")
	}
	copied := map[string]bool{}
	for _, m := range regexp.MustCompile(`(?m)^COPY (.+)$`).FindAllSubmatch(stage[1], -1) {
		fields := strings.Fields(string(m[1]))
		for _, f := range fields[:len(fields)-1] { // the last field is the destination
			copied[f] = true
		}
	}
	script, err := os.ReadFile(filepath.Join(root, "scripts", "typecheck.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range configs {
		name := filepath.Base(path)
		if !copied[name] {
			t.Errorf("the Dockerfile typecheck stage does not copy %s", name)
		}
		if !strings.Contains(string(script), `"`+name+`"`) {
			t.Errorf("scripts/typecheck.mjs does not run %s", name)
		}
	}
	if !copied["scripts/build-web.mjs"] {
		t.Error("the Dockerfile typecheck stage does not copy scripts/build-web.mjs")
	}
	if !strings.Contains(string(stage[1]), "scripts/build-web.mjs --check") {
		t.Error("the Dockerfile typecheck stage does not run scripts/build-web.mjs --check")
	}
	if !strings.Contains(string(stage[1]), "bun test internal/web/ts") {
		t.Error("the Dockerfile typecheck stage does not run bun test internal/web/ts")
	}
}

// Browser-script behaviour tests run under Bun with happy-dom (internal/web/ts/*.test.ts, through
// runBunTest), not as Node harnesses inside Go tests: the image's test stage has no Node, so such a
// harness would only skip there.
func TestBrowserTestsDoNotShellOutToNode(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	harness := regexp.MustCompile(`exec\.LookPath\("node"\)|vm\.runInNewContext|"node", "-e"|requireNode\(`)
	err = filepath.WalkDir(filepath.Join(root, "internal"), func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && d.Name() == "hygiene" {
			return filepath.SkipDir
		}
		if d.IsDir() || !strings.HasSuffix(path, "_test.go") {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if m := harness.Find(src); m != nil {
			rel, _ := filepath.Rel(root, path)
			t.Errorf("%s runs a Node harness (%s): port it to a bun test in internal/web/ts and call it with runBunTest", rel, m)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// The image build runs the tests in the Dockerfile's test stage, on Alpine with BusyBox's tools.
// CI runs that stage itself (docker build --target test ., as make test-docker does), so a test
// that passes on GNU tools and fails there fails the branch, not the deploy after it lands.
func TestCIRunsTheDockerTestStage(t *testing.T) {
	t.Parallel()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	read := func(p string) string {
		b, err := os.ReadFile(filepath.Join(root, p))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	if !regexp.MustCompile(`(?m)^FROM \S+ AS test$`).MatchString(read("Dockerfile")) {
		t.Fatal("the Dockerfile has no stage named test")
	}
	if !regexp.MustCompile(`(?m)^test-docker:\n\t(scripts/with-test-capacity )?docker build --target test \.$`).MatchString(read("Makefile")) {
		t.Error("the Makefile's test-docker target does not run `docker build --target test .`")
	}
	if !regexp.MustCompile(`(?m)^\s+run: docker build --target test (--build-arg TEST_SHARD=\S+ matrix\.shard \S+ --output type=cacheonly )?\.$`).MatchString(read(".github/workflows/ci.yml")) {
		t.Error("CI (.github/workflows/ci.yml) does not run `docker build --target test .`, the Dockerfile's test stage")
	}
}

// TestCleanCheckoutMakeTestInstallsBunDepsBeforeRaceAndChecks verifies the real Makefile in an
// isolated temporary checkout with an empty node_modules directory (never touching the shared
// repository install). Through scripts/bun, both test-race and test-checks (via
// typecheck-if-available) must share one frozen, script-free install prerequisite before either
// job uses node_modules, under both serial (-j1) and parallel (-j2/-j4) Make execution, cold and
// warm caches, and failing installs; with INTELLIGENCE_NO_BUN, typecheck is skipped and test-race still runs.
func TestCleanCheckoutMakeTestInstallsBunDepsBeforeRaceAndChecks(t *testing.T) {
	t.Parallel()
	makeBin, err := exec.LookPath("make")
	if err != nil {
		t.Skip("make not in PATH (e.g. Docker Alpine test stage)")
	}
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}

	writeExec := func(t *testing.T, path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// setupCheckout builds an isolated checkout with the real Makefile, package.json and bun.lock,
	// an initially empty node_modules directory, and stubbed scripts/binaries that record every
	// invocation and assert ordering and concurrency invariants.
	setupCheckout := func(t *testing.T, failInstall bool) (dir, logPath, pathEnv string) {
		t.Helper()
		dir = t.TempDir()
		for _, name := range []string{"Makefile", "package.json", "bun.lock"} {
			b, err := os.ReadFile(filepath.Join(root, name))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, name), b, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.MkdirAll(filepath.Join(dir, "node_modules"), 0o755); err != nil {
			t.Fatal(err)
		}
		logPath = filepath.Join(dir, "events.log")

		writeExec(t, filepath.Join(dir, "scripts", "with-test-capacity"), `#!/bin/sh
set -eu
echo "with-test-capacity" >> "$TEST_EVENT_LOG"
exec "$@"
`)
		writeExec(t, filepath.Join(dir, "scripts", "with-test-postgres"), `#!/bin/sh
set -eu
echo "with-test-postgres" >> "$TEST_EVENT_LOG"
exec "$@"
`)
		writeExec(t, filepath.Join(dir, "scripts", "skip-unchanged"), `#!/bin/sh
set -eu
while [ $# -gt 0 ] && [ "$1" != "--" ]; do shift; done
shift
exec "$@"
`)
		writeExec(t, filepath.Join(dir, "scripts", "typecheck.mjs"), "// stub\n")

		binDir := filepath.Join(dir, "bin")
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			t.Fatal(err)
		}
		// Expose make and basic POSIX tools without leaking the host's bun or node.
		for _, tool := range []string{"sh", "env", "touch", "mkdir", "rmdir", "sleep", "cat", "echo", "test", "true"} {
			if p, err := exec.LookPath(tool); err == nil {
				_ = os.Symlink(p, filepath.Join(binDir, tool))
			}
		}
		_ = os.Symlink(makeBin, filepath.Join(binDir, "make"))

		writeExec(t, filepath.Join(binDir, "gofmt"), `#!/bin/sh
exit 0
`)
		writeExec(t, filepath.Join(binDir, "go"), `#!/bin/sh
set -eu
case "${1:-}" in
  list)
    echo "example.com/intelligence"
    ;;
  vet)
    echo "go-vet" >> "$TEST_EVENT_LOG"
    ;;
  tool)
    if [ "${3:-}" = "-n" ] && [ "${4:-}" = "nilaway" ]; then
      echo "$TEST_BIN_DIR/true"
    else
      echo "go-tool" >> "$TEST_EVENT_LOG"
    fi
    ;;
  test)
    case " $* " in
      *" -tags=lint "*)
        echo "go-lint-tests" >> "$TEST_EVENT_LOG"
        ;;
      *)
        if [ "${TEST_REQUIRE_HAPPY_DOM:-0}" = "1" ] && [ ! -d node_modules/happy-dom ]; then
          echo "happy-dom is not installed" >&2
          exit 1
        fi
        echo "go-test-race:$*" >> "$TEST_EVENT_LOG"
        ;;
    esac
    ;;
esac
`)

		installBody := `
    if ! mkdir node_modules/.install-lock 2>/dev/null; then
      echo "concurrent bun install detected" >&2
      exit 1
    fi
    echo "bun-install:$*" >> "$TEST_EVENT_LOG"
    sleep 0.1
    mkdir -p node_modules/happy-dom node_modules/typescript
    echo '{"version":"7.0.2"}' > node_modules/typescript/package.json
    rmdir node_modules/.install-lock
`
		if failInstall {
			installBody = `
    echo "bun-install-fail:$*" >> "$TEST_EVENT_LOG"
    exit 1
`
		}
		writeExec(t, filepath.Join(dir, "scripts", "bun"), `#!/bin/sh
set -eu
case "${1:-}" in
  install)
    if [ "$*" != "install --frozen-lockfile --ignore-scripts" ]; then
      echo "unexpected bun install args: $*" >&2
      exit 1
    fi`+installBody+`    ;;
  scripts/typecheck.mjs)
    if [ ! -f node_modules/typescript/package.json ]; then
      echo "typescript is not installed" >&2
      exit 1
    fi
    echo "bun-typecheck" >> "$TEST_EVENT_LOG"
    ;;
  *)
    echo "unexpected bun args: $*" >&2
    exit 1
    ;;
esac
`)
		return dir, logPath, binDir
	}

	runMake := func(t *testing.T, dir, logPath, pathEnv string, requireHappyDOM bool, args ...string) (string, error) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), filepath.Join(pathEnv, "make"), args...)
		cmd.Dir = dir
		req := "0"
		if requireHappyDOM {
			req = "1"
		}
		cmd.Env = []string{
			"PATH=" + pathEnv,
			"TEST_EVENT_LOG=" + logPath,
			"TEST_BIN_DIR=" + pathEnv,
			"TEST_REQUIRE_HAPPY_DOM=" + req,
		}
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	readEvents := func(t *testing.T, logPath string) []string {
		t.Helper()
		b, err := os.ReadFile(logPath)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			t.Fatal(err)
		}
		var lines []string
		for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
			if line != "" {
				lines = append(lines, line)
			}
		}
		return lines
	}

	countPrefix := func(events []string, prefix string) int {
		n := 0
		for _, e := range events {
			if strings.HasPrefix(e, prefix) {
				n++
			}
		}
		return n
	}

	indexPrefix := func(events []string, prefix string) int {
		for i, e := range events {
			if strings.HasPrefix(e, prefix) {
				return i
			}
		}
		return -1
	}

	checkRaceEvent := func(event string) error {
		args := strings.Fields(strings.TrimPrefix(event, "go-test-race:"))
		if slices.Contains(args, "-race") {
			return fmt.Errorf("unexpected -race argument in %q", event)
		}
		webIdx := slices.Index(args, "./internal/web")
		allIdx := slices.Index(args, "./...")
		if webIdx < 0 || allIdx < 0 || webIdx >= allIdx || allIdx != len(args)-1 {
			return fmt.Errorf("expected ./internal/web before trailing ./... in %q", event)
		}
		return nil
	}
	if err := checkRaceEvent("go-test-race:test -race -trimpath ./internal/web ./..."); err == nil {
		t.Fatal("control failed: checkRaceEvent accepted go test args with -race")
	}
	if err := checkRaceEvent("go-test-race:test -trimpath ./... ./internal/web"); err == nil {
		t.Fatal("control failed: checkRaceEvent accepted out-of-order packages")
	}

	for _, tc := range []struct {
		name   string
		target string
		jobs   string
	}{
		{name: "make_test_serial", target: "test", jobs: "1"},
		{name: "make_test_parallel", target: "test", jobs: "2"},
		{name: "make_test_parallel_4", target: "test", jobs: "4"},
		{name: "make_test_full_serial", target: "test-full", jobs: "1"},
		{name: "make_test_full_parallel", target: "test-full", jobs: "2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir, logPath, pathEnv := setupCheckout(t, false)

			// Cold run on clean checkout with empty node_modules.
			out, err := runMake(t, dir, logPath, pathEnv, true, tc.target, "TEST_JOBS="+tc.jobs)
			if err != nil {
				t.Fatalf("cold %s (TEST_JOBS=%s) failed: %v\n%s", tc.target, tc.jobs, err, out)
			}
			events := readEvents(t, logPath)
			if got := countPrefix(events, "bun-install:"); got != 1 {
				t.Fatalf("expected exactly 1 bun install on cold run, got %d (events: %v)", got, events)
			}
			if countPrefix(events, "with-test-capacity") != 1 {
				t.Fatalf("expected host test capacity lease wrapper, got events: %v", events)
			}
			installIdx := indexPrefix(events, "bun-install:")
			raceIdx := indexPrefix(events, "go-test-race:")
			typecheckIdx := indexPrefix(events, "bun-typecheck")
			if raceIdx < 0 || typecheckIdx < 0 {
				t.Fatalf("expected both go-test-race and bun-typecheck to run, got events: %v", events)
			}
			if installIdx > raceIdx || installIdx > typecheckIdx {
				t.Fatalf("bun install (%d) must finish before go-test-race (%d) and bun-typecheck (%d): %v",
					installIdx, raceIdx, typecheckIdx, events)
			}
			if err := checkRaceEvent(events[raceIdx]); err != nil {
				t.Fatal(err)
			}

			// Warm run: node_modules/.installed is already present and up to date, so no reinstall.
			if err := os.WriteFile(logPath, nil, 0o644); err != nil {
				t.Fatal(err)
			}
			out, err = runMake(t, dir, logPath, pathEnv, true, tc.target, "TEST_JOBS="+tc.jobs)
			if err != nil {
				t.Fatalf("warm %s (TEST_JOBS=%s) failed: %v\n%s", tc.target, tc.jobs, err, out)
			}
			warmEvents := readEvents(t, logPath)
			if got := countPrefix(warmEvents, "bun-install:"); got != 0 {
				t.Fatalf("expected 0 bun installs on warm run, got %d (events: %v)", got, warmEvents)
			}
			if indexPrefix(warmEvents, "go-test-race:") < 0 || indexPrefix(warmEvents, "bun-typecheck") < 0 {
				t.Fatalf("expected both race tests and typecheck on warm run, got events: %v", warmEvents)
			}
		})
	}

	t.Run("failed_install_stops_before_either_job", func(t *testing.T) {
		t.Parallel()
		for _, jobs := range []string{"1", "2"} {
			dir, logPath, pathEnv := setupCheckout(t, true)
			out, err := runMake(t, dir, logPath, pathEnv, true, "test", "TEST_JOBS="+jobs)
			if err == nil {
				t.Fatalf("expected failed bun install to fail make test (TEST_JOBS=%s), got success:\n%s", jobs, out)
			}
			events := readEvents(t, logPath)
			if got := countPrefix(events, "bun-install-fail:"); got != 1 {
				t.Fatalf("TEST_JOBS=%s: expected 1 failed install attempt, got %d (events: %v)", jobs, got, events)
			}
			if countPrefix(events, "go-test-race:") != 0 || countPrefix(events, "bun-typecheck") != 0 {
				t.Fatalf("TEST_JOBS=%s: neither race tests nor typecheck may run after failed install (events: %v)", jobs, events)
			}
			if _, statErr := os.Stat(filepath.Join(dir, "node_modules", ".installed")); !os.IsNotExist(statErr) {
				t.Fatalf("TEST_JOBS=%s: node_modules/.installed must not exist after failed install", jobs)
			}
		}
	})

	t.Run("told_to_go_without_bun", func(t *testing.T) {
		t.Parallel()
		for _, jobs := range []string{"1", "2"} {
			dir, logPath, pathEnv := setupCheckout(t, true)
			out, err := runMake(t, dir, logPath, pathEnv, false, "test", "TEST_JOBS="+jobs, "INTELLIGENCE_NO_BUN=1")
			if err != nil {
				t.Fatalf("make test without bun (TEST_JOBS=%s) failed: %v\n%s", jobs, err, out)
			}
			if !strings.Contains(out, "typecheck skipped: INTELLIGENCE_NO_BUN") {
				t.Fatalf("TEST_JOBS=%s: expected typecheck skip message, got:\n%s", jobs, out)
			}
			events := readEvents(t, logPath)
			if indexPrefix(events, "go-test-race:") < 0 {
				t.Fatalf("TEST_JOBS=%s: expected go-test-race to run without bun, got events: %v", jobs, events)
			}
			if _, statErr := os.Stat(filepath.Join(dir, "node_modules", ".installed")); !os.IsNotExist(statErr) {
				t.Fatalf("TEST_JOBS=%s: node_modules/.installed must not be created without bun", jobs)
			}
		}
	})
}
