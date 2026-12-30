package testcapacity

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSlotsFor(t *testing.T) {
	t.Parallel()
	const gib = uint64(1) << 30
	for _, tc := range []struct {
		name string
		cpus int
		ram  uint64
		want int
	}{
		{"small 4c/8G", 4, 8 * gib, 2},
		{"ci 8c/16G", 8, 16 * gib, 2},
		{"linux 8c/15.5G", 8, 15*gib + gib/2, 2},
		{"medium 16c/32G", 16, 32 * gib, 2},
		{"cpu-bound 16c/64G", 16, 64 * gib, 2},
		{"ram-bound 24c/32G", 24, 32 * gib, 2},
		{"mid 24c/48G", 24, 48 * gib, 3},
		{"workstation 24c/64G", 24, 64 * gib, 4},
		{"linux workstation 24c/62G", 24, 62 * gib, 4},
		{"large 32c/64G", 32, 64 * gib, 4},
		{"large 32c/96G", 32, 96 * gib, 5},
		{"large 36c/96G", 36, 96 * gib, 6},
		{"server 64c/256G", 64, 256 * gib, 6},
		{"linux server 64c/251G", 64, 251 * gib, 6},
		{"unknown ram", 64, 0, 2},
		{"unknown cpus", 0, 256 * gib, 2},
		{"negative cpus", -4, 256 * gib, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := SlotsFor(tc.cpus, tc.ram); got != tc.want {
				t.Errorf("SlotsFor(%d, %d GiB) = %d, want %d", tc.cpus, tc.ram/gib, got, tc.want)
			}
		})
	}
}

