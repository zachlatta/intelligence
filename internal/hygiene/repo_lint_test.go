//go:build lint

package hygiene

import (
	"bytes"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
)

// The repository is public: none of its files may carry a private address, tailnet name,
// home-directory path, personal email or credential.
func TestRepositoryIsClean(t *testing.T) {
	t.Parallel()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("repository root not found at %s: %v", root, err)
	}
	findings, err := ScanTree(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range findings {
		t.Errorf("%s", f)
	}
}

// Agent output is not the repository's to publish: a tracked work/ or scratch folder, or a data
// file, would put reports, metrics or exports on a public GitHub. The Dockerfile's test stage
// has no .git (.dockerignore), so this check runs in make test and CI.
func TestRepositoryTracksNoAgentOutput(t *testing.T) {
	t.Parallel()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, ".git")); err != nil {
		t.Skip("no .git here (the Dockerfile's test stage): CI and make test run this check")
	}
	tracked, err := TrackedOutput(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range tracked {
		t.Errorf("%s: agent output or data file tracked in a public repository; keep it in .factory-scratch/ and deliver it privately", p)
	}
}

// This branch's commits not yet on origin/main add no agent output, even ones deleted later.
func TestOutgoingCommitsAddNoAgentOutput(t *testing.T) {
	t.Parallel()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	if err := exec.Command("git", "-C", root, "rev-parse", "--verify", "-q", "origin/main").Run(); err != nil {
		t.Skip("no origin/main here (the Dockerfile's test stage, a shallow CI checkout)")
	}
	got, err := OutgoingOutput(root, "origin/main")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range got {
		t.Errorf("%s: added by a commit not yet on origin/main; rewrite that commit before pushing", p)
	}
}

