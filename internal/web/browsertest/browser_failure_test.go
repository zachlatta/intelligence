package browsertest

import (
	"bytes"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/web/webtest"
)

func TestBrowserNetworkChanged(t *testing.T) {
	t.Parallel()
	runner := webtest.PlaywrightRunner{Require: webtest.BrowserRequired(os.Getenv(webtest.BrowserEnv))}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("<p>loaded</p>"))
	}))
	defer srv.Close()
	skipped, out, err := runner.Run(t.Context(), filepath.Join("testdata", "network_changed_browser.py"), srv.URL+"/example")
	if err != nil {
		t.Fatal(err)
	}
	if skipped {
		t.Skip(out)
	}
	t.Log(out)
}

func TestAFailedBrowserTestSaysWhatItsServerDid(t *testing.T) {
	t.Parallel()
	slow, answer := make(chan struct{}), make(chan struct{})
	var logged bytes.Buffer // its own: what other tests log at the same time would push its line out
	feed := log.New(&logged, "", 0)
	s := webtest.WatchServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	s.Logs = logged.String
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
	if held := s.Held(); !strings.HasSuffix(held, " GET /slow") || strings.Contains(held, "\n") {
		t.Errorf("held while one waits: %q", held)
	}
	close(answer)
	<-ended
	srv.Close() // all have ended
	if held := s.Held(); held != "" {
		t.Errorf("held after the end: %q", held)
	}
	runner := webtest.PlaywrightRunner{UVBin: filepath.Join(t.TempDir(), "no-such-uv"), Require: true}
	_, _, err := runner.RunWatched(t.Context(), s, "driver.py")
	for _, want := range []string{"uv not available", "GET /asked?n=1 = 418 after", "GET /gone = cut off after", "the example feed is late"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("the failure lacks %q: %v", want, err)
		}
	}
}
