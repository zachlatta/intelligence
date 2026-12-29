package testcapacity

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

func TestGoTempSkipsNoexec(t *testing.T) {
	t.Parallel()
	preferred, err := os.MkdirTemp("/dev/shm", "gotmp-test-")
	if err != nil {
		t.Skip(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(preferred) })
	var st unix.Statfs_t
	if unix.Statfs(preferred, &st) != nil || st.Flags&unix.ST_NOEXEC == 0 {
		t.Skip("requires a writable noexec mount")
	}
	cache := t.TempDir()
	// Treat both candidates as disk to isolate the real mount's noexec flag.
	got, err := goTempDir("", "/mem", []string{preferred, cache}, func(path string) bool { return path == "/mem" })
	if err != nil || filepath.Dir(got) != cache {
		t.Fatalf("selected %q (%v), want executable cache %q", got, err, cache)
	}
	wantEmpty(t, preferred)
}

// goTempCase starts the real command with its temporary directory in memory and its preferred base,
// which it returns, on disk.
func goTempCase(t *testing.T) (disk string, start func(name string, argv []string, env ...string) *proc) {
	t.Helper()
	made := func(parent string) string {
		dir, err := os.MkdirTemp(parent, "gotmp-test-")
		if err != nil {
			t.Skipf("cannot write in %s: %v", parent, err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		return dir
	}
	mem, disk := made("/dev/shm"), t.TempDir()
	if inMemory(disk) {
		cache, err := os.UserCacheDir()
		if err != nil {
			t.Skip(err)
		}
		disk = made(cache)
	}
	if !inMemory(mem) || inMemory(disk) || noExec(disk) {
		t.Skip("needs /dev/shm in memory and a writable executable disk directory")
	}
	h := newHost(t)
	h.serverDown()
	return disk, func(name string, argv []string, env ...string) *proc {
		t.Helper()
		return h.start(name, argv, append([]string{helperEnv + "=" + asCommand, limitedEnv + "=4", "GOENV=off",
			"GOTMPDIR=", "TMPDIR=" + mem, "TEST_CAPACITY_GOTMP_BASE=" + disk, "XDG_CACHE_HOME=" + filepath.Join(disk, "cache")}, env...)...)
	}
}

func wantEmpty(t *testing.T, dir string) {
	t.Helper()
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 0 {
		t.Errorf("%s holds %v (%v), want nothing", dir, files, err)
	}
}

// leaves writes a file as a build would, and says which directory it got and whether it is there.
const leaves = `mkdir "$GOTMPDIR/go-build1" && echo x > "$GOTMPDIR/go-build1/left" && echo "in $GOTMPDIR, limit <$INTELLIGENCE_TEST_CPUS>"; `

func TestGoTempFilesGoToDiskAndAreRemovedAtTheEnd(t *testing.T) {
	t.Parallel()
	disk, start := goTempCase(t)
	for name, flags := range map[string][]string{"suite": nil, "package": {"--package"}} {
		p := start(name, append(flags, "sh", "-c", leaves+"exit 7"))
		p.wantExit(7)
		p.wantSaid("in "+filepath.Join(disk, "igt-"), "limit <>")
		wantEmpty(t, disk)
	}
}

func TestGoTempFilesAreRemovedAfterAStop(t *testing.T) {
	t.Parallel()
	disk, start := goTempCase(t)
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		p := start(sig.String(), []string{"sh", "-c", "trap 'kill $!; exit 42' TERM; sleep 15 & " + leaves + "echo ready; wait"})
		p.wantSaid("in "+filepath.Join(disk, "igt-"), "ready")
		if err := p.Process.Signal(sig); err != nil {
			t.Fatal(err)
		}
		p.wantExit(42)
		wantEmpty(t, disk)
	}
}

func TestGoTempFilesStayWhereTheyAre(t *testing.T) {
	t.Parallel()
	disk, start := goTempCase(t)
	for name, tc := range map[string]struct{ env, want string }{
		"no-limit": {limitedEnv + "=", "GOTMPDIR <>"},
		"own":      {"GOTMPDIR=/srv/own", "GOTMPDIR </srv/own>"},
		"on-disk":  {"TMPDIR=" + disk, "GOTMPDIR <>"},
	} {
		p := start(name, []string{"sh", "-c", `echo "GOTMPDIR <$GOTMPDIR>"`}, tc.env)
		p.wantExit(0)
		p.wantSaid(tc.want)
		if strings.Contains(p.said(), "in memory") {
			t.Errorf("%s: it said %q", name, p.said())
		}
		wantEmpty(t, disk)
	}
}
