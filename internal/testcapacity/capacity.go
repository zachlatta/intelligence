// Package testcapacity bounds heavyweight test suites across worktrees on one host: one full suite
// at a time, which the run that is landing gets first, and host-wide slots (at least two, scaled
// with host CPU and RAM) that suites and single packages share. These are local process leases, not
// application state. The kernel releases them when the last process that holds one exits.
package testcapacity

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// Dir is where the leases live: INTELLIGENCE_TEST_CAPACITY_DIR when set; inside a V2 run
// container (INTELLIGENCE_RUNNER_IO, which only the runner sets) the container's own temp
// directory, since its root is read-only and its cgroup already bounds what its suites use; else
// /var/lock, which every user and worktree on a Linux host shares.
func Dir(getenv func(string) string) string {
	if d := getenv("INTELLIGENCE_TEST_CAPACITY_DIR"); d != "" {
		return d
	}
	if getenv("INTELLIGENCE_RUNNER_IO") != "" {
		return os.TempDir()
	}
	return "/var/lock"
}

// LegacyLock is the lock agents took by hand, with flock, before the command took one itself:
// /tmp/<host>-full-suite.lock, or INTELLIGENCE_TEST_LEGACY_LOCK ("off" for none). Suites take it
// too, so that a checkout without this command, whose suites are still wrapped by hand, and one with
// it exclude each other. A V2 run container has its own /tmp and no old wrapper.
func LegacyLock(getenv func(string) string, hostname string) string {
	switch p := getenv("INTELLIGENCE_TEST_LEGACY_LOCK"); {
	case p == "off":
		return ""
	case p != "":
		return p
	case getenv("INTELLIGENCE_RUNNER_IO") != "" || hostname == "":
		return ""
	}
	short, _, _ := strings.Cut(hostname, ".")
	return "/tmp/" + short + "-full-suite.lock"
}

// Request is one command that wants a lease.
type Request struct {
	Dir     string // where the leases live (Dir)
	Package bool   // a single package: a slot is enough
	Slots   int    // host-wide slots; <= 0 uses Slots(os.Getenv)
	Legacy  string // the old lock's path (LegacyLock), "" for none
	WorkDir string // the checkout it runs in, by its real path
	Command string // in words, for the others in line
	// Landing asks the server which checkouts are landing (askServer). Nil: plain order of arrival.
	Landing func(context.Context) (landing, error)
	Out     io.Writer // where the line is reported; nil for nowhere
}

// Lease is what a command holds while it runs. Its files must be passed to the command
// (ExtraFiles), so that killing the wrapper admits nobody while the command is still alive.
type Lease struct {
	Files []*os.File
	place *place
}

// Close lets go of the wrapper's own hold. The lease ends when the command's processes, which
// inherited it, are gone too.
func (l *Lease) Close() {
	for _, f := range l.Files {
		f.Close()
	}
	l.place.sweep()
}

const (
	pollEvery = 100 * time.Millisecond
	sayEvery  = 5 * time.Minute // how often a waiting command repeats an unchanged line
)

// Acquire waits for r's turn and its locks: for a single package, a slot; for a full suite, the old
// lock, then the suite lock, then a slot. Every suite takes them in that order, and whoever holds a
// slot already runs, so nobody waits for one who waits for them.
func Acquire(ctx context.Context, r Request) (*Lease, error) {
	p, err := join(r)
	if err != nil {
		return nil, err
	}
	slots := r.Slots
	if slots <= 0 {
		if n, err := Slots(os.Getenv); err == nil {
			slots = n
		} else {
			slots = MinSlots
		}
	}
	w := &waiter{Request: r, slots: slots, place: p, old: &oldLock{path: r.Legacy}, order: &order{ask: r.Landing}}
	if !r.Package {
		if w.wrapper, err = heldByWrapper(r.Legacy); err != nil {
			w.say("the old lock %s cannot be read (%v): going on without it", r.Legacy, err)
			w.old.path = ""
		}
		if w.wrapper.held {
			w.old.path = "" // the wrapper around this command has it
			w.say("the flock around this command already holds the old lock %s; the command takes the full-suite lock itself, so leave the flock out", r.Legacy)
		}
	}
	for {
		if err := ctx.Err(); err != nil {
			w.leave()
			return nil, err
		}
		lease, err := w.step(ctx)
		if err != nil {
			w.leave()
			return nil, err
		}
		if lease != nil {
			return lease, nil
		}
		timer := time.NewTimer(pollEvery)
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
	}
}

type waiter struct {
	Request
	slots   int
	place   *place
	wrapper wrapper
	old     *oldLock
	suite   *os.File
	order   *order

	said   string
	saidAt time.Time
}

