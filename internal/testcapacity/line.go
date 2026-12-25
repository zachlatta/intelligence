package testcapacity

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

// The line. Each command in it keeps a ticket: a file in the lease directory, locked for as long as
// the command lives (its suite inherits it, so for as long as the suite does too). A ticket nobody
// holds a lock on is a dead command's, and counts for nothing. The name carries what decides the
// order, so a rename moves a ticket on in one go:
//
//	intelligence-test-line.<kind>.<phase>.<arrival, in nanoseconds>.<pid>.json
//
// It holds the ticket and then, one a line, the server's answers on who is landing that the command
// added for everyone (answer): they go when it goes.

const ticketPrefix = "intelligence-test-line."

const (
	kindSuite   = "suite"
	kindPackage = "package"

	phaseWait = "wait"
	phaseSlot = "slot" // a suite with the suite lock that only lacks a slot
	phaseRun  = "run"
)

// ticket is one command in the line, as the others read it.
type ticket struct {
	name, kind, phase string // name is the same in every phase
	arrived           time.Time

	Dir     string `json:"dir"`
	Command string `json:"command"`
	PID     int    `json:"pid"`

	answer  answer      // the newest in the ticket
	landing *landingRun // set by order.sort
}

func (t ticket) String() string {
	return fmt.Sprintf("%s in %s (pid %d, since %s)", t.Command, t.Dir, t.PID, t.arrived.UTC().Format(time.RFC3339))
}

type place struct {
	dir, kind, name, path string
	f                     *os.File
}

func join(r Request) (*place, error) {
	kind := kindSuite
	if r.Package {
		kind = kindPackage
	}
	p := &place{dir: r.Dir, kind: kind, name: fmt.Sprintf("%020d.%d", time.Now().UnixNano(), os.Getpid())}
	f, err := os.CreateTemp(r.Dir, "intelligence-test-new.*")
	if err != nil {
		return nil, err
	}
	p.f, p.path = f, f.Name()
	b, _ := json.Marshal(ticket{Dir: r.WorkDir, Command: r.Command, PID: os.Getpid()})
	if _, err = f.Write(b); err == nil {
		err = f.Chmod(0o644) // every user in the line reads it
	}
	if err == nil {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	}
	if err == nil {
		err = p.phase(phaseWait) // only now, locked, is it in the line
	}
	if err != nil {
		f.Close()
		os.Remove(p.path)
		return nil, err
	}
	return p, nil
}

func (p *place) phase(phase string) error {
	path := filepath.Join(p.dir, ticketPrefix+p.kind+"."+phase+"."+p.name+".json")
	if path == p.path {
		return nil
	}
	if err := os.Rename(p.path, path); err != nil {
		return err
	}
	p.path = path
	return nil
}

// tell adds a to the ticket, in one write: who reads the ticket meanwhile finds the answer before it.
func (p *place) tell(a answer) error {
	b, err := json.Marshal(a)
	if err != nil {
		return err
	}
	_, err = p.f.Write(append([]byte{'\n'}, b...))
	return err
}

// sweep removes the ticket once nobody holds it: a process the command left behind may.
func (p *place) sweep() { alive(p.path) }

// alive says whether the ticket at path is held, and removes one that is not.
func alive(path string) (*os.File, bool) {
	f, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err == nil {
		os.Remove(path) // another user's stays, and still counts for nothing
		f.Close()
		return nil, false
	}
	return f, true
}

type line []ticket

// readLine reads the live tickets in dir, in order of arrival.
func readLine(dir string) (line, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var l line
	for _, e := range entries {
		rest, ok := strings.CutPrefix(e.Name(), ticketPrefix)
		parts := strings.Split(strings.TrimSuffix(rest, ".json"), ".")
		if !ok || len(parts) != 4 {
			continue
		}
		f, live := alive(filepath.Join(dir, e.Name()))
		if !live {
			continue
		}
		t := ticket{}
		d := json.NewDecoder(f)
		if err := d.Decode(&t); err != nil {
			t = ticket{Command: "a command"} // it still counts
		} else {
			for a := (answer{}); d.Decode(&a) == nil; a = (answer{}) {
				t.answer = a
			}
		}
		f.Close()
		var nanos int64
		if _, err := fmt.Sscan(strings.TrimLeft(parts[2], "0"), &nanos); err != nil {
			continue
		}
		t.kind, t.phase, t.name, t.arrived = parts[0], parts[1], parts[2]+"."+parts[3], time.Unix(0, nanos)
		l = append(l, t)
	}
	slices.SortFunc(l, func(a, b ticket) int { return strings.Compare(a.name, b.name) })
	return l, nil
}

