//go:build linux

package runner

import (
	"context"
	"net"
	"os"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/boxwire"
)

func TestBoxTerminalReconnect(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	pool := terminalPool{ctx: ctx, env: os.Environ(), dir: t.TempDir()}
	attach := func(id string) net.Conn {
		a, b := net.Pipe()
		go pool.serve(b)
		deadline, _ := ctx.Deadline()
		if err := a.SetDeadline(deadline); err != nil {
			t.Fatal(err)
		}
		if err := boxwire.Write(a, boxwire.Frame(boxwire.Open, []byte(`{"ID":"`+id+`"}`))); err != nil {
			t.Fatal(err)
		}
		return a
	}
	if pool.activity("/proc") != "idle" {
		t.Fatal("no active terminals")
	}
	first := attach("a")
	if err := boxwire.Write(first, boxwire.Frame(boxwire.Input, []byte("export FOO=alive\n"))); err != nil {
		t.Fatal(err)
	}
	if _, err := boxwire.Read(first); err != nil {
		t.Fatal(err)
	}
	first.Close()
	for _, id := range []string{"b", "a"} {
		conn := attach(id)
		if err := boxwire.Write(conn, boxwire.Frame(boxwire.Input, []byte("test \"$FOO\" = alive && exit 7 || exit 9\n"))); err != nil {
			t.Fatal(err)
		}
		for {
			p, err := boxwire.Read(conn)
			if err != nil {
				t.Fatal(err)
			}
			if p[1] == boxwire.Exit {
				if boxwire.Code(p) != map[string]int{"a": 7, "b": 9}[id] {
					t.Fatalf("%s: %v", id, p)
				}
				break
			}
		}
		conn.Close()
	}
}
