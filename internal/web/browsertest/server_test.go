// Package browsertest drives internal/web's pages in headless Chromium (uv and Playwright; the
// drivers are in testdata). It is a package of its own so that a change to a browser test, or to a
// driver, runs these tests again and leaves internal/web's own in Go's test cache.
package browsertest

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/cli"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/web"
	"github.com/zachlatta/intelligence/internal/web/webtest"
	"github.com/zachlatta/intelligence/internal/web/webtest/app"
	"github.com/zachlatta/intelligence/internal/web/webtest/v2rig"
)

// maxBrowsers is how many browser tests run at once: TestBotsNextBrowser and TestChannelsBrowser
// reuse a shared warm Chromium worker pool so parallel subtests mostly wait on timers and DOM
// checks without cold-launching Chromium per subtest.
const maxBrowsers = 10

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "workflow" {
		client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}} //nolint:gosec // tests only
		os.Exit(cli.CLI(context.Background(), os.Args[2:], os.Getenv, os.Stdin, os.Stdout, os.Stderr, client))
	}
	flag.Parse()
	if n, err := strconv.Atoi(flag.Lookup("test.parallel").Value.String()); err == nil && n > maxBrowsers {
		if err := flag.Set("test.parallel", strconv.Itoa(maxBrowsers)); err != nil {
			panic(err)
		}
	}
	webtest.UseBrowserHelp("../testdata")
	code := dbtest.RunWithTemplate(m)
	v2rig.CleanupTemplate()
	closeSharedBotsPool()
	os.Exit(code)
}

type testServer = app.Server

func newServer(t *testing.T, d dbtest.DB, mod ...func(*web.Config)) *testServer {
	t.Helper()
	return app.NewServer(t, d, mod...)
}

func dbServer(t *testing.T) (*testServer, dbtest.DB) {
	t.Helper()
	return app.DBServer(t)
}

// TestOldPageProbesUntilTheNewPageArrives holds a page's answer back once the app has made it, as a
// slow way back does, over both protocols browsers use. The page before must go on probing until the
// new page's first byte, with its probes answered, and the new page must report them
// (testdata/page_probes_browser.py, which makes a load again only when the computer's network changed
// under it). Skipped without uv or Chromium.
func TestOldPageProbesUntilTheNewPageArrives(t *testing.T) {
	t.Parallel()
	const held = 1500 * time.Millisecond
	for _, protocol := range []string{"http/1.1", "h2"} {
		t.Run(protocol, func(t *testing.T) {
			t.Parallel()
			h, d := dbServer(t)
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/usage" {
					h.ServeHTTP(w, r)
					return
				}
				made := httptest.NewRecorder()
				h.ServeHTTP(made, r)
				time.Sleep(held)
				for k, v := range made.Header() {
					w.Header()[k] = v
				}
				w.WriteHeader(made.Code)
				_, _ = w.Write(made.Body.Bytes())
			}))
			if protocol == "h2" {
				srv.EnableHTTP2 = true
				srv.StartTLS()
			} else {
				srv.Start()
			}
			defer srv.Close()
			skipped, out, err := webtest.PlaywrightRunner{Require: webtest.BrowserRequired(os.Getenv(webtest.BrowserEnv))}.Run(t.Context(),
				filepath.Join("testdata", "page_probes_browser.py"), srv.URL, h.Cookie.Name, h.Cookie.Value)
			if skipped {
				t.Skip(out)
			}
			if err != nil {
				t.Fatal(err)
			}
			t.Log(out)
			lines := strings.Split(strings.TrimSpace(out), "\n")
			var report struct {
				ResponseID string `json:"responseId"`
			}
			if err := json.Unmarshal([]byte(lines[len(lines)-1]), &report); err != nil || report.ResponseID == "" {
				t.Fatalf("the load reported no response id (%v)", err)
			}
			var got string
			var wait, last float64
			var sent, answered, seen int
			var known bool
			// by its id: a load made before it, and void, may have been reported too
			if err := d.Owner.QueryRow(t.Context(), `SELECT coalesce(protocol, ''), ttfb_ms, stream_bytes IS NOT NULL AND device LIKE 'Chrome on %',
					(SELECT count(*) FROM jsonb_array_elements(probes)),
					(SELECT count(*) FROM jsonb_array_elements(probes) p WHERE (p->>'backMs')::float8 <= ttfb_ms + 100),
					(SELECT count(*) FROM jsonb_array_elements(probes) p WHERE (p->>'serverAtMs')::float8 > 0),
					coalesce((SELECT max((p->>'sentMs')::float8) FROM jsonb_array_elements(probes) p), 0)
				FROM page_loads WHERE route = '/usage' AND response_id = $1`, report.ResponseID).Scan(&got, &wait, &known, &sent, &answered, &seen, &last); err != nil {
				t.Fatal(err)
			}
			summary := fmt.Sprintf("%s: first byte after %.0f ms; %d probes sent, %d seen by the server, %d answered, the last sent %.0f ms before the first byte",
				got, wait, sent, seen, answered, wait-last)
			t.Log(summary)
			// 200 ms apart for 1.5 s is 8; a busy computer may leave out some
			if got != protocol || !known || wait < float64(held.Milliseconds()) || sent < 4 || answered < sent-1 || seen < sent-1 || wait-last > 750 {
				t.Errorf("the load does not say what the wait was (streams and device known: %v): %s", known, summary)
			}
		})
	}
}
