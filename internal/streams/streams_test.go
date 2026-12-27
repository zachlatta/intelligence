package streams

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// sse is a handler that streams events until its request's context ends.
func sse(ended *atomic.Bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "no flusher", http.StatusInternalServerError)
			return
		}
		_, _ = io.WriteString(w, ": hello\n\n")
		flusher.Flush()
		<-r.Context().Done()
		ended.Store(true)
	})
}

// openSSE starts a GET on url and returns once the first event arrived.
func openSSE(t *testing.T, url string) *http.Response {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	line, err := bufio.NewReader(resp.Body).ReadString('\n')
	if err != nil || line != ": hello\n" {
		t.Fatalf("first line %q, %v", line, err)
	}
	return resp
}

// The server's shutdown returns at once with an event stream open: Close ends the stream's
// context, so srv.Shutdown does not wait out its timeout.
func TestCloseEndsAnOpenEventStream(t *testing.T) {
	t.Parallel()
	var s Tracker
	var ended atomic.Bool
	srv := httptest.NewServer(s.Wrap(sse(&ended)))
	t.Cleanup(srv.Close)
	srv.Config.RegisterOnShutdown(s.End)
	openSSE(t, srv.URL)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	if err := srv.Config.Shutdown(ctx); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	if err := s.Wait(ctx); err != nil {
		t.Fatalf("wait: %v", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("shutdown took %v with a stream open, want under 2s", d)
	}
	if !ended.Load() {
		t.Error("the stream's handler did not return")
	}
}

// An ordinary request in flight at shutdown keeps its context: only streams are ended.
func TestEndLeavesOrdinaryRequestsAlone(t *testing.T) {
	t.Parallel()
	var s Tracker
	started := make(chan struct{})
	release := make(chan struct{})
	var canceled atomic.Bool
	srv := httptest.NewServer(s.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		select {
		case <-release:
		case <-r.Context().Done():
			canceled.Store(true)
		}
		_, _ = io.WriteString(w, "done")
	})))
	t.Cleanup(srv.Close)
	got := make(chan string, 1)
	go func() {
		resp, err := http.Get(srv.URL)
		if err != nil {
			got <- err.Error()
			return
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		got <- string(b)
	}()
	<-started
	s.End()
	if err := s.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	close(release)
	if b := <-got; b != "done" {
		t.Errorf("body %q, want done", b)
	}
	if canceled.Load() {
		t.Error("End canceled an ordinary request")
	}
}

// A stream that starts after End is ended at once, so a client reconnecting during shutdown
// does not hold the server up either.
func TestAStreamAfterEndEndsAtOnce(t *testing.T) {
	t.Parallel()
	var s Tracker
	s.End()
	var ended atomic.Bool
	srv := httptest.NewServer(s.Wrap(sse(&ended)))
	t.Cleanup(srv.Close)
	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	done := make(chan struct{})
	go func() { _, _ = io.Copy(io.Discard, resp.Body); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("a stream started after End stayed open")
	}
}

// A host's WebSocket stream (a hijacked connection) ends too, and Wait waits for its handler,
// which srv.Shutdown never does for a hijacked connection.
func TestCloseEndsAWebSocketStream(t *testing.T) {
	t.Parallel()
	var s Tracker
	handlerDone := make(chan struct{})
	srv := httptest.NewServer(s.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(handlerDone)
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		<-r.Context().Done()
		_ = conn.Close(websocket.StatusGoingAway, "server shutting down")
	})))
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	readErr := make(chan error, 1)
	go func() { _, _, err := conn.Read(ctx); readErr <- err }()

	start := time.Now()
	if err := srv.Config.Shutdown(ctx); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	s.End()
	if err := s.Wait(ctx); err != nil {
		t.Fatalf("wait: %v", err)
	}
	select {
	case <-handlerDone:
	default:
		t.Fatal("Wait returned before the WebSocket handler did")
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("shutdown took %v with a WebSocket open, want under 2s", d)
	}
	if err := <-readErr; websocket.CloseStatus(err) != websocket.StatusGoingAway {
		t.Errorf("client read %v, want a going-away close", err)
	}
}

// hijackRecorder is a server's writer whose Hijack is the test's.
type hijackRecorder struct {
	*httptest.ResponseRecorder
	hijack func() error
}

func (h hijackRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) { return nil, nil, h.hijack() }

// A WebSocket upgrade is a stream before the server gives its connection up, since srv.Shutdown
// can return from then on. One that fails is an ordinary response again.
func TestHijackIsTrackedBeforeTheServerLetsGo(t *testing.T) {
	t.Parallel()
	for name, hijackErr := range map[string]error{"hijacked": nil, "failed": errors.New("no hijack")} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var s Tracker
			open := func() int {
				s.mu.Lock()
				defer s.mu.Unlock()
				return len(s.open)
			}
			rec := hijackRecorder{httptest.NewRecorder(), func() error {
				if n := open(); n != 1 {
					t.Errorf("%d streams open during the hijack, want 1", n)
				}
				return hijackErr
			}}
			s.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusSwitchingProtocols)
				_, _, err := http.NewResponseController(w).Hijack()
				if !errors.Is(err, hijackErr) {
					t.Errorf("hijack: %v, want %v", err, hijackErr)
				}
				s.End()
				if ended := r.Context().Err() != nil; ended != (hijackErr == nil) {
					t.Errorf("End canceled the request: %v, want %v", ended, hijackErr == nil)
				}
			})).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
			if n := open(); n != 0 {
				t.Errorf("%d streams open once the handler returned, want 0", n)
			}
		})
	}
}

// Wait gives up when its context ends, saying so.
func TestWaitStopsAtItsDeadline(t *testing.T) {
	t.Parallel()
	var s Tracker
	stuck := make(chan struct{})
	srv := httptest.NewServer(s.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-stuck // ignores its context
	})))
	t.Cleanup(func() { close(stuck); srv.Close() })
	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	s.End()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := s.Wait(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("wait: %v, want the deadline", err)
	}
}

// The wrapper keeps what handlers look for: a Flusher, and Unwrap for http.ResponseController.
func TestWrapperKeepsFlusherAndUnwrap(t *testing.T) {
	t.Parallel()
	var s Tracker
	h := s.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := w.(http.Flusher); !ok {
			t.Error("no http.Flusher")
		}
		if _, ok := w.(interface{ Unwrap() http.ResponseWriter }); !ok {
			t.Error("no Unwrap")
		}
		if err := http.NewResponseController(w).SetWriteDeadline(time.Now().Add(time.Second)); err != nil {
			t.Errorf("ResponseController: %v", err)
		}
	}))
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
}

// Refuse ends the streams open now and answers nothing until Resume.
func TestRefuseUntilResume(t *testing.T) {
	t.Parallel()
	var s Tracker
	var ended atomic.Bool
	srv := httptest.NewServer(s.Wrap(sse(&ended)))
	t.Cleanup(srv.Close)
	bounded, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	first := openSSE(t, srv.URL)
	if err := s.Refuse(bounded); err != nil || !ended.Load() {
		t.Fatalf("Refuse returned %v, the stream's handler ended: %v", err, ended.Load())
	}
	if _, err := io.ReadAll(first.Body); err != nil {
		t.Fatalf("the open stream: %v", err)
	}
	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") == "" {
		t.Errorf("a stream opened meanwhile: %d %v", resp.StatusCode, resp.Header)
	}
	s.Resume()
	openSSE(t, srv.URL)
	s.End()
	if err := s.Wait(bounded); err != nil {
		t.Error(err)
	}
}
