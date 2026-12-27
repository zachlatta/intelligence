package main

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// The server returns within 2 s of SIGTERM (its context ending) while a browser's event stream
// and a host's WebSocket stream are open, instead of waiting out the 10 s shutdown timeout: a
// deploy's `docker stop` is that much shorter.
func TestServeUntilReturnsPromptlyWithStreamsOpen(t *testing.T) {
	t.Parallel()
	mux := http.NewServeMux()
	mux.HandleFunc("/events", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, ": hello\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	hostDetached := make(chan struct{})
	mux.HandleFunc("/api/host/stream", func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		<-r.Context().Done()
		close(hostDetached)
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, sigterm := context.WithCancel(context.Background())
	defer sigterm()
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	served := make(chan error, 1)
	go func() { served <- serveUntil(ctx, srv, ln, drainAlone, nil) }()
	base := "http://" + ln.Addr().String()

	resp, err := http.Get(base + "/events")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if line, err := bufio.NewReader(resp.Body).ReadString('\n'); err != nil || line != ": hello\n" {
		t.Fatalf("first event line %q, %v", line, err)
	}
	dial, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(dial, "ws"+strings.TrimPrefix(base, "http")+"/api/host/stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()

	start := time.Now()
	sigterm()
	select {
	case err := <-served:
		if err != nil {
			t.Fatalf("serveUntil: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the server did not return within 5s of SIGTERM with streams open")
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("the server took %v to return after SIGTERM, want under 2s", d)
	}
	select {
	case <-hostDetached:
	default:
		t.Error("the server returned before the host stream's handler did")
	}
}

// A host's stream that does not end by the shutdown's timeout can still start work on a release: the server
// says so, and that work is not waited for as if nothing could add to it.
func TestReleasesAreWaitedForOnlyAfterTheStreams(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		holds bool
		waits int
	}{"the stream ends": {false, 1}, "the stream stays open past the timeout": {true, 0}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ended, let := make(chan struct{}), make(chan struct{})
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			srv := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(ended)
				conn, err := websocket.Accept(w, r, nil)
				if err != nil {
					return
				}
				defer conn.CloseNow()
				<-r.Context().Done()
				if c.holds {
					<-let
				}
			})}
			ctx, sigterm := context.WithCancel(t.Context())
			defer sigterm()
			served := make(chan error, 1)
			go func() { served <- serveUntil(ctx, srv, ln, 200*time.Millisecond, nil) }()
			conn, _, err := websocket.Dial(t.Context(), "ws://"+ln.Addr().String(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.CloseNow()
			sigterm()
			err = <-served
			if errors.Is(err, errStillServing) != c.holds {
				t.Fatalf("serveUntil says %v", err)
			}
			waits := 0
			if err := endReleases(err, time.Second, func(context.Context) error {
				waits++
				select {
				case <-ended:
				default:
					t.Error("waited for releases while a stream was open")
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if waits != c.waits {
				t.Fatalf("waited for releases %d times", waits)
			}
			close(let)
			<-ended
		})
	}
	broken := errors.New("the listener broke")
	if err := endReleases(broken, time.Second, func(context.Context) error { t.Error("waited"); return nil }); !errors.Is(err, broken) {
		t.Fatalf("lost the server's own error: %v", err)
	}
}
