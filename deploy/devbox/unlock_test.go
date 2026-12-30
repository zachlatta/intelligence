package devbox

import (
	"bufio"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestMain lets the test binary stand in for askpass and cryptsetup: devbox-unlock finds those by
// the executable a process runs, so the tests run copies of this binary that only wait. Each copy
// says it runs by writing its executable's path to the FIFO DEVBOX_TEST_READY names: by then its
// exec is done, so /proc shows its executable and its environment.
func TestMain(m *testing.M) {
	if os.Getenv("DEVBOX_TEST_WAIT") == "1" {
		if fifo := os.Getenv("DEVBOX_TEST_READY"); fifo != "" {
			if err := sayReady(fifo); err != nil {
				_, _ = os.Stderr.WriteString("devbox test fake: " + err.Error() + "\n")
				os.Exit(1)
			}
		}
		time.Sleep(time.Hour)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func sayReady(fifo string) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	f, err := os.OpenFile(fifo, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	// One write of less than PIPE_BUF bytes, so the lines of two fakes never mix.
	if _, err := f.WriteString(self + "\n"); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

const testPass = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// unlockBox is a fake initramfs for install/devbox-unlock: a crypttab, fake cryptroot-unlock,
// cryptsetup and dmsetup commands that record what they get, and the askpass and cryptsetup
// executables cryptroot's pipeline runs.
type unlockBox struct {
	t                     *testing.T
	dir, tab, src         string
	askpass, cryptsetupEx string
	env                   []string
}

func newUnlockBox(t *testing.T) *unlockBox {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping initramfs shell pipeline test in -short mode")
	}
	need(t, "sh", "readlink", "tr", "cut", "sleep", "kill")
	dir := t.TempDir()
	b := &unlockBox{t: t, dir: dir, tab: filepath.Join(dir, "crypttab"), src: filepath.Join(dir, "luks.img")}
	write := func(name, body string, mode os.FileMode) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
		return p
	}
	write("luks.img", "", 0o600)
	write("crypttab", "cryptroot "+b.src+" none luks,discard,initramfs\n", 0o600)
	// devbox-unlock takes a crypttab older than /proc/1 for one from before cryptroot ran at this
	// boot. /proc/1's time is when procfs made its inode, which can come after this file is
	// written, so the fixture is dated an hour ahead: set up at this boot whenever /proc/1 was
	// made. TestUnlockLeavesAnEarlyBootToCryptrootUnlock dates it back instead.
	soon := time.Now().Add(time.Hour)
	if err := os.Chtimes(b.tab, soon, soon); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	write("bin/cryptroot-unlock", `#!/bin/sh
cat > "$FAKE_DIR/unlock.stdin"
echo "${FAKE_UNLOCK_OUT:-}"
[ -z "${FAKE_UNLOCK_ERR:-}" ] || echo "$FAKE_UNLOCK_ERR" >&2
exit "${FAKE_UNLOCK_RC:-0}"
`, 0o755)
	write("bin/cryptsetup", `#!/bin/sh
echo "$*" > "$FAKE_DIR/open.args"
cat > "$FAKE_DIR/open.stdin"
[ -z "${FAKE_OPEN_ERR:-}" ] || echo "$FAKE_OPEN_ERR" >&2
exit "${FAKE_OPEN_RC:-0}"
`, 0o755)
	write("bin/dmsetup", "#!/bin/sh\nexit 1\n", 0o755)
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	b.askpass = copyExe(t, self, filepath.Join(dir, "askpass"))
	b.cryptsetupEx = copyExe(t, self, filepath.Join(dir, "cryptsetup-exe"))
	b.env = []string{"FAKE_DIR=" + dir, "DEVBOX_UNLOCK_PATH=" + bin, "DEVBOX_UNLOCK_TABFILE=" + b.tab,
		"DEVBOX_UNLOCK_ASKPASS=" + b.askpass, "DEVBOX_UNLOCK_CRYPTSETUP_EXE=" + b.cryptsetupEx,
		"DEVBOX_UNLOCK_SETTLE=0.2"}
	return b
}

// copyExe copies the executable from to to. It holds syscall.ForkLock for reading while the copy
// is open for writing, as the syscall package asks of code that opens file descriptors: otherwise a
// process another test forks at that moment inherits the descriptor until it execs, and running the
// copy meanwhile fails with "text file busy".
func copyExe(t *testing.T, from, to string) string {
	t.Helper()
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	in, err := os.Open(from)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out, err := os.OpenFile(to, os.O_CREATE|os.O_WRONLY, 0o755)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		t.Fatal(err)
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
	return to
}

// pipeline is a running fake cryptroot script; done closes when it has exited.
type pipeline struct {
	done chan struct{}
	err  error
}

// start runs cryptroot's stuck or waiting pipeline: a "cryptroot" script whose askpass waits, and,
// if withCryptsetup, a cryptsetup for cryptroot waiting too. It returns once each of them has said
// it runs, and fails the test with the script's stderr if the script exits first.
func (b *unlockBox) start(withCryptsetup bool) *pipeline {
	b.t.Helper()
	script := filepath.Join(b.dir, "cryptroot")
	right := "true"
	want := map[string]bool{b.askpass: true}
	if withCryptsetup {
		right = `CRYPTTAB_NAME=cryptroot "$2"`
		want[b.cryptsetupEx] = true
	}
	body := "#!/bin/sh\nCRYPTTAB_NAME=cryptroot CRYPTTAB_TRIED=0 \"$1\" | " + right + "\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		b.t.Fatal(err)
	}
	fifo := filepath.Join(b.dir, "ready")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		b.t.Fatal(err)
	}
	// Opened for reading and writing, so neither this open nor a fake's blocks, and a fake that
	// closes its end leaves no end of file to read.
	ready, err := os.OpenFile(fifo, os.O_RDWR, 0)
	if err != nil {
		b.t.Fatal(err)
	}
	b.t.Cleanup(func() { _ = ready.Close() })
	lines := make(chan string, 2)
	go func() {
		defer close(lines)
		for sc := bufio.NewScanner(ready); sc.Scan(); {
			lines <- sc.Text()
		}
	}()
	stderr, err := os.Create(filepath.Join(b.dir, "cryptroot.stderr"))
	if err != nil {
		b.t.Fatal(err)
	}
	defer stderr.Close()
	cmd := exec.Command("sh", script, b.askpass, b.cryptsetupEx)
	cmd.Env = append(os.Environ(), "DEVBOX_TEST_WAIT=1", "DEVBOX_TEST_READY="+fifo)
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		b.t.Fatal(err)
	}
	p := &pipeline{done: make(chan struct{})}
	go func() { p.err = cmd.Wait(); close(p.done) }()
	b.t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = exec.Command("sh", "-c", `for d in /proc/[0-9]*; do case "$(readlink -f "$d/exe" 2>/dev/null)" in "$1"|"$2") kill -9 "${d#/proc/}" ;; esac; done`,
			"sh", b.askpass, b.cryptsetupEx).Run()
		<-p.done
	})
	ctx, cancel := b.deadline()
	defer cancel()
	// The fakes write nothing to stderr, so anything there (the shell failing to run one) is a
	// failure; the other fake keeps the script running, so it would not show as an exit.
	check := time.NewTicker(100 * time.Millisecond)
	defer check.Stop()
	for len(want) > 0 {
		select {
		case l := <-lines:
			delete(want, l)
		case <-p.done:
			b.t.Fatalf("the cryptroot script exited (%v) before %v ran; stderr %q", p.err, keys(want), b.file("cryptroot.stderr"))
		case <-check.C:
			if e := b.file("cryptroot.stderr"); e != "" {
				b.t.Fatalf("%v did not start; stderr %q", keys(want), e)
			}
		case <-ctx.Done():
			b.t.Fatalf("%v did not start before the test's deadline; stderr %q", keys(want), b.file("cryptroot.stderr"))
		}
	}
	return p
}

