package devbox

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// diagnoseBox runs diagnose/devbox-diagnose against fake Rescue commands that record their
// arguments and stdin, with a directory standing in for the mounted root.
type diagnoseBox struct {
	t        *testing.T
	dir, mnt string
}

func newDiagnoseBox(t *testing.T) *diagnoseBox {
	t.Helper()
	need(t, "bash", "head", "cat", "mkdir")
	b := &diagnoseBox{t: t, dir: t.TempDir()}
	b.mnt = filepath.Join(b.dir, "mnt")
	for _, d := range []string{"bin", "mnt/etc/intelligence", "mnt/var/log/journal"} {
		if err := os.MkdirAll(filepath.Join(b.dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	b.write("mnt/etc/intelligence/tailscale-authkey", "join-file-content\n")
	logged := `echo "${0##*/} $*" >> "$FAKE_DIR/calls"` + "\n"
	b.cmd("blkid", `case "$*" in
*TYPE=crypto_LUKS*) [ -n "${FAKE_NO_VOLUME:-}" ] || printf '/dev/other\n/dev/md127\n' ;;
*/dev/md127) echo devbox-root ;;
*/dev/other) echo someone-else ;;
esac`)
	b.cmd("mdadm", logged)
	b.cmd("udevadm", logged)
	b.cmd("cryptsetup", logged+`[ "$1" != open ] || { cat > "$FAKE_DIR/key"; echo "tool noise" >&2; exit "${FAKE_OPEN_RC:-0}"; }`)
	b.cmd("mount", logged+`exit "${FAKE_MOUNT_RC:-0}"`)
	b.cmd("umount", logged)
	b.cmd("journalctl", logged+`cat >> "$FAKE_DIR/journal.stdin"; echo "line of $*"
[ -z "${FAKE_FLOOD:-}" ] || head -c 200000 /dev/zero | tr '\0' x`)
	return b
}

func (b *diagnoseBox) write(name, body string) {
	b.t.Helper()
	if err := os.WriteFile(filepath.Join(b.dir, name), []byte(body), 0o600); err != nil {
		b.t.Fatal(err)
	}
}

func (b *diagnoseBox) cmd(name, body string) {
	b.t.Helper()
	b.write("bin/"+name, "#!/bin/sh\n"+body+"\n")
	if err := os.Chmod(filepath.Join(b.dir, "bin", name), 0o755); err != nil {
		b.t.Fatal(err)
	}
}

func (b *diagnoseBox) run(env ...string) (string, string, int) {
	b.t.Helper()
	return run(b.t, append([]string{"FAKE_DIR=" + b.dir, "DEVBOX_DIAGNOSE_ROOT=" + b.mnt,
		"PATH=" + filepath.Join(b.dir, "bin") + ":" + os.Getenv("PATH")}, env...), testPass, "bash", "diagnose/devbox-diagnose")
}

func (b *diagnoseBox) calls() string { return readFile(b.t, filepath.Join(b.dir, "calls")) }

// It opens the devbox volume read-only with the passphrase on stdin alone, mounts it read-only
// without replaying its journal, prints the named units' last lines, and unmounts and closes it.
func TestDiagnoseReadsTheJournalReadOnly(t *testing.T) {
	t.Parallel()
	b := newDiagnoseBox(t)
	out, errOut, code := b.run()
	if code != 0 || errOut != "" {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	calls := b.calls()
	at := -1
	for _, want := range []string{
		"cryptsetup open --type luks2 --readonly --key-file=- /dev/md127 devbox-diagnose",
		"mount -t ext4 -o ro,noload,nosuid,nodev,noexec /dev/mapper/devbox-diagnose " + b.mnt,
		"journalctl -D " + b.mnt + "/var/log/journal",
		"umount " + b.mnt,
		"cryptsetup close devbox-diagnose",
	} {
		i := strings.Index(calls, want)
		if i <= at {
			t.Fatalf("calls:\n%s\nwant %q next", calls, want)
		}
		at = i
	}
	if got := readFile(t, filepath.Join(b.dir, "key")); got != testPass {
		t.Errorf("cryptsetup got %q on stdin", got)
	}
	if strings.Contains(calls+out, testPass) || readFile(t, filepath.Join(b.dir, "journal.stdin")) != "" {
		t.Error("the passphrase went somewhere other than cryptsetup's stdin")
	}
	for _, want := range []string{"Tailscale join: not done", "== tailscaled\n", "-u tailscaled.service", "_SYSTEMD_USER_UNIT=intelligence-host.service",
		"-u systemd-networkd.service", "-p warning _PID=1"} {
		if !strings.Contains(out, want) {
			t.Errorf("output misses %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "join-file-content") {
		t.Error("it printed the join file")
	}
	if err := os.Remove(filepath.Join(b.mnt, "etc/intelligence/tailscale-authkey")); err != nil {
		t.Fatal(err)
	}
	if out, _, _ := b.run(); !strings.Contains(out, "Tailscale join: done") {
		t.Errorf("without the join file:\n%s", out)
	}
}

// However it fails it says so in its own words, never a tool's, and leaves nothing open.
func TestDiagnoseFailsCleanly(t *testing.T) {
	t.Parallel()
	for env, want := range map[string]string{
		"FAKE_NO_VOLUME=1": "found no devbox volume",
		"FAKE_OPEN_RC=2":   "the encrypted volume did not open",
		"FAKE_MOUNT_RC=32": "did not mount read-only",
	} {
		b := newDiagnoseBox(t)
		out, errOut, code := b.run(env)
		if code != 1 || out != "" || !strings.Contains(errOut, want) || strings.Contains(errOut, "tool noise") {
			t.Errorf("%s: exit %d, %q, stderr %q", env, code, out, errOut)
		}
		if calls := b.calls(); strings.Contains(calls, "cryptsetup open") && !strings.Contains(calls, "cryptsetup close") {
			t.Errorf("%s: left the volume open:\n%s", env, calls)
		}
	}
	b := newDiagnoseBox(t)
	if out, _, code := b.run("FAKE_FLOOD=1"); len(out) != 65536 || !strings.Contains(b.calls(), "cryptsetup close") {
		t.Errorf("a flood of logs: exit %d, %d bytes, calls:\n%s", code, len(out), b.calls())
	}
}
