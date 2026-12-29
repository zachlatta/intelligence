package testshard

import (
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
)

// ciProblems says why CI's test job might not run every shard.
func ciProblems(workflow, makefile string) []string {
	var problems []string
	job := regexp.MustCompile(`(?ms)^  test:\n(.*?)^    steps:`).FindString(workflow)
	shards := regexp.MustCompile(`(?m)^        shard: \[([0-9, ]+)\]$`).FindStringSubmatch(job)
	total := regexp.MustCompile(`(?m)^      TEST_SHARD: ubuntu:\$\{\{ matrix\.shard \}\}/(\d+)$`).FindStringSubmatch(job)
	if shards == nil || total == nil {
		return append(problems, "the test job has no shards")
	}
	var want []string
	for i := range len(strings.Split(shards[1], ",")) {
		want = append(want, fmt.Sprint(i+1))
	}
	if shards[1] != strings.Join(want, ", ") || total[1] != want[len(want)-1] {
		problems = append(problems, fmt.Sprintf("the test job runs shards %s of %s", shards[1], total[1]))
	}
	if !strings.Contains(job, "fail-fast: false") {
		problems = append(problems, "one failed shard stops the others")
	}
	if strings.Contains(job, "exclude:") || strings.Contains(job, "include:") {
		problems = append(problems, "the test job changes its list of shards")
	}
	if strings.Count(makefile, "$(TEST_SHARD_CMD) go test $(GO_TEST_FLAGS) $(TEST_PACKAGES)") != 2 {
		problems = append(problems, "make test-go does not take the shard with and without TEST_DATABASE_URL")
	}
	if !regexp.MustCompile(`(?m)^TEST_SHARD_CMD = \$\(if \$\(TEST_SHARD\),\$\(if \$\(CI\),go run \./cmd/testshard \$\(TEST_SHARD\),\$\(error `).MatchString(makefile) {
		problems = append(problems, "a stray TEST_SHARD could make make test on a host run part of the suite")
	}
	return problems
}

func TestCIRunsEveryShard(t *testing.T) {
	t.Parallel()
	read := func(p string) string {
		b, err := os.ReadFile("../../" + p)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	workflow, makefile := read(".github/workflows/ci.yml"), read("Makefile")
	for _, p := range ciProblems(workflow, makefile) {
		t.Error(p)
	}
	for name, change := range map[string][2]string{
		"a shard left out":     {"shard: [1, 2, ", "shard: [1, "},
		"a shard twice":        {"shard: [1, 2, ", "shard: [1, 1, "},
		"another total":        {"TEST_SHARD: ubuntu:${{ matrix.shard }}/", "TEST_SHARD: ubuntu:${{ matrix.shard }}/1"},
		"Alpine tests twice":   {"TEST_SHARD: ubuntu:", "TEST_SHARD: "},
		"fail-fast":            {"fail-fast: false", "fail-fast: true"},
		"a shard excluded":     {"      fail-fast: false\n", "      fail-fast: false\n      exclude: [{shard: 1}]\n"},
		"a suite not sharded":  {"$(TEST_SHARD_CMD) go test", "go test"},
		"shards outside of CI": {"$(if $(CI),go run ./cmd/testshard $(TEST_SHARD),", "$(if 1,go run ./cmd/testshard $(TEST_SHARD),"},
	} {
		w, m := strings.Replace(workflow, change[0], change[1], 1), strings.Replace(makefile, change[0], change[1], 1)
		if w == workflow && m == makefile {
			t.Errorf("%s: nothing has %q to break", name, change[0])
		} else if len(ciProblems(w, m)) == 0 {
			t.Errorf("%s: no problem found", name)
		}
	}
}
