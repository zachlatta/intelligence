package testcapacity

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// These tests run the real command in processes of their own: this test binary is the command
// (asCommand), an old wrapper (asOldFlock) and a suite that runs until it is told to end (asSuite).
const (
	helperEnv  = "TEST_CAPACITY_HELPER"
	asCommand  = "command"
	asOldFlock = "old-flock"
	asSuite    = "suite"
)

func TestMain(m *testing.M) {
	switch os.Getenv(helperEnv) {
	case asCommand:
		// Helpers must never sweep the host's shared /var/tmp.
		preferredGoTempBase = os.Getenv("TEST_CAPACITY_GOTMP_BASE")
		os.Exit(Main(os.Args[1:], os.Getenv, os.Stderr))
	case asOldFlock:
		os.Exit(oldFlock(os.Args[1], os.Args[2:]))
	case asSuite:
		os.Exit(suite(os.Args[1], os.Args[2]))
	}
	os.Exit(m.Run())
}

// oldFlock is `flock <path> <command>`, as util-linux and BusyBox do it: the command inherits the
// locked descriptor. (macOS has no flock command, and these tests run there too.)
func oldFlock(path string, args []string) int {
	f, err := os.OpenFile(path, os.O_RDONLY|os.O_CREATE, 0o666)
	if err == nil {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 66
	}
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Stdout, cmd.Stderr, cmd.ExtraFiles = os.Stdout, os.Stderr, []*os.File{f}
	cmd.Env = append(os.Environ(), helperEnv+"="+os.Getenv("NEXT_HELPER"))
	if err := cmd.Run(); err != nil {
		return cmd.ProcessState.ExitCode()
	}
	return 0
}

// suite logs "start <name>", runs until the file <dir>/<name>.end holds its exit code, and logs
// "end <name>". One suite starting while another runs shows as two starts with no end between.
func suite(dir, name string) int {
	logLine := func(s string) {
		f, err := os.OpenFile(filepath.Join(dir, "log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			os.Exit(90)
		}
		fmt.Fprintln(f, s)
		f.Close()
	}
	logLine("start " + name)
	for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if b, err := os.ReadFile(filepath.Join(dir, name+".end")); err == nil {
			logLine("end " + name)
			var code int
			fmt.Sscan(string(b), &code)
			return code
		}
	}
	return 91
}

// host is a machine with its lock directory, its old lock, and what the server says is landing.
type host struct {
	t           *testing.T
	locks, logs string
	old         string // the old lock's path
	bin         string // holds the fake `intelligence` command
}

func newHost(t *testing.T) *host {
	t.Helper()
	root := t.TempDir()
	h := &host{t: t, locks: filepath.Join(root, "locks"), logs: filepath.Join(root, "logs"),
		old: filepath.Join(root, "host-1-full-suite.lock"), bin: filepath.Join(root, "bin")}
	for _, d := range []string{h.locks, h.logs, h.bin} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	h.write(filepath.Join(h.bin, "intelligence"), "#!/bin/sh\ncat '"+h.bin+"/answer' 2>/dev/null || { echo 'connection refused' >&2; exit 1; }\n", 0o755)
	return h
}

func (h *host) write(path, body string, mode os.FileMode) {
	h.t.Helper()
	if err := os.WriteFile(path+".new", []byte(body), mode); err != nil {
		h.t.Fatal(err)
	}
	if err := os.Rename(path+".new", path); err != nil {
		h.t.Fatal(err)
	}
}

// landing is what the server answers: the run that holds the landing place, in dir.
func (h *host) landing(dir string) {
	h.t.Helper()
	h.write(filepath.Join(h.bin, "answer"), fmt.Sprintf(
		`{"columns":[{"name":"run_id"},{"name":"title"},{"name":"directory"}],"rows":[["11111111-2222-3333-4444-555555555555","Add a page",%q]],"rowCount":1}`, dir), 0o644)
}

func (h *host) serverDown() { os.Remove(filepath.Join(h.bin, "answer")) }