func TestResolveSlots(t *testing.T) {
	t.Parallel()
	const gib = uint64(1) << 30
	bigMem := func() uint64 { return 256 * gib }
	noMemCall := func() uint64 {
		t.Helper()
		t.Fatal("host memory should not be queried when overridden or in CI/container")
		return 0
	}
	envOf := func(m map[string]string) func(string) string {
		return func(k string) string { return m[k] }
	}

	for _, tc := range []struct {
		name    string
		env     map[string]string
		cpus    int
		mem     func() uint64
		want    int
		wantErr bool
	}{
		{"host scaling 24c/64G", nil, 24, func() uint64 { return 64 * gib }, 4, false},
		{"host scaling 64c/256G", nil, 64, bigMem, 6, false},
		{"CI stays at 2", map[string]string{"CI": "true"}, 64, noMemCall, 2, false},
		{"V2 runner container stays at 2", map[string]string{"INTELLIGENCE_RUNNER_IO": "/run/sock"}, 64, noMemCall, 2, false},
		{"override beats host scaling", map[string]string{"INTELLIGENCE_TEST_SLOTS": "4"}, 8, noMemCall, 4, false},
		{"override beats CI", map[string]string{"CI": "true", "INTELLIGENCE_TEST_SLOTS": "3"}, 64, noMemCall, 3, false},
		{"override allows 1", map[string]string{"INTELLIGENCE_TEST_SLOTS": "1"}, 64, noMemCall, 1, false},
		{"override allows above MaxSlots", map[string]string{"INTELLIGENCE_TEST_SLOTS": "8"}, 64, noMemCall, 8, false},
		{"override rejects zero", map[string]string{"INTELLIGENCE_TEST_SLOTS": "0"}, 64, noMemCall, 0, true},
		{"override rejects negative", map[string]string{"INTELLIGENCE_TEST_SLOTS": "-2"}, 64, noMemCall, 0, true},
		{"override rejects non-int", map[string]string{"INTELLIGENCE_TEST_SLOTS": "four"}, 64, noMemCall, 0, true},
		{"override rejects excessive", map[string]string{"INTELLIGENCE_TEST_SLOTS": "65"}, 64, noMemCall, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveSlots(envOf(tc.env), tc.cpus, tc.mem)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("resolveSlots() = %d, nil; want error", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("resolveSlots() error: %v", err)
			}
			if got != tc.want {
				t.Errorf("resolveSlots() = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestSlotsDynamicAcquisition(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	const slots = 4
	leases := make([]*Lease, 0, slots)
	for i := range slots {
		l, err := Acquire(context.Background(), Request{Dir: dir, Package: true, Slots: slots})
		if err != nil {
			t.Fatalf("acquire slot %d: %v", i, err)
		}
		leases = append(leases, l)
	}
	defer func() {
		for _, l := range leases {
			if l != nil {
				l.Close()
			}
		}
	}()

	var out bytes.Buffer
	waited := make(chan struct{}, 1)
	acquired := make(chan *Lease, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	go func() {
		l, err := Acquire(ctx, Request{
			Dir:     dir,
			Package: true,
			Slots:   slots,
			Out: reports(func() {
				select {
				case waited <- struct{}{}:
				default:
				}
			}),
		})
		if err == nil {
			acquired <- l
		}
	}()
	select {
	case <-waited:
	case <-ctx.Done():
		t.Fatal("5th package did not wait with 4 slots held")
	}
	// Verify report text directly as well via a short canceled waiter.
	cctx, ccancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer ccancel()
	if l, err := Acquire(cctx, Request{Dir: dir, Package: true, Slots: slots, Out: &out}); err == nil {
		l.Close()
		t.Fatal("extra package admitted while all 4 slots held")
	}
	if !strings.Contains(out.String(), "waiting for test capacity (4 host-wide slots)") {
		t.Errorf("wait output = %q, want (4 host-wide slots)", out.String())
	}

	leases[2].Close()
	leases[2] = nil
	select {
	case l := <-acquired:
		l.Close()
	case <-ctx.Done():
		t.Fatal("released slot not reused by waiting 5th package")
	}
}

// With INTELLIGENCE_TEST_SLOTS=4, four packages run concurrently while a fifth waits, a full suite
// reports that single packages hold all 4 slots and gets the next freed slot ahead of queued
// packages, and an invalid INTELLIGENCE_TEST_SLOTS exits 2.
func TestSlotsEnvOverrideInCommand(t *testing.T) {
	t.Parallel()
	h := newHost(t)
	h.serverDown()

	for _, bad := range []string{"0", "-1", "abc", "65"} {
		p := h.start("bad-"+bad, []string{"--package", "/bin/sh", "-c", "exit 0"},
			helperEnv+"="+asCommand, "INTELLIGENCE_TEST_SLOTS="+bad)
		p.wantExit(2)
		p.wantSaid("INTELLIGENCE_TEST_SLOTS")
	}

	pkg4 := func(name string) *proc {
		t.Helper()
		return h.start(name, append([]string{"--package"}, h.suite(name)...),
			helperEnv+"="+asCommand, "INTELLIGENCE_TEST_SLOTS=4")
	}
	suite4 := func(name string) *proc {
		t.Helper()
		return h.start(name, h.suite(name),
			helperEnv+"="+asCommand, "INTELLIGENCE_TEST_SLOTS=4")
	}

	pkg4("p1")
	h.wantLog("start p1")
	pkg4("p2")
	h.wantLog("start p1, start p2")
	pkg4("p3")
	h.wantLog("start p1, start p2, start p3")
	pkg4("p4")
	h.wantLog("start p1, start p2, start p3, start p4")

	p5 := pkg4("p5")
	p5.wantSaid("waiting for test capacity (4 host-wide slots)")
	s := suite4("s")
	s.wantSaid("a slot: single packages hold all 4")
	h.stays("start p1, start p2, start p3, start p4")

	h.end("p1", 0)
	h.wantLog("start p1, start p2, start p3, start p4, end p1, start s")
	h.end("p2", 0)
	h.wantLog("start p1, start p2, start p3, start p4, end p1, start s, end p2, start p5")

	for _, name := range []string{"p3", "p4", "p5", "s"} {
		h.end(name, 0)
	}
	p5.wantExit(0)
	s.wantExit(0)
}

func TestWithTestPostgresWarmTmpfsSize(t *testing.T) {
	t.Parallel()
	script, err := filepath.Abs("../../scripts/with-test-postgres")
	if err != nil {
		t.Fatal(err)
	}
	runWithFakeDocker := func(t *testing.T, extraEnv ...string) string {
		t.Helper()
		bin, state := t.TempDir(), t.TempDir()
		dockerScript := `#!/bin/sh
set -eu
echo "$*" >> "$FAKE_STATE/log"
case "$1" in
inspect) exit 1 ;;
port) echo "127.0.0.1:15432" ;;
esac
`
		if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(dockerScript), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bin, "flock"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("bash", script, "true")
		cmd.Env = append(os.Environ(),
			"PATH="+bin+string(filepath.ListSeparator)+os.Getenv("PATH"),
			"FAKE_STATE="+state,
			"XDG_RUNTIME_DIR="+t.TempDir(),
			"INTELLIGENCE_TEST_CAPACITY_HELD=1",
			"INTELLIGENCE_TEST_PG_LOCAL=0",
			"INTELLIGENCE_TEST_PG_VIA_PORT=1",
			"INTELLIGENCE_TEST_PG_NAME=tmpfs-test-warm",
			"INTELLIGENCE_TEST_PG_RESET=1",
			"INTELLIGENCE_TEST_PG_EPHEMERAL=",
			"INTELLIGENCE_TEST_PG_TMPFS_SIZE=",
			"INTELLIGENCE_TEST_PG_CLEANUP=",
			"INTELLIGENCE_TEST_SUITE=", // a full suite sets it, and gets a larger disk
		)
		cmd.Env = append(cmd.Env, extraEnv...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("with-test-postgres failed: %v\n%s", err, out)
		}
		b, err := os.ReadFile(filepath.Join(state, "log"))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	t.Run("warm scales with host RAM", func(t *testing.T) {
		log := runWithFakeDocker(t)
		memMiB := hostMemoryBytes() >> 20
		want := "size=4g"
		switch {
		case memMiB >= 122880:
			want = "size=12g"
		case memMiB >= 61440:
			want = "size=8g"
		}
		if !strings.Contains(log, "--tmpfs /var/lib/postgresql/18/docker:rw,"+want) {
			t.Errorf("warm docker run log missing %q:\n%s", want, log)
		}
	})

	t.Run("warm honors INTELLIGENCE_TEST_PG_TMPFS_SIZE", func(t *testing.T) {
		log := runWithFakeDocker(t, "INTELLIGENCE_TEST_PG_TMPFS_SIZE=9g")
		if !strings.Contains(log, "--tmpfs /var/lib/postgresql/18/docker:rw,size=9g") {
			t.Errorf("warm docker run log missing override size=9g:\n%s", log)
		}
	})

	t.Run("ephemeral defaults to 4g", func(t *testing.T) {
		log := runWithFakeDocker(t, "INTELLIGENCE_TEST_PG_EPHEMERAL=1")
		if !strings.Contains(log, "--tmpfs /var/lib/postgresql/18/docker:rw,size=4g") {
			t.Errorf("ephemeral docker run log missing size=4g:\n%s", log)
		}
	})
}
