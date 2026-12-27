package testcapacity

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

const gibKiB = 1 << 20

// What each size of machine gets from scripts/test-cpus and the Makefile. Only many CPUs with little
// memory changes anything; the other rows are what the Makefile gave before it had a limit.
var testSizes = []struct {
	name      string
	cpus, kib int
	limit     string // scripts/test-cpus
	suite     string // -p, -parallel, web groups, jobs
	buildArg  string // make test-docker
}{
	{"CI 4c/16G", 4, 15 * gibKiB, "", "4 4 1 1", ""},
	{"small 8c/8G", 8, 8 * gibKiB, "", "4 8 2 2", ""},
	{"16c/16G", 16, 16 * gibKiB, "", "8 16 2 2", ""},
	{"23c/16G", 23, 16 * gibKiB, "", "11 16 2 2", ""},
	{"24c/23G", 24, 23 * gibKiB, "4", "4 8 1 1", "--build-arg GOMAXPROCS=4"},
	{"24c, just under 36G", 24, 36*gibKiB - 1, "4", "4 8 1 1", "--build-arg GOMAXPROCS=4"},
	{"24c/36G", 24, 36 * gibKiB, "", "12 16 2 2", ""},
	{"24c/62G", 24, 62 * gibKiB, "", "12 16 2 2", ""},
	{"48c/125G", 48, 125 * gibKiB, "", "12 16 2 2", ""},
	{"64c/64G", 64, 64 * gibKiB, "4", "4 8 1 1", "--build-arg GOMAXPROCS=4"},
}

func TestCPULimitForEachMachine(t *testing.T) {
	t.Parallel()
	for _, tc := range testSizes {
		out, err := exec.Command("../../scripts/test-cpus", strconv.Itoa(tc.cpus), strconv.Itoa(tc.kib)).CombinedOutput()
		if got := strings.TrimSpace(string(out)); err != nil || got != tc.limit {
			t.Errorf("%s: scripts/test-cpus printed %q (%v), want %q", tc.name, got, err, tc.limit)
		}
	}
	for _, args := range [][]string{{"many", "1"}, {"24", "little"}, {"-24", "1"}} {
		if out, err := exec.Command("../../scripts/test-cpus", args...).CombinedOutput(); err != nil || len(out) > 0 {
			t.Errorf("scripts/test-cpus %q printed %q (%v), want no limit", args, out, err)
		}
	}
}

func TestMakefileUsesTheCPULimit(t *testing.T) {
	t.Parallel()
	makeBin, err := exec.LookPath("make")
	if err != nil {
		t.Skip("make not available")
	}
	show := filepath.Join(t.TempDir(), "show.mk")
	if err := os.WriteFile(show, []byte("show-limits:\n"+
		"\t@echo '$(GO_TEST_P) $(GO_TEST_PARALLEL) $(WEB_GROUPS) $(TEST_JOBS)'\n"+
		"\t@echo '$(TEST_BUILD_ARG)'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range testSizes {
		cmd := exec.Command(makeBin, "-s", "--no-print-directory", "-f", "Makefile", "-f", show, "show-limits",
			"NPROC="+strconv.Itoa(tc.cpus), "MEM_KIB="+strconv.Itoa(tc.kib))
		cmd.Dir = filepath.Join("..", "..")
		cmd.Env = append(os.Environ(), "MAKEFLAGS=", "MFLAGS=") // not those of a make test around this one
		out, err := cmd.CombinedOutput()
		if want := tc.suite + "\n" + tc.buildArg + "\n"; err != nil || string(out) != want {
			t.Errorf("%s: the Makefile gives %q (%v), want %q", tc.name, out, err, want)
		}
	}
}

// writeScripts writes programs that a test runs into dir.
func writeScripts(t *testing.T, dir string, scripts map[string]string) {
	t.Helper()
	for name, body := range scripts {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		// No fork while it is open: a child of a parallel test would hold it, and running it fail
		// with "text file busy".
		syscall.ForkLock.RLock()
		err := os.WriteFile(p, []byte(body), 0o755)
		syscall.ForkLock.RUnlock()
		if err != nil {
			t.Fatal(err)
		}
	}
}

// Where there is a limit the checks start once the suite has ended; elsewhere they run beside it. It
// runs the real Makefile in a directory of its own, with stand-ins for all that it starts.
func TestChecksRunAfterTheSuiteWhereCPUsAreLimited(t *testing.T) {
	t.Parallel()
	makeBin, err := exec.LookPath("make")
	if err != nil {
		t.Skip("make not available")
	}
	makefile, err := os.ReadFile("../../Makefile")
	if err != nil {
		t.Fatal(err)
	}
	const pass = "#!/bin/sh\nexec \"$@\"\n"
	for _, tc := range []struct {
		name, nproc, limit string
		tenths             string // how long the suite waits for a check to start beside it
		beside             bool
	}{
		{"24c/23G", "24", "4", "5", false},
		{"48c/125G", "48", "", "200", true},
		{"CI 4c/16G", "4", "", "5", false},
	} {
		for _, target := range []string{"test", "test-full"} {
			t.Run(tc.name+" "+target, func(t *testing.T) {
				t.Parallel()
				dir := t.TempDir()
				if err := os.WriteFile(filepath.Join(dir, "Makefile"), makefile, 0o600); err != nil {
					t.Fatal(err)
				}
				writeScripts(t, dir, map[string]string{
					"scripts/test-cpus":          "#!/bin/sh\necho " + tc.limit + "\n",
					"scripts/with-test-capacity": pass,
					"scripts/with-test-postgres": pass,
					"scripts/skip-unchanged":     "#!/bin/sh\necho \"check $1\" >> \"$EVENTS\"\n",
					"bin/go": `#!/bin/sh
case "$1" in
test)
    echo "suite starts" >> "$EVENTS"
    i=0
    while [ "$i" -lt "$TENTHS" ] && ! grep -q "^check" "$EVENTS"; do
        sleep 0.1
        i=$((i + 1))
    done
    echo "suite ends" >> "$EVENTS"
    ;;
tool | vet) echo "check go $1" >> "$EVENTS" ;;
esac
`,
				})
				events := filepath.Join(dir, "events")
				cmd := exec.Command(makeBin, target, "NPROC="+tc.nproc)
				cmd.Dir = dir
				cmd.Env = append(os.Environ(), "PATH="+filepath.Join(dir, "bin")+string(filepath.ListSeparator)+os.Getenv("PATH"),
					"EVENTS="+events, "TENTHS="+tc.tenths, "MAKEFLAGS=", "MFLAGS=", "INTELLIGENCE_NO_BUN=1", "TEST_SHARD=", "TEST_DATABASE_URL=")
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("make %s: %v\n%s", target, err, out)
				}
				b, err := os.ReadFile(events)
				if err != nil {
					t.Fatal(err)
				}
				log := string(b)
				check, end := strings.Index(log, "check "), strings.Index(log, "suite ends")
				if check < 0 || end < 0 || !strings.Contains(log, "check lint\n") || !strings.Contains(log, "check go vet\n") {
					t.Fatalf("the suite or a check did not run:\n%s", log)
				}
				if beside := check < end; beside != tc.beside {
					t.Errorf("a check ran beside the suite: %v, want %v:\n%s", beside, tc.beside, log)
				}
			})
		}
	}
}