func keys(m map[string]bool) []string {
	var ks []string
	for k := range m {
		ks = append(ks, filepath.Base(k))
	}
	return ks
}

// deadline gives a context that ends a little before the test's own deadline (-timeout), so a
// wait that never ends fails the test with what it waited for instead of panicking the whole binary.
func (b *unlockBox) deadline() (context.Context, context.CancelFunc) {
	ctx := b.t.Context()
	if d, ok := b.t.Deadline(); ok {
		return context.WithDeadline(ctx, d.Add(-time.Until(d)/10))
	}
	return context.WithCancel(ctx)
}

// waitFor polls ok until it holds or ctx ends. Only for what no process can say itself: that a
// killed one has gone.
func (b *unlockBox) waitFor(ctx context.Context, what string, ok func() bool) {
	b.t.Helper()
	for !ok() {
		select {
		case <-ctx.Done():
			b.t.Fatalf("timed out waiting for %s", what)
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func (b *unlockBox) running(exe string) bool {
	matches, _ := filepath.Glob("/proc/[0-9]*/exe")
	for _, m := range matches {
		if l, err := os.Readlink(m); err == nil && l == exe {
			return true
		}
	}
	return false
}

func (b *unlockBox) unlock(env ...string) (string, string, int) {
	b.t.Helper()
	return run(b.t, append(append([]string{}, b.env...), env...), testPass, "install/devbox-unlock")
}

func (b *unlockBox) file(name string) string {
	b.t.Helper()
	got, err := os.ReadFile(filepath.Join(b.dir, name))
	if err != nil {
		return ""
	}
	return string(got)
}

// While cryptroot's cryptsetup waits for the key, devbox-unlock hands stdin to cryptroot-unlock
// unchanged and passes on its result.
func TestUnlockHandsTheKeyToCryptrootUnlock(t *testing.T) {
	t.Parallel()
	b := newUnlockBox(t)
	b.start(true)
	out, errOut, code := b.unlock("FAKE_UNLOCK_OUT=cryptsetup: cryptroot set up successfully")
	if code != 0 || !strings.Contains(out, "set up successfully") || b.file("unlock.stdin") != testPass {
		t.Fatalf("exit %d, stdout %q, stderr %q, cryptroot-unlock stdin %q", code, out, errOut, b.file("unlock.stdin"))
	}
	if b.file("open.args") != "" {
		t.Errorf("opened the volume itself: %s", b.file("open.args"))
	}
}

// When cryptroot-unlock fails, its exit code and stderr come back with one line of the box's state.
func TestUnlockReportsTheBoxStateWhenCryptrootUnlockFails(t *testing.T) {
	t.Parallel()
	b := newUnlockBox(t)
	_, errOut, code := b.unlock("FAKE_UNLOCK_RC=1", "FAKE_UNLOCK_ERR=Error: Timeout reached while waiting for askpass.")
	if code != 1 || !strings.Contains(errOut, "Timeout reached while waiting for askpass") ||
		!strings.Contains(errOut, "devbox-unlock: cryptroot-unlock exited 1; state: crypttab: cryptroot "+b.src) ||
		!strings.Contains(errOut, "source: "+b.src) {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	if strings.Contains(errOut, testPass) {
		t.Fatal("the passphrase is in stderr")
	}
}

// The live failure: cryptsetup exited before it read a key, askpass waits forever, and
// cryptroot-unlock exits 1 with nothing to say. devbox-unlock opens the volume with stdin itself
// and ends the stuck askpass and the cryptroot script, so the boot goes on.
func TestUnlockOpensTheVolumeWhenCryptsetupIsGone(t *testing.T) {
	t.Parallel()
	b := newUnlockBox(t)
	stuck := b.start(false)
	out, errOut, code := b.unlock("FAKE_UNLOCK_RC=1")
	if code != 0 || !strings.Contains(out, "cryptsetup: cryptroot set up successfully") ||
		!strings.Contains(out, "devbox-unlock: opened cryptroot itself") ||
		!strings.Contains(errOut, "cryptsetup exited without reading a key") {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, out, errOut)
	}
	if args := b.file("open.args"); !strings.Contains(args, "--type luks --allow-discards --key-file=- open -- "+b.src+" cryptroot") {
		t.Errorf("cryptsetup %s", args)
	}
	if b.file("open.stdin") != testPass || b.file("unlock.stdin") != "" {
		t.Errorf("cryptsetup stdin %q, cryptroot-unlock stdin %q", b.file("open.stdin"), b.file("unlock.stdin"))
	}
	// devbox-unlock has sent both the script and askpass SIGKILL before it exits 0; they end when
	// the kernel next runs them, which a loaded machine can put off for a while.
	ctx, cancel := b.deadline()
	defer cancel()
	select {
	case <-stuck.done:
	case <-ctx.Done():
		t.Fatal("the stuck cryptroot script still runs")
	}
	b.waitFor(ctx, "askpass to end", func() bool { return !b.running(b.askpass) })
}

// If cryptsetup refuses the key (or cannot open the device), its own error comes back and the
// pipeline is left alone.
func TestUnlockReportsCryptsetupsOwnError(t *testing.T) {
	t.Parallel()
	b := newUnlockBox(t)
	b.start(false)
	_, errOut, code := b.unlock("FAKE_OPEN_RC=2", "FAKE_OPEN_ERR=No key available with this passphrase.")
	if code != 2 || !strings.Contains(errOut, "No key available with this passphrase.") ||
		!strings.Contains(errOut, "devbox-unlock: cryptsetup open "+b.src+" exited 2; state:") {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	if !b.running(b.askpass) {
		t.Error("askpass was ended although nothing was unlocked")
	}
}

// Before cryptroot has set up its crypttab at this boot, an askpass without cryptsetup is not the
// stuck state: leave it to cryptroot-unlock ("Try again later").
func TestUnlockLeavesAnEarlyBootToCryptrootUnlock(t *testing.T) {
	t.Parallel()
	b := newUnlockBox(t)
	old := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := os.Chtimes(b.tab, old, old); err != nil {
		t.Fatal(err)
	}
	b.start(false)
	_, errOut, code := b.unlock("FAKE_UNLOCK_RC=1", "FAKE_UNLOCK_ERR=Try again later")
	if code != 1 || !strings.Contains(errOut, "Try again later") || !strings.Contains(errOut, "crypttab: not yet set up") ||
		b.file("open.args") != "" {
		t.Fatalf("exit %d, stderr %q, cryptsetup %q", code, errOut, b.file("open.args"))
	}
}