// Tests keep their scratch in t.TempDir, outside the repository. A test that makes and removes a
// directory under the repository's .factory-scratch/ changes that directory's listing, which Go's
// test cache records: every run would then re-run the tests (and lint) that saw the old listing.
func TestNoTestWritesScratchInsideTheRepository(t *testing.T) {
	t.Parallel()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	inRepo := regexp.MustCompile(`filepath\.Join\("\.\.", "\.\.", "\.factory-scratch"|"\.\./\.\./\.factory-scratch`)
	for _, dir := range []string{"cmd", "internal", "deploy"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, "_test.go") {
				return err
			}
			src, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			for i, line := range strings.Split(string(src), "\n") {
				if inRepo.MatchString(line) {
					rel, _ := filepath.Rel(root, path)
					t.Errorf("%s:%d puts test scratch in the repository's .factory-scratch/; use t.TempDir(): %s", rel, i+1, strings.TrimSpace(line))
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

// Go's test cache keys a listed directory on the modification time of each entry, subdirectories
// too, so an internal/web test that lists its own directory runs the package's tests again after any
// save in internal/web/browsertest. They read sourceFiles, an embed.FS, instead.
func TestWebTestsDoNotListTheirOwnDirectory(t *testing.T) {
	t.Parallel()
	files, err := filepath.Glob("../../internal/web/*_test.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("found no internal/web tests: %v", err)
	}
	lists := regexp.MustCompile(`(?:ReadDir|WalkDir|Walk|DirFS)\("\."|Glob\("[^"/]*\*[^"/]*"\)`)
	for _, name := range files {
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(src), "\n") {
			if lists.MatchString(line) && !strings.Contains(line, "sourceFiles") {
				t.Errorf("%s:%d lists internal/web itself; use sourceFiles: %s", filepath.Base(name), i+1, strings.TrimSpace(line))
			}
		}
	}
}

// make lint runs the lint-tagged tests by name (LINT_TESTS); one left off that list never runs.
func TestMakeLintRunsEveryLintTest(t *testing.T) {
	t.Parallel()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	makefile, err := os.ReadFile(filepath.Join(root, "Makefile"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^LINT_TESTS := \^\(([^)]*)\)\$\$$`).FindSubmatch(makefile)
	if m == nil {
		t.Fatal("no LINT_TESTS := ^(...)$$ line in the Makefile")
	}
	listed := map[string]bool{}
	for _, name := range strings.Split(string(m[1]), "|") {
		listed[name] = true
	}
	testFunc := regexp.MustCompile(`(?m)^func (Test\w+)\(t \*testing\.T\)`)
	found := 0
	for _, dir := range []string{"internal/hygiene", "internal/dbtest", "internal/preflight"} {
		files, err := filepath.Glob(filepath.Join(root, dir, "*_test.go"))
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			src, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.HasPrefix(src, []byte("//go:build lint\n")) {
				continue
			}
			for _, fn := range testFunc.FindAllSubmatch(src, -1) {
				found++
				if !listed[string(fn[1])] {
					rel, _ := filepath.Rel(root, f)
					t.Errorf("%s: %s is lint-tagged but not in the Makefile's LINT_TESTS, so make lint never runs it", rel, fn[1])
				}
			}
		}
	}
	if found == 0 {
		t.Fatal("found no lint-tagged tests: the scan is broken")
	}
}

func TestNoRestatingDocComments(t *testing.T) {
	t.Parallel()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, dir := range []string{"cmd", "internal"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") {
				return err
			}
			paths = append(paths, path)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	// Parse on every CPU; report in walk order.
	msgs := make([][]string, len(paths))
	errs := make([]error, len(paths))
	next := make(chan int)
	var wg sync.WaitGroup
	for range runtime.GOMAXPROCS(0) {
		wg.Go(func() {
			for i := range next {
				b, err := os.ReadFile(paths[i])
				if err != nil {
					errs[i] = err
					continue
				}
				rel, _ := filepath.Rel(root, paths[i])
				msgs[i] = checkRestatingDocComments(rel, string(b))
			}
		})
	}
	for i := range paths {
		next <- i
	}
	close(next)
	wg.Wait()
	for i := range paths {
		if errs[i] != nil {
			t.Fatal(errs[i])
		}
		for _, msg := range msgs[i] {
			t.Error(msg)
		}
	}
}

// No page formats a clock time on the server: every one goes through localTime, so it shows in the
// reader's zone. Text other packages store or return for pages to show (an error, a reason) names
// an instant in RFC 3339, UTC, which localText shows locally. A new template, handler or package
// that formats a clock time fails here.
func TestNoServerFormattedClockTimes(t *testing.T) {
	t.Parallel()
	clock := regexp.MustCompile(`15:04|"Mon Jan|"Jan 2|\bMST\b|time\.(DateTime|Kitchen|Stamp\w*|ANSIC|UnixDate|RubyDate|RFC822\w*|RFC850|RFC1123\w*)\b|` +
		`toISOString\(\)\.replace\("T"|toISOString\(\)\.slice\(0, 16\)`)
	// what is never shown on a page: localtime.go holds the fallback layouts, and the host client's
	// enrollment code is logged on the host itself, in that host's zone; hostwatch writes phone
	// notifications, read on the phone in NOTIFY_TIME_ZONE (the banner formats its own times in the browser);
	// owner_time.go tells a bot, in its prompt, the time in the zone the owner's own browser reported;
	// sessionnotice.go writes phone notifications in that zone
	// watched.go is a browser test's, whose failure output has the driver's times beside the server's
	allowed := map[string]bool{
		filepath.Join("..", "web", "localtime.go"):       true,
		filepath.Join("..", "hostclient", "keys.go"):     true,
		filepath.Join("..", "hostwatch", "hostwatch.go"): true,
		filepath.Join("..", "bot", "owner_time.go"):      true,

		filepath.Join("..", "devbox", "sessionnotice.go"):   true,
		filepath.Join("..", "web", "webtest", "watched.go"): true,
	}
	for _, root := range []string{"..", filepath.Join("..", "..", "cmd")} {
		err := filepath.WalkDir(root, func(f string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				return nil
			}
			if strings.HasSuffix(f, "_test.go") || allowed[f] ||
				!(strings.HasSuffix(f, ".go") || strings.HasSuffix(f, ".html") || strings.HasSuffix(f, ".js")) {
				return nil
			}
			b, err := os.ReadFile(f)
			if err != nil {
				return err
			}
			// Fast literal prefilter avoids running the 12-way NFA regexp on files that cannot match.
			matched := false
			for _, lit := range [][]byte{
				[]byte("15:04"), []byte(`"Mon Jan`), []byte(`"Jan 2`), []byte("MST"),
				[]byte("time.DateTime"), []byte("time.Kitchen"), []byte("time.Stamp"),
				[]byte("time.ANSIC"), []byte("time.UnixDate"), []byte("time.RubyDate"),
				[]byte("time.RFC822"), []byte("time.RFC850"), []byte("time.RFC1123"),
				[]byte("toISOString"),
			} {
				if bytes.Contains(b, lit) {
					matched = true
					break
				}
			}
			if !matched || !clock.Match(b) {
				return nil
			}
			for i, line := range strings.Split(string(b), "\n") {
				if clock.MatchString(line) {
					t.Errorf("%s:%d formats a clock time on the server; use localTime (internal/web/localtime.go), or RFC 3339 in UTC for text a page shows: %s",
						f, i+1, strings.TrimSpace(line))
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}