func (h *host) worktree(name string) string {
	h.t.Helper()
	dir := filepath.Join(filepath.Dir(h.locks), "worktrees", name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		h.t.Fatal(err)
	}
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		h.t.Fatal(err)
	}
	return real
}

type proc struct {
	*exec.Cmd
	t       *testing.T
	name    string
	mu      sync.Mutex
	out     bytes.Buffer
	done    chan struct{}
	drained chan struct{}
	readErr error
}

func (p *proc) said() string { p.mu.Lock(); defer p.mu.Unlock(); return p.out.String() }

// Wait for the last write only when checking the complete output. A killed
// wrapper can exit while its suite still holds the pipe open.
func (p *proc) finalOutput() string {
	p.t.Helper()
	select {
	case <-p.drained:
		if p.readErr != nil {
			p.t.Fatalf("reading %s output: %v", p.name, p.readErr)
		}
	case <-time.After(20 * time.Second):
		p.t.Fatalf("%s output did not end: %q", p.name, p.said())
	}
	return p.said()
}

// run starts the command for suite name in worktree name; with helper asOldFlock it is wrapped in
// the old lock first, and next says what the wrapper runs.
func (h *host) run(name, helper, next string, args ...string) *proc {
	h.t.Helper()
	argv := append(args, h.suite(name)...)
	if helper == asOldFlock {
		pre := []string{h.old}
		if next == asCommand {
			pre = append(pre, os.Args[0])
		}
		argv = append(pre, argv...)
	}
	return h.start(name, argv, helperEnv+"="+helper, "NEXT_HELPER="+next)
}

// suite is the command line of suite name.
func (h *host) suite(name string) []string {
	return []string{"env", helperEnv + "=" + asSuite, os.Args[0], h.logs, name}
}

func (h *host) start(name string, argv []string, env ...string) *proc {
	h.t.Helper()
	p := &proc{Cmd: exec.Command(os.Args[0], argv...), t: h.t, name: name, done: make(chan struct{})}
	p.Dir = h.worktree(name)
	p.Env = append(os.Environ(), "PATH="+h.bin+":"+os.Getenv("PATH"), "PWD="+p.Dir,
		"INTELLIGENCE_TEST_CAPACITY_HELD=", "INTELLIGENCE_RUNNER_IO=", "INTELLIGENCE_TEST_CAPACITY_DIR="+h.locks,
		"INTELLIGENCE_TEST_LEGACY_LOCK="+h.old, "INTELLIGENCE_TEST_SLOTS=2")
	p.Env = append(p.Env, env...)
	r, w, err := os.Pipe()
	if err != nil {
		h.t.Fatal(err)
	}
	p.Stderr, p.Stdout = w, w
	if err := p.Start(); err != nil {
		h.t.Fatal(errors.Join(err, r.Close(), w.Close()))
	}
	p.drained = make(chan struct{})
	go func() {
		s := bufio.NewReader(r)
		for {
			line, err := s.ReadString('\n')
			p.mu.Lock()
			p.out.WriteString(line)
			p.mu.Unlock()
			if err != nil {
				if err != io.EOF {
					p.readErr = err
				}
				p.readErr = errors.Join(p.readErr, r.Close())
				close(p.drained)
				return
			}
		}
	}()
	go func() { p.Wait(); close(p.done) }()
	h.t.Cleanup(func() {
		p.Process.Kill()
		<-p.done
		// What it started may go on without it, and writes in the folder that the test then removes.
		h.end(name, 0)
		select {
		case <-p.drained:
		case <-time.After(10 * time.Second):
		}
	})
	if err := w.Close(); err != nil {
		h.t.Fatal(err)
	}
	return p
}

// command is a full suite through the command; pkg is a single package through it.
func (h *host) command(name string) *proc { h.t.Helper(); return h.run(name, asCommand, asSuite) }
func (h *host) pkg(name string) *proc {
	h.t.Helper()
	return h.run(name, asCommand, asSuite, "--package")
}