// step looks at the line once and takes what it can: the lease when all is taken, else nil.
func (w *waiter) step(ctx context.Context) (*Lease, error) {
	line, err := readLine(w.Dir)
	if err != nil {
		return nil, err
	}
	if w.Package {
		// A suite that has its lock and only lacks a slot gets the next one.
		ahead := w.ahead(line.waiting(kindPackage))
		if n := len(line.inPhase(kindSuite, phaseSlot)); n > 0 || len(ahead) > 0 {
			w.report("waiting for test capacity (%d host-wide slots): %d ahead", w.slots, n+len(ahead))
			return nil, nil
		}
		slot, err := takeSlot(w.Dir, w.slots)
		if err != nil || slot == nil {
			if err == nil {
				w.report("waiting for test capacity (%d host-wide slots): nobody is ahead", w.slots)
			}
			return nil, err
		}
		return w.run(slot)
	}

	suites := line.waiting(kindSuite)
	if len(suites) > 1 {
		// It matters who is landing only when several wait.
		if !w.order.refresh(ctx, line, w.place) {
			return nil, nil
		}
		suites = w.order.sort(suites)
	}
	ahead := w.ahead(suites)
	// Inside the old wrapper it holds the lock everyone else needs first, so none of them can be
	// ahead: waiting for them would be waiting for itself.
	if len(ahead) > 0 && !w.wrapper.held {
		w.release()
		if err := w.place.phase(phaseWait); err != nil {
			return nil, err
		}
		w.reportLine(line, suites, len(ahead), "")
		return nil, nil
	}
	if ok, err := w.old.take(); err != nil || !ok {
		if err == nil {
			w.reportLine(line, suites, 0, "the old lock "+w.Legacy+", which a checkout without this command holds"+holderWords(w.Legacy))
		}
		return nil, err
	}
	if w.suite == nil {
		if w.suite, err = tryLock(filepath.Join(w.Dir, "intelligence-full-suite.lock")); err != nil || w.suite == nil {
			if err == nil {
				w.reportLine(line, suites, 0, "the suite in progress")
			}
			return nil, err
		}
		if err := w.place.phase(phaseSlot); err != nil {
			return nil, err
		}
	}
	slot, err := takeSlot(w.Dir, w.slots)
	if err != nil || slot == nil {
		if err == nil {
			waitsFor := "a slot: single packages have both"
			if w.slots != 2 {
				waitsFor = fmt.Sprintf("a slot: single packages hold all %d", w.slots)
			}
			w.reportLine(line, suites, 0, waitsFor)
		}
		return nil, err
	}
	return w.run(slot)
}

// run is the lease, now that w has all it needs.
func (w *waiter) run(slot *os.File) (*Lease, error) {
	if err := w.place.phase(phaseRun); err != nil {
		slot.Close()
		return nil, err
	}
	l := &Lease{Files: []*os.File{slot, w.place.f}, place: w.place}
	for _, f := range []*os.File{w.suite, w.old.held, w.wrapper.file} {
		if f != nil {
			l.Files = append(l.Files, f)
		}
	}
	return l, nil
}

// ahead is what of line comes before w.
func (w *waiter) ahead(line []ticket) []ticket {
	for i, t := range line {
		if t.name == w.place.name {
			return line[:i]
		}
	}
	return line
}

func (w *waiter) release() {
	w.old.yield()
	if w.suite != nil {
		w.suite.Close()
		w.suite = nil
	}
}

func (w *waiter) leave() {
	w.release()
	w.place.f.Close()
	w.place.sweep()
}

// takeSlot takes a free slot, or returns nil when all slots are taken.
func takeSlot(dir string, slots int) (*os.File, error) {
	for slot := range slots {
		f, err := tryLock(filepath.Join(dir, fmt.Sprintf("intelligence-heavy-test-%d.lock", slot)))
		if err != nil || f != nil {
			return f, err
		}
	}
	return nil, nil
}

// tryLock takes the lock file at path if it is free now, or returns nil.
func tryLock(path string) (*os.File, error) {
	f, err := openLease(path)
	if err != nil {
		return nil, err
	}
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err == nil {
		return f, nil
	}
	f.Close()
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return nil, nil
	}
	return nil, err
}

// openLease opens a lock file, making it if it is missing. A read-only descriptor lets different
// users share one. Never unlink a lock file: that would make two lock domains. Existing files are
// opened without O_CREATE: protected_regular rejects nonexclusive creation opens of another user's
// file in a shared sticky directory, even read-only.
func openLease(path string) (*os.File, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		f, err = os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDONLY, 0o444)
		if errors.Is(err, os.ErrExist) {
			f, err = os.Open(path)
		} else if err == nil {
			// All users must be able to read new leases, even with a restrictive creator umask.
			err = f.Chmod(0o444)
		}
	}
	if err != nil {
		if f != nil {
			f.Close()
		}
		return nil, err
	}
	info, err := f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = fmt.Errorf("test lease %s is not a regular file", path)
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}
