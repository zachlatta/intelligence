package web

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/email"
	"github.com/zachlatta/intelligence/internal/secretbox"
	"github.com/zachlatta/intelligence/internal/timing"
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

	changesOnce sync.Once
	grimmOnce   sync.Once
	mailOnce    sync.Once
}

// fixture is one test database's account, shared by every server instance on it: "someone",
// signed in, with a key for each host a test streams as.
type fixture struct {
	store  *accounts.Store
	acct   accounts.Account
	cookie *http.Cookie

	mu   sync.Mutex
	keys map[string]string
}

var fixtures sync.Map // database name -> *fixture

const testPassword = "a test password"

// testPasswordHash caches one real argon2id hash of testPassword so parallel tests do not
// each allocate 19 MiB (plus race-detector shadow memory) just to create the default "someone"
// fixture account. createFixtureAccount mirrors accounts.Store.Create's insert with that hash.
var (
	testPasswordHashOnce sync.Once
	testPasswordHash     string
	testPasswordHashErr  error
)

func fixtureFor(t *testing.T, d dbtest.DB) *fixture {
	t.Helper()
	if f, ok := fixtures.Load(d.Name); ok {
		return f.(*fixture)
	}
	roles := db.NewAccountRoles(d.Owner, d.Readonly)
	t.Cleanup(roles.Close)
	f := &fixture{store: accounts.New(d.Owner, roles), keys: map[string]string{}}
	ctx := context.Background()
	var created accounts.Account
	createdInOnce := false
	testPasswordHashOnce.Do(func() {
		created, testPasswordHashErr = f.store.Create(ctx, "someone", testPassword)
		if testPasswordHashErr != nil {
			return
		}
		createdInOnce = true
		testPasswordHashErr = d.Owner.QueryRow(ctx, "SELECT password_hash FROM accounts WHERE id = $1", created.ID).Scan(&testPasswordHash)
	})
	if testPasswordHashErr != nil {
		t.Fatal(testPasswordHashErr)
	}
	if createdInOnce {
		f.acct = created
	} else {
		f.acct = createFixtureAccount(t, d.Owner, roles, "someone", testPasswordHash)
	}
	f.cookie = sessionFor(t, f.store, f.acct)
	fixtures.Store(d.Name, f)
	t.Cleanup(func() { fixtures.Delete(d.Name) })
	return f
}

func createFixtureAccount(t *testing.T, p *pgxpool.Pool, roles *db.AccountRoles, username, hash string) accounts.Account {
	t.Helper()
	ctx := context.Background()
	a := accounts.Account{Username: username}
	err := pgx.BeginFunc(ctx, p, func(tx pgx.Tx) error {
		var err error
		if err := tx.QueryRow(ctx, "SELECT nextval(pg_get_serial_sequence('accounts', 'id'))").Scan(&a.ID); err != nil {
			return err
		}
		if a.Role, err = roles.RoleName(a.ID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO accounts (id, username, password_hash, role_name, created_at, password_changed_at)
			VALUES ($1, $2, $3, $4, now(), now())`, a.ID, a.Username, hash, a.Role); err != nil {
			return err
		}
		return roles.Ensure(ctx, tx, a.Role)
	})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func sessionFor(t *testing.T, s *accounts.Store, a accounts.Account) *http.Cookie {
	t.Helper()
	tok, _, err := s.StartSession(context.Background(), a, accounts.SessionMetadata{CreatedFromPath: "/login"})
	if err != nil {
		t.Fatal(err)
	}
	return &http.Cookie{Name: sessionCookie, Value: tok}
}

// joinHost adds host to account a through the enrollment flow, and returns its key.
func joinHost(t *testing.T, s *accounts.Store, a accounts.Account, host string) string {
	t.Helper()
	ctx := context.Background()
	e, err := s.Enroll(ctx, host)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Claim(ctx, a, e.Code); err != nil {
		t.Fatal(err)
	}
	key, _, err := s.Collect(ctx, e.ID, e.Secret)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// keyFor is host's key in the fixture's account, joining it the first time.
func (f *fixture) keyFor(t *testing.T, host string) string {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if k, ok := f.keys[host]; ok {
		return k
	}
	f.keys[host] = joinHost(t, f.store, f.acct, host)
	return f.keys[host]
}

// newServer is a server instance on d's database through p, at version v, with d's account.
// Background workers are disabled by default; helpers that need LISTEN/NOTIFY, Grimm, or mail
// start only those loops on demand, or callers can use newServerWithWorkers.
func newServer(t *testing.T, d dbtest.DB, p *pgxpool.Pool, v string, mod ...func(*Config)) *testServer {
	t.Helper()
	cfg := Config{Context: t.Context(), Version: v, DB: p, Readonly: d.Readonly}
	for _, m := range mod {
		m(&cfg)
	}
	if cfg.Timing == nil {
		// Avoid allocating a 10,000-slot (~800 KiB) request-timing channel and background
		// flush/prune loop on every test server that does not inspect http_requests.
		cfg.Timing = timing.New(p, 64)
	}
	h, a := newHandlerApp(cfg, false)
	return &testServer{Handler: h, srv: a, d: d, fixture: fixtureFor(t, d)}
}

func newServerWithWorkers(t *testing.T, d dbtest.DB, p *pgxpool.Pool, v string, mod ...func(*Config)) *testServer {
	t.Helper()
	cfg := Config{Context: t.Context(), Version: v, DB: p, Readonly: d.Readonly}
	for _, m := range mod {
		m(&cfg)
	}
	if cfg.Timing == nil {
		cfg.Timing = timing.New(p, 64)
	}
	return &testServer{Handler: New(cfg), d: d, fixture: fixtureFor(t, d)}
}

func ensureChanges(h http.Handler) {
	if ts, ok := h.(*testServer); ok && ts.srv != nil {
		ts.changesOnce.Do(func() {
			go ts.srv.changes.Run(ts.srv.cfg.Context)
		})
	}
}

func ensureGrimm(h http.Handler) {
	ensureChanges(h)
	if ts, ok := h.(*testServer); ok && ts.srv != nil {
		ts.grimmOnce.Do(func() {
			go ts.srv.grimm.Run(ts.srv.cfg.Context, ts.srv.changes)
		})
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

// extraAccount creates an additional account in d reusing the cached testPasswordHash so tests
// do not re-run argon2id (19 MiB x 2 passes) per test.
func extraAccount(t *testing.T, d dbtest.DB, username string) accounts.Account {
	t.Helper()
	// Ensure testPasswordHash is initialized via fixtureFor.
	_ = fixtureFor(t, d)
	roles := db.NewAccountRoles(d.Owner, d.Readonly)
	t.Cleanup(roles.Close)
	return createFixtureAccount(t, d.Owner, roles, username, testPasswordHash)
}

func extraAccountFor(t *testing.T, h http.Handler, username string) accounts.Account {
	t.Helper()
	return extraAccount(t, h.(*testServer).d, username)
}

// anon is h with no one signed in.
func anon(h http.Handler) http.Handler {
	if ts, ok := h.(*testServer); ok {
		return ts.Handler
	}
	return h
}

// signedIn adds the fixture's session cookie to req when h is a test server and req has none.
func signedIn(h http.Handler, req *http.Request) {
	if ts, ok := h.(*testServer); ok && req.Header.Get("Cookie") == "" {
		req.AddCookie(ts.cookie)
	}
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

func keyOf(t *testing.T, h http.Handler, host string) string {
	t.Helper()
	ts, ok := h.(*testServer)
	if !ok {
		t.Fatal("not a test server")
	}
	return ts.keyFor(t, host)
}