func (h *host) end(name string, code int) {
	h.t.Helper()
	h.write(filepath.Join(h.logs, name+".end"), fmt.Sprint(code), 0o644)
}

func (h *host) again(name string) { os.Remove(filepath.Join(h.logs, name+".end")) }

func (h *host) log() string {
	b, _ := os.ReadFile(filepath.Join(h.logs, "log"))
	return strings.ReplaceAll(strings.TrimSpace(string(b)), "\n", ", ")
}

func (h *host) wantLog(want string) {
	h.t.Helper()
	eventually(h.t, func() bool { return h.log() == want }, func() string { return fmt.Sprintf("suites ran %q, want %q", h.log(), want) })
}

// stays checks that the log is still want a moment later: nothing else started.
func (h *host) stays(want string) {
	h.t.Helper()
	time.Sleep(400 * time.Millisecond)
	if got := h.log(); got != want {
		h.t.Fatalf("suites ran %q, want still %q", got, want)
	}
}

func (p *proc) wantSaid(want ...string) {
	p.t.Helper()
	eventually(p.t, func() bool {
		for _, w := range want {
			if !strings.Contains(p.said(), w) {
				return false
			}
		}
		return true
	}, func() string { return fmt.Sprintf("%s said %q, want all of %q", p.name, p.said(), want) })
}

func (p *proc) wantExit(code int) {
	p.t.Helper()
	select {
	case <-p.done:
	case <-time.After(20 * time.Second):
		p.t.Fatalf("%s did not end; it said %q", p.name, p.said())
	}
	if got := p.ProcessState.ExitCode(); got != code {
		p.t.Fatalf("%s exited %d, want %d; it said %q", p.name, got, code, p.said())
	}
}

func eventually(t *testing.T, ok func() bool, why func() string) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal(why())
		}
	}
}

// One full suite at a time, in the order they came; the line says who runs, who is ahead and why.
func TestSuitesRunOneAtATimeInArrivalOrder(t *testing.T) {
	t.Parallel()
	h := newHost(t)
	h.landing("/nowhere")
	h.command("a")
	h.wantLog("start a")
	b := h.command("b")
	b.wantSaid("waiting for the full-suite lock", "running now: ", "worktrees/a", "nobody is ahead")
	c := h.command("c")
	c.wantSaid("1 ahead", "worktrees/b", "came first")
	h.stays("start a")
	h.end("a", 0)
	h.wantLog("start a, end a, start b")
	h.stays("start a, end a, start b")
	h.end("b", 3)
	b.wantExit(3)
	h.wantLog("start a, end a, start b, end b, start c")
	h.end("c", 0)
	c.wantExit(0)
}

// The run that holds the landing place goes next though it came last, and the suite in progress
// finishes untouched. It fails, comes back last again and is first again.
func TestTheLandingRunGoesNextAndKeepsItsPlaceWhenItsSuiteFails(t *testing.T) {
	t.Parallel()
	h := newHost(t)
	h.landing(h.worktree("landing"))
	a := h.command("a")
	h.wantLog("start a")
	b := h.command("b")
	b.wantSaid("nobody is ahead")
	c := h.command("c")
	c.wantSaid("1 ahead")
	l := h.command("landing")
	l.wantSaid("nobody is ahead", "holds the landing place")
	b.wantSaid("1 ahead", "worktrees/landing", "run 11111111-2222-3333-4444-555555555555", "holds the landing place")
	h.stays("start a")
	h.end("a", 0)
	a.wantExit(0)
	h.wantLog("start a, end a, start landing")
	h.end("landing", 1)
	l.wantExit(1)
	h.wantLog("start a, end a, start landing, end landing, start b")

	h.again("landing")
	l = h.command("landing")
	l.wantSaid("nobody is ahead", "holds the landing place")
	c.wantSaid("1 ahead", "worktrees/landing")
	h.end("b", 0)
	h.wantLog("start a, end a, start landing, end landing, start b, end b, start landing")
	h.end("landing", 0)
	l.wantExit(0)
	h.wantLog("start a, end a, start landing, end landing, start b, end b, start landing, end landing, start c")
	h.end("c", 0)
	c.wantExit(0)
}

