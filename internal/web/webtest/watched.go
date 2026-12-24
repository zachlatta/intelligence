package webtest

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// WatchedServer is the server of one browser test, with what it was asked and what it logged kept,
// for the output of a failure: a test that failed on a busy computer need not be run again to know why.
type WatchedServer struct {
	http.Handler
	Logs func() string // what was logged so far

	mu    sync.Mutex
	asked []*askedRequest
	open  map[*askedRequest]struct{} // those with no end yet, however many came since
}

// askedRequest is one request: when, what, and how it ended.
type askedRequest struct{ what, how string }

// The last lines of each that a failure has.
const (
	keptRequests = 80
	keptLogLines = 40
)

// WatchServer is h, watched until the test ends.
func WatchServer(t *testing.T, h http.Handler) *WatchedServer {
	t.Helper()
	return &WatchedServer{Handler: h, Logs: CaptureServerLog(t), open: map[*askedRequest]struct{}{}}
}

func (s *WatchedServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	began, sw := time.Now(), &statusWriter{ResponseWriter: w}
	req := &askedRequest{what: fmt.Sprintf("%s %s %.160s", began.Format("15:04:05.000"), r.Method, r.URL.RequestURI()), how: "no end yet"}
	s.mu.Lock()
	s.asked = append(s.asked, req)
	s.open[req] = struct{}{}
	s.asked = s.asked[max(0, len(s.asked)-keptRequests):]
	s.mu.Unlock()
	how := "cut off"
	defer func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.open, req)
		req.how = fmt.Sprintf("%s after %d ms", how, time.Since(began).Milliseconds())
	}()
	s.Handler.ServeHTTP(sw, r)
	how = fmt.Sprint(cmp.Or(sw.status, http.StatusOK))
}

// Held is the requests that have not ended, but for a test's own (/__test/).
func (s *WatchedServer) Held() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var held []string
	for r := range s.open {
		if !strings.Contains(r.what, " /__test/") {
			held = append(held, r.what)
		}
	}
	slices.Sort(held)
	return strings.Join(held, "\n")
}

// Said is what the server was asked last and how each request ended, and what was logged.
func (s *WatchedServer) Said() string {
	var b strings.Builder
	b.WriteString("SERVER, its last requests:\n")
	s.mu.Lock()
	for _, r := range s.asked {
		fmt.Fprintf(&b, "%s = %s\n", r.what, r.how)
	}
	s.mu.Unlock()
	logged := strings.Split(strings.TrimSpace(s.Logs()), "\n")
	b.WriteString("SERVER LOG, its last lines (tests that ran at the same time log here too):\n")
	b.WriteString(strings.Join(logged[max(0, len(logged)-keptLogLines):], "\n"))
	return b.String()
}

// RunWatched is RunDriver, whose failure also has what the server said.
func (r PlaywrightRunner) RunWatched(ctx context.Context, s *WatchedServer, script string, args ...string) (skipped bool, output string, err error) {
	skipped, output, err = r.RunDriver(ctx, script, args...)
	if err != nil {
		err = fmt.Errorf("%w\n%s", err, s.Said())
	}
	return skipped, output, err
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	w.status = cmp.Or(w.status, code)
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	w.status = cmp.Or(w.status, http.StatusOK)
	return w.ResponseWriter.Write(b)
}

func (w *statusWriter) Flush() {
	w.status = cmp.Or(w.status, http.StatusOK)
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
