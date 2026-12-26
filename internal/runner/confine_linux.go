package runner

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// A repository's setup and check commands run while the run container holds no login, and nothing
// they start may live on into the time it holds the run's. A process group or a session does not
// bound what a command starts (setsid leaves both), and a process whose parents are gone belongs to
// the container's init. So each command runs under a process of its own that adopts such orphans
// (a child subreaper), and ends only when the kernel says it has no child left: whatever the
// command started is its descendant, and so is dead. That process is this same binary under the
// name confineArg0, which works in a test's binary too; a subreaper inside the runner itself would
// have to tell its own children from the command's.
//
// The command has the same user and can kill that process, which then stops nothing, and can have it end with
// any exit code. So how it ended says nothing of what is left. Only its mark does: once nothing is left it
// writes confinedMark to a pipe from the runner that the command never has, and runConfined asks for it.

const (
	confineArg0 = "intelligence-confine"
	confineExe  = "/proc/self/exe"
	// confineKill is how long the command's processes may take to die once killed.
	confineKill = 10 * time.Second
	// confineFailed is the exit code of a command that could not be confined, as env's and timeout's own
	// failures have it.
	confineFailed = 125
	confinedFD    = 3 // the pipe for the mark: the first of ExtraFiles
)

func init() {
	if len(os.Args) == 2 && os.Args[0] == confineArg0 {
		os.Exit(confine(os.Args[1]))
	}
}

// confine runs command with sh, stops everything it left running, leaves its mark that it did and returns the
// command's exit code. A SIGTERM stops the command itself too.
func confine(command string) int {
	fail := func(err error) int {
		_, _ = fmt.Fprintln(os.Stderr, "[the command could not be confined: "+err.Error()+"]")
		return confineFailed
	}
	// Before anything of the command's runs: it neither inherits the pipe nor can open it in /proc.
	if _, err := unix.FcntlInt(confinedFD, unix.F_SETFD, unix.FD_CLOEXEC); err != nil {
		return fail(fmt.Errorf("no pipe for its mark: %w", err))
	}
	if err := errors.Join(unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0), keepMemoryPrivate()); err != nil {
		return fail(err)
	}
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM)
	cmd := exec.Command("sh", "-c", command)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		return fail(err)
	}
	ended := make(chan error, 1)
	go func() { ended <- cmd.Wait() }()
	var err error
	select {
	case err = <-ended:
	case <-stop:
		for running := true; running; {
			killDescendants()
			select {
			case err = <-ended:
				running = false
			case <-time.After(time.Millisecond):
			}
		}
	}
	if serr := stopDescendants(time.Now().Add(confineKill)); serr != nil {
		return fail(serr)
	}
	if _, werr := unix.Write(confinedFD, []byte(confinedMark)); werr != nil {
		return fail(fmt.Errorf("leaving its mark: %w", werr))
	}
	var ee *exec.ExitError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &ee) && ee.ExitCode() >= 0:
		return ee.ExitCode()
	case errors.As(err, &ee):
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return 128 + int(ws.Signal()) // as a shell reports it
		}
	}
	return fail(err)
}

// stopDescendants kills every descendant of this process until it has no child left, which the
// kernel, not a look at /proc, decides: as their reaper, it is the parent of the topmost of any that live.
func stopDescendants(deadline time.Time) error {
	for {
		pid, err := unix.Wait4(-1, nil, unix.WNOHANG|unix.WALL, nil)
		switch {
		case errors.Is(err, unix.ECHILD):
			return nil
		case errors.Is(err, unix.EINTR), pid > 0:
			continue
		case err != nil:
			return err
		}
		if time.Now().After(deadline) {
			return errors.New("processes it started would not stop")
		}
		killDescendants()
		time.Sleep(time.Millisecond)
	}
}

func killDescendants() {
	parents := map[int]int{}
	stats, _ := filepath.Glob("/proc/[0-9]*/stat")
	for _, name := range stats {
		b, err := os.ReadFile(name)
		if err != nil {
			continue // it ended meanwhile
		}
		// pid (comm) state ppid ...: comm may hold anything, a ')' too.
		s := string(b)
		pid, perr := strconv.Atoi(strings.TrimSpace(s[:max(0, strings.IndexByte(s, '('))]))
		f := strings.Fields(s[strings.LastIndexByte(s, ')')+1:])
		if perr != nil || len(f) < 2 {
			continue
		}
		if ppid, err := strconv.Atoi(f[1]); err == nil {
			parents[pid] = ppid
		}
	}
	self := os.Getpid()
	for pid := range parents {
		for p, n := pid, 0; p > 1 && n < len(parents); p, n = parents[p], n+1 {
			if parents[p] == self {
				_ = unix.Kill(pid, unix.SIGKILL)
				break
			}
		}
	}
}

// keepMemoryPrivate keeps this process's memory, environment and file descriptors from the other
// processes of its user, which could otherwise read them in /proc or attach to it.
func keepMemoryPrivate() error { return unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0) }