// A landing run that dies while it waits holds nobody up, and one that says it is landing but is
// not the server's gets no turn before its own.
func TestADeadLandingRunHoldsNobodyUpAndAClaimIsNotEnough(t *testing.T) {
	t.Parallel()
	h := newHost(t)
	h.landing(h.worktree("landing"))
	h.command("a")
	h.wantLog("start a")
	b := h.command("b")
	b.wantSaid("nobody is ahead")
	l := h.command("landing")
	b.wantSaid("1 ahead")
	claims := h.start("claims", h.suite("claims"), helperEnv+"="+asCommand,
		"INTELLIGENCE_TEST_LANDING=1", "LANDING=1")
	claims.wantSaid("2 ahead")
	l.Process.Kill()
	<-l.done
	h.end("a", 0)
	h.wantLog("start a, end a, start b")
	h.end("b", 0)
	h.wantLog("start a, end a, start b, end b, start claims")
	h.end("claims", 0)
	claims.wantExit(0)
}

// With no answer from the server, and with none at all on this host, suites still run, in plain
// order, and the line says so.
func TestSuitesRunInPlainOrderWithoutTheServer(t *testing.T) {
	t.Parallel()
	h := newHost(t)
	h.serverDown()
	h.command("a")
	h.wantLog("start a")
	b := h.command("b")
	b.wantSaid("nobody is ahead")
	l := h.command("landing")
	l.wantSaid("1 ahead", "plain order of arrival", "connection refused")
	h.end("a", 0)
	h.wantLog("start a, end a, start b")
	h.end("b", 0)
	h.wantLog("start a, end a, start b, end b, start landing")
	h.end("landing", 0)
	l.wantExit(0)
}

// Waiters that got different answers from the server still agree on who goes next. If each went by
// its own, the landing suite would step aside for one that came first and that one for the landing
// suite, and the free lock would stay free.
func TestTheLandingRunGoesNextThoughItsOwnCommandCannotAsk(t *testing.T) {
	t.Parallel()
	h := newHost(t)
	h.landing(h.worktree("landing"))
	h.command("a")
	h.wantLog("start a")
	b := h.command("b")
	b.wantSaid("nobody is ahead")
	env, err := exec.LookPath("env")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir() // without an intelligence command
	if err := os.Symlink(env, filepath.Join(bin, "env")); err != nil {
		t.Fatal(err)
	}
	l := h.start("landing", h.suite("landing"), helperEnv+"="+asCommand, "PATH="+bin)
	l.wantSaid("worktrees/landing")
	b.wantSaid("1 ahead", "worktrees/landing")
	h.end("a", 0)
	h.wantLog("start a, end a, start landing")
	h.end("landing", 0)
	l.wantExit(0)
	h.wantLog("start a, end a, start landing, end landing, start b")
	h.end("b", 0)
	b.wantExit(0)
}

func TestTheLandingRunGoesNextThoughTheServerWentDownBeforeItCame(t *testing.T) {
	t.Parallel()
	h := newHost(t)
	h.landing(h.worktree("landing"))
	h.command("a")
	h.wantLog("start a")
	b := h.command("b")
	b.wantSaid("nobody is ahead")
	c := h.command("c")
	c.wantSaid("1 ahead")
	eventually(t, func() bool { // on a busy host both may have asked in vain, and ask again later
		l, err := readLine(h.locks)
		return err == nil && l.answer().good()
	}, func() string { return "the server's answer never got into the line" })
	h.serverDown()
	l := h.command("landing")
	l.wantSaid("worktrees/landing")
	b.wantSaid("1 ahead", "worktrees/landing")
	h.end("a", 0)
	h.wantLog("start a, end a, start landing")
	h.end("landing", 0)
	l.wantExit(0)
	h.wantLog("start a, end a, start landing, end landing, start b")
	h.end("b", 0)
	h.wantLog("start a, end a, start landing, end landing, start b, end b, start c")
	h.end("c", 0)
	c.wantExit(0)
}

