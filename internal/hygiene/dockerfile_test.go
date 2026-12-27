//go:build lint

package hygiene

import (
	"os"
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

// The image build's test stage runs the whole suite against a throwaway Postgres, and that
// Postgres is as fast as the one make test uses: its data on tmpfs, durability off, with every
// setting scripts/with-test-postgres gives its container, max_connections with them (a fast
// Postgres lets more packages overlap, and 500 ran out). Before, each test's CREATE DATABASE
// forced a checkpoint and fsync on overlayfs, and the stage took 7-10 minutes of every deploy.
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

// The test stage reads the toolchain, the module cache and the source through bind mounts, not
// copies: copying them took about 5 s of every deploy before any test ran. Each comes from a stage
// of its own (go, modules, source): BuildKit checksums what a RUN mounts, and mounting the
// toolchain and module cache from the stage that holds the source checksummed them again on every
// commit, about 30 s.
func TestDockerTestStageMountsTheSource(t *testing.T) {
	t.Parallel()
	stage := dockerStage(t, "test")
	if strings.Contains(stage, "COPY --from=") && !strings.Contains(stage, "COPY --from=typecheck") {
		t.Error("the test stage copies from another stage; bind-mount it (RUN --mount=type=bind,from=...)")
	}
	for stageName, dir := range map[string]string{"go": "/usr/local/go", "modules": "/go/pkg/mod", "source": "/src"} {
		mount := `--mount=type=bind,from=` + stageName + `,source=` + regexp.QuoteMeta(dir) + `,target=` + regexp.QuoteMeta(dir) + `\b`
		if !regexp.MustCompile(mount).MatchString(stage) {
			t.Errorf("the test stage does not bind-mount %s from the %s stage", dir, stageName)
		}
	}
}

// The typecheck stage runs the browser tests with bunfig.toml, whose preload loads React with a page
// present. Without it they still run, and pass or fail by the order the files are listed in.
func TestDockerBrowserTestsGetTheirPreload(t *testing.T) {
	t.Parallel()
	stage := dockerStage(t, "typecheck")
	config := regexp.MustCompile(`(?m)^COPY [^\n]*\bbunfig\.toml\b`).FindStringIndex(stage)
	tests := strings.Index(stage, "bun test ")
	if config == nil || tests < config[0] {
		t.Error("the typecheck stage does not copy bunfig.toml before it runs bun test")
	}
}

// The type check gates the test stage, and so the image, but runs beside the Go tests rather than
// before them: the stage takes its marker after the tests' RUN.
func TestDockerTypeCheckRunsBesideTheTests(t *testing.T) {
	t.Parallel()
	stage := dockerStage(t, "test")
	tests := strings.Index(stage, "go test ")
	marker := strings.Index(stage, "COPY --from=typecheck /typecheck-passed")
	if tests < 0 || marker < 0 {
		t.Fatal("the test stage lacks its go test RUN or the type check's marker")
	}
	if marker < tests {
		t.Error("the test stage waits for the type check before its tests start; take the marker after the tests' RUN")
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

// The release binaries build in the test stage, beside the tests and at the lowest CPU priority
// (nice -n 19), into the Go build cache that outlives the build. A separate stage ran in its own
// cgroup and took half the CPU while the tests were compiling; at idle priority the builds use what
// the tests leave. Each build is waited for by its PID under set -e, so a failed one fails the
// build, and the image takes them from the test stage.
func TestDockerTestStageBuildsTheReleaseBinariesBesideTheTests(t *testing.T) {
	t.Parallel()
	stage := dockerStage(t, "test")
	if !regexp.MustCompile(`RUN [^\n]*--mount=type=cache,id=intelligence-gocache,target=/root/\.cache/go-build\b`).MatchString(joinLines(stage)) {
		t.Error("the test stage's RUN does not mount the shared Go build cache")
	}
	if !strings.Contains(stage, "GOCACHE=/root/.cache/go-build") {
		t.Error("the test stage does not set GOCACHE to the mounted cache")
	}
	if !strings.Contains(stage, "set -eu") {
		t.Error("the test stage's RUN does not set -eu")
	}
	if !regexp.MustCompile(`nice -n 19 go build [^\n]*&`).MatchString(stage) {
		t.Error("the test stage does not start the release builds in the background at nice -n 19")
	}
	if !regexp.MustCompile(`wait "?\$pid"?`).MatchString(stage) {
		t.Error("the test stage does not wait for each build by its PID, so a failed one would not fail the build")
	}
	dockerfile := readDockerfile(t)
	if regexp.MustCompile(`(?m)^FROM \S+ AS build$`).MatchString(dockerfile) {
		t.Error("the Dockerfile still has a separate build stage")
	}
	final := dockerfile[strings.LastIndex(dockerfile, "\nFROM "):]
	for _, want := range []string{"COPY --from=test /out/host ", "COPY --from=test /out/intelligence "} {
		if !strings.Contains(final, want) {
			t.Errorf("the image does not take its binaries from the test stage (%s)", want)
		}
	}
}

// The tests compile with -trimpath, as the release binaries do (and as make test does), so the
// linux/amd64 release build reuses the packages the tests compiled: cold, it took about 2
// CPU-seconds after them instead of about 106.
func TestDockerTestsCompileLikeTheReleaseBinaries(t *testing.T) {
	t.Parallel()
	stage := joinLines(dockerStage(t, "test"))
	if !regexp.MustCompile(`go test -tags=lint -count=1 (?:-\S+ )*-trimpath `).MatchString(stage) {
		t.Error("the test stage's go test does not compile with -trimpath, so the release build compiles every package again")
	}
	if !regexp.MustCompile(`go build -trimpath `).MatchString(stage) {
		t.Error("the release builds do not compile with -trimpath")
	}
}

// The linux/amd64 host binary and the image's own are the same build: it runs once.
func TestDockerReleaseBuildsLinuxAmd64Once(t *testing.T) {
	t.Parallel()
	stage := dockerStage(t, "test")
	if n := len(regexp.MustCompile(`go build `).FindAllString(stage, -1)); n != 1 {
		t.Errorf("the test stage has %d go build commands; want one, in a loop over the host platforms", n)
	}
	if !strings.Contains(stage, "/out/intelligence") || !regexp.MustCompile(`cp [^\n]*/out/host/intelligence-[^\n]* /out/intelligence`).MatchString(stage) {
		t.Error("the image's own binary is not copied from the host binary for its platform")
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

// The local race suite should start its longest packages early too, with or
// without a caller-supplied database. Keep ./... so new packages run as well.
func TestLocalRaceSuiteStartsSlowPackagesFirst(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile("../../Makefile")
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`(?m)^TEST_PACKAGES := .*\./internal/web \./internal/bot \./internal/web/browsertest .*\./internal/db .*\./\.\.\.$`).Match(data) ||
		strings.Count(string(data), "go test $(GO_TEST_FLAGS) $(TEST_PACKAGES)") != 2 {
		t.Error("both local race commands must use the complete, slowest-first package list")
	}
}
