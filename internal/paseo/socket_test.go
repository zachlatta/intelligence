package paseo_test

import (
	"io"
	"net"
	"net/url"
	"path/filepath"
	"testing"

	. "github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/paseo/paseotest"
)

// A V2 run's daemon is reached through a Unix socket the run's container serves (Target.Socket):
// the WebSocket handshake and every frame go over it. The URL's host is only the Host header,
// which the daemon wants loopback (paseotest refuses anything else, as Paseo does).
func TestDialOverUnixSocket(t *testing.T) {
	f := paseotest.New(t, token)
	u, err := url.Parse(f.URL())
	if err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(t.TempDir(), "paseo.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	accepted := make(chan struct{}, 4)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			accepted <- struct{}{}
			go func() {
				defer c.Close()
				up, err := net.Dial("tcp", u.Host)
				if err != nil {
					return
				}
				defer up.Close()
				go func() { _, _ = io.Copy(up, c) }()
				_, _ = io.Copy(c, up)
			}()
		}
	}()
	c, err := Dial(ctx5(t), Target{URL: "ws://localhost/ws", Socket: sock, Token: token, ClientID: "intelligence-test"})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	select {
	case <-accepted:
	default:
		t.Fatal("the dial did not go through the socket")
	}
	if c.Info().ServerID == "" {
		t.Fatal("no server info over the socket")
	}
	if _, err := c.DaemonStatus(ctx5(t)); err != nil {
		t.Fatalf("a request over the socket: %v", err)
	}
}
