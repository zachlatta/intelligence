package hostclient

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// leftovers ends the commands a stopped agent left running. PASEO_AGENT_ID in a process's
// environment does not prove it may be ended: the agent's own runtime and its MCP servers carry it
// too, and so does a service the agent once started that others use now. A process is ended only
// when it was seen, in this order:
//
//   - under the agent's runtime, itself under the Paseo daemon;
//   - as a command of the runtime's shell tool (toolShell), or started from one, by parent pid;
//   - in that command's own session: what called setsid, or lost its parent before the first look,
//     detached itself and may serve others;
//   - carrying this agent's id, as every process between it and the runtime does.
//
// So note runs before an interrupt: an interrupt can end a command's shell and orphan the rest of
// it, which then looks just like a service detached on purpose. What cannot be proved is left alone
// and counted.
type leftovers struct {
	proc    string        // default /proc
	grace   time.Duration // between SIGTERM and SIGKILL; default 5s
	signal  func(p process, sig unix.Signal) error
	known   map[int]process // the agents' own commands, as first seen
	stopped map[string]bool // agents end was called for
	last    map[int]process // the processes at the last look

	ended     int
	unchecked bool
}

// process is one process as /proc shows it. A pid alone is not a process: it is reused, so start
// (its start time) goes with it everywhere.
type process struct {
	pid, ppid, sid int
	start          uint64
	dead           bool // a zombie, or exiting
	name           string
	agent          string // PASEO_AGENT_ID
	tool           string // the pid of the runtime whose shell tool ran it, "?" when it does not say, "" for none
}

func (p process) same(q process) bool { return p.pid == q.pid && p.start == q.start }

// toolShell reads which provider's shell tool a process comes from, by the variables only that
// tool sets, as measured on Paseo 0.21. CLAUDECODE is not one: Claude's MCP servers get it too.
func toolShell(env map[string]string) string {
	_, codex := env["CODEX_THREAD_ID"]
	_, agy := env["ANTIGRAVITY_AGENT"]
	_, claude := env["CLAUDE_CODE_CHILD_SESSION"]
	switch {
	case claude && env["CLAUDE_PID"] != "":
		return env["CLAUDE_PID"]
	case claude || codex || agy:
		return "?"
	}
	return ""
}

func (l *leftovers) root() string {
	if l.proc != "" {
		return l.proc
	}
	return "/proc"
}

// read is process pid now; ok false when it is gone or another user's.
func (l *leftovers) read(pid int) (process, bool) {
	dir := filepath.Join(l.root(), strconv.Itoa(pid))
	stat, err := os.ReadFile(filepath.Join(dir, "stat"))
	if err != nil {
		return process{}, false
	}
	// The name may hold spaces and parentheses, so fields count from the last ')'.
	open, end := bytes.IndexByte(stat, '('), bytes.LastIndexByte(stat, ')')
	if open < 0 || end < open {
		return process{}, false
	}
	f := strings.Fields(string(stat[end+1:])) // state ppid pgrp session ...; the start time is the 20th
	if len(f) < 20 {
		return process{}, false
	}
	p := process{pid: pid, name: plainName(string(stat[open+1:end]), 20), dead: f[0] == "Z" || f[0] == "X"}
	var errs [3]error
	p.ppid, errs[0] = strconv.Atoi(f[1])
	p.sid, errs[1] = strconv.Atoi(f[3])
	p.start, errs[2] = strconv.ParseUint(f[19], 10, 64)
	if errs != [3]error{} {
		return process{}, false
	}
	raw, err := os.ReadFile(filepath.Join(dir, "environ"))
	if err != nil {
		return p, true // someone else's: it carries no agent's id, so it is never ended
	}
	env := map[string]string{}
	for _, kv := range bytes.Split(raw, []byte{0}) {
		k, v, _ := bytes.Cut(kv, []byte{'='})
		switch string(k) {
		case "PASEO_AGENT_ID", "CLAUDE_CODE_CHILD_SESSION", "CLAUDE_PID", "CODEX_THREAD_ID", "ANTIGRAVITY_AGENT":
			env[string(k)] = string(v)
		}
	}
	p.agent, p.tool = env["PASEO_AGENT_ID"], toolShell(env)
	return p, true
}

