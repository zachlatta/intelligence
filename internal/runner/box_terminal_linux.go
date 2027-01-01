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
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/zachlatta/intelligence/internal/boxwire"
)

type terminalPool struct {
	ctx          context.Context
	env          []string
	dir, wrapper string
	mu           sync.Mutex
	sessions     map[string]*boxTerminal
}

type boxTerminal struct {
	mu        sync.Mutex
	input     io.WriteCloser
	master    *os.File
	pid       int
	output    chan []byte
	history   [][]byte
	bytes     int
	done      bool
	delivered bool
}

func (p *terminalPool) busy() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, t := range p.sessions {
		t.mu.Lock()
		active := !t.done
		if active && t.master != nil {
			group, err := unix.IoctlGetInt(int(t.master.Fd()), unix.TIOCGPGRP)
			active = err != nil || group != t.pid
		}
		t.mu.Unlock()
		if active {
			return true
		}
	}
	return false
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
	t, err := p.session(r)
	if err != nil {
		_ = boxwire.Write(c, boxwire.Frame(boxwire.Stderr, []byte("Cannot start command\n")))
		_ = boxwire.Write(c, boxwire.Number(boxwire.Exit, 126))
		return
	}
	t.mu.Lock()
	if t.output != nil {
		close(t.output)
	}
	out := make(chan []byte, len(t.history)+32)
	t.output = out
	for _, f := range t.history {
		out <- f
	}
	t.mu.Unlock()
	gone := make(chan struct{})
	go func() {
		defer close(gone)
		defer c.Close()
		for f := range out {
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
		t.mu.Lock()
		if t.output == out {
			close(out)
			t.output = nil
		}
		t.mu.Unlock()
		_ = c.Close()
		<-gone
	}()
	for {
		frame, err := boxwire.Read(c)
		if err != nil {
			return
		}
		switch frame[1] {
		case boxwire.Input:
			if _, err = t.input.Write(frame[2:]); err != nil {
				return
			}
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

func (p *terminalPool) session(r boxwire.Request) (*boxTerminal, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.sessions == nil {
		p.sessions = make(map[string]*boxTerminal)
	}
	if t := p.sessions[r.ID]; t != nil {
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
	t := new(boxTerminal)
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
		if t.master != nil {
			_, _ = io.Copy(terminalWriter{t, boxwire.Output}, t.master)
		}
		code := 0
		if err := cmd.Wait(); err != nil {
			code = 1
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				code = exitStatus(ee)
			}
		}
		t.mu.Lock()
		t.done = true
		_ = t.input.Close()
		t.append(boxwire.Number(boxwire.Exit, code))
		t.mu.Unlock()
	}()
	return t, nil
}

// A blocked display never blocks the foreground process. Replay only the
// newest 128 KiB, also bounding allocations from one-byte writes.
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
		case t.output <- f:
		default:
			close(t.output)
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
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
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