// scripts/with-test-capacity gives the limit to whatever it runs, and leaves the environment alone
// where there is none and inside a command that already has a lease. The caller's own GOMAXPROCS stays.
func TestWithTestCapacitySetsTheCPULimit(t *testing.T) {
	t.Parallel()
	script, err := os.ReadFile("../../scripts/with-test-capacity")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, limit, own, held, want string }{
		{"limited", "4", "", "", "4 4"},
		{"no limit", "", "", "", "unset unset"},
		{"the caller's own", "4", "7", "", "7 4"},
		{"nested keeps its parent's", "9", "4", "1", "4 unset"},
		{"nested without a limit", "9", "", "1", "unset unset"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeScripts(t, dir, map[string]string{
				"scripts/with-test-capacity": string(script),
				"scripts/test-cpus":          "#!/bin/sh\necho " + tc.limit + "\n",
				"bin/go":                     "#!/bin/sh\necho \"${GOMAXPROCS-unset} ${INTELLIGENCE_TEST_CPUS-unset}\"\n",
			})
			cmd := exec.Command("scripts/with-test-capacity", "go", "test", "./...")
			cmd.Dir = dir
			for _, kv := range os.Environ() {
				if !strings.HasPrefix(kv, "GOMAXPROCS=") && !strings.HasPrefix(kv, limitedEnv+"=") {
					cmd.Env = append(cmd.Env, kv)
				}
			}
			cmd.Env = append(cmd.Env, "PATH="+filepath.Join(dir, "bin")+string(filepath.ListSeparator)+os.Getenv("PATH"),
				"INTELLIGENCE_TEST_CAPACITY_HELD="+tc.held)
			if tc.own != "" {
				cmd.Env = append(cmd.Env, "GOMAXPROCS="+tc.own)
			}
			out, err := cmd.CombinedOutput()
			if got := strings.TrimSpace(string(out)); err != nil || got != tc.want {
				t.Errorf("GOMAXPROCS and %s are %q (%v), want %q", limitedEnv, got, err, tc.want)
			}
		})
	}
}

// A docker build gets none of the caller's environment, so the Dockerfile's test stage takes the limit
// as an argument, with no default: production's and CI's builds pass none and use every CPU.
func TestDockerTestStageTakesTheCPULimit(t *testing.T) {
	t.Parallel()
	b, err := os.ReadFile("../../Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	_, stage, _ := strings.Cut(string(b), " AS test\n")
	stage, _, _ = strings.Cut(stage, "\nFROM ")
	arg, run := strings.Index(stage, "\nARG GOMAXPROCS\n"), strings.Index(stage, "go test ")
	if arg < 0 || run < arg || strings.Count(string(b), "ARG GOMAXPROCS") != 1 {
		t.Error("the Dockerfile's test stage does not declare ARG GOMAXPROCS, without a default, before its tests")
	}
}
