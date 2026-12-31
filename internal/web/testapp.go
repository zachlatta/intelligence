package web

import (
	"context"
	"net/http"
	"os"
	"time"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/devbox"
	"github.com/zachlatta/intelligence/internal/email"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/runcreds"
	"github.com/zachlatta/intelligence/internal/schedule"
	"github.com/zachlatta/intelligence/internal/scheduler"
	"github.com/zachlatta/intelligence/internal/subbroker"
	"github.com/zachlatta/intelligence/internal/timing"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// TestApp is the app without its background workers, for tests: this package's, and those of
// subpackages (browsertest, webtest/app, domain web test packages), which cannot reach inside
// unexported app fields. A test runs only the worker or engine pass it needs.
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

func (t *TestApp) Workflows() *workflow.Engine        { return t.app.wf }
func (t *TestApp) Bots() *bot.Store                   { return t.app.bots }
func (t *TestApp) BotEngine() *bot.Engine             { return t.app.botEngine }
func (t *TestApp) Schedules() *schedule.Service       { return t.app.schedules }
func (t *TestApp) RunCreds() *runcreds.Store          { return t.app.runCreds }
func (t *TestApp) Accounts() *accounts.Store          { return t.app.store }
func (t *TestApp) Registry() *fleet.Registry          { return t.app.reg }
func (t *TestApp) Broker() *subbroker.Broker          { return t.app.broker }
func (t *TestApp) Mail() *email.Service               { return t.app.mail }
func (t *TestApp) DevboxDetector() *devbox.Detector   { return t.app.devboxDet }
func (t *TestApp) Scheduler() *scheduler.Scheduler    { return t.app.sched }
func (t *TestApp) SetSecretRequests(s SecretRequests) { t.app.cfg.SecretRequests = s }
func (t *TestApp) Now() time.Time                     { return t.app.now() }
func (t *TestApp) BotTurnKey(turn string) string      { return botTurnKey(t.app.embedSignKey, turn) }
