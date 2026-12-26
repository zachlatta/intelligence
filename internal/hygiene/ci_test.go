package hygiene

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const ciWorkflow = "../../.github/workflows/ci.yml"

// ciOnce lists what CI runs, each in one place: a second one costs minutes and checks nothing new.
// The formal models have no line of their own: make test-race runs them, with -race, as
// internal/workflow's tests.
var ciOnce = map[string]string{
	"the type check":                          "make typecheck",
	"the bundle check":                        "make check-web-dist",
	"the browser script tests":                "make test-web",
	"gofmt, vet and lint, and the race suite": "make ${{ github.job == 'lint' && 'fmt-vet lint' || 'test-race' }}",
	"the image build's test stage":            "docker build --target test ",
	"gitleaks":                                "./gitleaks git . ",
}

// ciConditional has the only steps that may have a condition, each up to its condition and what it
// does: those that keep Go's caches. GitHub counts a skipped job as passed and goes on past a skipped
// step, so a condition anywhere else could turn a check off with CI still green.
var ciConditional = []string{
	`      - name: Go caches, saved after the job
        id: cache
        if: github.ref == 'refs/heads/main' && (matrix.shard || 1) == 1
        uses: actions/cache@`,
	`      - name: Go caches, read only
        if: ${{ !(github.ref == 'refs/heads/main' && (matrix.shard || 1) == 1) }}
        uses: actions/cache/restore@`,
	`      - name: make the next entry
        if: github.ref == 'refs/heads/main' && (matrix.shard || 1) == 1 && steps.cache.outputs.cache-hit != 'true'
        run: |
`,
}

// ciConditionProblems finds a condition on a job, or on a step that is not one of ciConditional, and
// a check that has moved into one of those.
func ciConditionProblems(code string) []string {
	var problems []string
	for _, step := range ciConditional {
		before, after, found := strings.Cut(code, step)
		if !found {
			continue
		}
		body, _, _ := strings.Cut(after, "\n      - ")
		for what, command := range ciOnce {
			if strings.Contains(body, command) {
				problems = append(problems, what+" is in a step that does not always run")
			}
		}
		code = before + after
	}
	for _, m := range regexp.MustCompile(`(?m)^.*\bif["']?[ \t]*:.*$`).FindAllString(code, -1) {
		problems = append(problems, fmt.Sprintf("%q can skip a check, and CI still passes", strings.TrimSpace(m)))
	}
	return problems
}

// ciProblems says what is wrong with CI's jobs: a check that is missing or runs twice, a job that
// can pass without its checks, or a token that can write.
func ciProblems(workflow string) []string {
	var problems []string
	code := regexp.MustCompile(`(?m)^\s*#.*$`).ReplaceAllString(workflow, "")
	for what, command := range ciOnce {
		if n := strings.Count(code, command); n != 1 {
			problems = append(problems, fmt.Sprintf("%s (%s) is there %d times, want once", what, command, n))
		}
	}
	for _, again := range []string{"make test\n", "make lint", "TestFormalModel"} {
		if strings.Contains(code, again) {
			problems = append(problems, fmt.Sprintf("%q runs checks another job has", strings.TrimSpace(again)))
		}
	}
	for _, job := range []string{"test", "web", "lint", "docker-test", "secrets"} {
		if !strings.Contains(code, "\n  "+job+":\n") {
			problems = append(problems, "there is no job "+job)
		}
	}
	if !regexp.MustCompile(`(?m)^    steps: &go_steps$`).MatchString(code) || strings.Count(code, "    steps: *go_steps\n") != 1 {
		problems = append(problems, "the lint job does not share the test job's steps")
	}
	if strings.Contains(code, "continue-on-error") {
		problems = append(problems, "continue-on-error lets a failed check pass")
	}
	// Go remembers a passing test by the files it read. Every CI run runs every test.
	if !strings.Contains(code, "run: GOFLAGS=-count=1 make ") {
		problems = append(problems, "the Go checks may take a result from Go's test cache (no -count=1)")
	}
	problems = append(problems, ciConditionProblems(code)...)
	return append(problems, workflowProblems(code)...)
}

