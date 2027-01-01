package boxwire

import (
	"context"
	"github.com/coder/websocket"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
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
	c, _, err := websocket.Dial(dial, strings.TrimRight(server, "/")+DisplayPath, &websocket.DialOptions{HTTPClient: &hc, HTTPHeader: http.Header{"Authorization": {"Bearer " + key}, TicketHeader: {token}}})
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
