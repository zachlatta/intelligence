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

// dockerStage returns the text of the Dockerfile's stage named name, up to the next FROM.
func dockerStage(t *testing.T, name string) string {
	t.Helper()
	m := regexp.MustCompile(`(?ms)^FROM \S+ AS ` + regexp.QuoteMeta(name) + `\n(.*?)(?:^FROM |\z)`).FindStringSubmatch(readDockerfile(t))
	if m == nil {
		t.Fatalf("the Dockerfile has no stage named %s", name)
	}
	return m[1]
}

// The Dockerfile's test stage runs the whole suite against a throwaway Postgres, and that
// Postgres is as fast as the one make test uses: its data on tmpfs, durability off, with every
// setting scripts/with-test-postgres gives its container, max_connections with them (a fast
// Postgres lets more packages overlap, and 500 ran out). Before, each test's CREATE DATABASE
// forced a checkpoint and fsync on overlayfs, and the stage took 7-10 minutes.
// Nothing here touches production's Postgres.
func TestDockerTestStagePostgresIsTunedLikeMakeTest(t *testing.T) {
	t.Parallel()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	script, err := os.ReadFile(filepath.Join(root, "scripts/with-test-postgres"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(script), "pg_image=postgres:18-bookworm") || strings.Count(string(script), `"$pg_image"`) != 2 {
		t.Error("both local test containers should use the same glibc Postgres image")
	}
	stage := dockerStage(t, "test")
	if !regexp.MustCompile(`--mount=type=tmpfs,target=/run/pgtest\b`).MatchString(stage) {
		t.Error("the test stage's Postgres data (/run/pgtest) is not on a tmpfs mount")
	}
	settings := regexp.MustCompile(`(?m)^\s+-c (\w+)=(\S+)$`).FindAllStringSubmatch(string(script), -1)
	if len(settings) < 5 {
		t.Fatalf("found only %d settings in scripts/with-test-postgres", len(settings))
	}
	for _, s := range settings {
		if !strings.Contains(stage, "-c "+s[1]+"="+s[2]) {
			t.Errorf("the test stage's Postgres lacks -c %s=%s, which scripts/with-test-postgres sets", s[1], s[2])
		}
	}
	if !regexp.MustCompile(`go test -tags=lint -count=1 [^;]*\./\.\.\.`).MatchString(stage) {
		t.Error("the test stage no longer runs the whole suite uncached (go test -tags=lint -count=1 ... ./...)")
	}
}

// The test stage's Postgres allocates with jemalloc: musl's malloc maps and unmaps memory on
// every large allocation and free, and the suite's Postgres spent about a third more CPU than
// with jemalloc (373 against 240 CPU-seconds for one run of the suite on 16 CPUs).
func TestDockerTestStagePostgresAllocatesWithJemalloc(t *testing.T) {
	t.Parallel()
	stage := dockerStage(t, "test")
	if !regexp.MustCompile(`(?m)^RUN apk add --no-cache [^\n]*\bjemalloc\b`).MatchString(stage) {
		t.Error("the test stage does not install jemalloc")
	}
	if !regexp.MustCompile(`LD_PRELOAD=/usr/lib/libjemalloc\.so\.2 pg_ctl [^\n]*start`).MatchString(stage) {
		t.Error("the test stage does not start Postgres with jemalloc preloaded")
	}
}

// The build and test stages read the module cache and the source through bind mounts, not copies, and
// the test stage the toolchain too: copying them took about 5 s of every build. Each comes from a stage
// of its own (go, modules, source): BuildKit checksums what a RUN mounts, and mounting the module cache
// from the stage that holds the source checksummed it again on every commit, about 30 s.
func TestDockerStagesMountTheSource(t *testing.T) {
	t.Parallel()
	dirs := map[string]string{"go": "/usr/local/go", "modules": "/go/pkg/mod", "source": "/src"}
	for name, from := range map[string][]string{"build": {"modules", "source"}, "test": {"go", "modules", "source"}} {
		stage := dockerStage(t, name)
		for _, f := range from {
			dir := regexp.QuoteMeta(dirs[f])
			if !regexp.MustCompile(`--mount=type=bind,from=` + f + `,source=` + dir + `,target=` + dir + `\b`).MatchString(stage) {
				t.Errorf("the %s stage does not bind-mount %s from the %s stage", name, dirs[f], f)
			}
		}
	}
}

// The test stage's go test starts the slowest packages first. go test runs each package's tests
// only once every package before it on its command line is built, so a slow package listed late
// (internal/web sorts near the end of ./...) started last and set the stage's length. Each named
// package must exist, or go test fails.
func TestDockerTestStageRunsTheSlowestPackagesFirst(t *testing.T) {
	t.Parallel()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`go test -tags=lint -count=1 (?:-\S+ )*((?:\./[\w/.-]+ )+)\./\.\.\.`).FindStringSubmatch(joinLines(dockerStage(t, "test")))
	if m == nil {
		t.Fatal("the test stage's go test does not name its slowest packages before ./...")
	}
	pkgs := strings.Fields(m[1])
	for _, want := range []string{"./internal/web", "./internal/bot", "./internal/db"} {
		if !slices.Contains(pkgs, want) {
			t.Errorf("the test stage's go test does not start %s early", want)
		}
	}
	for _, p := range pkgs {
		tests, err := filepath.Glob(filepath.Join(root, p, "*_test.go"))
		if err != nil || len(tests) == 0 {
			t.Errorf("the test stage names %s, which has no tests", p)
		}
	}
}

