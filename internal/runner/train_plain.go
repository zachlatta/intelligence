package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

// PlainTrainChecks runs a release's checks as this host's own user, with no wall around them.
// Because HOME is the host user's own, the checked code can read what that user can read. So it may
// run only as the Unix user that this host's runs have already: see ExpectedUID.
//
// Run gives a check's outcome only once its whole process group is gone. A process that moved to
// another group or session, or that another service (Docker, systemd) started for the check, is not
// stopped: that too would take a wall.
type PlainTrainChecks struct {
	// ExpectedUID is the Unix user ID that runs use on this host, from the host's own settings. Run
	// refuses every check when it is nil (not known) or is not this process's user. Never fill it
	// from os.Getuid: that would compare the user with itself.
	ExpectedUID *int
	// Env is PATH, HOME and the other settings a check needs. Nothing is inherited.
	Env []string
	// Lock takes the host's full-suite test line for command in dir (testcapacity.Acquire). It must
	// stop waiting when ctx ends, and what it took must outlive ctx, until release. The check
	// inherits files (testcapacity.Lease.Files), the open files that carry the locks, so the line
	// stays taken while the check lives even if this process dies. Only preflight, lint-go and build run
	// without it: with a nil Lock, or no files, every other check is refused.
	Lock    func(ctx context.Context, dir, command string) (release func(), files []*os.File, err error)
	MaxWait time.Duration // for Lock, apart from the check's own timeout; 0 means one hour

	// For tests; the zero values mean the real ones.
	getuid func() int
	now    func() time.Time
	kill   func(pid int, sig syscall.Signal) error
	grace  time.Duration
}

// ErrTrainLine says nothing about the release: no check ran, so it can be asked for again.
var ErrTrainLine = errors.New("the host's test line did not move in time")

// PlainChecksNotice tells the people who read a release's result what PlainTrainChecks lacks.
const PlainChecksNotice = "checks run without a wall around them"

var (
	errPlainUser    = errors.New("release checks require the same Unix user that runs use on this host")
	errPlainCleanup = errors.New("a release check's processes could not be confirmed gone")
)

const (
	plainLineWait = time.Hour
	plainGrace    = 5 * time.Second // for killed processes to be gone and their output to end
	// The variable that tells scripts/with-test-capacity its caller holds the line already.
	plainLineHeld = "INTELLIGENCE_TEST_CAPACITY_HELD"
)

var _ TrainIsolation = PlainTrainChecks{}

func (p PlainTrainChecks) Run(ctx context.Context, before func(context.Context) error, dir string, env []string, c GateCheck) (GateOutcome, error) {
	getuid := p.getuid
	if getuid == nil {
		getuid = os.Getuid
	}
	if p.ExpectedUID == nil || getuid() != *p.ExpectedUID {
		return GateOutcome{}, errPlainUser
	}
	if dir == "" {
		return GateOutcome{}, errors.New("a release check needs a directory")
	}
	if strings.TrimSpace(c.Run) == "" {
		return GateOutcome{}, errors.New("a release check needs a command")
	}
	child, err := plainCheckEnv(p.Env, env)
	if err != nil {
		return GateOutcome{}, err
	}
	if err := ctx.Err(); err != nil {
		return GateOutcome{}, err
	}
	var files []*os.File
	if c.Name != "preflight" && c.Name != "lint-go" && c.Name != "build" {
		release, held, err := p.line(ctx, dir, c.Run)
		if err != nil {
			return GateOutcome{}, err
		}
		defer release()
		files = held
		child = append(child, plainLineHeld+"=1")
	}
	return p.run(ctx, before, dir, child, files, c)
}

// line waits for the host's test line, at most MaxWait.
func (p PlainTrainChecks) line(ctx context.Context, dir, command string) (func(), []*os.File, error) {
	if p.Lock == nil {
		return nil, nil, errors.New("this release check needs the host's test line, and none is set up")
	}
	limit := p.MaxWait
	if limit <= 0 {
		limit = plainLineWait
	}
	wait, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	release, files, err := p.Lock(wait, dir, command)
	// First of all, since Lock may still take the line as its time ends: too late to start work.
	now := p.now
	if now == nil {
		now = time.Now
	}
	deadline, _ := wait.Deadline()
	late := ctx.Err()
	if late == nil && (wait.Err() != nil || !now().Before(deadline)) {
		late = ErrTrainLine
	}
	switch {
	case late != nil:
		err = late
	case err != nil:
		return nil, nil, fmt.Errorf("take the host's test line: %w", err)
	case release == nil:
		return nil, nil, errors.New("take the host's test line: no way to release it")
	case len(files) == 0 || slices.Contains(files, nil):
		err = errors.New("take the host's test line: no open files for the check to hold it with")
	default:
		return release, files, nil
	}
	if release != nil {
		release()
	}
	return nil, nil, err
}

