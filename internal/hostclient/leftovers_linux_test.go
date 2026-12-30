package hostclient

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// These tests run real processes, all their own: this test binary again, playing (procRole) an
// agent's runtime, its MCP server, its shell tool's command and what that command starts, in the
// shapes measured for Claude, Codex and Antigravity. The test process plays the Paseo daemon.

func init() {
	if role := os.Getenv("STOP_TEST_ROLE"); role != "" {
		procRole(role)
		os.Exit(0)
	}
}

// toolVars are the variables each provider's shell tool gives a command.
var toolVars = map[string]func(runtime int) []string{
	"claude": func(pid int) []string {
		return []string{"CLAUDECODE=1", "CLAUDE_CODE_CHILD_SESSION=1", fmt.Sprintf("CLAUDE_PID=%d", pid)}
	},
	"codex":       func(int) []string { return []string{"CODEX_THREAD_ID=t"} },
	"antigravity": func(int) []string { return []string{"ANTIGRAVITY_AGENT=1"} },
}

func procRole(role string) {
	_ = os.WriteFile("/proc/self/comm", []byte(role), 0o600)
	child := func(role string, attr *syscall.SysProcAttr, env ...string) *exec.Cmd {
		c := exec.Command("/proc/self/exe")
		c.Env = append(append(os.Environ(), env...), "STOP_TEST_ROLE="+role)
		c.Stdout, c.SysProcAttr = os.Stdout, attr
		if err := c.Start(); err != nil {
			fmt.Println("error", 0, err)
			os.Exit(1)
		}
		return c
	}
	reap := func(cs ...*exec.Cmd) {
		for _, c := range cs {
			go func() { _ = c.Wait() }()
		}
	}
	switch role {
	case "runtime":
		pid := os.Getpid()
		if os.Getenv("STOP_TEST_WRONG_PID") != "" {
			pid++
		}
		reap(child("mcp", nil, "CLAUDECODE=1"),
			child("shell", &syscall.SysProcAttr{Setsid: true}, toolVars[os.Getenv("STOP_TEST_PROVIDER")](pid)...))
	case "shell":
		reap(child("stubborn", nil),
			child("grouped", &syscall.SysProcAttr{Setpgid: true}), // as timeout(1) runs a command
			child("service", &syscall.SysProcAttr{Setsid: true}),
			child("foreign", nil, "PASEO_AGENT_ID=someone-else"),
			child("forker", nil))
	case "forker": // leaves its child with parent 1, as `( server & )` does
		child("daemonized", nil)
		return
	case "stubborn":
		if os.Getenv("STOP_TEST_LATE_SETSID") != "" { // detaches itself in place, once told to
			told := make(chan os.Signal, 1)
			signal.Notify(told, unix.SIGUSR1)
			go func() { <-told; _, _ = unix.Setsid() }()
		}
		signal.Ignore(unix.SIGTERM, unix.SIGINT, unix.SIGHUP)
	}
	fmt.Println(role, os.Getpid())
	time.Sleep(time.Minute) // the test ends it long before
}

// agentProcs starts agent id's processes and returns each one's pid by role.
func agentProcs(t *testing.T, id, provider string, env ...string) map[string]process {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping /proc process-tree test in -short mode")
	}
	r, wr, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	c := exec.Command(os.Args[0])
	// none of the variables this test may itself run under
	c.Env = append(slices.DeleteFunc(os.Environ(), func(kv string) bool {
		return strings.HasPrefix(kv, "CLAUDE") || strings.HasPrefix(kv, "CODEX") || strings.HasPrefix(kv, "ANTIGRAVITY") || strings.HasPrefix(kv, "PASEO")
	}), append(env, "STOP_TEST_ROLE=runtime", "STOP_TEST_PROVIDER="+provider, "PASEO_AGENT_ID="+id)...)
	c.Stdout = wr
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	_ = wr.Close()
	go func() { _ = c.Wait() }()
	ps := map[string]process{}
	t.Cleanup(func() {
		for _, p := range ps {
			if now, ok := (&leftovers{}).read(p.pid); ok && now.same(p) { // only the very process this test started
				_ = (&leftovers{}).send(now, unix.SIGKILL)
			}
		}
		_ = r.Close()
	})
	roles := []string{"runtime", "mcp", "shell", "stubborn", "grouped", "service", "foreign", "daemonized"}
	_ = r.SetReadDeadline(time.Now().Add(20 * time.Second))
	for in := bufio.NewReader(r); len(ps) < len(roles); {
		line, err := in.ReadString('\n')
		if err != nil && err != io.EOF || err == io.EOF {
			t.Fatalf("started only %v: %v", slices.Sorted(maps.Keys(ps)), err)
		}
		var role string
		var pid int
		if _, err := fmt.Sscan(line, &role, &pid); err != nil {
			t.Fatalf("%q: %v", line, err)
		}
		p, ok := (&leftovers{}).read(pid)
		if !ok {
			t.Fatalf("%s (%d) is gone at once", role, pid)
		}
		ps[role] = p
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) { // its forker has exited
		if p, _ := (&leftovers{}).read(ps["daemonized"].pid); p.ppid != ps["shell"].pid {
			if up, ok := (&leftovers{}).read(p.ppid); !ok || up.name != "forker" {
				return ps
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("the daemonized process kept its parent")
		}
	}
}

