package webtest

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

// Host is a host's end of the stream, driven frame by frame.
type Host struct {
	Conn     *websocket.Conn
	Hello    hostclient.Hello
	Commands []hostclient.Command // that arrived before an ack Call waited for

	t    *testing.T
	next uint64
}

// NewHost is a host's end of conn, its hello already read.
func NewHost(t *testing.T, conn *websocket.Conn, hello hostclient.Hello) *Host {
	return &Host{t: t, Conn: conn, Hello: hello}
}

// StreamWait bounds each wait on a host stream: the hello, an ack, a command. It only ends a
// wait that would fail anyway, so it is generous: under -race, with every package's tests
// sharing the machine and Postgres, the hello's three queries can take more than a few seconds.
const StreamWait = 30 * time.Second

// StreamURL is the address of host's stream on srv.
func StreamURL(srv *httptest.Server, host string) string {
	return "ws" + strings.TrimPrefix(srv.URL, "http") + hostclient.StreamPath(host)
}

// DialStream opens host's stream to h with token; the response is the refusal when err is set.
func DialStream(t *testing.T, srv *httptest.Server, host, token string) (*Host, *http.Response, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), StreamWait)
	defer cancel()
	hdr := http.Header{}
	if token != "" {
		hdr.Set("Authorization", "Bearer "+token)
	}
	conn, resp, err := websocket.Dial(ctx, StreamURL(srv, host), &websocket.DialOptions{HTTPHeader: hdr})
	if err != nil {
		return nil, resp, err
	}
	conn.SetReadLimit(hostclient.MaxFrame)
	t.Cleanup(func() { conn.CloseNow() })
	f, err := hostclient.ReadFrame(ctx, conn)
	if err != nil || f.Type != hostclient.HelloFrame {
		t.Fatalf("hello = %+v, %v", f, err)
	}
	return NewHost(t, conn, *f.Hello), resp, nil
}

// OpenStream opens host's stream to h, with its key in h's account.
func OpenStream(t *testing.T, h http.Handler, host string) *Host {
	t.Helper()
	b, _, err := DialStream(t, Serve(t, h), host, KeyOf(t, h, host))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// SendReport sends rep on its host's stream, which stays open (so the host is online), and fails
// the test unless it is stored.
func SendReport(t *testing.T, h http.Handler, rep hostclient.Report) *Host {
	t.Helper()
	b := OpenStream(t, h, rep.Name)
	if ack := b.Call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
		t.Fatalf("report refused: %s", ack.Error)
	}
	return b
}

// Serve is h on a loopback address until the test ends, its change listener running.
func Serve(t *testing.T, h http.Handler) *httptest.Server {
	t.Helper()
	if s, ok := h.(TestServer); ok {
		s.TestServer().StartChanges()
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv
}

// Call sends f and returns its ack, retaining commands that arrive before it.
func (b *Host) Call(f hostclient.Frame) hostclient.Frame {
	b.t.Helper()
	b.next++
	f.ID = b.next
	ctx, cancel := context.WithTimeout(context.Background(), StreamWait)
	defer cancel()
	if err := hostclient.WriteFrame(ctx, b.Conn, f); err != nil {
		b.t.Fatal(err)
	}
	for {
		got, err := hostclient.ReadFrame(ctx, b.Conn)
		if err != nil {
			b.t.Fatalf("waiting for the ack of %s: %v", f.Type, err)
		}
		if got.Type == hostclient.AckFrame {
			if got.ID != f.ID {
				b.t.Fatalf("ack %d, want %d", got.ID, f.ID)
			}
			return got
		}
		if got.Type == hostclient.CommandFrame {
			b.Commands = append(b.Commands, *got.Command)
		}
	}
}

// Command reads frames until a command arrives.
func (b *Host) Command() hostclient.Command {
	b.t.Helper()
	if len(b.Commands) > 0 {
		c := b.Commands[0]
		b.Commands = b.Commands[1:]
		return c
	}
	ctx, cancel := context.WithTimeout(context.Background(), StreamWait)
	defer cancel()
	for {
		f, err := hostclient.ReadFrame(ctx, b.Conn)
		if err != nil {
			b.t.Fatalf("waiting for a command: %v", err)
		}
		if f.Type == hostclient.CommandFrame {
			return *f.Command
		}
	}
}