// plainCheckEnv joins the host's settings and the call's own. The call's win, except PATH: it names
// only the system's directories there, and the host's says where its tools are. Every directory in a
// PATH must be absolute: a relative or empty one would find programs in the checkout.
//
// The result is never nil, since os/exec gives a nil environment everything this process has.
func plainCheckEnv(host, call []string) ([]string, error) {
	out := make([]string, 0, len(host)+len(call)+1)
	path := ""
	for i, list := range [][]string{host, call} {
		for _, entry := range list {
			name, value, ok := strings.Cut(entry, "=")
			if !ok || name == "" || strings.Contains(entry, "\x00") {
				// The entry itself may be a secret: do not show it.
				return nil, errors.New("a release check's environment has a malformed entry")
			}
			upper := strings.ToUpper(name)
			for _, word := range []string{"TOKEN", "KEY", "SECRET", "PASSWORD", "AUTH"} {
				if strings.Contains(upper, word) {
					return nil, fmt.Errorf("a release check may not have the variable %s", name)
				}
			}
			if name == plainLineHeld { // only Run knows whether the line is held
				continue
			}
			if name == "PATH" {
				if value == "" { // the shell reads it as the current directory
					return nil, errors.New("a release check's PATH may not be empty")
				}
				for _, dir := range filepath.SplitList(value) {
					if !filepath.IsAbs(dir) {
						return nil, errors.New("a release check's PATH may name only absolute directories")
					}
				}
				if i == 0 {
					path = entry
				}
			}
			out = append(out, entry)
		}
	}
	if path != "" {
		out = append(out, path) // os/exec uses the last of a name
	}
	return out, nil
}

func (p PlainTrainChecks) run(ctx context.Context, before func(context.Context) error, dir string, env []string, files []*os.File, c GateCheck) (GateOutcome, error) {
	if err := ctx.Err(); err != nil {
		return GateOutcome{}, err
	}
	o := GateOutcome{Name: c.Name, Run: c.Run, Required: c.Required, Heavy: c.Heavy}
	// A pipe of our own, not os/exec's: Wait then returns as the shell exits, even while something
	// it left behind still holds the output open, and that can be killed at once.
	r, w, err := os.Pipe()
	if err != nil {
		return GateOutcome{}, err
	}
	defer func() { _ = r.Close() }()
	cmd := exec.Command("/bin/sh", "-c", c.Run)
	cmd.Dir, cmd.Env = dir, env
	cmd.Stdout, cmd.Stderr, cmd.ExtraFiles = w, w, files
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if before != nil {
		if err := before(ctx); err != nil {
			_ = w.Close()
			return GateOutcome{}, err
		}
		if err := ctx.Err(); err != nil {
			_ = w.Close()
			return GateOutcome{}, err
		}
	}
	start := time.Now()
	err = cmd.Start()
	_ = w.Close()
	if err != nil {
		o.Result, o.ExitCode, o.Output = GateError, -1, cleanOutput(err.Error())
		return o, nil
	}
	group := cmd.Process.Pid

	out := &tailBuffer{max: maxGateOutput}
	copied := make(chan struct{})
	go func() {
		defer close(copied)
		_, _ = io.Copy(out, r)
	}()
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()

	var expired <-chan time.Time
	if c.Timeout > 0 {
		timer := time.NewTimer(c.Timeout)
		defer timer.Stop()
		expired = timer.C
	}
	timedOut, running := false, true
	select {
	case err = <-exited:
		running = false
	case <-expired:
		timedOut = true
	case <-ctx.Done():
	}
	o.DurationMS = time.Since(start).Milliseconds()
	grace := p.grace
	if grace <= 0 {
		grace = plainGrace
	}
	deadline := time.Now().Add(grace)
	killed := p.signal(group, syscall.SIGKILL)
	if running {
		select {
		case err = <-exited:
		case <-time.After(grace):
			return GateOutcome{}, errors.Join(ctx.Err(), errPlainCleanup, killed)
		}
	}
	if err := p.gone(group, deadline); err != nil {
		return GateOutcome{}, errors.Join(ctx.Err(), errPlainCleanup, err)
	}
	select {
	case <-copied:
	case <-time.After(grace):
		_ = r.Close() // a process outside the group still holds the other end
		<-copied
	}

	if err := ctx.Err(); err != nil {
		return GateOutcome{}, err
	}
	var exit *exec.ExitError
	switch {
	case timedOut:
		o.Result, o.ExitCode = GateTimeout, -1
		out.WriteString(fmt.Sprintf("\n[stopped after its timeout, %s]", c.Timeout))
	case err == nil:
		o.Result = GatePass
	case errors.As(err, &exit) && exit != nil:
		o.Result, o.ExitCode = GateFail, exit.ExitCode()
	default:
		o.Result, o.ExitCode = GateError, -1
		out.WriteString("\n" + err.Error())
	}
	o.Output = cleanOutput(out.String())
	return o, nil
}

func (p PlainTrainChecks) signal(group int, sig syscall.Signal) error {
	if p.kill != nil {
		return p.kill(-group, sig)
	}
	return syscall.Kill(-group, sig)
}

// gone waits until a killed process group, whose leader was collected, has no process left. Only
// ESRCH says so: any other answer, a permission error too, means that something may be there. A dead
// process counts until its new parent collects it.
func (p PlainTrainChecks) gone(group int, deadline time.Time) error {
	for {
		err := p.signal(group, 0)
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		if !time.Now().Before(deadline) {
			if err == nil {
				err = errors.New("the process group is still there")
			}
			return err
		}
		// This process is that new parent when it is a container's first process.
		_, _ = syscall.Wait4(-group, nil, syscall.WNOHANG, nil)
		time.Sleep(5 * time.Millisecond)
	}
}