// workflowProblems checks what holds for every workflow of a public repository: a read-only token,
// no secrets, and actions from anyone but GitHub pinned by commit.
func workflowProblems(code string) []string {
	var problems []string
	if !strings.Contains(code, "\npermissions:\n  contents: read\njobs:\n") || strings.Count(code, "permissions:") != 1 {
		problems = append(problems, "the token is not read-only for the whole workflow")
	}
	if strings.Contains(code, "secrets.") || strings.Contains(code, "pull_request_target") {
		problems = append(problems, "it can reach secrets")
	}
	for _, m := range regexp.MustCompile(`uses:\s*(\S+)`).FindAllStringSubmatch(code, -1) {
		if !strings.HasPrefix(m[1], "actions/") && !regexp.MustCompile(`@[0-9a-f]{40}$`).MatchString(m[1]) {
			problems = append(problems, m[1]+" is not pinned by commit")
		}
	}
	return problems
}

func TestCIRunsEachCheckOnce(t *testing.T) {
	t.Parallel()
	b, err := os.ReadFile(ciWorkflow)
	if err != nil {
		t.Fatal(err)
	}
	workflow := string(b)
	for _, p := range ciProblems(workflow) {
		t.Errorf("ci.yml: %s", p)
	}
	for name, change := range map[string][2]string{
		"a check gone":            {"run: make check-web-dist", "run: true"},
		"lint gone":               {"'fmt-vet lint'", "'fmt-vet'"},
		"a check twice":           {"run: make typecheck", "run: make typecheck && make typecheck"},
		"the suite whole again":   {"run: make test-web", "run: make test-web\n      - run: make test"},
		"a commented-out check":   {"        run: make test-web", "        # run: make test-web"},
		"a job gone":              {"\n  secrets:\n", "\n  other:\n"},
		"steps not shared":        {"steps: *go_steps", "steps: []"},
		"failures ignored":        {"    runs-on: ubuntu-latest\n", "    runs-on: ubuntu-latest\n    continue-on-error: true\n"},
		"the lint job off":        {"\n  lint:\n", "\n  lint:\n    if: false\n"},
		"the Docker job off":      {"\n  docker-test:\n", "\n  docker-test:\n    if: ${{ github.event_name == 'push' }}\n"},
		"a quoted condition":      {"\n  web:\n", "\n  web:\n    \"if\": false\n"},
		"a check step off":        {"      - name: type-check internal/web\n", "      - name: type-check internal/web\n        if: false\n"},
		"the Go checks off":       {"        run: GOFLAGS=-count=1 make ", "        if: false\n        run: GOFLAGS=-count=1 make "},
		"another cache condition": {"      - name: type-check internal/web\n", "      - name: make the next entry\n        if: always()\n        run: |\n          true\n      - name: type-check internal/web\n"},
		"a check in a cache step": {"      - name: type-check internal/web\n        run: ", ciConditional[2] + "          "},
		"cached test results":     {"GOFLAGS=-count=1 ", ""},
		"a token that writes":     {"contents: read", "contents: write"},
		"a job's own permissions": {"    runs-on: ubuntu-latest\n", "    permissions: write-all\n    runs-on: ubuntu-latest\n"},
		"a secret":                {"persist-credentials: false", "token: ${{ secrets.TOKEN }}"},
		"an action by tag":        {"oven-sh/setup-bun@0c5077e51419868618aeaa5fe8019c62421857d6", "oven-sh/setup-bun@v2"},
	} {
		broken := strings.Replace(workflow, change[0], change[1], 1)
		if broken == workflow {
			t.Errorf("%s: ci.yml has no %q to break", name, change[0])
		} else if len(ciProblems(broken)) == 0 {
			t.Errorf("%s: no problem found", name)
		}
	}
}

func TestWorkflowsHaveAReadOnlyTokenAndPinnedActions(t *testing.T) {
	t.Parallel()
	files, err := filepath.Glob("../../.github/workflows/*")
	if err != nil || len(files) < 2 {
		t.Fatalf("found workflows %v (%v)", files, err)
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range workflowProblems(regexp.MustCompile(`(?m)^\s*#.*$`).ReplaceAllString(string(b), "")) {
			t.Errorf("%s: %s", filepath.Base(f), p)
		}
	}
}
