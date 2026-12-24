// Package webtest is what internal/web's tests share with those of internal/web/browsertest: a test
// database's account, signed in, a host's end of the stream, throwaway data and the Playwright
// runner. It does not import internal/web, whose own tests use it.
package webtest

import (
	"context"
	"net/http"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

// Password is the fixture account's.
const Password = "a test password"

// SessionCookie is the name of internal/web's session cookie.
const SessionCookie = "intelligence_session"

// Fixture is one test database's account, shared by every server instance on it: "someone",
// signed in, with a key for each host a test streams as.
type Fixture struct {
	Store   *accounts.Store
	Account accounts.Account
	Cookie  *http.Cookie

	mu   sync.Mutex
	keys map[string]string
}

// NewFixture signs a in: a server's account other than FixtureFor's.
func NewFixture(t *testing.T, s *accounts.Store, a accounts.Account) *Fixture {
	t.Helper()
	return &Fixture{Store: s, Account: a, Cookie: SessionFor(t, s, a), keys: map[string]string{}}
}

var fixtures sync.Map // database name -> *Fixture

// Server is a server on a test database, with that database's account signed in: Call sends its
// session cookie, and OpenStream streams with each host's key. Anon(h) is the same server with no
// one signed in.
type Server struct {
	http.Handler
	DB dbtest.DB
	*Fixture
	// Changes runs the app's LISTEN loop until the test ends. Serve starts it, once: most tests
	// need none.
	Changes func()

	changesOnce sync.Once
}

// TestServer is a handler that has a Server: a *Server, or internal/web's own test server.
type TestServer interface{ TestServer() *Server }

func (s *Server) TestServer() *Server { return s }

// StartChanges is safe to repeat: one LISTEN loop serves every stream of the app.
func (s *Server) StartChanges() {
	s.changesOnce.Do(func() {
		if s.Changes != nil {
			go s.Changes()
		}
	})
}

func serverOf(t *testing.T, h http.Handler) *Server {
	t.Helper()
	s, ok := h.(TestServer)
	if !ok {
		t.Fatal("not a test server")
	}
	return s.TestServer()
}

// Anon is h with no one signed in.
func Anon(h http.Handler) http.Handler {
	if s, ok := h.(TestServer); ok {
		return s.TestServer().Handler
	}
	return h
}

// SignIn adds the fixture's session cookie to req when h is a test server and req has none.
func SignIn(h http.Handler, req *http.Request) {
	if s, ok := h.(TestServer); ok && req.Header.Get("Cookie") == "" {
		req.AddCookie(s.TestServer().Cookie)
	}
}

func KeyOf(t *testing.T, h http.Handler, host string) string {
	t.Helper()
	return serverOf(t, h).HostKey(t, host)
}

// passwordHash caches one real argon2id hash of Password so parallel tests do not
// each allocate 19 MiB (plus race-detector shadow memory) just to create the default "someone"
// fixture account. createAccount mirrors accounts.Store.Create's insert with that hash.
var (
	passwordHashOnce sync.Once
	passwordHash     string
	passwordHashErr  error
)

// FixtureFor is d's fixture, made the first time.
func FixtureFor(t *testing.T, d dbtest.DB) *Fixture {
	t.Helper()
	if f, ok := fixtures.Load(d.Name); ok {
		return f.(*Fixture)
	}
	roles := db.NewAccountRoles(d.Owner, d.Readonly)
	t.Cleanup(roles.Close)
	store := accounts.New(d.Owner, roles)
	ctx := context.Background()
	var account accounts.Account
	createdInOnce := false
	passwordHashOnce.Do(func() {
		account, passwordHashErr = store.Create(ctx, "someone", Password)
		if passwordHashErr != nil {
			return
		}
		createdInOnce = true
		passwordHashErr = d.Owner.QueryRow(ctx, "SELECT password_hash FROM accounts WHERE id = $1", account.ID).Scan(&passwordHash)
	})
	if passwordHashErr != nil {
		t.Fatal(passwordHashErr)
	}
	if !createdInOnce {
		account = createAccount(t, d.Owner, roles, "someone", passwordHash)
	}
	f := NewFixture(t, store, account)
	fixtures.Store(d.Name, f)
	t.Cleanup(func() { fixtures.Delete(d.Name) })
	return f
}

func createAccount(t *testing.T, p *pgxpool.Pool, roles *db.AccountRoles, username, hash string) accounts.Account {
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

// ExtraAccount creates an additional account in d reusing the cached password hash so tests
// do not re-run argon2id (19 MiB x 2 passes) per test.
func ExtraAccount(t *testing.T, d dbtest.DB, username string) accounts.Account {
	t.Helper()
	FixtureFor(t, d) // makes the hash
	roles := db.NewAccountRoles(d.Owner, d.Readonly)
	t.Cleanup(roles.Close)
	return createAccount(t, d.Owner, roles, username, passwordHash)
}

// SessionFor signs a in and returns its session cookie.
func SessionFor(t *testing.T, s *accounts.Store, a accounts.Account) *http.Cookie {
	t.Helper()
	tok, _, err := s.StartSession(context.Background(), a, accounts.SessionMetadata{CreatedFromPath: "/login"})
	if err != nil {
		t.Fatal(err)
	}
	return &http.Cookie{Name: SessionCookie, Value: tok}
}

// JoinHost adds host to account a through the enrollment flow, and returns its key.
func JoinHost(t *testing.T, s *accounts.Store, a accounts.Account, host string) string {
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

// HostKey is host's key in the fixture's account, joining it the first time.
func (f *Fixture) HostKey(t *testing.T, host string) string {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if k, ok := f.keys[host]; ok {
		return k
	}
	f.keys[host] = JoinHost(t, f.Store, f.Account, host)
	return f.keys[host]
}
