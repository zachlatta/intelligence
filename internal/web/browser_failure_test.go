package web

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// watchedServer is the server of one browser test, with what it was asked and what it logged kept,
// for the output of a failure: a test that failed on a busy computer need not be run again to know why.
type watchedServer struct {
	http.Handler
	logs func() string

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

func watchServer(t *testing.T, h http.Handler) *watchedServer {
	t.Helper()
	return &watchedServer{Handler: h, logs: captureServerLog(t), open: map[*askedRequest]struct{}{}}
}

func (s *watchedServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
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

// held is the requests that have not ended, but for a test's own (/__test/).
func (s *watchedServer) held() string {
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

// said is what the server was asked last and how each request ended, and what was logged.
func (s *watchedServer) said() string {
	var b strings.Builder
	b.WriteString("SERVER, its last requests:\n")
	s.mu.Lock()
	for _, r := range s.asked {
		fmt.Fprintf(&b, "%s = %s\n", r.what, r.how)
	}
	s.mu.Unlock()
	logged := strings.Split(strings.TrimSpace(s.logs()), "\n")
	b.WriteString("SERVER LOG, its last lines (tests that ran at the same time log here too):\n")
	b.WriteString(strings.Join(logged[max(0, len(logged)-keptLogLines):], "\n"))
	return b.String()
}

// runWatched is runDriver, whose failure also has what the server said.
func (r uvPlaywrightRunner) runWatched(ctx context.Context, s *watchedServer, script string, args ...string) (skipped bool, output string, err error) {
	skipped, output, err = r.runDriver(ctx, script, args...)
	if err != nil {
		err = fmt.Errorf("%w\n%s", err, s.said())
	}
	return skipped, output, err
}

func TestAFailedBrowserTestSaysWhatItsServerDid(t *testing.T) {
	t.Parallel()
	slow, answer := make(chan struct{}), make(chan struct{})
	var logged bytes.Buffer // its own: what other tests log at the same time would push its line out
	feed := log.New(&logged, "", 0)
	s := watchServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/gone" {
			panic(http.ErrAbortHandler)
		}
		if r.URL.Path == "/slow" {
			close(slow)
			<-answer
		}
		feed.Print("the example feed is late")
		http.Error(w, "no", http.StatusTeapot)
	}))
	s.logs = logged.String
	srv := httptest.NewServer(s)
	defer srv.Close()
	for _, path := range []string{"/asked?n=1", "/gone"} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+path, http.NoBody)
		if err != nil {
			t.Fatal(err)
		}
		if resp, err := http.DefaultClient.Do(req); err == nil {
			_ = resp.Body.Close()
		}
	}
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/slow", http.NoBody)
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		s.ServeHTTP(httptest.NewRecorder(), req)
	}()
	<-slow
	if held := s.held(); !strings.HasSuffix(held, " GET /slow") || strings.Contains(held, "\n") {
		t.Errorf("held while one waits: %q", held)
	}
	close(answer)
	<-ended
	srv.Close() // all have ended
	if held := s.held(); held != "" {
		t.Errorf("held after the end: %q", held)
	}
	runner := uvPlaywrightRunner{uvBin: filepath.Join(t.TempDir(), "no-such-uv"), require: true}
	_, _, err := runner.runWatched(t.Context(), s, "driver.py")
	for _, want := range []string{"uv not available", "GET /asked?n=1 = 418 after", "GET /gone = cut off after", "the example feed is late"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("the failure lacks %q: %v", want, err)
		}
	}
}
