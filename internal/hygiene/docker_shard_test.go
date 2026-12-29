package hygiene

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// dockerShardProblems says what could let part of the suite pass for all of it in the test stage.
func dockerShardProblems(dockerfile, workflow string) []string {
	var problems []string
	check := func(ok bool, problem string) {
		if !ok {
			problems = append(problems, problem)
		}
	}
	check(strings.Contains(dockerfile, "\nARG TEST_SHARD=\n") && strings.Count(dockerfile, "ARG TEST_SHARD") == 1 &&
		!strings.Contains(dockerfile, "ENV TEST_SHARD"), "the test stage does not run every test by default")
	_, stage, _ := strings.Cut(dockerfile, " AS test\n")
	stage, _, _ = strings.Cut(stage, "\nFROM ")
	for _, tool := range []string{"bash", "git"} {
		check(regexp.MustCompile(`(?m)^RUN apk add --no-cache .*\b`+tool+`\b`).MatchString(stage),
			"the test stage needs "+tool+" for the shell script tests")
	}
	job := regexp.MustCompile(`(?ms)^  docker-test:\n(.*?)(?:^  \S|\z)`).FindString(workflow)
	check(!strings.Contains(job, "matrix:") &&
		strings.Contains(job, "\n        run: docker build --target test --build-arg TEST_SHARD=alpine --output type=cacheonly .\n"),
		"CI must run the Alpine tests exactly once")
	return problems
}

// testStageScript is the shell script of the test stage's RUN.
func testStageScript(t *testing.T, dockerfile string) string {
	t.Helper()
	m := regexp.MustCompile(`(?s)\n    set -eu; \\\n    chown postgres.*?KiB"\n`).FindString(dockerfile)
	if m == "" {
		t.Fatal("the test stage's RUN does not go from set -eu to the size of its Postgres")
	}
	return strings.ReplaceAll(m, "\\\n", "") // as Docker joins them
}

// runTestStage runs the test stage's script with stand-ins for go and Postgres, and returns the go
// commands it ran.
func runTestStage(t *testing.T, script, shard string, tool bool, testExit string) (string, error) {
	t.Helper()
	dir := t.TempDir()
	for name, text := range map[string]string{"chown": "exit 0", "su": "exit 0", "du": "echo 1 x",
		"go": `echo "go $*" >> "$STAGE_LOG"; exit "$TEST_EXIT"`} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+text+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	src := filepath.Join(dir, "src")
	made := src
	if tool {
		made = filepath.Join(src, "cmd/testshard")
	}
	if err := os.MkdirAll(made, 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", script)
	cmd.Dir = src
	cmd.Env = []string{"PATH=" + dir + ":" + os.Getenv("PATH"), "STAGE_LOG=" + dir + "/log", "TEST_EXIT=" + testExit, "TEST_SHARD=" + shard}
	out, err := cmd.CombinedOutput()
	t.Logf("shard %q: %v %s", shard, err, out)
	log, readErr := os.ReadFile(dir + "/log")
	if readErr != nil {
		t.Fatal(readErr)
	}
	return string(log), err
}

func TestTheTestStageRunsEveryTestOrItsShard(t *testing.T) {
	t.Parallel()
	read := func(p string) string {
		b, err := os.ReadFile("../../" + p)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	dockerfile, workflow := read("Dockerfile"), read(".github/workflows/ci.yml")
	for _, p := range dockerShardProblems(dockerfile, workflow) {
		t.Error(p)
	}
	for name, change := range map[string][2]string{
		"a shard by default": {"\nARG TEST_SHARD=\n", "\nARG TEST_SHARD=1/3\n"},
		"a shard from ENV":   {"\nARG TEST_SHARD=\n", "\nARG TEST_SHARD=\nENV TEST_SHARD=1/3\n"},
		"whole suite twice":  {"--build-arg TEST_SHARD=alpine ", ""},
		"Alpine matrix":      {"  docker-test:\n", "  docker-test:\n    strategy:\n      matrix: {shard: [1, 2]}\n"},
		"no bash":            {"--no-cache bash ", "--no-cache "},
	} {
		d, w := strings.Replace(dockerfile, change[0], change[1], 1), strings.Replace(workflow, change[0], change[1], 1)
		if d == dockerfile && w == workflow {
			t.Errorf("%s: nothing has %q to break", name, change[0])
		} else if len(dockerShardProblems(d, w)) == 0 {
			t.Errorf("%s: no problem found", name)
		}
	}

	script := testStageScript(t, dockerfile)
	whole, err := runTestStage(t, script, "", true, "0")
	if err != nil || !regexp.MustCompile(`^go test -tags=lint -count=1 .* \./\.\.\.\n$`).MatchString(whole) {
		t.Errorf("without a shard, the test stage ran %q (%v)", whole, err)
	}
	if got, err := runTestStage(t, script, "alpine", true, "0"); err != nil || got != "go run ./cmd/testshard alpine "+whole {
		t.Errorf("Alpine shard ran %q (%v)", got, err)
	}
	// Without the tool, a shard runs everything.
	if got, err := runTestStage(t, script, "2/3", false, "0"); err != nil || got != whole {
		t.Errorf("without cmd/testshard it ran %q (%v)", got, err)
	}
	for _, shard := range []string{"", "alpine"} {
		if _, err := runTestStage(t, script, shard, true, "1"); err == nil {
			t.Errorf("shard %q passes with a failed test", shard)
		}
	}
}
