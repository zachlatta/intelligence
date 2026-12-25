package testcapacity

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Exercise both private modes in the same job. The local server must die
// with the tests, but the one-shot Docker server needs an explicit stop.
func TestPackagePostgresCleanup(t *testing.T) {
	requireDelegation(t)
	script, err := filepath.Abs("../../scripts/with-test-postgres")
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"limit", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			h := newHost(t)
			h.write(filepath.Join(h.bin, "docker"), `#!/bin/sh
set -eu
case "$1" in
run)
    shift
    while [ "$1" != --name ]; do shift; done
    echo "$2" > "$TMPDIR/container"
    ;;
port) echo localhost:15433 ;;
stop)
    test "$2" = "$(cat "$TMPDIR/container")"
    if [ "$MODE" = cancel ]; then
        echo stopping > "$TMPDIR/stopping"
        for i in $(seq 1 200); do
            if [ -f "$TMPDIR/release" ]; then break; fi
            sleep 0.05
        done
    fi
    echo "$2" > "$TMPDIR/stopped"
    ;;
esac
`, 0755)
			h.write(filepath.Join(h.bin, "initdb"), "#!/bin/sh\necho ok\n", 0755)
			h.write(filepath.Join(h.bin, "postgres"), `#!/bin/sh
cat /proc/self/cgroup > "$TMPDIR/server"
exec sleep 15
`, 0755)
			h.write(filepath.Join(h.bin, "pg_isready"), "#!/bin/sh\ntest -s \"$TMPDIR/server\"\n", 0755)
			p := h.start(mode, []string{"--package", "bash", script, "env", "INTELLIGENCE_TEST_PG_LOCAL=1", "bash", script, "sh", "-ec", `
                cmp /proc/self/cgroup "$TMPDIR/server"
                cat /proc/self/cgroup
                if [ "$MODE" = cancel ]; then
                    trap '' TERM
                    echo ready
                    exec sleep 12
                fi
                TEST_CAPACITY_HELPER= TEST_CAPACITY_ALLOCATE=postgres "$1" -test.run=^TestPackageAllocation$
            `, "sh", os.Args[0]}, helperEnv+"="+asCommand, "MODE="+mode, "TMPDIR="+h.logs, "INTELLIGENCE_TEST_PG_EPHEMERAL=1", "INTELLIGENCE_TEST_PG_LOCAL=0", "INTELLIGENCE_TEST_PG_VIA_PORT=1", "INTELLIGENCE_TEST_PACKAGE_MIB=256")
			if mode == "cancel" {
				p.wantSaid("ready")
				if err := p.Process.Signal(syscall.SIGTERM); err != nil {
					t.Fatal(err)
				}
				select {
				case <-p.done:
					t.Errorf("returned before slow stop: %q", p.said())
				case <-time.After(2200 * time.Millisecond):
					eventually(t, func() bool { _, err := os.Stat(filepath.Join(h.logs, "stopping")); return err == nil }, func() string { return "stop never started" })
					if err := p.Process.Signal(syscall.SIGINT); err != nil {
						t.Fatal(err)
					}
					l, err := readLine(h.locks)
					if err != nil || len(l) != 1 {
						t.Fatalf("lost lease during cleanup: %v, %v", l, err)
					}
					h.write(filepath.Join(h.logs, "release"), "ok", 0600)
				}
				p.wantExit(255)
			} else {
				p.wantExit(1)
				p.wantSaid("exceeded the package memory limit")
				t.Log(p.said())
			}
			name, _ := os.ReadFile(filepath.Join(h.logs, "container"))
			stopped, _ := os.ReadFile(filepath.Join(h.logs, "stopped"))
			if len(name) == 0 || string(stopped) != string(name) {
				t.Errorf("one-shot container %q, stopped %q: %s", name, stopped, p.said())
			}
			server, _ := os.ReadFile(filepath.Join(h.logs, "server"))
			if !strings.HasSuffix(strings.TrimSpace(string(server)), "/job") {
				t.Fatalf("server outside job: %s", server)
			}
			files, err := os.ReadDir(h.logs)
			if err != nil {
				t.Fatal(err)
			}
			for _, f := range files {
				if f.IsDir() {
					t.Errorf("private data remains after job: %s", f.Name())
				}
			}
		})
	}
}