func survivors(ps map[string]process) []string {
	var out []string
	for role, p := range ps {
		if now, ok := (&leftovers{}).read(p.pid); ok && now.same(p) && !now.dead {
			out = append(out, role)
		}
	}
	slices.Sort(out)
	return out
}

var untouchable = []string{"daemonized", "foreign", "mcp", "runtime", "service"}

// On a busy host one pass can outlast the grace and the wait after it: SIGKILL is still sent.
func TestLeftoverDeafToSIGTERMIsKilledHoweverSlowTheHost(t *testing.T) {
	t.Parallel()
	ps := agentProcs(t, "agent-slow", "claude")
	l := leftovers{grace: time.Millisecond}
	slow := sync.OnceFunc(func() { time.Sleep(2100 * time.Millisecond) })
	l.signal = func(p process, sig unix.Signal) error {
		slow()
		return l.send(p, sig)
	}
	l.note(os.Getpid(), []string{"agent-slow"})
	l.end(t.Context(), os.Getpid(), []string{"agent-slow"}, nil)
	if got := survivors(ps); !slices.Equal(got, untouchable) || l.ended != 3 {
		t.Errorf("still there: %v (ended %d), want %v", got, l.ended, untouchable)
	}
}

func TestLeftoverCommandsEndAndNothingElseDoes(t *testing.T) {
	t.Parallel()
	for provider := range toolVars {
		t.Run(provider, func(t *testing.T) {
			t.Parallel()
			id := "agent-" + provider
			ps := agentProcs(t, id, provider)
			l := leftovers{grace: 300 * time.Millisecond}
			l.note(os.Getpid(), []string{id})
			l.end(t.Context(), os.Getpid(), []string{id}, nil)
			if got := survivors(ps); !slices.Equal(got, untouchable) {
				t.Errorf("still there: %v, want %v", got, untouchable)
			}
			if l.ended != 3 || l.unchecked || len(l.notEnded()) != 0 {
				t.Errorf("ended %d (unchecked %v, not ended %v), want the shell and its 2 commands, one deaf to SIGTERM", l.ended, l.unchecked, l.notEnded())
			}
			if got := l.leftAlone(); !slices.Equal(got, []string{"2 detached processes (daemonized, service)"}) {
				t.Errorf("left alone = %q", got)
			}
		})
	}
}