// Every waiter goes by the newest answer in the line, and by its own only once it is in there.
func TestWaitersGoByTheLinesNewestAnswer(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	at := func(dir string) landing { return landing{dir: {ID: "11111111-2222-3333-4444-555555555555"}} }
	enter := func() *place {
		p, err := join(Request{Dir: dir, WorkDir: "/w"})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { p.f.Close() })
		return p
	}
	goesBy := func(o *order, p *place) string {
		t.Helper()
		l, err := readLine(dir)
		if err != nil {
			t.Fatal(err)
		}
		if !o.refresh(t.Context(), l, p) {
			t.Fatal("waits, though it asks nobody")
		}
		for d := range o.known.Landing {
			return d
		}
		return "nobody"
	}
	now := time.Now().Round(0)
	b, c, l := enter(), enter(), enter()
	forB := &order{mine: answer{now.Add(-3 * time.Minute), at("/old")}}
	forC := &order{mine: answer{now.Add(-2 * time.Minute), at("/new")}}
	forL := &order{}
	if got := goesBy(forB, b); got != "/old" {
		t.Errorf("b, alone with an answer, goes by %q", got)
	}
	if got := goesBy(forL, l); got != "/old" {
		t.Errorf("one with no answer goes by %q, not b's", got)
	}
	for name, got := range map[string]string{"c": goesBy(forC, c), "b": goesBy(forB, b), "l": goesBy(forL, l)} {
		if got != "/new" {
			t.Errorf("%s goes by %q, not the newest answer", name, got)
		}
	}
	// leaves waits: a process another test is starting may hold p's lock for a moment.
	leaves := func(p *place) {
		t.Helper()
		p.f.Close()
		eventually(t, func() bool {
			f, live := alive(p.path)
			if live {
				f.Close()
			}
			return !live
		}, func() string { return p.path + " is still held" })
	}
	leaves(c) // and its answer with it
	if b, l := goesBy(forB, b), goesBy(forL, l); b != "/old" || l != "/old" {
		t.Errorf("without c, b goes by %q and l by %q", b, l)
	}

	// An answer that cannot go in the line counts for nobody, its own command included.
	late := enter()
	leaves(late)
	forLate := &order{mine: answer{now, at("/late")}}
	if got := goesBy(forLate, late); got != "/old" {
		t.Errorf("with an answer nobody else can read it goes by %q", got)
	}

	leaves(b)
	old := enter()
	if got := goesBy(&order{mine: answer{now.Add(-answerGood - time.Second), at("/old")}}, old); got != "nobody" {
		t.Errorf("an answer older than %s still counts: %q", answerGood, got)
	}
}

// Until every checkout has this command, some wrap theirs in the old lock by hand: old and new
// exclude each other both ways, and this command inside the old wrapper does not wait for itself.
func TestTheOldLockAndThisCommandExcludeEachOther(t *testing.T) {
	t.Parallel()
	h := newHost(t)
	h.serverDown()
	old := h.run("old", asOldFlock, asSuite) // an old checkout: flock <lock> <suite>
	h.wantLog("start old")
	n := h.command("new")
	n.wantSaid("waiting for the full-suite lock", "old lock "+h.old)
	h.stays("start old")
	h.end("old", 0)
	old.wantExit(0)
	h.wantLog("start old, end old, start new")

	h.again("old")
	old = h.run("old", asOldFlock, asSuite)
	h.stays("start old, end old, start new")
	h.end("new", 0)
	n.wantExit(0)
	h.wantLog("start old, end old, start new, end new, start old")
	h.end("old", 0)
	old.wantExit(0)
}

