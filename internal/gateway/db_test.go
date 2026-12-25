package gateway

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/secretbox"
	"github.com/zachlatta/intelligence/internal/subbroker"
)

func TestMain(m *testing.M) {
	os.Exit(dbtest.RunWithTemplate(m))
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func newBox(t *testing.T) *secretbox.Box {
	t.Helper()
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	b, err := secretbox.New(base64.StdEncoding.EncodeToString(key))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// dbFixture is one account (1) with a broker that can enroll logins, as the server does.
type dbFixture struct {
	d      dbtest.DB
	box    *secretbox.Box
	broker *subbroker.Broker
	clk    *clock
	acct   int64 // whose logins enrollClaude and enrollCodex enroll
}

func newDBFixture(t *testing.T) dbFixture {
	t.Helper()
	d := dbtest.New(t)
	if _, err := d.Owner.Exec(context.Background(),
		`INSERT INTO accounts (id, username, password_hash, role_name) VALUES (1, 'ann', 'x', 'role_1')`); err != nil {
		t.Fatal(err)
	}
	f := dbFixture{d: d, box: newBox(t), clk: &clock{t: time.Now().UTC().Truncate(time.Second)}, acct: 1}
	f.broker = &subbroker.Broker{DB: d.Owner, Box: f.box, Now: f.clk.now, Logf: t.Logf,
		Endpoints: subbroker.Endpoints{ClaudeTokenURL: "http://127.0.0.1:1/never", ClaudeClientID: "c",
			CodexTokenURL: "http://127.0.0.1:1/never", CodexClientID: "c"}}
	return f
}

// enrollClaude seals a Claude login whose access token is access, ending at exp.
func (f dbFixture) enrollClaude(t *testing.T, login, access string, exp time.Time) subbroker.Login {
	t.Helper()
	file := `{"claudeAiOauth":{"accessToken":"` + access + `","refreshToken":"refresh-x","expiresAt":` +
		strconv.FormatInt(exp.UnixMilli(), 10) + `,"scopes":["user:inference"],"subscriptionType":"max"}}`
	l, err := f.broker.Enroll(context.Background(), f.acct, "enrolling-host", subbroker.Claude, login, []byte(file))
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// enrollCodex seals a Codex (ChatGPT) login whose access token, an unsigned JWT made at run time,
// ends at exp, for the ChatGPT account chatgptAccount. It returns the login and its access token.
func (f dbFixture) enrollCodex(t *testing.T, login, chatgptAccount string, exp time.Time) (subbroker.Login, string) {
	t.Helper()
	enc := base64.RawURLEncoding.EncodeToString
	nonce := make([]byte, 12)
	_, _ = rand.Read(nonce)
	access := enc([]byte(`{"alg":"none"}`)) + "." + enc([]byte(`{"exp":`+strconv.FormatInt(exp.Unix(), 10)+`,"n":"`+enc(nonce)+`"}`)) + ".sig"
	file := `{"auth_mode":"chatgpt","tokens":{"access_token":"` + access + `","refresh_token":"refresh-x","account_id":"` + chatgptAccount + `"}}`
	l, err := f.broker.Enroll(context.Background(), f.acct, "enrolling-host", subbroker.Codex, login, []byte(file))
	if err != nil {
		t.Fatal(err)
	}
	return l, access
}

// pool is a separate owner pool, as the gateway's own process has.
func (f dbFixture) pool(t *testing.T) *pgxpool.Pool { return dbtest.Pool(t, f.d) }

// runUntilCleanup runs fn(ctx) in the background until the test ends.
func runUntilCleanup(t *testing.T, fn func(context.Context)) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); fn(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting: %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