// Codex and Antigravity end a command's shell and its process group at an interrupt; what ran in a
// group of its own is orphaned.
func TestCommandsAnInterruptOrphansEnd(t *testing.T) {
	t.Parallel()
	interrupt := func(t *testing.T, ps map[string]process) {
		t.Helper()
		for _, role := range []string{"shell", "stubborn"} {
			if err := (&leftovers{}).send(ps[role], unix.SIGKILL); err != nil {
				t.Fatal(err)
			}
		}
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			// Both have ended, not only the shell, or the other would count among what end ends.
			p, _ := (&leftovers{}).read(ps["grouped"].pid)
			if p.ppid != ps["shell"].pid && !slices.Contains(survivors(ps), "shell") && !slices.Contains(survivors(ps), "stubborn") {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("not orphaned by the end of its shell: still there: %v", survivors(ps))
			}
		}
	}
	t.Run("noted before the interrupt", func(t *testing.T) {
		t.Parallel()
		ps := agentProcs(t, "orphans-1", "codex")
		l := leftovers{grace: 300 * time.Millisecond}
		l.note(os.Getpid(), []string{"orphans-1"})
		interrupt(t, ps)
		l.note(os.Getpid(), []string{"orphans-1"})
		l.end(t.Context(), os.Getpid(), []string{"orphans-1"}, nil)
		if got := survivors(ps); !slices.Equal(got, untouchable) || l.ended != 1 {
			t.Errorf("ended %d, still there: %v", l.ended, got)
		}
	})
	t.Run("seen only after it", func(t *testing.T) { // like a detached service: named, not ended
		t.Parallel()
		ps := agentProcs(t, "orphans-2", "codex")
		interrupt(t, ps)
		l := leftovers{grace: 300 * time.Millisecond}
		l.note(os.Getpid(), []string{"orphans-2"})
		l.end(t.Context(), os.Getpid(), []string{"orphans-2"}, nil)
		if got := survivors(ps); !slices.Contains(got, "grouped") || l.ended != 0 {
			t.Errorf("ended %d, still there: %v", l.ended, got)
		}
		if got := strings.Join(l.leftAlone(), ""); !strings.Contains(got, "grouped") {
			t.Errorf("left alone = %q", got)
		}
	})
}

// detach has the noted process p put itself in a session of its own.
func detach(t *testing.T, p process) {
	t.Helper()
	if err := (&leftovers{}).send(p, unix.SIGUSR1); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if now, ok := (&leftovers{}).read(p.pid); ok && now.sid == p.pid {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("never detached")
		}
	}
}

// A command may become a service after it was noted, while its agent's turn is being stopped.
func TestACommandThatDetachesAfterItWasNotedIsLeftAlone(t *testing.T) {
	t.Parallel()
	for when, before := range map[string]func(t *testing.T, l *leftovers, p process){
		"before the first signal": func(t *testing.T, _ *leftovers, p process) { detach(t, p) },
		"after it was listed as running": func(t *testing.T, l *leftovers, p process) {
			l.signal = func(q process, sig unix.Signal) error {
				if q.same(p) {
					if now, _ := l.read(p.pid); now.sid != p.pid {
						detach(t, p)
					}
				}
				return l.send(q, sig)
			}
		},
	} {
		t.Run(when, func(t *testing.T) {
			t.Parallel()
			id := "late-" + strings.Fields(when)[0]
			ps := agentProcs(t, id, "codex", "STOP_TEST_LATE_SETSID=1")
			l := leftovers{grace: 300 * time.Millisecond}
			l.note(os.Getpid(), []string{id})
			if _, ok := l.known[ps["stubborn"].pid]; !ok {
				t.Fatal("the command was not noted")
			}
			before(t, &l, ps["stubborn"])
			l.end(t.Context(), os.Getpid(), []string{id}, nil)
			want := append(slices.Clone(untouchable), "stubborn")
			if got := survivors(ps); !slices.Equal(got, want) || l.ended != 2 {
				t.Errorf("still there: %v (ended %d), want %v", got, l.ended, want)
			}
			if got := l.leftAlone(); !slices.Equal(got, []string{"3 detached processes (daemonized, service, stubborn)"}) || len(l.notEnded()) != 0 {
				t.Errorf("left alone = %q, not ended = %q", got, l.notEnded())
			}
		})
	}
}

