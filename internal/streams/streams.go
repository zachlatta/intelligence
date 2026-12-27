// Package streams ends the server's long-lived responses when it shuts down.
//
// http.Server.Shutdown waits for every request in flight, and an event stream (SSE) never ends on
// its own, so a server with a browser tab open waited out its whole shutdown timeout, and every
// deploy's `docker stop` took that long. It does not wait for a hijacked connection (a host's
// WebSocket stream) at all, so that one's handler never got to detach. A Tracker wraps the
// handler and marks a response as a stream when it declares itself one (Content-Type
// text/event-stream) or hijacks its connection. End cancels the context of every stream, and of
// any that start later; ordinary requests keep theirs and finish as before. Wait waits for the
// streams' handlers to return.
package streams

import (
	"bufio"
	"context"
	"net"
	"net/http"
	"strings"
	"sync"
)

// Tracker tracks the long-lived responses of the handlers it wraps. Its zero value is ready.
type Tracker struct {
	mu    sync.Mutex
	ended bool
	// refusing: the server stepped aside, and answers nothing until Resume
	refusing bool
	open     map[*writer]struct{}
	// idle is closed while no stream is open; nil means none is (made when the first one opens)
	idle chan struct{}
}

// Wrap gives each request a context of its own, which End cancels once the response turns out
// to be a stream; an ordinary response keeps its context to the end.
func (s *Tracker) Wrap(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.refuses() {
			w.Header().Set("Retry-After", "2")
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("X-Intelligence-Restarting", "1") // as the proxy says it: not done, so safe to send again
			http.Error(w, "Intelligence is restarting. Try again in a few seconds.", http.StatusServiceUnavailable)
			return
		}
		ctx, cancel := context.WithCancel(r.Context())
		sw := &writer{ResponseWriter: w, tracker: s, cancel: cancel}
		defer func() {
			cancel()
			sw.done()
		}()
		h.ServeHTTP(sw, r.WithContext(ctx))
	})
}

// End cancels every open stream's context, and that of any stream that starts after it. It suits
// http.Server.RegisterOnShutdown.
func (s *Tracker) End() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ended = true
	for w := range s.open {
		w.cancel()
	}
}

// Refuse ends every open stream, waits until ctx ends for their handlers to return, and has every
// request answered 503 until Resume. A stream whose request came just before ends as it opens.
func (s *Tracker) Refuse(ctx context.Context) error {
	s.mu.Lock()
	s.refusing = true
	for w := range s.open {
		w.cancel()
	}
	s.mu.Unlock()
	return s.Wait(ctx)
}

// Resume has requests answered again after Refuse.
func (s *Tracker) Resume() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refusing = false
}

func (s *Tracker) refuses() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.refusing
}

// Wait returns once no stream's handler is running, or with ctx's error when it ends first.
func (s *Tracker) Wait(ctx context.Context) error {
	s.mu.Lock()
	idle := s.idle
	s.mu.Unlock()
	if idle == nil {
		return nil
	}
	select {
	case <-idle:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// add records w as an open stream, or cancels it at once after End.
func (s *Tracker) add(w *writer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ended || s.refusing {
		w.cancel()
	}
	if s.open == nil {
		s.open = map[*writer]struct{}{}
	}
	if len(s.open) == 0 {
		s.idle = make(chan struct{})
	}
	s.open[w] = struct{}{}
}

// remove forgets w, once its handler returned or its hijack failed.
func (s *Tracker) remove(w *writer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.open[w]; !ok {
		return
	}
	delete(s.open, w)
	if len(s.open) == 0 && s.idle != nil {
		close(s.idle)
	}
}

// writer is the ResponseWriter a wrapped handler gets: it notices the response becoming a stream.
type writer struct {
	http.ResponseWriter
	tracker *Tracker
	cancel  context.CancelFunc
	// headerSeen: the status line is decided, so whether this is an event stream is known
	headerSeen bool
	stream     bool
}

// Unwrap lets http.ResponseController reach the server's writer.
func (w *writer) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// WriteHeader marks an event stream before writing the status.
func (w *writer) WriteHeader(code int) {
	w.sawHeader()
	w.ResponseWriter.WriteHeader(code)
}

// Write marks an event stream before the first bytes go out.
func (w *writer) Write(b []byte) (int, error) {
	w.sawHeader()
	return w.ResponseWriter.Write(b)
}

// Flush marks an event stream (flushing sends the header) and flushes.
func (w *writer) Flush() {
	w.sawHeader()
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Hijack marks the connection a stream before hijacking it: srv.Shutdown stops waiting for it
// partway through, so Wait must already know of it. A failed hijack leaves an ordinary response.
func (w *writer) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	already := w.stream
	w.markStream()
	conn, rw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err != nil {
		if !already {
			w.tracker.remove(w)
			w.stream = false
		}
		return nil, nil, err
	}
	return conn, rw, nil
}

func (w *writer) sawHeader() {
	if w.headerSeen {
		return
	}
	w.headerSeen = true
	if strings.HasPrefix(strings.ToLower(w.Header().Get("Content-Type")), "text/event-stream") {
		w.markStream()
	}
}

func (w *writer) markStream() {
	if w.stream {
		return
	}
	w.stream = true
	w.tracker.add(w)
}

// done forgets the stream once its handler returned.
func (w *writer) done() {
	if w.stream {
		w.tracker.remove(w)
	}
}
