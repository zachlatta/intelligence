package testshard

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

func TestParseShard(t *testing.T) {
	t.Parallel()
	if s, err := parseShard("2/4"); err != nil || s != (shard{2, 4}) {
		t.Errorf("2/4 = %v, %v", s, err)
	}
	for _, bad := range []string{"", " ", "1", "0/4", "5/4", "-1/4", "1/0", "1/4 ", "1/4/4", "a/b", "01/4", "+1/4"} {
		if s, err := parseShard(bad); err == nil {
			t.Errorf("%q = %v, want an error", bad, s)
		}
	}
}

// Every package that is not split is in one shard and every split one in all of them, whatever the
// shard count, new packages (no weight) too.
func TestEveryPackageIsInOneShard(t *testing.T) {
	t.Parallel()
	const module = "example.com/app"
	pkgs := []string{module, module + "/cmd/new", module + "/other/internal/web2"}
	for p := range weights {
		pkgs = append(pkgs, module+"/"+p)
	}
	for total := 1; total <= 12; total++ {
		seen := map[string]int{}
		for i := 1; i <= total; i++ {
			for _, p := range packagesFor(shard{i, total}, module, pkgs) {
				seen[p]++
			}
		}
		for _, p := range pkgs {
			want := 1
			if slices.Contains(split, strings.TrimPrefix(p, module+"/")) {
				want = total
			}
			if seen[p] != want {
				t.Errorf("%d shards: %s is in %d, want %d", total, p, seen[p], want)
			}
		}
		if len(seen) != len(pkgs) {
			t.Errorf("%d shards: %d packages, want %d", total, len(seen), len(pkgs))
		}
	}
}

// The slowest packages come first (go test starts them in this order).
func TestPackagesAreSlowestFirstAndBalanced(t *testing.T) {
	t.Parallel()
	var pkgs []string
	for p := range weights {
		pkgs = append(pkgs, "example.com/app/"+p)
	}
	load := func(i int) (sum int) {
		for _, p := range packagesFor(shard{i, 4}, "example.com/app", pkgs) {
			if dir := strings.TrimPrefix(p, "example.com/app/"); !slices.Contains(split, dir) {
				sum += weights[dir]
			}
		}
		return sum
	}
	if got := packagesFor(shard{1, 4}, "example.com/app", pkgs); got[0] != "example.com/app/internal/web" {
		t.Errorf("the slowest package is not first: %v", got)
	}
	low, high := load(1), load(1)
	for i := 2; i <= 4; i++ {
		low, high = min(low, load(i)), max(high, load(i))
	}
	if high-low > 20 {
		t.Errorf("the shards' whole packages take from %d to %d", low, high)
	}
}

func TestEveryTestIsInOneShard(t *testing.T) {
	t.Parallel()
	var names []string
	for i := range 101 {
		names = append(names, fmt.Sprintf("Test%d", i))
	}
	for total := 1; total <= 12; total++ {
		var joined []string
		for i := 1; i <= total; i++ {
			part := testsFor(shard{i, total}, names)
			if len(part) < 101/total || len(part) > 101/total+1 {
				t.Errorf("shard %d/%d has %d tests", i, total, len(part))
			}
			joined = append(joined, part...)
		}
		slices.Sort(joined)
		if want := slices.Sorted(slices.Values(names)); !slices.Equal(joined, want) {
			t.Errorf("%d shards joined are not the tests: %v", total, joined)
		}
	}
}

// The static BusyBox check cannot see shell code embedded in Go. Keep a real
// execution of each of these scripts on Alpine, including the tools they call.
func TestAlpineRunsShellScripts(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ pkg, test string }{
		{"internal/runner", "TestNewCommandIDTerminatesPriorAttemptAndRespectsPIDSafety"},
		{"internal/runner", "TestLandRebuildsConflictingBuiltFiles"},
		{"internal/runner", "TestTrainGuardProbe"},
		{"internal/hostclient", "TestPublicWorktreeGetsTheHostsHooks"},
		{"internal/hygiene", "TestSkipUnchangedSeesAnyName"},
		{"internal/sshaccess", "TestWrapRunsTheCommandVerbatimUnderSh"},
		{"internal/dbtest", "TestWithTestPostgresOneShotContainersKeepTheirAddress"},
		{"internal/dbtest", "TestWithTestPostgresWarmContainerKeepsItsAddress"},
		{"internal/dbtest", "TestWithTestPostgresWithoutItsOwnNetwork"},
	} {
		if !slices.Contains(alpineTests[tc.pkg], tc.test) {
			t.Errorf("%s/%s needs to run under BusyBox", tc.pkg, tc.test)
		}
	}
}

func TestParseTestsRefusesWhatItCannotRead(t *testing.T) {
	t.Parallel()
	got, err := parseTests("TestA\nFuzzB\nExampleC_d\nBenchmarkÉ\nTest\n")
	if err != nil || !slices.Equal(got, []string{"TestA", "FuzzB", "ExampleC_d", "BenchmarkÉ", "Test"}) {
		t.Errorf("parseTests = %v, %v", got, err)
	}
	for _, bad := range []string{"", "\n", "TestA\nstarting\n", "TestA\nTestA\n", "TestA|TestB\n"} {
		if got, err := parseTests(bad); err == nil {
			t.Errorf("parseTests(%q) = %v, want an error", bad, got)
		}
	}
}

