package runner

import (
	"bytes"
	"encoding/json"
	"net"
	"os"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/boxwire"
)

func connectTerminal(t *testing.T, pool *terminalPool, req boxwire.Request) (net.Conn, <-chan struct{}) {
	t.Helper()
	c, other := net.Pipe()
	done := make(chan struct{})
	go func() { defer close(done); pool.serve(other) }()
	t.Cleanup(func() { _ = c.Close() })
	if err := c.SetDeadline(time.Now().Add(30 * time.Second)); err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	if err := boxwire.Write(c, boxwire.Frame(boxwire.Open, body)); err != nil {
		t.Fatal(err)
	}
	return c, done
}

func writeTerminal(t *testing.T, c net.Conn, command string) {
	t.Helper()
	if err := boxwire.Write(c, boxwire.Frame(boxwire.Input, []byte(command+"\n"))); err != nil {
		t.Fatal(err)
	}
}

func readTerminalExit(t *testing.T, c net.Conn, code int) []byte {
	t.Helper()
	var out bytes.Buffer
	for {
		p, err := boxwire.Read(c)
		if err != nil {
			t.Fatalf("display ended after %d bytes before exit: %v", out.Len(), err)
		}
		if p[1] == boxwire.Exit {
			if boxwire.Code(p) != code {
				t.Fatalf("exit %d, want %d", boxwire.Code(p), code)
			}
			return out.Bytes()
		}
		out.Write(p[2:])
	}
}

func TestBoxDisplayBurst(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"exec", "interactive"} {
		t.Run(mode, func(t *testing.T) {
			pool := terminalPool{ctx: t.Context(), dir: t.TempDir(), env: os.Environ()}
			req := boxwire.Request{ID: "burst"}
			if mode == "exec" {
				req.Args = []string{"sh", "-c", "head -c 20000000 /dev/zero; printf end >&2; exit 7"}
			}
			c, _ := connectTerminal(t, &pool, req)
			if mode == "interactive" {
				writeTerminal(t, c, "seq 1 300000; exit 7")
			}
			// Let a burst fill the buffer before draining it.
			time.Sleep(150 * time.Millisecond)
			out := readTerminalExit(t, c, 7)
			if mode == "exec" {
				if len(out) != 20000003 || bytes.Count(out, []byte{0}) != 20000000 || !bytes.Contains(out, []byte("end")) {
					t.Errorf("incomplete streams: %d bytes", len(out))
				}
			} else if bytes.Count(out, []byte("\r\n")) < 300000 || !bytes.Contains(out, []byte("299999\r\n300000\r\n")) {
				t.Errorf("short seq: %d bytes", len(out))
			}
		})
	}
}

func TestBoxStalledDisplay(t *testing.T) {
	t.Parallel()
	pool := terminalPool{ctx: t.Context(), dir: t.TempDir(), env: os.Environ()}
	c, done := connectTerminal(t, &pool, boxwire.Request{ID: "slow"})
	writeTerminal(t, c, "export STILL_HERE=12; seq 1 10000")
	select {
	case <-done:
	case <-time.After(16 * time.Second):
		t.Fatal("stalled display remained attached")
	}
	c, _ = connectTerminal(t, &pool, boxwire.Request{ID: "slow", Resume: true})
	writeTerminal(t, c, "exit $STILL_HERE")
	readTerminalExit(t, c, 12)
}

func TestBoxPTYExit(t *testing.T) {
	t.Parallel()
	for _, background := range []bool{true, false} {
		name := "tail"
		if background {
			name = "background"
		}
		t.Run(name, func(t *testing.T) {
			pool := terminalPool{ctx: t.Context(), dir: t.TempDir(), env: os.Environ()}
			c, _ := connectTerminal(t, &pool, boxwire.Request{ID: "shell"})
			if err := c.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
				t.Fatal(err)
			}
			if background {
				writeTerminal(t, c, "sleep 12 &\nexit 3")
				readTerminalExit(t, c, 3)
			} else {
				writeTerminal(t, c, "printf '%s%s' trail ing; exit 0")
				if !bytes.Contains(readTerminalExit(t, c, 0), []byte("trailing")) {
					t.Error("lost final output")
				}
			}
		})
	}
}

func TestBoxDetachedWork(t *testing.T) {
	t.Parallel()
	pool := terminalPool{ctx: t.Context(), dir: t.TempDir(), env: os.Environ()}
	c, done := connectTerminal(t, &pool, boxwire.Request{ID: "worker"})
	writeTerminal(t, c, "nohup sleep 30 </dev/null >/dev/null 2>&1 & worker=$!; printf '%s%s' rea dy")
	var output bytes.Buffer
	for !bytes.Contains(output.Bytes(), []byte("ready")) {
		p, err := boxwire.Read(c)
		if err != nil {
			t.Fatal(err)
		}
		output.Write(p[2:])
	}
	c.Close()
	<-done
	if pool.activity("/proc") != "busy" {
		t.Error("background worker classified as idle")
	}
	c, done = connectTerminal(t, &pool, boxwire.Request{ID: "worker", Resume: true})
	writeTerminal(t, c, "kill $worker; wait $worker; printf '%s%s' fi nished")
	output.Reset()
	for !bytes.Contains(output.Bytes(), []byte("finished")) {
		p, err := boxwire.Read(c)
		if err != nil {
			t.Fatal(err)
		}
		output.Write(p[2:])
	}
	if pool.activity("/proc") != "busy" {
		t.Error("attached shell counted idle")
	}
	c.Close()
	<-done
	// Wait for bash to finish printing the prompt and block on its next read.
	for until := time.Now().Add(2 * time.Second); pool.activity("/proc") != "idle" && time.Now().Before(until); {
		time.Sleep(10 * time.Millisecond)
	}
	if pool.activity("/proc") != "idle" {
		t.Error("idle shell classified as work")
	}
	c, _ = connectTerminal(t, &pool, boxwire.Request{ID: "worker", Resume: true})
	writeTerminal(t, c, "exit 0")
	readTerminalExit(t, c, 0)
}

func TestBoxProcessActivity(t *testing.T) {
	t.Parallel()
	pool := terminalPool{ctx: t.Context(), daemonHome: t.TempDir()}
	if pool.activity("/proc") != "busy" {
		t.Error("missing daemon identity counted idle")
	}
	if err := os.WriteFile(pool.daemonHome+"/paseo.pid", []byte(`{"pid":99999999}`), 0600); err != nil {
		t.Fatal(err)
	}
	if pool.activity("/proc") != "busy" {
		t.Error("unknown daemon worker counted idle")
	}
}
