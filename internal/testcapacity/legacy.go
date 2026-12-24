package testcapacity

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

// The changeover. Before the command took the full-suite lock, agents wrapped suites by hand in
// `flock <LegacyLock> <command>`, and until every open run's checkout has this command, some still
// do. A suite therefore holds the old lock too. When every checkout has the command, this file, the
// waiter's old and wrapper fields and LegacyLock can go.

// oldLock is the old lock, taken in its own queue. The kernel wakes those who block on a lock in
// turn, and passes over one who only looks now and then, so a suite at the head of the line blocks
// too, in the background.
type oldLock struct {
	path  string // "" for none
	held  *os.File
	turns chan *os.File // of the wait under way; nil when there is none
}

func (l *oldLock) take() (bool, error) {
	if l.path == "" || l.held != nil {
		return true, nil
	}
	if l.turns == nil {
		f, err := tryLock(l.path)
		if err != nil || f != nil {
			l.held = f
			return f != nil, err
		}
		if f, err = openLease(l.path); err != nil {
			return false, err
		}
		l.turns = make(chan *os.File, 1)
		go func(turn chan<- *os.File) {
			for {
				err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
				if err == nil {
					turn <- f
					return
				}
				if !errors.Is(err, syscall.EINTR) {
					f.Close()
					turn <- nil // ask again
					return
				}
			}
		}(l.turns)
	}
	select {
	case f := <-l.turns:
		l.turns, l.held = nil, f
	default:
	}
	return l.held != nil, nil
}

// yield lets the old lock go, and lets a turn that comes later pass.
func (l *oldLock) yield() {
	if l.turns != nil {
		select {
		case l.held = <-l.turns:
			l.turns = nil
		default:
		}
	}
	if l.held != nil {
		l.held.Close()
		l.held = nil
	}
}

// wrapper is the old lock as a flock around this command holds it, with the descriptor it passed
// down, if it did.
type wrapper struct {
	held bool
	file *os.File
}

// heldByWrapper says whether a flock around this command holds the old lock at path: this process
// inherited the locked descriptor (locking that one again succeeds, since the lock is its own), or
// an ancestor took the lock and kept the descriptor to itself (flock -o; Linux only).
func heldByWrapper(path string) (wrapper, error) {
	if path == "" {
		return wrapper{}, nil
	}
	probe, err := openLease(path)
	if err != nil {
		return wrapper{}, err
	}
	info, err := probe.Stat()
	probe.Close()
	if err != nil {
		return wrapper{}, err
	}
	fds, _ := os.ReadDir("/dev/fd")
	for _, e := range fds {
		fd, err := strconv.Atoi(e.Name())
		if err != nil || fd < 3 {
			continue
		}
		dup, err := syscall.Dup(fd)
		if err != nil {
			continue
		}
		syscall.CloseOnExec(dup)
		f := os.NewFile(uintptr(dup), path)
		if i, err := f.Stat(); err == nil && os.SameFile(i, info) &&
			syscall.Flock(dup, syscall.LOCK_EX|syscall.LOCK_NB) == nil {
			return wrapper{held: true, file: f}, nil
		}
		f.Close()
	}
	return wrapper{held: slices.Contains(ancestors(), lockHolder(path))}, nil
}

// lockHolder is the process that took the lock on path, from /proc/locks, or 0.
func lockHolder(path string) int {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0
	}
	b, _ := os.ReadFile("/proc/locks")
	for _, l := range strings.Split(string(b), "\n") {
		// 1: FLOCK  ADVISORY  WRITE 1234 fd:01:5678 0 EOF (a waiter's line has "->" first)
		f := strings.Fields(l)
		if len(f) < 6 || f[1] != "FLOCK" || !strings.HasSuffix(f[5], ":"+strconv.FormatUint(st.Ino, 10)) {
			continue
		}
		if pid, err := strconv.Atoi(f[4]); err == nil {
			return pid
		}
	}
	return 0
}

func holderWords(path string) string {
	if pid := lockHolder(path); pid > 0 {
		return fmt.Sprintf(" (pid %d)", pid)
	}
	return ""
}

// ancestors are the processes above this one (Linux; none elsewhere).
func ancestors() []int {
	var out []int
	for pid := os.Getppid(); pid > 1 && len(out) < 64; {
		out = append(out, pid)
		b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		if err != nil {
			return out
		}
		// "<pid> (<name>) <state> <parent> ...": the name may hold spaces and parentheses
		_, rest, _ := strings.Cut(string(b[strings.LastIndexByte(string(b), ')')+1:]), " ")
		f := strings.Fields(rest)
		if len(f) < 2 {
			return out
		}
		if pid, err = strconv.Atoi(f[1]); err != nil {
			return out
		}
	}
	return out
}