// Real go test runs of a throwaway module: the shards together run each of its tests once, a
// split package's too, and one failing test fails its shard and no other.
func TestShardsRunAModulesTestsOnce(t *testing.T) {
	t.Parallel()
	bin := filepath.Join(t.TempDir(), "testshard")
	if out, err := exec.CommandContext(t.Context(), "go", "build", "-o", bin, "../../cmd/testshard").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	dir := t.TempDir()
	want := map[string]int{}
	write := func(path, text string) {
		path = filepath.Join(dir, path)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module example.com/app\n\ngo 1.27\n")
	for pkg, n := range map[string]int{"internal/web": 7, "internal/bot": 1, "internal/web/browsertest": 2, "cmd/app": 2} {
		text := "package app\n\nimport (\n\t\"os\"\n\t\"testing\"\n)\n"
		for i := range n {
			name := fmt.Sprintf("Test_%s%d", filepath.Base(pkg), i)
			text += fmt.Sprintf("\nfunc %s(t *testing.T) {\n\tif os.Getenv(\"BREAK\") == t.Name() {\n\t\tt.Fatal(\"broken\")\n\t}\n\tt.Run(\"sub\", func(t *testing.T) {})\n}\n", name)
			want[name]++
		}
		write(pkg+"/app_test.go", text)
	}
	write("internal/preflight/app_test.go", `package preflight
import "testing"
func TestBusyBoxRejectsEveryOptionPreflightFlags(t *testing.T) {}
func TestBunFetchesWithWget(t *testing.T) {}
func TestNew(t *testing.T) {}
`)
	write("internal/preflight/lint_test.go", `//go:build lint

package preflight
import "testing"
func TestLintOnly(t *testing.T) {}
`)
	const busybox = "TestBusyBoxRejectsEveryOptionPreflightFlags"
	const wget = "TestBunFetchesWithWget"
	want[busybox], want[wget], want["TestNew"] = 1, 1, 1
	run := func(shard, broken string, flags ...string) (string, error) {
		args := append([]string{shard, "go", "test", "-count=1"}, append(flags, "./internal/web", "./...")...)
		cmd := exec.CommandContext(t.Context(), bin, args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "BREAK="+broken, "GOFLAGS=", "GOWORK=off")
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	ran, listed, failures := map[string]int{}, map[string]int{}, 0
	for i := 1; i <= 3; i++ {
		shard := fmt.Sprintf("%d/3", i)
		out, err := run(shard, "", "-v")
		if err != nil {
			t.Fatalf("shard %s: %v\n%s", shard, err, out)
		}
		for _, m := range regexp.MustCompile(`(?m)^--- PASS: (\w+) `).FindAllStringSubmatch(out, -1) {
			ran[m[1]]++
		}
		out, err = run(shard, "", "-list", ".")
		if err != nil {
			t.Fatalf("listing shard %s: %v\n%s", shard, err, out)
		}
		for _, m := range regexp.MustCompile(`(?m)^(Test\w+)$`).FindAllStringSubmatch(out, -1) {
			listed[m[1]]++
		}
		if out, err := run(shard, "Test_web3"); err != nil {
			failures++
			if !strings.Contains(out, "--- FAIL: Test_web3") {
				t.Errorf("shard %s failed without the broken test:\n%s", shard, out)
			}
		}
	}
	if fmt.Sprint(ran) != fmt.Sprint(want) {
		t.Errorf("the shards ran %v, want %v", ran, want)
	}
	if fmt.Sprint(listed) != fmt.Sprint(want) {
		t.Errorf("the shards list %v, want %v", listed, want)
	}
	if failures != 1 {
		t.Errorf("a broken test failed %d shards, want 1", failures)
	}
	// The test stage builds with the lint tag. The lint job owns those tests.
	// A new test in a mixed package and new packages default to Ubuntu.
	for _, flag := range []string{"-v", "-list=."} {
		seen := map[string]int{}
		for _, shard := range []string{"ubuntu:1/2", "ubuntu:2/2", "alpine"} {
			flags := []string{flag}
			if shard == "alpine" {
				// As in docker-test, each pass or skip must be visible without an explicit -v.
				flags = []string{"-tags=lint"}
				if flag == "-list=." {
					flags = append(flags, flag)
				}
			}
			out, err := run(shard, "", flags...)
			if err != nil {
				t.Fatalf("%s: %v\n%s", shard, err, out)
			}
			for _, m := range regexp.MustCompile(`(?m)^(?:--- PASS: )?(Test\w+)(?: .*)?$`).FindAllStringSubmatch(out, -1) {
				seen[m[1]]++
				if (shard == "alpine") != (m[1] == busybox || m[1] == wget) {
					t.Errorf("%s routed to %s", m[1], shard)
				}
			}
		}
		if fmt.Sprint(seen) != fmt.Sprint(want) {
			t.Errorf("CI %s got %v, want %v", flag, seen, want)
		}
	}
	write("internal/preflight/app_test.go", "package preflight\nimport \"testing\"\nfunc TestRenamed(t *testing.T) {}\n")
	if out, err := run("alpine", "", "-list=."); err == nil || !strings.Contains(out, busybox) {
		t.Errorf("stale Alpine selector: %v\n%s", err, out)
	}
	for _, args := range [][]string{{}, {"1/3"}, {"4/3", "go", "test", "./..."}, {"1/3", "go", "vet", "./..."},
		{"1/3", "go", "test", "-v"}, {"1/3", "go", "test", "-run", "TestX", "./..."}, {"1/3", "go", "test", "./missing"}} {
		cmd := exec.CommandContext(t.Context(), bin, args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err == nil {
			t.Errorf("testshard %v passed:\n%s", args, out)
		}
	}
}
