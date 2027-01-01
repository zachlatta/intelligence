//go:build linux

package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/zachlatta/intelligence/internal/boxwire"
	"github.com/zachlatta/intelligence/internal/paseo"
)

type terminalPool struct {
	ctx          context.Context
	env          []string
	dir, wrapper string
	daemonHome   string
	mu           sync.Mutex
	sessions     map[string]*boxTerminal
}

type boxTerminal struct {
	mu        sync.Mutex
	input     io.WriteCloser
	master    *os.File
	pid       int
	output    *boxDisplay
	history   [][]byte
	bytes     int
	done      bool
	delivered bool
}

func (p *terminalPool) activity(proc string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	idle := map[int]bool{1: true, os.Getpid(): true}
	for _, t := range p.sessions {
		t.mu.Lock()
		active := !t.done
		if active && t.master != nil && t.output == nil {
			active = !idleShell(t.pid)
			idle[t.pid] = true
		}
		t.mu.Unlock()
		if active {
			return "busy"
		}
	}
	// Only a guest with its own PID namespace can enumerate the entire
	// box. This also finds jobs reparented to init (tmux, setsid, etc.).
	if p.daemonHome == "" {
		return "idle"
	}
	supervisor, err := paseo.DaemonPID(p.daemonHome)
	if err != nil {
		return "busy"
	}
	data, err := os.ReadFile(filepath.Join(p.daemonHome, "worker-owner-endpoint.json"))
	var worker struct{ PID, SupervisorPID int }
	if err != nil || json.Unmarshal(data, &worker) != nil || worker.SupervisorPID != supervisor || worker.PID <= 1 || worker.PID == supervisor {
		return "busy"
	}
	idle[supervisor], idle[worker.PID] = true, true
	providers := boxProviders{agents: make(map[string]string), codex: make(map[string]bool)}
	entries, err := os.ReadDir(proc)
	if err != nil {
		return "busy"
	}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		if !idle[pid] && !providers.paseoProcess(filepath.Join(proc, e.Name()), worker.PID, p.daemonHome) {
			return "busy"
		}
		delete(idle, pid)
	}
	if len(idle) != 0 {
		return "busy"
	}
	// /proc is sorted by name, so a helper can precede its parent.
	for _, parent := range providers.helperParents {
		if !providers.codex[parent] {
			return "busy"
		}
	}
	if len(providers.agents) == 0 {
		return "idle"
	}
	// Only send agent IDs and provider names to the host. It already
	// samples the daemon for active turns and permissions.
	report, err := json.Marshal(providers.agents)
	if err != nil {
		return "busy"
	}
	return string(report)
}

type boxProviders struct {
	agents        map[string]string // agent ID to provider, checked against live Paseo state by the host
	codex         map[string]bool   // matched app-server PIDs
	helperParents []string
}

// Each PID must be accounted for separately. Never exempt a process
// tree: background commands inherit their agent's environment too.
func (p *boxProviders) paseoProcess(dir string, daemon int, home string) bool {
	parent, args := boxProcess(dir)
	if len(args) == 0 {
		return false
	}
	name := filepath.Base(args[0])
	if name == "codex-code-mode-host" {
		// Codex starts this sibling binary on the first exec call and keeps
		// it between turns. Check both executable links, not just argv[0].
		if len(args) != 3 || args[1] != "--listen" || args[2] != "grpc+stdio://" {
			return false
		}
		server, err := os.Readlink(filepath.Join(filepath.Dir(dir), parent, "exe"))
		if err != nil || filepath.Base(server) != "codex" {
			return false
		}
		helper, err := os.Readlink(filepath.Join(dir, "exe"))
		if err != nil || helper != filepath.Join(filepath.Dir(server), name) || args[0] != helper {
			return false
		}
		p.helperParents = append(p.helperParents, parent)
		return true
	}
	if parent == "1" && name == "node" && len(args) >= 3 {
		return strings.HasPrefix(args[1], filepath.Join(home, "terminal-worker")+"/") && filepath.Base(args[1]) == "terminal-worker.mjs" && args[2] == "--paseo-terminal-worker"
	}
	worker := strconv.Itoa(daemon)
	if parent == worker && paseoLauncher(args) {
		return true
	}
	// Paseo can spawn a provider directly or via its process launcher.
	if parent != worker {
		pp, cmd := boxProcess(filepath.Join(filepath.Dir(dir), parent))
		if pp != worker || !paseoLauncher(cmd) {
			return false
		}
	}
	switch name {
	case "codex":
		if len(args) < 2 || args[1] != "app-server" {
			return false
		}
	case "claude":
	case "agy":
		name = "antigravity"
	default:
		return false
	}
	env, err := os.ReadFile(filepath.Join(dir, "environ"))
	if err != nil {
		return false
	}
	id := envOf(strings.Split(string(env), "\x00"), "PASEO_AGENT_ID")
	if id == "" || p.agents[id] != "" {
		return false
	}
	p.agents[id] = name
	if name == "codex" {
		p.codex[filepath.Base(dir)] = true
	}
	return true
}

