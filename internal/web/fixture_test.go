package web

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/email"
	"github.com/zachlatta/intelligence/internal/secretbox"
	"github.com/zachlatta/intelligence/internal/web/webtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// testServer is a server on a test database, with that database's account signed in: get and
// call send its session cookie, and openStream streams with each host's key. anon(h) is the same
// server with no one signed in.
type testServer struct {
	local *app
	srv   *app
	http.Handler
	d dbtest.DB
	*fixture

	shared   *webtest.Server
	mailOnce sync.Once
}

// newTestServer is h, the handler of srv (nil when the test drives local instead), with f's account
// signed in.
func newTestServer(h http.Handler, srv *app, d dbtest.DB, f *fixture) *testServer {
	shared := &webtest.Server{Handler: h, DB: d, Fixture: f.shared}
	if srv != nil {
		shared.Changes = func() { srv.changes.Run(srv.cfg.Context) }
	}
	return &testServer{Handler: h, srv: srv, d: d, fixture: f, shared: shared}
}

// TestServer is s as webtest's helpers take it.
func (s *testServer) TestServer() *webtest.Server { return s.shared }

// fixture is a webtest.Fixture by the names this package's tests use.
type fixture struct {
	shared *webtest.Fixture
	store  *accounts.Store
	acct   accounts.Account
	cookie *http.Cookie
}

func fixtureFor(t *testing.T, d dbtest.DB) *fixture {
	t.Helper()
	return fixtureOf(webtest.FixtureFor(t, d))
}

func fixtureOf(f *webtest.Fixture) *fixture {
	return &fixture{shared: f, store: f.Store, acct: f.Account, cookie: f.Cookie}
}

// keyFor is host's key in the fixture's account, joining it the first time.
func (f *fixture) keyFor(t *testing.T, host string) string {
	t.Helper()
	return f.shared.HostKey(t, host)
}

// newServer is a server instance on d's database through p, at version v, with d's account.
// Background workers are disabled by default; helpers that need LISTEN/NOTIFY or mail
// start only those loops on demand, or callers can use newServerWithWorkers.
func newServer(t *testing.T, d dbtest.DB, p *pgxpool.Pool, v string, mod ...func(*Config)) *testServer {
	t.Helper()
	cfg := Config{Context: t.Context(), Version: v, DB: p, Readonly: d.Readonly}
	for _, m := range mod {
		m(&cfg)
	}
	a := NewTestApp(cfg)
	return newTestServer(a.Handler, a.app, d, fixtureFor(t, d))
}

func ensureChanges(h http.Handler) {
	if ts, ok := h.(*testServer); ok {
		ts.shared.StartChanges()
	}
}

func ensureMail(h http.Handler) {
	if ts, ok := h.(*testServer); ok && ts.srv != nil && ts.srv.mail != nil {
		ts.mailOnce.Do(func() {
			interval := ts.srv.cfg.EmailInterval
			if interval == 0 {
				interval = email.Interval
			}
			go ts.srv.mail.Run(ts.srv.cfg.Context, interval)
		})
	}
}

func extraAccountFor(t *testing.T, h http.Handler, username string) accounts.Account {
	t.Helper()
	return extraAccount(t, h.(*testServer).d, username)
}

func dbServerWithPublicURL(t *testing.T, publicURL string, opts ...func(*Config)) (http.Handler, dbtest.DB) {
	t.Helper()
	d := dbtest.New(t)
	return newServer(t, d, d.Owner, "test", func(cfg *Config) {
		cfg.PublicURL = publicURL
		for _, opt := range opts {
			opt(cfg)
		}
	}), d
}

func TestFixtureForReusesPasswordHash(t *testing.T) {
	t.Parallel()
	d1, d2 := dbtest.New(t), dbtest.New(t)
	f1, f2 := fixtureFor(t, d1), fixtureFor(t, d2)

	var h1, h2 string
	if err := d1.Owner.QueryRow(t.Context(), "SELECT password_hash FROM accounts WHERE id = $1", f1.acct.ID).Scan(&h1); err != nil {
		t.Fatal(err)
	}
	if err := d2.Owner.QueryRow(t.Context(), "SELECT password_hash FROM accounts WHERE id = $1", f2.acct.ID).Scan(&h2); err != nil {
		t.Fatal(err)
	}
	if h1 == "" || h1 != h2 {
		t.Fatalf("fixtureFor computed distinct password hashes (%q vs %q); want one shared argon2id hash", h1, h2)
	}
	if _, err := f2.store.Authenticate(t.Context(), "someone", testPassword); err != nil {
		t.Fatalf("reused fixture hash failed Authenticate: %v", err)
	}
}

func TestNewStartsAndStopsBackgroundWorkers(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	box, err := secretbox.New(base64.StdEncoding.EncodeToString(make([]byte, 32)))
	if err != nil {
		t.Fatal(err)
	}
	pdw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer pdw.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	h := New(Config{
		Context:           ctx,
		Version:           "test",
		DB:                d.Owner,
		Readonly:          d.Readonly,
		SecretBox:         box,
		PDWURL:            pdw.URL,
		PDWKey:            "k",
		PDWAccount:        "someone",
		VoiceMemoInterval: time.Hour,
	})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("healthz = %d %s", rec.Code, rec.Body)
	}
	// Brief yield so background Run goroutines enter their loops before cancellation.
	time.Sleep(25 * time.Millisecond)
	cancel()
}

func TestWorkflowReconcilersHandleCanceledContext(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	e := workflow.NewEngine(d.Owner, nil)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := e.ReconcileModelWaits(ctx); err == nil {
		t.Error("ReconcileModelWaits with canceled ctx: want error")
	}
	if err := e.RecoverInterruptions(ctx); err == nil {
		t.Error("RecoverInterruptions with canceled ctx: want error")
	}
	if err := e.StartQueued(ctx); err == nil {
		t.Error("StartQueued with canceled ctx: want error")
	}
	if err := e.RetryStarts(ctx); err == nil {
		t.Error("RetryStarts with canceled ctx: want error")
	}
	if err := e.ReconcileStalls(ctx); err == nil {
		t.Error("ReconcileStalls with canceled ctx: want error")
	}

	// Closed pool exercises RunQueue/RunModelQuotaWatcher/RunStartRetries/RunStallWatchdog/RunInterruptionRecovery
	// non-canceled error logging on startup before context cancellation.
	closed := dbtest.Pool(t, d)
	closed.Close()
	eClosed := workflow.NewEngine(closed, nil)
	rctx, rcancel := context.WithTimeout(t.Context(), 15*time.Millisecond)
	defer rcancel()
	var wg sync.WaitGroup
	for _, fn := range []func(context.Context){
		func(c context.Context) { eClosed.RunQueue(c, 5*time.Millisecond) },
		eClosed.RunStartRetries,
		eClosed.RunStallWatchdog,
		eClosed.RunInterruptionRecovery,
		eClosed.RunModelQuotaWatcher,
	} {
		wg.Go(func() { fn(rctx) })
	}
	wg.Wait()
}