func TestThisCommandInsideTheOldLockDoesNotWaitForItself(t *testing.T) {
	t.Parallel()
	h := newHost(t)
	h.serverDown()
	a := h.command("a")
	h.wantLog("start a")
	b := h.command("b") // at the head of the line, waiting for a
	b.wantSaid("nobody is ahead")
	w := h.run("wrapped", asOldFlock, asCommand)
	h.stays("start a")
	h.end("a", 0)
	a.wantExit(0)
	// Whichever of the two the old lock lets in, both run, one at a time.
	for range 2 {
		eventually(t, func() bool { return strings.Count(h.log(), "start") > strings.Count(h.log(), "end") }, h.log)
		log := h.log()
		h.stays(log)
		h.end(log[strings.LastIndex(log, " ")+1:], 0)
		eventually(t, func() bool { return strings.Count(h.log(), "end") > strings.Count(log, "end") }, h.log)
	}
	b.wantExit(0)
	w.wantExit(0)
	if got := h.log(); strings.Count(got, "start") != 3 || strings.Count(got, "end") != 3 {
		t.Fatalf("suites ran %q", got)
	}

	// With nobody else about, it runs at once and says that the wrapper is not needed.
	h.again("wrapped")
	w = h.run("wrapped", asOldFlock, asCommand)
	w.wantSaid("already holds the old lock")
	h.end("wrapped", 0)
	w.wantExit(0)
}

// The host's own flock command, where it has one, is an old wrapper too: with its descriptor
// inherited, and with it closed (-o), when only the lock's holder being an ancestor says so.
func TestThisCommandInsideTheHostsFlockCommand(t *testing.T) {
	t.Parallel()
	flock, err := exec.LookPath("flock")
	if err != nil {
		t.Logf("no flock command here; TestThisCommandInsideTheOldLockDoesNotWaitForItself covers the inherited descriptor")
		return
	}
	forms := [][]string{{}}
	if out, _ := exec.Command(flock, "--help").CombinedOutput(); strings.Contains(string(out), "--close") {
		forms = append(forms, []string{"-o"})
	}
	for _, form := range forms {
		h := newHost(t)
		h.serverDown()
		cmd := exec.Command(flock, append(append(form, h.old, "env", helperEnv+"="+asCommand, os.Args[0]), "true")...)
		cmd.Env = append(os.Environ(), "INTELLIGENCE_TEST_CAPACITY_HELD=", "INTELLIGENCE_RUNNER_IO=",
			"INTELLIGENCE_TEST_CAPACITY_DIR="+h.locks, "INTELLIGENCE_TEST_LEGACY_LOCK="+h.old, "PATH="+h.bin+":"+os.Getenv("PATH"))
		var out bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &out
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("flock %q: %v\n%s", form, err, out.String())
			}
		case <-time.After(20 * time.Second):
			cmd.Process.Kill()
			<-done
			t.Fatalf("flock %q waited for itself:\n%s", form, out.String())
		}
	}
}

// A killed wrapper frees the lock only when its suite is gone, and the old lock with it.
func TestAKilledWrapperKeepsTheLockWhileItsSuiteRuns(t *testing.T) {
	t.Parallel()
	h := newHost(t)
	h.serverDown()
	a := h.command("a")
	h.wantLog("start a")
	a.Process.Kill()
	<-a.done
	b := h.command("b")
	b.wantSaid("running now: ", "worktrees/a")
	old := h.run("old", asOldFlock, asSuite)
	h.stays("start a")
	h.end("a", 0)
	eventually(t, func() bool { return strings.Count(h.log(), "start") == 2 }, h.log)
	h.end("b", 0)
	h.end("old", 0)
	b.wantExit(0)
	old.wantExit(0)
	if got := h.log(); strings.Count(got, "start") != 3 || strings.Contains(got, "start b, start") || strings.Contains(got, "start old, start") {
		t.Fatalf("suites ran %q", got)
	}
}

