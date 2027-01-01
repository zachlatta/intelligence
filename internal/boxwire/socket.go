package boxwire

import (
	"bufio"
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

func Secure(server string) bool {
	u, err := url.Parse(server)
	if err != nil || u.User != nil || u.Host == "" || u.Fragment != "" || u.RawQuery != "" {
		return false
	}
	return u.Scheme == "https" || u.Scheme == "http" && (u.Hostname() == "localhost" || net.ParseIP(u.Hostname()).IsLoopback())
}

func Dial(ctx context.Context, server, key, token string, client *http.Client) (*websocket.Conn, error) {
	if !Secure(server) || key == "" || token == "" {
		return nil, ErrFrame
	}
	if client == nil {
		client = http.DefaultClient
	}
	hc := *client
	hc.Timeout = 0
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	dial, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var socket atomic.Pointer[httptrace.GotConnInfo]
	dial = httptrace.WithClientTrace(dial, &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) { socket.Store(&info) },
	})
	c, _, err := websocket.Dial(dial, strings.TrimRight(server, "/")+DisplayPath, &websocket.DialOptions{HTTPClient: &hc, HTTPHeader: http.Header{"Authorization": {"Bearer " + key}, TicketHeader: {token}}})
	if err != nil {
		return nil, err
	}
	if info := socket.Load(); info != nil {
		displayBuffers(info.Conn)
	}
	c.SetReadLimit(Max + 2)
	return c, nil
}

// Limit buffering on each display hop. With multi-megabyte TCP queues a
// slow reader can drain continuously while the previous hop spends its
// whole write deadline waiting for the kernel to wake the writer.
func displayBuffers(conn net.Conn) {
	if secure, ok := conn.(*tls.Conn); ok {
		conn = secure.NetConn()
	}
	if tcp, ok := conn.(*net.TCPConn); ok {
		_ = tcp.SetWriteBuffer(8 * Max)
		_ = tcp.SetReadBuffer(8 * Max)
	}
}

type displayWriter struct{ http.ResponseWriter }

func (w displayWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err == nil {
		displayBuffers(conn)
	}
	return conn, rw, err
}

func Accept(w http.ResponseWriter, r *http.Request) (*websocket.Conn, error) {
	c, err := websocket.Accept(displayWriter{w}, r, nil)
	if err != nil {
		return nil, err
	}
	c.SetReadLimit(Max + 2)
	return c, nil
}

func Receive(ctx context.Context, c *websocket.Conn, fromHost bool) ([]byte, error) {
	typ, p, err := c.Read(ctx)
	if err != nil {
		return nil, err
	}
	if typ != websocket.MessageBinary || !Valid(p) {
		return nil, ErrFrame
	}
	switch p[1] {
	case Ping:
		return p, nil
	case Input, Resize, EOF, Detach:
		if !fromHost {
			return p, nil
		}
	case Output, Stderr, Exit:
		if fromHost {
			return p, nil
		}
	}
	return nil, ErrFrame
}

func Send(ctx context.Context, c *websocket.Conn, p []byte) error {
	send, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return c.Write(send, websocket.MessageBinary, p)
}
