package web

import (
	"context"
	"net/http"
	"os"

	"github.com/zachlatta/intelligence/internal/timing"
)

// TestApp is the app without its background workers, for tests: this package's, and those of
// internal/web/browsertest, which cannot reach inside the app. A test runs the worker it needs.
type TestApp struct {
	http.Handler
	app *app
}

// StrictPagesEnv, set, gives every test's app the strict page policy that PDW's review app brings
// (strictPolicy), so that the browser tests, which fail on anything a policy stops, show that no page needs
// what it forbids.
const StrictPagesEnv = "INTELLIGENCE_TEST_STRICT_PAGES"

// NewTestApp is New for a test, starting no background worker.
func NewTestApp(cfg Config) *TestApp {
	if cfg.Timing == nil {
		// Avoid allocating a 10,000-slot (~800 KiB) request-timing channel and background
		// flush/prune loop on every test server that does not inspect http_requests.
		cfg.Timing = timing.New(cfg.DB, 64)
	}
	if cfg.PDWReviewOrigin == "" && os.Getenv(StrictPagesEnv) != "" {
		cfg.PDWReviewOrigin = "https://pdw.example.com"
	}
	h, a := newHandlerApp(cfg, false)
	return &TestApp{Handler: h, app: a}
}

// RunChanges listens for the database's changes until the app's context ends.
func (t *TestApp) RunChanges() { t.app.changes.Run(t.app.cfg.Context) }

// PassBots makes one pass of the engine that runs bots' turns and routines.
func (t *TestApp) PassBots(ctx context.Context) error { return t.app.botEngine.Pass(ctx) }