// While one agent's interrupt drags on, someone writes to another agent of the run that rests.
// From then on it is theirs, with what it runs.
func TestStopRunAgentsLeavesAnAgentWrittenToDuringASlowInterruptAlone(t *testing.T) {
	t.Parallel()
	// An id no other test uses: they all see these real processes in /proc.
	ps := agentProcs(t, "slow-resting", "claude")
	before := survivors(ps)
	d := daemon(t)
	d.SetAgents(runAgent("orch", "w1", "running"), runAgent("slow-resting", "w1", "idle", parentLabel, "orch"),
		runAgent("below", "w1", "idle", parentLabel, "slow-resting"))
	w := stopWatcher(t, d)
	w.mu.Lock()
	w.status.PID = os.Getpid() // this test plays the daemon the runtimes are under
	w.mu.Unlock()
	d.OnCancel(func(id string) bool {
		if id == "orch" {
			d.WriteTo("slow-resting", stopAt.Add(time.Minute)) // typed in Paseo: no command of ours
			d.MoveAgent("below", "running")
			time.Sleep(300 * time.Millisecond)
		}
		return true
	})
	r := stopRun(t, w, stopArgs)
	if got := interrupts(d); !slices.Equal(got, []string{"orch"}) {
		t.Errorf("interrupted %v, want only orch", got)
	}
	if got := survivors(ps); !slices.Equal(got, before) || r.Processes != 0 {
		t.Errorf("ended %d of the commands of an agent in use again; still there: %v", r.Processes, got)
	}
	if got := strings.Join(r.LeftAlone, "\n"); !strings.Contains(got, `"Agent slow-resting"`) || !strings.Contains(got, `"Agent below"`) || len(r.NotStopped) != 0 {
		t.Errorf("result = %+v, want both agents named as left alone", r)
	}
}

// Whose the commands are is asked again before each round of signals, not only before the first.
func TestLeftoversAreNotSignaledOnceTheirAgentIsInUseAgain(t *testing.T) {
	t.Parallel()
	ps := agentProcs(t, "in-use", "claude")
	l := leftovers{grace: 300 * time.Millisecond}
	l.note(os.Getpid(), []string{"in-use"})
	asked := 0
	l.end(t.Context(), os.Getpid(), []string{"in-use"}, func() []string {
		if asked++; asked == 1 {
			return []string{"in-use"}
		}
		return nil // someone wrote to it between SIGTERM and SIGKILL
	})
	if got := survivors(ps); !slices.Contains(got, "stubborn") || asked < 2 {
		t.Errorf("asked %d times; still there: %v, want the one deaf to SIGTERM", asked, got)
	}
}

func TestNothingEndsWithoutProof(t *testing.T) {
	t.Parallel()
	ps := agentProcs(t, "unproved", "claude")
	wrong := agentProcs(t, "wrong-pid", "claude", "STOP_TEST_WRONG_PID=1")
	all, others := survivors(ps), survivors(wrong)
	for name, c := range map[string]struct {
		daemon int
		agents []string
	}{
		"the daemon's pid is not known":            {0, []string{"unproved"}},
		"the runtime is not the daemon's":          {ps["mcp"].pid, []string{"unproved"}},
		"another agent's processes":                {os.Getpid(), []string{"unprove", "unproved-2", ""}},
		"the command names another runtime's tool": {os.Getpid(), []string{"wrong-pid"}},
	} {
		l := leftovers{grace: 50 * time.Millisecond, signal: func(p process, sig unix.Signal) error {
			t.Errorf("%s: signaled %s", name, p.name)
			return nil
		}}
		l.note(c.daemon, c.agents)
		l.end(t.Context(), c.daemon, c.agents, nil)
		if l.ended != 0 || len(l.known) != 0 {
			t.Errorf("%s: noted %v", name, l.known)
		}
	}
	if !slices.Equal(survivors(ps), all) || !slices.Equal(survivors(wrong), others) {
		t.Error("something ended")
	}
}

// A noted pid may be another process by the time it is signaled.
func TestAReusedPidIsNotSignaled(t *testing.T) {
	t.Parallel()
	ps := agentProcs(t, "reused", "claude")
	before := survivors(ps)
	l := leftovers{grace: 50 * time.Millisecond}
	l.note(os.Getpid(), []string{"reused"})
	for pid, p := range l.known { // each ended, and its pid went to the process there now
		p.start--
		l.known[pid] = p
		if err := l.send(p, unix.SIGKILL); err == nil {
			t.Errorf("signaled the process that has %s's pid now", p.name)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	known := maps.Clone(l.known)
	if got := l.running([]string{"reused"}); len(got) != 0 {
		t.Errorf("running = %v", got)
	}
	l.end(ctx, os.Getpid(), []string{"reused"}, nil)
	if len(known) != 3 || l.ended != 0 || !slices.Equal(survivors(ps), before) {
		t.Errorf("noted %d, ended %d, still there: %v, want %v", len(known), l.ended, survivors(ps), before)
	}
}