// Single packages share the two slots: one runs beside a full suite and a third waits, and a full
// suite that waits for a slot gets the next one, ahead of the packages in line. Asking for every
// package is a full suite, whatever it is called.
func TestPackagesShareTheSlotsBesideASuite(t *testing.T) {
	t.Parallel()
	h := newHost(t)
	h.serverDown()
	h.pkg("p1")
	h.wantLog("start p1")
	h.pkg("p2")
	h.wantLog("start p1, start p2")
	p3 := h.pkg("p3")
	p3.wantSaid("waiting for test capacity (2 host-wide slots)")
	s := h.command("s")
	s.wantSaid("a slot")
	h.stays("start p1, start p2")
	if pids := WaitingForSuite(h.locks); len(pids) != 0 {
		t.Errorf("s has the full-suite lock, and %v wait for it", pids)
	}
	h.end("p1", 0)
	h.wantLog("start p1, start p2, end p1, start s")
	h.stays("start p1, start p2, end p1, start s")
	h.end("p2", 0)
	h.wantLog("start p1, start p2, end p1, start s, end p2, start p3")
	all := h.start("all", append(append([]string{"--package"}, h.suite("all")...), "./..."), helperEnv+"="+asCommand)
	all.wantSaid("waiting for the full-suite lock")
	h.end("s", 0)
	h.wantLog("start p1, start p2, end p1, start s, end p2, start p3, end s, start all")
	h.end("p3", 0)
	h.end("all", 0)
	all.wantExit(0)
}

// A command ends by saying how long it waited for its turn, apart from how long it then ran.
func TestACommandSaysHowLongItWaitedApartFromItsRun(t *testing.T) {
	t.Parallel()
	h := newHost(t)
	h.serverDown()
	h.pkg("p1")
	h.wantLog("start p1")
	h.pkg("p2")
	h.wantLog("start p1, start p2")
	p3 := h.pkg("p3")
	p3.wantSaid("waiting for test capacity")
	time.Sleep(300 * time.Millisecond) // the wait that is measured
	h.end("p1", 0)
	h.wantLog("start p1, start p2, end p1, start p3")
	h.end("p2", 0)
	h.end("p3", 3)
	p3.wantExit(3)
	out := p3.finalOutput()
	m := regexp.MustCompile(`(?m)^waited (\S+) for test capacity, then ran for (\S+)$`).FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("no waiting time apart from the run's:\n%s", out)
	}
	waited, err := time.ParseDuration(m[1])
	if _, err2 := time.ParseDuration(m[2]); err != nil || err2 != nil || waited < 300*time.Millisecond {
		t.Errorf("waited %s, ran %s; want a wait of at least 300ms", m[1], m[2])
	}
}

// --status prints the line without joining it.
func TestStatusPrintsTheLine(t *testing.T) {
	t.Parallel()
	h := newHost(t)
	h.landing("/nowhere")
	if s := h.start("ask", []string{"--status"}, helperEnv+"="+asCommand); true {
		s.wantExit(0)
		s.wantSaid("no full suite is running or waiting")
	}
	h.command("a")
	h.wantLog("start a")
	b := h.command("b")
	b.wantSaid("nobody is ahead")
	s := h.start("ask", []string{"--status"}, helperEnv+"="+asCommand)
	s.wantExit(0)
	s.wantSaid("running now: ", "worktrees/a", "1. ", "worktrees/b")
	h.end("a", 0)
	h.end("b", 0)
	b.wantExit(0)
}

// Only a suite that waits for the full-suite lock is waiting for it: not the one that runs, and not
// a single package that waits for a slot.
func TestWaitingForSuiteNamesTheWaitingProcesses(t *testing.T) {
	t.Parallel()
	h := newHost(t)
	h.serverDown()
	if pids := WaitingForSuite(filepath.Join(h.locks, "none")); len(pids) != 0 {
		t.Errorf("without a line: %v wait", pids)
	}
	a := h.command("a")
	h.wantLog("start a")
	h.pkg("p1")
	h.wantLog("start a, start p1")
	p2 := h.pkg("p2")
	p2.wantSaid("waiting for test capacity")
	b := h.command("b")
	b.wantSaid("waiting for the full-suite lock")
	if pids := WaitingForSuite(h.locks); len(pids) != 1 || !pids[b.Process.Pid] {
		t.Errorf("%v wait for the lock, want only b (%d); a (%d) runs", pids, b.Process.Pid, a.Process.Pid)
	}
	p2.Process.Kill() // or it might take a's slot before b
	<-p2.done
	h.end("a", 0)
	h.wantLog("start a, start p1, end a, start b")
	if pids := WaitingForSuite(h.locks); len(pids) != 0 {
		t.Errorf("b runs, and %v wait for the lock", pids)
	}
	h.end("b", 0)
	h.end("p1", 0)
	b.wantExit(0)
}

