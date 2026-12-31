package clientgw

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// exchange makes a and b change places in one step.
func exchange(a, b string) error {
	return unix.Renameat2(unix.AT_FDCWD, a, unix.AT_FDCWD, b, unix.RENAME_EXCHANGE)
}

// agyProcs are the agy processes that run now, but for this one. One of this user's that hides its
// environment has none here, so where it works is not known; another user's is known by its flag only.
func agyProcs() ([]agyProc, error) {
	es, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	self := false
	var out []agyProc
	for _, e := range es {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		if pid == os.Getpid() {
			self = true
			continue
		}
		dir := filepath.Join("/proc", e.Name())
		cmdline, err := os.ReadFile(filepath.Join(dir, "cmdline"))
		if err != nil || len(cmdline) == 0 {
			continue // it ended, or is the kernel's own
		}
		comm, _ := os.ReadFile(filepath.Join(dir, "comm"))
		p := agyProc{pid: pid, comm: strings.TrimSpace(string(comm)), args: nulStrings(cmdline)}
		if !p.isAgy() {
			continue
		}
		env, err := os.ReadFile(filepath.Join(dir, "environ"))
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.ESRCH) {
			continue
		}
		if err != nil && !hasFlag(p.args, geminiDirFlags...) && !ownProc(dir) {
			continue
		}
		if len(env) == 0 {
			// it may have ended since: then nothing of it is there any more
			if again, err := os.ReadFile(filepath.Join(dir, "cmdline")); err != nil || len(again) == 0 {
				continue
			}
		}
		p.env = nulStrings(env)
		p.cwd, _ = os.Readlink(filepath.Join(dir, "cwd"))
		fds, _ := os.ReadDir(filepath.Join(dir, "fd"))
		for _, fd := range fds {
			if f, err := os.Readlink(filepath.Join(dir, "fd", fd.Name())); err == nil {
				p.open = append(p.open, f)
			}
		}
		out = append(out, p)
	}
	if !self {
		return nil, errors.New("/proc does not list this process")
	}
	return out, nil
}

// ownProc says whether the process at dir runs as this user. The owner of dir does not tell: it is
// root for a process that hides its environment.
func ownProc(dir string) bool {
	b, err := os.ReadFile(filepath.Join(dir, "status"))
	return err == nil && strings.Contains(string(b), fmt.Sprintf("\nUid:\t%d\t", os.Getuid()))
}

func nulStrings(b []byte) []string {
	return strings.Split(strings.TrimSuffix(string(b), "\x00"), "\x00")
}