// imageStages is the text of the final stage and of every stage it needs, by name ("" the final one):
// what the production image build runs, since BuildKit skips the others.
func imageStages(dockerfile string) map[string]string {
	all := map[string]string{}
	last := ""
	for _, part := range regexp.MustCompile(`(?m)^FROM `).Split(dockerfile, -1)[1:] {
		first, _, _ := strings.Cut(part, "\n")
		name := ""
		if f := strings.Fields(first); len(f) == 3 {
			name = f[2]
		}
		all[name], last = part, name
	}
	need := map[string]string{}
	for next := []string{last}; len(next) > 0; next = next[1:] {
		text, ok := all[next[0]]
		if _, seen := need[next[0]]; seen || !ok {
			continue
		}
		need[next[0]] = text
		next = append(next, strings.Fields(text)[0])
		for _, m := range regexp.MustCompile(`(?:--|,)from=([\w-]+)`).FindAllStringSubmatch(text, -1) {
			next = append(next, m[1])
		}
	}
	return need
}

// imageBuildProblems says what the production image build runs that it should not, or lets through.
func imageBuildProblems(dockerfile string) []string {
	var problems []string
	code := regexp.MustCompile(`(?m)^\s*#.*\n`).ReplaceAllString(dockerfile, "")
	stages := imageStages(code)
	for name, text := range stages {
		if m := regexp.MustCompile(`go test|bun test|initdb|pg_ctl|testshard`).FindString(text); m != "" {
			problems = append(problems, "stage "+name+" runs "+m)
		}
	}
	for name, want := range map[string][]string{
		"typecheck": {"RUN bun scripts/typecheck.mjs && bun scripts/build-web.mjs --check && touch /typecheck-passed\n"},
		"build":     {"set -eu;", "for p in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64; do", "go build -trimpath"},
		"":          {"COPY --from=typecheck /typecheck-passed ", "COPY --from=build /out/host ", "COPY --from=build /out/intelligence "},
	} {
		for _, w := range want {
			if !strings.Contains(joinLines(stages[name])+"\n", w) {
				problems = append(problems, fmt.Sprintf("stage %q lacks %q", name, w))
			}
		}
	}
	return problems
}