// The whole chain agents run: an old wrapper, make's shell, the script, go run, the command. The
// inherited lock survives it, so nothing waits for itself, and a nested entry point shares the lease.
func TestTheScriptsInsideAnOldWrapper(t *testing.T) {
	t.Parallel()
	h := newHost(t)
	h.serverDown()
	p := &proc{Cmd: exec.Command(os.Args[0], h.old, "sh", "-c",
		"scripts/with-test-capacity sh -c 'scripts/with-test-capacity --package echo nested ran'"), t: t, name: "chain", done: make(chan struct{})}
	p.Dir = filepath.Join("..", "..")
	p.Env = append(os.Environ(), helperEnv+"="+asOldFlock, "NEXT_HELPER=", "INTELLIGENCE_TEST_CAPACITY_HELD=", "INTELLIGENCE_RUNNER_IO=",
		"INTELLIGENCE_TEST_CAPACITY_DIR="+h.locks, "INTELLIGENCE_TEST_LEGACY_LOCK="+h.old, "GOTMPDIR="+t.TempDir())
	p.Stdout, p.Stderr = &p.out, &p.out
	if err := p.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { p.Wait(); close(p.done) }()
	t.Cleanup(func() { p.Process.Kill(); <-p.done })
	select {
	case <-p.done:
	case <-time.After(2 * time.Minute): // go run may have to build the command
		t.Fatal("the scripts wait for the wrapper around them")
	}
	p.wantExit(0)
	p.wantSaid("already holds the old lock", "test capacity acquired", "nested ran")
}

// The test commands say which lease they need: make test-pkg one package's, the others a suite's.
// It reads the Makefile: make -n would run any recipe line that names $(MAKE), and so take this
// host's real lock.
func TestMakeTargetsNameTheirLease(t *testing.T) {
	t.Parallel()
	b, err := os.ReadFile(filepath.Join("..", "..", "Makefile"))
	if err != nil {
		t.Fatal(err)
	}
	for target, want := range map[string]string{
		"test": "scripts/with-test-capacity $(MAKE) ", "test-full": "scripts/with-test-capacity env ",
		"test-docker": "scripts/with-test-capacity docker build ", "test-pkg": "scripts/with-test-postgres --package ",
		"whatsnew-shot": "scripts/with-test-postgres --package ",
	} {
		_, rest, ok := strings.Cut(string(b), "\n"+target+":")
		recipe, _, _ := strings.Cut(rest, "\n\n")
		if !ok || !strings.Contains(recipe, "\t"+want) {
			t.Errorf("make %s does not run through %q:%s", target, want, recipe)
		}
	}
}

func TestLegacyLock(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		env        map[string]string
		host, want string
	}{
		{nil, "host-1", "/tmp/host-1-full-suite.lock"},
		{nil, "host-1.example.com", "/tmp/host-1-full-suite.lock"},
		{nil, "", ""},
		{map[string]string{"INTELLIGENCE_TEST_LEGACY_LOCK": "/srv/old.lock"}, "host-1", "/srv/old.lock"},
		{map[string]string{"INTELLIGENCE_TEST_LEGACY_LOCK": "off"}, "host-1", ""},
		{map[string]string{"INTELLIGENCE_RUNNER_IO": "/run/x"}, "host-1", ""}, // a container's own /tmp: no old wrapper
	} {
		if got := LegacyLock(func(k string) string { return c.env[k] }, c.host); got != c.want {
			t.Errorf("LegacyLock(%v, %q) = %q, want %q", c.env, c.host, got, c.want)
		}
	}
}
