package web

import (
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
	asked []string
}

// The last lines of each that a failure has.
const (
	keptRequests = 80
	keptLogLines = 40
)

func watchServer(t *testing.T, h http.Handler) *watchedServer {
	t.Helper()
	return &watchedServer{Handler: h, logs: captureServerLog(t)}
}

func (s *watchedServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	began, sw := time.Now(), &statusWriter{ResponseWriter: w}
	done := false
	defer func() {
		how := fmt.Sprint(sw.status)
		if !done {
			how = "cut off"
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		s.asked = append(s.asked, fmt.Sprintf("%s %s %.160s = %s after %d ms", began.Format("15:04:05.000"), r.Method, r.URL.RequestURI(), how, time.Since(began).Milliseconds()))
		s.asked = s.asked[max(0, len(s.asked)-keptRequests):]
	}()
	s.Handler.ServeHTTP(sw, r)
	done = true
}

// said is what the server was asked last, by when that began, and what was logged.
func (s *watchedServer) said() string {
	s.mu.Lock()
	asked := slices.Sorted(slices.Values(s.asked))
	s.mu.Unlock()
	logged := strings.Split(strings.TrimSpace(s.logs()), "\n")
	logged = logged[max(0, len(logged)-keptLogLines):]
	return "SERVER, its last requests that ended:\n" + strings.Join(asked, "\n") +
		"\nSERVER LOG, its last lines (tests that ran at the same time log here too):\n" + strings.Join(logged, "\n")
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
	s := watchServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/gone" {
			panic(http.ErrAbortHandler)
		}
		log.Print("the example feed is late")
		http.Error(w, "no", http.StatusTeapot)
	}))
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
	srv.Close() // both have ended
	runner := uvPlaywrightRunner{uvBin: filepath.Join(t.TempDir(), "no-such-uv"), require: true}
	_, _, err := runner.runWatched(t.Context(), s, "driver.py")
	for _, want := range []string{"uv not available", "GET /asked?n=1 = 418 after", "GET /gone = cut off after", "the example feed is late"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("the failure lacks %q: %v", want, err)
		}
	}
}
