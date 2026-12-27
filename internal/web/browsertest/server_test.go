// Package browsertest drives internal/web's pages in headless Chromium (uv and Playwright; the
// drivers are in testdata). It is a package of its own so that a change to a browser test, or to a
// driver, runs these tests again and leaves internal/web's own in Go's test cache.
package browsertest

import (
	"flag"
	"os"
	"strconv"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/web"
	"github.com/zachlatta/intelligence/internal/web/webtest"
)

// maxBrowsers is how many browser tests run at once: TestBotsNextBrowser and TestChannelsBrowser
// reuse a shared warm Chromium worker pool so parallel subtests mostly wait on timers and DOM
// checks without cold-launching Chromium per subtest.
const maxBrowsers = 10

func TestMain(m *testing.M) {
	flag.Parse()
	if n, err := strconv.Atoi(flag.Lookup("test.parallel").Value.String()); err == nil && n > maxBrowsers {
		if err := flag.Set("test.parallel", strconv.Itoa(maxBrowsers)); err != nil {
			panic(err)
		}
	}
	webtest.UseBrowserHelp("../testdata")
	code := dbtest.RunWithTemplate(m)
	closeSharedBotsPool()
	os.Exit(code)
}

// testServer is the app on a test database, its account signed in. No background worker runs.
type testServer struct {
	*webtest.Server
	app *web.TestApp
}

func newServer(t *testing.T, d dbtest.DB, mod ...func(*web.Config)) *testServer {
	t.Helper()
	cfg := web.Config{Context: t.Context(), Version: "v", DB: d.Owner, Readonly: d.Readonly}
	for _, m := range mod {
		m(&cfg)
	}
	app := web.NewTestApp(cfg)
	return &testServer{app: app, Server: &webtest.Server{Handler: app, DB: d, Fixture: webtest.FixtureFor(t, d), Changes: app.RunChanges}}
}

// dbServer is a newServer on a new database.
func dbServer(t *testing.T) (*testServer, dbtest.DB) {
	t.Helper()
	d := dbtest.New(t)
	return newServer(t, d), d
}