// The production image build type-checks the browser scripts, checks the built web files and compiles
// every release binary, and any of them that fails leaves no image. It runs no tests.
func TestImageBuildRunsNoTests(t *testing.T) {
	t.Parallel()
	dockerfile := readDockerfile(t)
	for _, p := range imageBuildProblems(dockerfile) {
		t.Error(p)
	}
	for name, change := range map[string][2]string{
		"the image from the test stage": {"COPY --from=build /out/host ", "COPY --from=test /out/host "},
		"browser tests in the check":    {"build-web.mjs --check && ", "build-web.mjs --check && bun test internal/web/ts && "},
		"no type check":                 {"bun scripts/typecheck.mjs && ", ""},
		"no check of the bundles":       {"bun scripts/build-web.mjs --check && ", ""},
		"a type check nothing needs":    {"COPY --from=typecheck /typecheck-passed ", "# COPY --from=typecheck /typecheck-passed "},
		"a platform left out":           {" darwin/arm64;", ";"},
		"a failed compile let through":  {"    set -eu; \\\n    mkdir -p /out/host", "    mkdir -p /out/host"},
	} {
		if broken := strings.Replace(dockerfile, change[0], change[1], 1); broken == dockerfile {
			t.Errorf("%s: the Dockerfile has no %q to break", name, change[0])
		} else if len(imageBuildProblems(broken)) == 0 {
			t.Errorf("%s: no problem found", name)
		}
	}
}

// The build stage's script stops at the first binary that does not compile. The image's own binary is
// the host binary for its platform, built once.
func TestImageBuildCompilesEveryReleaseBinary(t *testing.T) {
	t.Parallel()
	stage := dockerStage(t, "build")
	if !strings.Contains(stage, "--mount=type=cache,id=intelligence-gocache,target=/root/.cache/go-build ") || !strings.Contains(stage, "GOCACHE=/root/.cache/go-build") {
		t.Error("the build stage does not keep Go's build cache from one build to the next")
	}
	_, script, ok := strings.Cut(stage, "    set -eu;")
	if !ok {
		t.Fatal("the build stage's RUN has no set -eu")
	}
	for _, broken := range []string{"", "arm64"} {
		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, "bin"), 0o755); err != nil {
			t.Fatal(err)
		}
		fake := `#!/bin/sh
if [ "$1" = env ]; then case "$2" in GOOS) echo linux ;; *) echo amd64 ;; esac; exit; fi
[ "$GOARCH" != "$BROKEN" ] || exit 1
while [ "$1" != -o ]; do shift; done
echo "$GOOS $GOARCH" > "$2"
`
		if err := os.WriteFile(filepath.Join(dir, "bin", "go"), []byte(fake), 0o755); err != nil {
			t.Fatal(err)
		}
		run := "set -eu;" + strings.ReplaceAll(strings.ReplaceAll(script, "\\\n", ""), "/out/", dir+"/out/")
		cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", strings.ReplaceAll(run, "mkdir -p /out", "mkdir -p "+dir+"/out"))
		cmd.Dir = dir
		cmd.Env = []string{"PATH=" + dir + "/bin:" + os.Getenv("PATH"), "BROKEN=" + broken, "SOURCE_COMMIT=dev"}
		out, err := cmd.CombinedOutput()
		own, readErr := os.ReadFile(filepath.Join(dir, "out", "intelligence"))
		if broken != "" {
			if err == nil || readErr == nil {
				t.Errorf("a binary that does not compile passes: %s", out)
			}
			continue
		}
		hosts, _ := filepath.Glob(filepath.Join(dir, "out", "host", "intelligence-*-*"))
		if err != nil || len(hosts) != 4 || string(own) != "linux amd64\n" {
			t.Errorf("made %q and the image's own %q: %v %s", hosts, own, err, out)
		}
	}
}

// joinLines joins a Dockerfile's continued lines (a backslash at the end of a line) into one.
func joinLines(s string) string {
	return regexp.MustCompile(`\s*\\\n\s*`).ReplaceAllString(s, " ")
}

func readDockerfile(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(root, "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// The local Go suite should start its longest packages early too, with or
// without a caller-supplied database. Keep ./... so new packages run as well.
func TestLocalGoSuiteStartsSlowPackagesFirst(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile("../../Makefile")
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`(?m)^TEST_PACKAGES := .*\./internal/web \./internal/bot \./internal/web/browsertest .*\./internal/db .*\./\.\.\.$`).Match(data) ||
		strings.Count(string(data), "go test $(GO_TEST_FLAGS) $(TEST_PACKAGES)") != 2 {
		t.Error("both local Go commands must use the complete, slowest-first package list")
	}
}