func paseoLauncher(args []string) bool {
	return len(args) >= 3 && filepath.Base(args[0]) == "node" && args[1] == "-e" && strings.Contains(args[2], "Process launcher helper is not ready") && strings.Contains(args[2], "pruneDeadDetachedGroups")
}

func boxProcess(dir string) (string, []string) {
	stat, err := os.ReadFile(filepath.Join(dir, "stat"))
	if err != nil {
		return "", nil
	}
	s := string(stat)
	i := strings.LastIndexByte(s, ')')
	fields := strings.Fields(s[i+1:])
	if i < 0 || len(fields) < 2 {
		return "", nil
	}
	cmd, err := os.ReadFile(filepath.Join(dir, "cmdline"))
	if err != nil || len(cmd) == 0 {
		return "", nil
	}
	return fields[1], strings.Split(strings.TrimSuffix(string(cmd), "\x00"), "\x00")
}

// Ignore only sleeping login shells with no children and control of
// their own terminal. Read stat after the last ')' as comm can contain spaces.
func idleShell(pid int) bool {
	dir := filepath.Join("/proc", strconv.Itoa(pid))
	stat, err := os.ReadFile(filepath.Join(dir, "stat"))
	if err != nil {
		return false
	}
	rest := string(stat)
	end := strings.LastIndexByte(rest, ')')
	fields := strings.Fields(rest[end+1:])
	if end < 0 || len(fields) < 6 || fields[0] != "S" || fields[5] != strconv.Itoa(pid) {
		return false
	}
	children, err := os.ReadFile(filepath.Join(dir, "task", strconv.Itoa(pid), "children"))
	return err == nil && len(children) == 0
}

func (p *terminalPool) serve(c net.Conn) {
	defer c.Close()
	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
	msg, err := boxwire.Read(c)
	var r boxwire.Request
	if err != nil || msg[1] != boxwire.Open || json.Unmarshal(msg[2:], &r) != nil || r.ID == "" {
		return
	}
	_ = c.SetReadDeadline(time.Time{})
	display := &boxDisplay{frames: make(chan []byte, 32), gone: make(chan struct{})}
	t, err := p.session(r, display)
	if err != nil {
		_ = boxwire.Write(c, boxwire.Frame(boxwire.Stderr, []byte("Cannot start command\n")))
		_ = boxwire.Write(c, boxwire.Number(boxwire.Exit, 126))
		return
	}
	go func() {
		defer close(display.gone)
		defer c.Close()
		for f := range display.frames {
			_ = c.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if boxwire.Write(c, f) != nil {
				return
			}
			if f[1] == boxwire.Exit {
				t.mu.Lock()
				t.delivered = true
				t.mu.Unlock()
				return
			}
		}
	}()
	defer func() {
		_ = c.Close()
		t.mu.Lock()
		if t.output == display {
			close(display.frames)
			t.output = nil
		}
		t.mu.Unlock()
		<-display.gone
	}()
	for {
		frame, err := boxwire.Read(c)
		if err != nil {
			return
		}
		switch frame[1] {
		case boxwire.Input:
			// An early stdin close must not truncate stdout or the exit frame.
			_, _ = t.input.Write(frame[2:])
		case boxwire.Resize:
			if t.master != nil {
				n := boxwire.Code(frame)
				_ = unix.IoctlSetWinsize(int(t.master.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Row: uint16(n >> 16), Col: uint16(n)})
			}
		case boxwire.EOF:
			if t.master == nil {
				_ = t.input.Close()
			} else {
				_, _ = t.input.Write([]byte{4})
			}
		case boxwire.Ping:
		default:
			return
		}
	}
}

type boxDisplay struct {
	frames chan []byte
	gone   chan struct{}
}

