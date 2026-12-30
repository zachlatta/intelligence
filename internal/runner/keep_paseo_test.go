package runner

import (
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A run whose Paseo daemon was killed, its supervisor with it, gets it back: the host reaches the new one over the
// same socket, with the credential the new one takes, and while it answers nothing starts another.
func TestADeadPaseoDaemonIsStartedAgain(t *testing.T) {
	t.Parallel()
	c := testConfig(t, origin(t))
	c.Paseo, c.PaseoCheckEvery = true, 20*time.Millisecond
	var starts atomic.Int32
	daemons := make(chan net.Listener, 9)
	c.StartPaseo = func(_ context.Context, home string, _ []string) error {
		n := starts.Add(1)
		if n == 2 {
			return io.ErrUnexpectedEOF // one that could not start yet, for want of memory, say
		}
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return err
		}
		t.Cleanup(func() { _ = l.Close() })
		go func() {
			for {
				conn, err := l.Accept()
				if err != nil {
					return
				}
				_, _ = io.WriteString(conn, "daemon "+strconv.Itoa(int(n)))
				_ = conn.Close()
			}
		}()
		daemons <- l
		if err := os.WriteFile(filepath.Join(home, "paseo.pid"), []byte(`{"listen":"`+l.Addr().String()+`"}`), 0o600); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(home, "local-credential"), []byte("tok_"+strconv.Itoa(int(n))), 0o600)
	}
	c.StopPaseo = func(context.Context, string, []string) error { return nil }
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- Supervise(ctx, c) }()
	reach := func() string {
		conn, err := net.Dial("unix", filepath.Join(c.IO, PaseoSockName))
		if err != nil {
			return err.Error()
		}
		defer func() { _ = conn.Close() }()
		b, _ := io.ReadAll(conn)
		return string(b)
	}
	until := func(want string) {
		t.Helper()
		got := ""
		for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
			if got = reach(); got == want {
				return
			}
		}
		t.Fatalf("the host reaches %q, want %q", got, want)
	}
	until("daemon 1")
	time.Sleep(10 * c.PaseoCheckEvery)
	if n := starts.Load(); n != 1 {
		t.Fatalf("a daemon that answers was started %d times", n)
	}

	_ = (<-daemons).Close()
	until("daemon 3")
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		cred, _ := os.ReadFile(filepath.Join(c.IO, PaseoCredName))
		if strings.TrimSpace(string(cred)) == "tok_3" {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("the host has the credential %q", cred)
		}
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if n := starts.Load(); n != 3 {
		t.Errorf("%d starts, want 3", n)
	}
}

// A container is ready once its daemon takes connections, not when it only says where it will.
func TestTheContainerIsReadyOnceItsDaemonAnswers(t *testing.T) {
	t.Parallel()
	c := testConfig(t, origin(t))
	c.Paseo = true
	c.StartPaseo = func(_ context.Context, home string, _ []string) error {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return err
		}
		addr := l.Addr().String()
		_ = l.Close()
		time.AfterFunc(700*time.Millisecond, func() {
			l, err := net.Listen("tcp", addr)
			if err != nil {
				return // another process took the port: the test then fails for want of a daemon
			}
			t.Cleanup(func() { _ = l.Close() })
			for {
				conn, err := l.Accept()
				if err != nil {
					return
				}
				_, _ = io.WriteString(conn, "daemon")
				_ = conn.Close()
			}
		})
		if err := os.WriteFile(filepath.Join(home, "paseo.pid"), []byte(`{"listen":"`+addr+`"}`), 0o600); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(home, "local-credential"), []byte("tok_1"), 0o600)
	}
	c.StopPaseo = func(context.Context, string, []string) error { return nil }
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- Supervise(ctx, c) }()
	waitFor(t, "ready container", func() bool { s, _ := ReadStatus(c.IO); return s.Phase == PhaseReady })
	conn, err := net.Dial("unix", filepath.Join(c.IO, PaseoSockName))
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := io.ReadAll(conn); string(b) != "daemon" {
		t.Errorf("the host reaches %q as the container is ready", b)
	}
	_ = conn.Close()
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// A daemon that ends again and again is given up on, and the runner's status says how often it was started.
func TestAPaseoDaemonThatKeepsEndingIsGivenUp(t *testing.T) {
	t.Parallel()
	c := testConfig(t, origin(t))
	c.Paseo, c.PaseoCheckEvery = true, 5*time.Millisecond
	var starts atomic.Int32
	c.StartPaseo = func(_ context.Context, home string, _ []string) error {
		starts.Add(1)
		// It takes one connection, and ends.
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return err
		}
		go func() {
			if conn, err := l.Accept(); err == nil {
				_ = conn.Close()
			}
			_ = l.Close()
		}()
		if err := os.WriteFile(filepath.Join(home, "paseo.pid"), []byte(`{"listen":"`+l.Addr().String()+`"}`), 0o600); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(home, "local-credential"), []byte("tok_1"), 0o600)
	}
	c.StopPaseo = func(context.Context, string, []string) error { return nil }
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- Supervise(ctx, c) }()
	var s Status
	waitFor(t, "end of the new starts", func() bool { s, _ = ReadStatus(c.IO); return s.DaemonGone })
	if s.Phase != PhaseReady || s.DaemonRestarts != maxPaseoRestarts {
		t.Errorf("the status is %+v", s)
	}
	time.Sleep(20 * c.PaseoCheckEvery)
	if n := starts.Load(); n != 1+maxPaseoRestarts {
		t.Errorf("%d starts", n)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
