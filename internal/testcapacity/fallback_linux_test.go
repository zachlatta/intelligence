package testcapacity

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Even the last setup step can fail. The one real command must still
// inherit the caller's cgroup and lease, and return its own exit code.
func TestPackageLateFallback(t *testing.T) {
	requireDelegation(t)
	original, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		t.Fatal(err)
	}
	bus, err := exec.LookPath("busctl")
	if err != nil {
		t.Fatal(err)
	}
	for _, where := range []string{"moved", "clone3", "tmpdir"} {
		t.Run(where, func(t *testing.T) {
			h := newHost(t)
			// Block the first mkdir, or let it proceed and make the
			// kernel refuse CLONE_INTO_CGROUP via strace below.
			h.write(filepath.Join(h.bin, "busctl"), `#!/bin/sh
set -eu
"$BUS" "$@"
for arg do
    case "$arg" in test-package-*.scope) unit=$arg;; esac
done
pid=${unit#test-package-}
pid=${pid%.scope}
for i in $(seq 1 200); do
    path=$(cut -d: -f3 "/proc/$pid/cgroup")
    if [ "${path##*/}" = "$unit" ]; then
        echo "/sys/fs/cgroup$path" > "$LOG/scope"
        if [ "$WHERE" = moved ]; then mkdir "/sys/fs/cgroup$path/supervisor"; fi
        exit 0
    fi
    sleep 0.01
done
exit 1
`, 0755)
			argv := []string{os.Args[0], "--package", "sh", "-ec", `
cat /proc/self/cgroup
test "$INTELLIGENCE_TEST_CAPACITY_HELD" = 1
test /proc/self/fd/3 -ef "$INTELLIGENCE_TEST_CAPACITY_DIR"/intelligence-heavy-test-*.lock
test /proc/self/fd/4 -ef "$INTELLIGENCE_TEST_CAPACITY_DIR"/intelligence-test-line.package.run.*.json
exit 17`}
			trace := filepath.Join(h.logs, "trace")
			if where == "clone3" {
				if _, err := exec.LookPath("strace"); err != nil {
					t.Skip("strace unavailable for syscall injection")
				}
				argv = append([]string{"strace", "-o", trace, "-f", "-e", "trace=clone3,openat", "-e", "inject=clone3:error=ENOSYS"}, argv...)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
			cmd.Env = append(os.Environ(), helperEnv+"="+asCommand, "PATH="+h.bin+":"+os.Getenv("PATH"), "BUS="+bus, "LOG="+h.logs, "WHERE="+where,
				"INTELLIGENCE_TEST_CAPACITY_HELD=", "INTELLIGENCE_TEST_CAPACITY_DIR="+h.locks)
			if where == "tmpdir" {
				cmd.Env = append(cmd.Env, "TMPDIR="+filepath.Join(h.logs, "missing"))
			}
			out, err := cmd.Output()
			if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 17 {
				t.Fatalf("want exit 17, got %v, output %q", err, out)
			}
			b, err := os.ReadFile(filepath.Join(h.logs, "scope"))
			if err != nil {
				t.Fatal("scope not created:", err)
			}
			if where == "clone3" {
				log, _ := os.ReadFile(trace)
				if !strings.Contains(string(log), "/job/memory.max") || !strings.Contains(string(log), "INJECTED") {
					t.Fatal("did not exercise late fallback")
				}
			}
			if string(out) != string(original) {
				t.Errorf("command ran in %q, want exactly once in %q", out, original)
			}
			scope := strings.TrimSpace(string(b))
			eventually(t, func() bool { _, err := os.Stat(scope); return os.IsNotExist(err) }, func() string { return "leaked " + scope })
		})
	}
}