func (l *leftovers) look() map[int]process {
	entries, _ := os.ReadDir(l.root())
	out := make(map[int]process, len(entries))
	for _, e := range entries {
		if pid, err := strconv.Atoi(e.Name()); err == nil {
			if p, ok := l.read(pid); ok {
				out[pid] = p
			}
		}
	}
	return out
}

// under reports whether p is daemon or below it.
func under(all map[int]process, p process, daemon int) bool {
	for range len(all) {
		if p.pid == daemon {
			return true
		}
		up, ok := all[p.ppid]
		if !ok || up.start > p.start { // gone, and its pid reused
			return false
		}
		p = up
	}
	return false
}

// isToolCommand reports whether p is a command agent p.agent's runtime ran with its shell tool: the
// runtime's own child, leading a session of its own, with the tool's variables, which the runtime
// and everything between it and the daemon lack.
func isToolCommand(all map[int]process, p process, daemon int) bool {
	runtime, ok := all[p.ppid]
	if !ok || p.tool == "" || p.sid != p.pid || runtime.agent != p.agent || runtime.start > p.start ||
		(p.tool != "?" && p.tool != strconv.Itoa(runtime.pid)) {
		return false
	}
	for up := runtime; up.agent == p.agent; {
		if up.tool != "" || up.pid == daemon {
			return false
		}
		next, ok := all[up.ppid]
		if !ok || next.start > up.start {
			return false
		}
		up = next
	}
	return under(all, runtime, daemon)
}

// note adds the commands agents run now to those that may be ended later. daemon is the Paseo
// daemon's pid (0: not known, so nothing can be proved).
func (l *leftovers) note(daemon int, agents []string) {
	l.last = l.look()
	if l.unchecked = daemon <= 1 || l.last[daemon].pid == 0; l.unchecked {
		return
	}
	if l.known == nil {
		l.known = map[int]process{}
	}
	// Never this client or the daemon, nor anything above them, whatever they carry.
	keep := map[int]bool{0: true, 1: true}
	for _, pid := range []int{os.Getpid(), daemon} {
		for p, ok := l.last[pid]; ok && !keep[p.pid]; p, ok = l.last[p.ppid] {
			keep[p.pid] = true
		}
	}
	for changed := true; changed; {
		changed = false
		for pid, p := range l.last {
			if k, ok := l.known[pid]; ok && k.same(p) || keep[pid] || p.dead || p.agent == "" || !slices.Contains(agents, p.agent) {
				continue
			}
			parent, up := l.last[p.ppid]
			k, known := l.known[p.ppid]
			if isToolCommand(l.last, p, daemon) ||
				(up && known && k.same(parent) && k.agent == p.agent && k.sid == p.sid && parent.start <= p.start) {
				l.known[pid], changed = p, true
			}
		}
	}
}

// running are the noted commands of agents that still run: the same process (pid and start time),
// still carrying the agent's id. One that has left its command's session since it was noted has
// detached itself, as a server does when it is up: it is forgotten here, so never ended, and leftAlone
// names it.
func (l *leftovers) running(agents []string) []process {
	var out []process
	for pid, k := range l.known {
		if !slices.Contains(agents, k.agent) {
			continue
		}
		if p, ok := l.read(pid); ok && p.same(k) && !p.dead && p.agent == k.agent {
			if p.sid != k.sid {
				delete(l.known, pid)
				continue
			}
			out = append(out, k)
		}
	}
	return out
}

// working reports whether a command of agents' shell tools still runs, as far as can be proved.
func (l *leftovers) working(daemon int, agents []string) bool {
	l.note(daemon, agents)
	return len(l.running(agents)) > 0
}

// An open shell is only safe to interrupt if we can see the agent
// under this daemon and no tool process, even a detached one.
func (l *leftovers) shellGone(daemon int, agent string) bool {
	if l.unchecked {
		return false
	}
	seen := false
	for _, p := range l.last {
		if p.agent == agent && !p.dead {
			if p.tool != "" {
				return false
			}
			seen = seen || under(l.last, p, daemon)
		}
	}
	return seen
}

