package testcapacity

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Only the re-executed test worker sees the injected filesystem error.
// Never exhaust space on a shared filesystem.
func init() {
	if os.Getenv(helperEnv) == asCommand && os.Getenv("TEST_CAPACITY_FULL") == "1" {
		makePackageRoot = func(string, string) (string, error) { return "", syscall.ENOSPC }
	}
}

func packageTempDir(t *testing.T, h *host, kind string) string {
	t.Helper()
	tmp := t.TempDir()
	switch kind {
	case "missing":
		return filepath.Join(tmp, "missing")
	case "readonly":
		tmp = filepath.Join(tmp, "readonly")
		if err := os.Mkdir(tmp, 0555); err != nil {
			t.Fatal(err)
		}
		if syscall.Access(tmp, 2) == nil {
			t.Skip("caller can write read-only directories")
		}
	case "write":
		// The directory fits, but the first data write gets ENOSPC.
		h.write(filepath.Join(h.bin, "mktemp"), `#!/bin/sh
set -e
PATH=${PATH#*:}
dir=$(mktemp "$@")
ln -s /dev/full "$dir/owner"
echo "$dir"
`, 0755)
	}
	return tmp
}

// onlyRan is all that a command which got its turn and ran once may say.
var onlyRan = regexp.MustCompile(`\Atest capacity acquired\nran\nwaited [0-9.]+m?s for test capacity, then ran for [0-9.]+m?s\n\z`)