// answer is the newest in the line that is still good, the same for all who read it.
func (l line) answer() answer {
	var newest answer
	for _, t := range l {
		if t.answer.good() && t.answer.At.After(newest.At) {
			newest = t.answer
		}
	}
	return newest
}

func (l line) inPhase(kind, phase string) []ticket {
	var out []ticket
	for _, t := range l {
		if t.kind == kind && t.phase == phase {
			out = append(out, t)
		}
	}
	return out
}

func (l line) waiting(kind string) []ticket {
	var out []ticket
	for _, t := range l {
		if t.kind == kind && t.phase != phaseRun {
			out = append(out, t)
		}
	}
	return out
}

// describe is the full-suite line in words: what runs, then who waits, in the order they go, and
// why each is where it is.
func describe(l line, suites []ticket, me string) string {
	var b strings.Builder
	for _, t := range l.inPhase(kindSuite, phaseRun) {
		fmt.Fprintf(&b, "\n  running now: %s", t)
	}
	for i, t := range suites {
		fmt.Fprintf(&b, "\n  %d. ", i+1)
		if t.name == me {
			b.WriteString("this one: ")
		}
		b.WriteString(t.String())
		switch {
		case t.landing != nil:
			fmt.Fprintf(&b, ": goes first, run %s (%q) holds the landing place", t.landing.ID, t.landing.Title)
		case i > 0 && suites[i-1].landing == nil:
			b.WriteString(": the one before it came first")
		}
	}
	return b.String()
}

// WaitingForSuite returns the processes that wait in dir's line for the full-suite lock. One whose
// suite runs, or that only waits for a slot with the lock in hand, is not among them.
func WaitingForSuite(dir string) map[int]bool {
	l, err := readLine(dir)
	if err != nil {
		return nil
	}
	pids := map[int]bool{}
	for _, t := range l.inPhase(kindSuite, phaseWait) {
		pids[t.PID] = true
	}
	return pids
}

func (w *waiter) reportLine(l line, suites []ticket, ahead int, waitsFor string) {
	head := "nobody is ahead"
	if ahead > 0 {
		head = fmt.Sprintf("%d ahead", ahead)
	}
	if waitsFor != "" {
		head += "; it waits for " + waitsFor
	}
	text := "waiting for the full-suite lock (one full suite at a time on this host): " + head + describe(l, suites, w.place.name)
	if note := w.order.note(); note != "" && len(suites) > 1 {
		text += "\n  " + note
	}
	w.report("%s", text)
}

// report says how the wait stands: when that changed, and every sayEvery.
func (w *waiter) report(format string, args ...any) {
	text := fmt.Sprintf(format, args...)
	if text == w.said && time.Since(w.saidAt) < sayEvery {
		return
	}
	w.said, w.saidAt = text, time.Now()
	w.say("%s", text)
}

func (w *waiter) say(format string, args ...any) {
	if w.Out != nil {
		fmt.Fprintf(w.Out, format+"\n", args...)
	}
}

// Status is the full-suite line of dir in words, without joining it.
func Status(dir string, landing landing, askErr error) (string, error) {
	l, err := readLine(dir)
	if errors.Is(err, os.ErrNotExist) || err == nil && len(l.inPhase(kindSuite, phaseRun))+len(l.waiting(kindSuite)) == 0 {
		return "no full suite is running or waiting", nil
	}
	if err != nil {
		return "", err
	}
	o := &order{known: answer{time.Now(), landing}, err: askErr}
	if askErr != nil {
		o.known = l.answer()
	}
	text := "full suites on this host, one at a time:" + describe(l, o.sort(l.waiting(kindSuite)), "")
	if note := o.note(); note != "" {
		text += "\n  " + note
	}
	return text, nil
}