func (p *terminalPool) session(r boxwire.Request, display *boxDisplay) (*boxTerminal, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.sessions == nil {
		p.sessions = make(map[string]*boxTerminal)
	}
	if t := p.sessions[r.ID]; t != nil {
		t.mu.Lock()
		defer t.mu.Unlock()
		if t.output != nil {
			close(t.output.frames)
		}
		display.frames = make(chan []byte, len(t.history)+32)
		for _, f := range t.history {
			display.frames <- f
		}
		t.output = display
		return t, nil
	}
	if r.Resume {
		return nil, errors.New("terminal no longer available")
	}
	// Keep undelivered exits for reconnection. A busy box can run more
	// than 128 commands over its lifetime without losing live terminals.
	if len(p.sessions) >= 128 {
		for id, previous := range p.sessions {
			previous.mu.Lock()
			reclaim := previous.delivered && previous.output == nil
			previous.mu.Unlock()
			if reclaim {
				delete(p.sessions, id)
				break
			}
		}
	}
	if len(p.sessions) >= 128 {
		return nil, errors.New("terminal limit")
	}
	argv := r.Args
	tty := len(argv) == 0
	if tty {
		argv = []string{"bash", "-i"}
	}
	if p.wrapper != "" {
		argv = append([]string{p.wrapper}, argv...)
	}
	cmd := exec.CommandContext(p.ctx, argv[0], argv[1:]...)
	cmd.Dir, cmd.Env = p.dir, p.env
	t := &boxTerminal{output: display}
	var err error
	if tty {
		master, slave, err := openBoxPTY()
		if err != nil {
			return nil, err
		}
		defer slave.Close()
		t.input, t.master = master, master
		cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
	} else {
		t.input, err = cmd.StdinPipe()
		if err != nil {
			return nil, err
		}
		cmd.Stdout = terminalWriter{t, boxwire.Output}
		cmd.Stderr = terminalWriter{t, boxwire.Stderr}
	}
	if err = cmd.Start(); err != nil {
		_ = t.input.Close()
		return nil, err
	}
	t.pid = cmd.Process.Pid
	p.sessions[r.ID] = t
	go func() {
		drained := make(chan struct{})
		if t.master != nil {
			go func() {
				defer close(drained)
				_, _ = io.Copy(terminalWriter{t, boxwire.Output}, t.master)
			}()
		}
		code := 0
		if err := cmd.Wait(); err != nil {
			code = 1
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				code = exitStatus(ee)
			}
		}
		// A descendant can hold the slave open after bash exits. Drain
		// the tail, but never let that descendant own the shell's exit.
		if t.master != nil {
			if err := t.master.SetReadDeadline(time.Now().Add(300 * time.Millisecond)); err != nil {
				_ = t.master.Close()
			}
			<-drained
		}
		t.mu.Lock()
		t.done = true
		_ = t.input.Close()
		t.append(boxwire.Number(boxwire.Exit, code))
		t.mu.Unlock()
	}()
	return t, nil
}

// Replay is bounded. Live output instead waits for the writer, whose
// socket deadline releases the producer even if the display stops reading.
func (t *boxTerminal) append(f []byte) {
	for len(t.history) > 0 && (t.bytes+len(f) > 128<<10 || len(t.history) >= 256) {
		t.bytes -= len(t.history[0])
		t.history[0] = nil
		t.history = t.history[1:]
	}
	t.history = append(t.history, f)
	t.bytes += len(f)
	if t.output != nil {
		select {
		case t.output.frames <- f:
		case <-t.output.gone:
			t.output = nil
		}
	}
}

type terminalWriter struct {
	t    *boxTerminal
	kind byte
}

func (w terminalWriter) Write(b []byte) (int, error) {
	w.t.mu.Lock()
	defer w.t.mu.Unlock()
	n := len(b)
	for len(b) > 0 {
		size := min(boxwire.Max, len(b))
		w.t.append(boxwire.Frame(w.kind, b[:size]))
		b = b[size:]
	}
	return n, nil
}

func openBoxPTY() (*os.File, *os.File, error) {
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	fd := int(master.Fd())
	if err := unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0); err != nil {
		master.Close()
		return nil, nil, err
	}
	id, err := unix.IoctlGetInt(fd, unix.TIOCGPTN)
	if err != nil {
		master.Close()
		return nil, nil, err
	}
	slave, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", id), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		master.Close()
		return nil, nil, err
	}
	return master, slave, nil
}