func TestPackageTempDir(t *testing.T) {
	requireDelegation(t)
	script, err := filepath.Abs("../../scripts/with-test-postgres")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ dir, job string }{
		{"missing", "command"}, {"missing", "local"},
		{"readonly", "command"}, {"readonly", "local"},
		{"full", "command"}, {"full", "local"},
		{"write", "local"}, {"missing", "oneshot"}, {"missing", "warm"},
	} {
		t.Run(tc.dir+"-"+tc.job, func(t *testing.T) {
			h := newHost(t)
			tmp := packageTempDir(t, h, tc.dir)
			full := "0"
			if tc.dir == "full" {
				full = "1"
			}
			const unexpected = "#!/bin/sh\necho unexpected >> \"$LOG/created\"\nexit 1\n"
			if tc.dir != "write" {
				h.write(filepath.Join(h.bin, "mktemp"), unexpected, 0755)
			}
			h.write(filepath.Join(h.bin, "initdb"), unexpected, 0755)
			h.write(filepath.Join(h.bin, "docker"), `#!/bin/sh
case "$1" in
inspect) echo true ;;
run) echo "$5" >> "$LOG/docker" ;;
port) echo localhost:15433 ;;
stop) echo "$2" >> "$LOG/docker" ;;
esac
`, 0755)

			const check = `
path=$(cut -d: -f3 /proc/self/cgroup)
echo "$path"
cat "/sys/fs/cgroup$path/memory.max" "/sys/fs/cgroup$path/memory.swap.max"
test "$INTELLIGENCE_TEST_CAPACITY_HELD" = 1
test /proc/self/fd/3 -ef "$INTELLIGENCE_TEST_CAPACITY_DIR"/intelligence-heavy-test-*.lock
test /proc/self/fd/4 -ef "$INTELLIGENCE_TEST_CAPACITY_DIR"/intelligence-test-line.package.run.*.json
exec "$@"
`
			args := []string{"--package", "sh", "-ec", check, "sh"}
			local, ephemeral := "0", "0"
			if tc.job != "command" {
				args = append(args, "env", "XDG_RUNTIME_DIR="+t.TempDir(), "bash", script)
				if tc.job == "local" {
					local = "1"
				}
				if tc.job == "oneshot" {
					ephemeral = "1"
				}
			}
			args = append(args, "sh", "-ec", `cat; echo ran >&2; exit 17`)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], args...)
			cmd.Env = append(os.Environ(), helperEnv+"="+asCommand, "PATH="+h.bin+":"+os.Getenv("PATH"),
				"TMPDIR="+tmp, "TEST_CAPACITY_FULL="+full, "LOG="+h.logs, "LC_ALL=C",
				"INTELLIGENCE_TEST_CAPACITY_HELD=", "INTELLIGENCE_TEST_CAPACITY_DIR="+h.locks,
				"INTELLIGENCE_TEST_PACKAGE_MIB=512", "INTELLIGENCE_TEST_PG_ROOT="+h.logs,
				"INTELLIGENCE_TEST_PG_CLEANUP="+h.logs, "INTELLIGENCE_TEST_PG_LOCAL="+local,
				"INTELLIGENCE_TEST_PG_EPHEMERAL="+ephemeral, "INTELLIGENCE_TEST_PG_VIA_PORT=1",
				"INTELLIGENCE_TEST_PG_NAME=private", "INTELLIGENCE_TEST_PG_RESET=0")
			cmd.Stdin = strings.NewReader("input\n")
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			out, err := cmd.Output()
			t.Logf("job %q, stderr %q", out, stderr.String())
			path, rest, _ := strings.Cut(string(out), "\n")
			want := "536870912\n0\n"
			if tc.job == "local" {
				if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 1 || !strings.Contains(stderr.String(), "set TMPDIR to a writable directory with room") {
					t.Errorf("want local setup error, got %v", err)
				}
				if tc.dir == "write" && !strings.Contains(stderr.String(), "No space left on device") {
					t.Error("expected a failed write to the owner file")
				}
			} else {
				want += "input\n"
				if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 17 || !onlyRan.MatchString(stderr.String()) {
					t.Errorf("want a single run and exit 17, got %v", err)
				}
			}
			if !strings.HasSuffix(path, ".scope/job") || rest != want {
				t.Errorf("want capped job and %q, got %q", want, out)
			} else {
				scope := filepath.Dir(filepath.Join("/sys/fs/cgroup", path))
				eventually(t, func() bool { _, err := os.Stat(scope); return os.IsNotExist(err) }, func() string { return "leaked " + scope })
			}
			if line, err := readLine(h.locks); err != nil || len(line) != 0 {
				t.Fatalf("leaked lease: %v %v", line, err)
			}
			if tc.job == "oneshot" {
				log, _ := os.ReadFile(filepath.Join(h.logs, "docker"))
				names := strings.Fields(string(log))
				if len(names) != 2 || names[0] != names[1] {
					t.Errorf("expected one matching docker stop, got %q", log)
				}
			}
			for _, dir := range []string{tmp, h.logs} {
				files, err := os.ReadDir(dir)
				if err != nil && !(dir == tmp && tc.dir == "missing" && os.IsNotExist(err)) {
					t.Fatal(err)
				}
				for _, file := range files {
					if tc.job != "oneshot" || file.Name() != "docker" {
						t.Errorf("unexpected file %s in %s", file.Name(), dir)
					}
				}
			}
		})
	}
}

func TestPackageBadTempLimit(t *testing.T) {
	requireDelegation(t)
	h := newHost(t)
	// Even if setup regresses, only allocate after checking the actual cap.
	p := h.start("badtemp", []string{"--package", "sh", "-ec", `
cat /proc/self/cgroup
path=$(cut -d: -f3 /proc/self/cgroup)
test "$(cat "/sys/fs/cgroup$path/memory.max")" = 268435456
test "$(cat "/sys/fs/cgroup$path/memory.swap.max")" = 0
export TEST_CAPACITY_HELPER=
exec "$1" -test.run=^TestPackageAllocation$
`, "sh", os.Args[0]}, helperEnv+"="+asCommand, "TMPDIR="+filepath.Join(h.logs, "missing"),
		"INTELLIGENCE_TEST_PACKAGE_MIB=256", "TEST_CAPACITY_ALLOCATE=postgres")
	p.wantExit(1)
	p.wantSaid("exceeded the package memory limit", "256 MiB", "INTELLIGENCE_TEST_PACKAGE_MIB")
	t.Log(p.said())
}
