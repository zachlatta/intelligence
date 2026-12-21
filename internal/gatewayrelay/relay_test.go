package gatewayrelay

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

// A gateway may start its answer before it has read the whole request (a stream's first event, an
// early refusal). The relay keeps sending the agent's request body on while the answer streams
// back, so the stream is not cut off with the body half sent, and the gateway gets all of it.
func TestRelayStreamsTheAnswerWhileTheRequestBodyIsStillComing(t *testing.T) {
	const tok = "igt_test-token"
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+tok {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if err := http.NewResponseController(w).EnableFullDuplex(); err != nil {
			t.Errorf("upstream full duplex: %v", err)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "first\n")
		_ = http.NewResponseController(w).Flush()
		body, err := io.ReadAll(r.Body)
		if err != nil {
			_, _ = io.WriteString(w, "body error: "+err.Error()+"\n")
			return
		}
		_, _ = io.WriteString(w, "got "+string(body)+"\nlast\n")
	}))
	t.Cleanup(up.Close)
	gw, err := url.Parse(up.URL)
	if err != nil {
		t.Fatal(err)
	}
	relay := httptest.NewServer(&Relay{Gateway: gw, Token: func(context.Context) (string, error) { return tok, nil },
		Logf: func(string, ...any) {}})
	t.Cleanup(relay.Close)

	// The agent sends its body only once the first of the answer is back.
	pr, pw := io.Pipe()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	// A relay that holds the answer until it has the whole body would wait on the agent for ever:
	// end the body when the time is up, so that fails here rather than hanging.
	stop := context.AfterFunc(ctx, func() { _ = pw.CloseWithError(ctx.Err()) })
	defer stop()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, relay.URL+"/anthropic/stream", pr)
	if err != nil {
		t.Fatal(err)
	}
	req.ContentLength = int64(len(`{"stream":true}`))
	tr := &http.Transport{}
	t.Cleanup(tr.CloseIdleConnections)
	// The headers go out with no body yet, so the relay and the gateway start answering first.
	res, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status %d", res.StatusCode)
	}
	br := bufio.NewReader(res.Body)
	if line, err := br.ReadString('\n'); err != nil || line != "first\n" {
		t.Fatalf("the first of the stream: %q %v", line, err)
	}
	if _, err := io.WriteString(pw, `{"stream":true}`); err != nil {
		t.Fatalf("sending the body after the first event: %v", err)
	}
	_ = pw.Close()
	rest, err := io.ReadAll(br)
	if err != nil || string(rest) != "got {\"stream\":true}\nlast\n" {
		t.Fatalf("the rest of the stream: %q %v", rest, err)
	}
}

// A bot's CONNECT refused with 407 retries once with the host token on a new connection; when
// that second dial fails, the relay answers 502 rather than closing a connection it never got.
func TestRelayConnectBotRetryDialFailureAnswersBadGateway(t *testing.T) {
	t.Parallel()
	const botID = "11111111-2222-4333-8444-555555555555"
	dials := 0
	var rejected string
	g := &Relay{
		Proxy:    "gateway.invalid:3128",
		Token:    func(context.Context) (string, error) { return "igt_host", nil },
		BotToken: func(context.Context, string) (string, error) { return "igt_bot", nil },
		OnBotTokenRejected: func(id, tok string) {
			rejected = id + " " + tok
		},
		Dial: func(context.Context, string, string) (net.Conn, error) {
			dials++
			if dials > 1 {
				return nil, errors.New("dial refused")
			}
			c, s := net.Pipe()
			go func() {
				defer func() { _ = s.Close() }()
				if _, err := http.ReadRequest(bufio.NewReader(s)); err != nil {
					return
				}
				_, _ = io.WriteString(s, "HTTP/1.1 407 Proxy Authentication Required\r\nContent-Length: 0\r\n\r\n")
			}()
			return c, nil
		},
		Logf: func(string, ...any) {},
	}
	req := httptest.NewRequest(http.MethodConnect, "api.anthropic.com:443", nil)
	req.RequestURI = "api.anthropic.com:443"
	req.Header.Set("Proxy-Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte("bot-"+botID+":x")))
	rec := httptest.NewRecorder()
	g.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadGateway || dials != 2 || rejected != botID+" igt_bot" {
		t.Fatalf("code=%d dials=%d rejected=%q", rec.Code, dials, rejected)
	}
}
