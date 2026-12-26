package hygiene

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// dockerShardProblems says what could let part of the suite pass for all of it. The image takes
// /tests-passed from the test stage, so a build that makes it must have run every test.
func dockerShardProblems(dockerfile, workflow string) []string {
	var problems []string
	check := func(ok bool, problem string) {
		if !ok {
			problems = append(problems, problem)
		}
	}
	check(strings.Contains(dockerfile, "\nARG TEST_SHARD=\n") && strings.Count(dockerfile, "ARG TEST_SHARD") == 1 &&
		!strings.Contains(dockerfile, "ENV TEST_SHARD"), "the image build does not run every test by default")
	check(strings.Count(dockerfile, "touch /tests-passed") == 1 && strings.Contains(dockerfile, "\nCOPY --from=test /tests-passed "),
		"the image does not need the test stage's /tests-passed, made in one place")
	job := regexp.MustCompile(`(?ms)^  docker-test:\n(.*?)(?:^  \S|\z)`).FindString(workflow)
	check(strings.Contains(job, "fail-fast: false") && strings.Contains(job, "\n        shard: [1, 2, 3]\n") &&
		!strings.Contains(job, "exclude:") && !strings.Contains(job, "include:") &&
		strings.Contains(job, "\n        run: docker build --target test --build-arg TEST_SHARD=${{ matrix.shard }}/3 --output type=cacheonly .\n"),
		"CI does not run every shard of the test stage")
	return problems
}

// testStageScript is the shell script of the test stage's RUN.
func testStageScript(t *testing.T, dockerfile string) string {
	t.Helper()
	m := regexp.MustCompile(`(?s)\n    set -eu; \\\n.*?touch /tests-passed\n`).FindString(dockerfile)
	if m == "" {
		t.Fatal("the test stage's RUN does not go from set -eu to touch /tests-passed")
	}
	return strings.ReplaceAll(m, "\\\n", "") // as Docker joins them
}

type stageRun struct {
	log              string // the go commands it ran
	marker, binaries bool
	err              error
}

// runTestStage runs the test stage's script with stand-ins for go and Postgres.
func runTestStage(t *testing.T, script, shard string, tool bool, testExit string) stageRun {
	t.Helper()
	dir := t.TempDir()
	for path, text := range map[string]string{
		"bin/chown": "exit 0", "bin/su": "exit 0", "bin/du": "echo 1 x",
		"bin/go": `echo "go $*" >> "$STAGE_LOG"
case "$1" in
  env) if [ "$2" = GOOS ]; then echo linux; else echo amd64; fi ;;
  build) while [ "$1" != -o ]; do shift; done; echo binary > "$2" ;;
  test | run) exit "$TEST_EXIT" ;;
esac`,
	} {
		path = filepath.Join(dir, path)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("#!/bin/sh\n"+text+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	src := filepath.Join(dir, "src")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	if tool {
		if err := os.MkdirAll(filepath.Join(src, "cmd/testshard"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	script = strings.NewReplacer("/out/", dir+"/out/", "/tests-passed", dir+"/tests-passed").Replace(script)
	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", script)
	cmd.Dir = src
	cmd.Env = []string{"PATH=" + dir + "/bin:" + os.Getenv("PATH"), "STAGE_LOG=" + dir + "/log", "TEST_EXIT=" + testExit,
		"SOURCE_COMMIT=dev", "TEST_SHARD=" + shard}
	out, err := cmd.CombinedOutput()
	t.Logf("shard %q: %v %s", shard, err, out)
	log, readErr := os.ReadFile(dir + "/log")
	if readErr != nil {
		t.Fatal(readErr)
	}
	exists := func(p string) bool { _, err := os.Stat(filepath.Join(dir, p)); return err == nil }
	return stageRun{log: string(log), marker: exists("tests-passed"), binaries: exists("out/intelligence"), err: err}
}

func TestOnlyTheWholeSuiteMakesTheImage(t *testing.T) {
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
		"a shard by default":     {"\nARG TEST_SHARD=\n", "\nARG TEST_SHARD=1/3\n"},
		"a shard from ENV":       {"\nARG TEST_SHARD=\n", "\nARG TEST_SHARD=\nENV TEST_SHARD=1/3\n"},
		"a second marker":        {"    set -eu; \\\n", "    set -eu; touch /tests-passed; \\\n"},
		"an image without tests": {"COPY --from=test /tests-passed ", "# COPY --from=test /tests-passed "},
		"a shard left out":       {"shard: [1, 2, 3]\n", "shard: [1, 2]\n"},
		"another total":          {"matrix.shard }}/3 --output", "matrix.shard }}/4 --output"},
	} {
		d, w := strings.Replace(dockerfile, change[0], change[1], 1), strings.Replace(workflow, change[0], change[1], 1)
		if d == dockerfile && w == workflow {
			t.Errorf("%s: nothing has %q to break", name, change[0])
		} else if len(dockerShardProblems(d, w)) == 0 {
			t.Errorf("%s: no problem found", name)
		}
	}

	script := testStageScript(t, dockerfile)
	whole := runTestStage(t, script, "", true, "0")
	wholeTests := regexp.MustCompile(`(?m)^go test -tags=lint -count=1 .* \./\.\.\.$`).FindString(whole.log)
	if whole.err != nil || !whole.marker || !whole.binaries || wholeTests == "" || strings.Contains(whole.log, "testshard") || strings.Count(whole.log, "go build ") != 4 {
		t.Errorf("without a shard, the test stage does not run every test and make the binaries: %+v", whole)
	}
	for _, c := range []struct {
		shard  string
		builds int
	}{{"1/3", 4}, {"2/3", 0}, {"3/3", 0}} {
		got := runTestStage(t, script, c.shard, true, "0")
		if got.err != nil || got.marker || got.binaries {
			t.Errorf("shard %s passes for the whole suite: %+v", c.shard, got)
		}
		if want := "go run ./cmd/testshard -first 160 " + c.shard + " " + wholeTests + "\n"; !strings.Contains(got.log, want) || strings.Count(got.log, "go build ") != c.builds {
			t.Errorf("shard %s ran\n%swant %d builds and\n%s", c.shard, got.log, c.builds, want)
		}
	}
	// Without the tool, a shard runs everything, and still does not make the marker.
	if got := runTestStage(t, script, "2/3", false, "0"); got.err != nil || got.marker || !strings.Contains(got.log, "\n"+wholeTests+"\n") && !strings.HasPrefix(got.log, wholeTests+"\n") {
		t.Errorf("without cmd/testshard: %+v", got)
	}
	for _, shard := range []string{"", "1/3", "2/3"} {
		if got := runTestStage(t, script, shard, true, "1"); got.err == nil || got.marker {
			t.Errorf("shard %q with a failed test: %+v", shard, got)
		}
	}
	// The runs above notice a script that lets a shard through.
	leaky := strings.Replace(dockerfile, "    [ -z \"$TEST_SHARD\" ] || exit 0; \\\n", "", 1)
	if got := runTestStage(t, testStageScript(t, leaky), "1/3", true, "0"); leaky == dockerfile || !got.marker {
		t.Errorf("the check does not see a shard that makes the marker: %+v", got)
	}
}
