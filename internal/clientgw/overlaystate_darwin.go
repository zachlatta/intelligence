package clientgw

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// exchange makes a and b change places in one step (APFS and HFS+).
func exchange(a, b string) error {
	return unix.RenamexNp(a, b, unix.RENAME_SWAP)
}

// darwinZombie is SZOMB in <sys/proc.h>: a process that ended and waits for its parent.
const darwinZombie = 5

// agyProcs are this user's agy processes that run now, but for this one. Their open files are not
// known here. One whose arguments or environment the kernel does not show has none, so where it
// works is not known.
func agyProcs() ([]agyProc, error) {
	kps, err := unix.SysctlKinfoProcSlice("kern.proc.uid", os.Getuid())
	if err != nil {
		return nil, err
	}
	self := false
	var out []agyProc
	for i := range kps {
		pid := int(kps[i].Proc.P_pid)
		if pid <= 0 || kps[i].Proc.P_stat == darwinZombie {
			continue
		}
		p := agyProc{pid: pid, comm: unix.ByteSliceToString(kps[i].Proc.P_comm[:])}
		if raw, err := unix.SysctlRaw("kern.procargs2", pid); err == nil {
			p.args, p.env, _ = parseProcArgs2(raw)
		} else if errors.Is(unix.Kill(pid, 0), unix.ESRCH) {
			continue // it ended
		}
		if pid == os.Getpid() {
			self = len(p.args) > 0
			continue
		}
		if p.isAgy() {
			out = append(out, p)
		}
	}
	if !self {
		return nil, errors.New("the kernel does not show this process's own arguments")
	}
	return out, nil
}
