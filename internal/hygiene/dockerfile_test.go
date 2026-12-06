//go:build lint

package hygiene

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// dockerStage returns the text of the Dockerfile's stage named name, up to the next FROM.
func dockerStage(t *testing.T, name string) string {
	t.Helper()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(root, "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?ms)^FROM \S+ AS ` + regexp.QuoteMeta(name) + `\n(.*?)(?:^FROM |\z)`).FindStringSubmatch(string(b))
	if m == nil {
		t.Fatalf("the Dockerfile has no stage named %s", name)
	}
	return m[1]
}

// The image build's test stage runs the whole suite against a throwaway Postgres, and that
// Postgres is as fast as the one make test uses: its data on tmpfs, durability off, with every
// setting scripts/with-test-postgres gives its container, max_connections with them (a fast
// Postgres lets more packages overlap, and 500 ran out). Before, each test's CREATE DATABASE forced a checkpoint and fsync on overlayfs,
// and the stage took 7-10 minutes of every deploy. Nothing here touches production's Postgres.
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
	if !strings.Contains(stage, "go test -tags=lint -count=1 ./...") {
		t.Error("the test stage no longer runs the whole suite uncached (go test -tags=lint -count=1 ./...)")
	}
}

// The build and test stages compile into one Go build cache that outlives the build (a BuildKit
// cache mount), so a deploy recompiles only the packages its commit changed. -count=1 still runs
// every test.
func TestDockerBuildAndTestStagesShareTheGoBuildCache(t *testing.T) {
	t.Parallel()
	mount := regexp.MustCompile(`RUN --mount=type=cache,id=intelligence-gocache,target=/root/\.cache/go-build\b`)
	for _, name := range []string{"build", "test"} {
		stage := dockerStage(t, name)
		if !mount.MatchString(stage) {
			t.Errorf("the %s stage's go RUN does not mount the shared Go build cache", name)
		}
	}
	if !strings.Contains(dockerStage(t, "test"), "GOCACHE=/root/.cache/go-build") {
		t.Error("the test stage does not set GOCACHE to the mounted cache")
	}
}

// The release binaries build at once, not one after another, and a failed one fails the build:
// each is waited for by its PID under set -e.
func TestDockerBuildStageBuildsBinariesInParallel(t *testing.T) {
	t.Parallel()
	stage := dockerStage(t, "build")
	if !strings.Contains(stage, "set -eu") {
		t.Error("the build stage's RUN does not set -eu")
	}
	if !regexp.MustCompile(`go build [^\n]*&`).MatchString(stage) && !regexp.MustCompile(`\) &`).MatchString(stage) {
		t.Error("the build stage does not start its go builds in the background")
	}
	if !regexp.MustCompile(`wait "?\$pid"?`).MatchString(stage) {
		t.Error("the build stage does not wait for each build by its PID, so a failed one would not fail the build")
	}
}
