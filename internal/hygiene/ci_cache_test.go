package hygiene

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

const (
	cacheSaver = "github.ref == 'refs/heads/main' && (matrix.shard || 1) == 1"
	cacheKey   = "go-${{ github.job }}-${{ runner.os }}-${{ runner.arch }}-"
)

// ciCacheProblems says what would leave CI's Go caches behind main, or let them outgrow GitHub's
// 10 GB for a repository. An entry never changes once it is saved, so the key has the date in it, in
// steps of two days: the first green run on main in each saves a new entry from the newest before it.
// GitHub drops an entry 7 days after its last use, so each of the two jobs has at most 5.
func ciCacheProblems(workflow string) []string {
	var problems []string
	check := func(ok bool, problem string) {
		if !ok {
			problems = append(problems, problem)
		}
	}
	check(strings.Contains(workflow, "\n          cache: false\n"), "setup-go keeps a cache of its own, which changes only with go.sum")
	check(strings.Contains(workflow, `run: echo "date=$(($(date +%s) / 172800))" >> "$GITHUB_OUTPUT"`), "there is no date for the key")
	check(strings.Contains(workflow, "\n          key: "+cacheKey+"${{ steps.date.outputs.date }}\n"), "the key does not change every two days")
	check(strings.Contains(workflow, "\n          restore-keys: "+cacheKey+"\n"), "a new entry does not start from the newest entry")
	for _, dir := range []string{"~/.cache/go-build", "~/.cache/golangci-lint", "~/go/pkg/mod"} {
		check(strings.Contains(workflow, "\n            "+dir+"\n"), dir+" is not kept")
	}
	pinned := regexp.MustCompile(`uses: actions/cache(/restore)?@([0-9a-f]{40}) # v\d+\.\d+\.\d+\n`).FindAllStringSubmatch(workflow, -1)
	check(len(pinned) == 2 && pinned[0][2] == pinned[1][2] && strings.Count(workflow, "uses: actions/cache") == 2,
		"the cache action is not there twice, pinned to one commit (once to save, once to read)")
	check(strings.Contains(workflow, "if: "+cacheSaver+"\n        uses: actions/cache@"), "more than one job on main saves an entry")
	check(strings.Contains(workflow, "if: ${{ !("+cacheSaver+") }}\n        uses: actions/cache/restore@"), "the other jobs do not read the cache, or save it too")
	check(strings.Contains(workflow, "if: "+cacheSaver+" && steps.cache.outputs.cache-hit != 'true'\n"), "a new entry is not trimmed and filled")
	check(strings.Contains(workflow, "-exec rm -rf {} +"), "a new entry keeps what the last one no longer used, and grows")
	check(strings.Contains(workflow, "go list -race -trimpath -test -deps -export ./..."), "a new entry lacks the packages the saving job does not test")
	return problems
}

func TestCICachesFollowMainAndStaySmall(t *testing.T) {
	t.Parallel()
	b, err := os.ReadFile("../../.github/workflows/ci.yml")
	if err != nil {
		t.Fatal(err)
	}
	workflow := string(b)
	for _, p := range ciCacheProblems(workflow) {
		t.Errorf("ci.yml: %s", p)
	}
	for name, change := range map[string][2]string{
		"setup-go's own cache":      {"cache: false", "cache: true"},
		"a key that stays":          {"-${{ steps.date.outputs.date }}", "-${{ hashFiles('go.sum') }}"},
		"an entry for every commit": {"-${{ steps.date.outputs.date }}", "-${{ github.sha }}"},
		"a cold start every time":   {"          restore-keys: ", "          # restore-keys: "},
		"no lint cache":             {"            ~/.cache/golangci-lint\n", ""},
		"a tag for the action":      {"actions/cache@0057852bfaa89a56745cba8c7296529d2fc39830", "actions/cache@v4"},
		"branches that save":        {"github.ref == 'refs/heads/main' && ", ""},
		"every shard saving":        {" && (matrix.shard || 1) == 1", ""},
		"nothing trimmed":           {"-exec rm -rf {} +", "-print"},
		"nothing filled":            {"go list -race", "true go list"},
	} {
		if broken := strings.Replace(workflow, change[0], change[1], 1); broken == workflow {
			t.Errorf("%s: ci.yml has no %q to break", name, change[0])
		} else if len(ciCacheProblems(broken)) == 0 {
			t.Errorf("%s: no problem found", name)
		}
	}
}