// end ends the noted commands of agents, which no longer work: SIGTERM, then SIGKILL for what is
// still there after the grace. What they start meanwhile is noted and ended too. still, if any, is
// asked before each round of signals which agents may still have theirs ended: one that works again,
// or that someone has written to, is left out from then on.
func (l *leftovers) end(ctx context.Context, daemon int, agents []string, still func() []string) {
	if l.stopped == nil {
		l.stopped = map[string]bool{}
	}
	for _, id := range agents {
		l.stopped[id] = true
	}
	if l.unchecked || len(l.running(agents)) == 0 {
		return
	}
	send := l.signal
	if send == nil {
		send = l.send
	}
	grace := l.grace
	if grace <= 0 {
		grace = 5 * time.Second
	}
	told := map[int]process{}
	kill := time.Now().Add(grace)
	var killed time.Time // when the first SIGKILLs went, however late a busy host got to them
	for {
		alive := l.running(agents)
		if len(alive) == 0 || !killed.IsZero() && time.Since(killed) > 2*time.Second {
			break
		}
		sig := unix.SIGTERM
		if !time.Now().Before(kill) {
			sig = unix.SIGKILL
		}
		alive = slices.DeleteFunc(alive, func(p process) bool {
			t, ok := told[p.pid]
			return ok && t.same(p) && sig != unix.SIGKILL
		})
		if len(alive) > 0 && still != nil {
			now := still()
			agents = slices.DeleteFunc(slices.Clone(agents), func(id string) bool { return !slices.Contains(now, id) })
		}
		for _, p := range alive {
			if slices.Contains(agents, p.agent) && send(p, sig) == nil {
				told[p.pid] = p
			}
		}
		if sig == unix.SIGKILL && killed.IsZero() {
			killed = time.Now()
		}
		if sleep(ctx, 200*time.Millisecond); ctx.Err() != nil {
			break
		}
		l.note(daemon, agents)
	}
	for _, p := range told {
		if now, ok := l.read(p.pid); !ok || !now.same(p) || now.dead {
			l.ended++
			delete(l.known, p.pid)
		}
	}
}

// send signals exactly p. The pidfd holds on to whatever has p's pid when it is opened, so the
// check after it is of the process the signal reaches: a pid reused before or since gets none, nor
// does a process that has detached itself from its command's session.
func (l *leftovers) send(p process, sig unix.Signal) error {
	fd, err := unix.PidfdOpen(p.pid, 0)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(fd) }()
	now, ok := l.read(p.pid)
	if !ok || !now.same(p) || now.agent != p.agent || now.sid != p.sid {
		return fmt.Errorf("process %d is not the one noted", p.pid)
	}
	return unix.PidfdSendSignal(fd, sig, nil, 0)
}

// notEnded are the noted commands of the stopped agents that still run.
func (l *leftovers) notEnded() []string { return countNames("process", l.running(l.stoppedAgents())) }

// leftAlone are the stopped agents' other commands: they carry an agent's id and its shell tool's
// variables, so it started them, but they detached themselves, so they may serve others.
func (l *leftovers) leftAlone() []string {
	var out []process
	for pid, p := range l.last {
		if k, ok := l.known[pid]; ok && k.same(p) || p.tool == "" || !l.stopped[p.agent] {
			continue
		}
		if now, ok := l.read(pid); ok && now.same(p) && !now.dead {
			out = append(out, p)
		}
	}
	return countNames("detached process", out)
}

func (l *leftovers) stoppedAgents() []string {
	out := make([]string, 0, len(l.stopped))
	for id := range l.stopped {
		out = append(out, id)
	}
	return out
}

// countNames is "2 detached processes (adb, server)", or nothing for none.
func countNames(what string, ps []process) []string {
	if len(ps) == 0 {
		return nil
	}
	var names []string
	for _, p := range ps {
		if !slices.Contains(names, p.name) {
			names = append(names, p.name)
		}
	}
	slices.Sort(names)
	if len(names) > 5 {
		names = append(names[:5], "…")
	}
	if len(ps) > 1 {
		what += "es"
	}
	return []string{fmt.Sprintf("%d %s (%s)", len(ps), what, strings.Join(names, ", "))}
}
