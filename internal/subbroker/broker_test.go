package subbroker

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/devboxsecrets"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/secretbox"
	"github.com/zachlatta/intelligence/internal/usage"
)

func TestMain(m *testing.M) {
	os.Exit(dbtest.RunWithTemplate(m))
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func newBox(t *testing.T) *secretbox.Box {
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	b, err := secretbox.New(base64.StdEncoding.EncodeToString(key))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

const (
	claudeA = "first@example.com"
	claudeB = "second@example.com"
	codexL  = "first@example.com"
	agyL    = "agy@example.com"
)

type fixture struct {
	d       dbtest.DB
	acct    int64
	reader  *pgxpool.Pool // the account's SQL API role
	clock   *clock
	broker  *Broker
	claudeA *fakeOAuth
	start   time.Time
	codex   *fakeOAuth
	google  *fakeOAuth
}

// newFixture enrolls the four broker logins: two Claude, one Codex, one Antigravity.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	d := dbtest.New(t)
	f := &fixture{d: d, clock: &clock{t: time.Now().UTC().Truncate(time.Second)}}
	f.start = f.clock.Now()
	f.reader = dbtest.Reader(t, d, "devbox-1")
	if err := d.Owner.QueryRow(t.Context(), `SELECT account_id FROM host_keys WHERE host = 'devbox-1'`).Scan(&f.acct); err != nil {
		t.Fatal(err)
	}
	f.claudeA = newFakeOAuth(t, "claude-a-refresh-0", true, false, 8*time.Hour)
	f.codex = newFakeOAuth(t, "codex-refresh-0", true, false, 10*24*time.Hour)
	f.google = newFakeOAuth(t, "agy-refresh-0", false, true, time.Hour)
	f.broker = &Broker{DB: d.Owner, Box: newBox(t), Now: f.clock.Now, Logf: t.Logf, QuotaWait: time.Minute,
		Endpoints: Endpoints{ClaudeTokenURL: f.claudeA.srv.URL, ClaudeClientID: "c", CodexTokenURL: f.codex.srv.URL, CodexClientID: "x",
			GoogleTokenURL: f.google.srv.URL, GoogleClientID: "g", GoogleClientSecret: "s"}}
	f.enrollFirst(t, claudeA, agyL)
	return f
}

// enrollFirst enrolls f.acct's first logins: a Claude and a Codex one named login, and an
// Antigravity one named agy.
func (f *fixture) enrollFirst(t *testing.T, login, agy string) {
	t.Helper()
	now := f.clock.Now()
	f.enroll(t, Claude, login, claudeFile("claude-a-refresh-0", now.Add(8*time.Hour), now.Add(29*24*time.Hour)))
	f.enroll(t, Codex, login, `{"auth_mode":"chatgpt","tokens":{"id_token":"id-0","access_token":"`+
		fakeJWT(t, map[string]any{"exp": now.Add(10 * 24 * time.Hour).Unix()})+`","refresh_token":"codex-refresh-0","account_id":"acct-1"}}`)
	// agy's own nested shape
	f.enroll(t, Antigravity, agy, `{"token":{"access_token":"agy-access-0","token_type":"Bearer","refresh_token":"agy-refresh-0","expiry":"`+
		now.Add(time.Hour).Format(time.RFC3339)+`","expires_in":3599},"auth_method":"consumer"}`)
}

func claudeFile(refresh string, exp, loginExp time.Time) string {
	return `{"claudeAiOauth":{"accessToken":"claude-access-0","refreshToken":"` + refresh + `","expiresAt":` + jsonNum(exp.UnixMilli()) +
		`,"scopes":["user:inference"],"subscriptionType":"max","rateLimitTier":"t","refreshTokenExpiresAt":` + jsonNum(loginExp.UnixMilli()) + `}}`
}

func (f *fixture) enroll(t *testing.T, provider, login, file string) Login {
	t.Helper()
	l, err := f.broker.Enroll(t.Context(), f.acct, "enrolling-host", provider, login, []byte(file))
	if err != nil {
		t.Fatalf("enroll %s %s: %v", provider, login, err)
	}
	return l
}

func TestEnrollSealsTheLogin(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	// the account reads its broker logins through SQL, and gets only ciphertext
	rows, err := f.reader.Query(ctx, `SELECT provider, login, status, sealed FROM broker_provider_logins ORDER BY provider, login`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var provider, login, status string
		var sealed []byte
		if err := rows.Scan(&provider, &login, &status, &sealed); err != nil {
			t.Fatal(err)
		}
		n++
		if status != "active" || len(sealed) == 0 || bytes.Contains(sealed, []byte("refresh")) || bytes.Contains(sealed, []byte("access")) {
			t.Fatalf("%s %s: status %s, sealed %q", provider, login, status, sealed)
		}
	}
	if n != 3 {
		t.Fatalf("%d logins", n)
	}
	// another account sees none of them
	other := dbtest.Reader(t, f.d, "someone-elses-host")
	var seen int
	if err := other.QueryRow(ctx, `SELECT count(*) FROM broker_provider_logins`).Scan(&seen); err != nil || seen != 0 {
		t.Fatalf("other account sees %d (%v)", seen, err)
	}
	// re-enrolling a login replaces its grant in place, so its leases carry on
	var before, after string
	_ = f.d.Owner.QueryRow(ctx, `SELECT id::text FROM broker_provider_logins WHERE provider='claude'`).Scan(&before)
	now := f.clock.Now()
	f.enroll(t, Claude, claudeA, claudeFile("claude-a-refresh-new", now.Add(8*time.Hour), now.Add(30*24*time.Hour)))
	_ = f.d.Owner.QueryRow(ctx, `SELECT id::text FROM broker_provider_logins WHERE provider='claude'`).Scan(&after)
	if before != after {
		t.Fatalf("re-enroll made a new row: %s then %s", before, after)
	}
	// a ciphertext moved to another row does not open
	if _, err := f.d.Owner.Exec(ctx, `UPDATE broker_provider_logins SET sealed = (SELECT sealed FROM broker_provider_logins WHERE provider='claude') WHERE provider='codex'`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.broker.open(ctx, f.d.Owner, Codex, codexL, f.acct); !errors.Is(err, secretbox.ErrOpen) {
		t.Fatalf("moved ciphertext: %v", err)
	}
	if _, err := f.broker.Enroll(ctx, f.acct, "h", "gemini", "x@example.com", []byte(`{}`)); err == nil {
		t.Fatal("enrolled a disabled provider")
	}
}

// A credential file that names its email is enrolled as that login only, however its case is written; one
// that names none is taken as the login given.
func TestEnrollTakesOnlyTheSignInsOwnEmail(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	exp := f.clock.Now().Add(10 * 24 * time.Hour)
	codex := func(email string) string {
		return `{"auth_mode":"chatgpt","tokens":{"id_token":"` + fakeJWT(t, map[string]any{"email": email}) + `","access_token":"` +
			fakeJWT(t, map[string]any{"exp": exp.Unix()}) + `","refresh_token":"codex-refresh-9","account_id":"acct-9"}}`
	}
	agy := func(email string) string {
		return `{"token":{"access_token":"agy-access-9","refresh_token":"agy-refresh-9","expiry":"` + exp.Format(time.RFC3339) + `"},"id_token_email":"` + email + `"}`
	}
	row := func(provider, login string) (s string) {
		t.Helper()
		if err := f.d.Owner.QueryRow(ctx, `SELECT coalesce((SELECT encode(sealed, 'hex') || enrolled_from || enrolled_at || updated_at FROM broker_provider_logins
			WHERE provider = $1 AND login = $2), '')`, provider, login).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	for _, c := range []struct{ provider, login, file string }{
		{Codex, codexL, codex("other@example.com")}, {Antigravity, agyL, agy("other@example.com")},
	} {
		before := row(c.provider, c.login)
		if before == "" {
			t.Fatalf("no %s login to begin with", c.provider)
		}
		f.clock.t = f.clock.t.Add(time.Minute)
		_, err := f.broker.Enroll(ctx, f.acct, "enrolling-host", c.provider, c.login, []byte(c.file))
		if !errors.As(err, new(*InvalidError)) || !strings.Contains(err.Error(), "other@example.com") {
			t.Errorf("%s: %v, want it refused", c.provider, err)
		}
		if row(c.provider, c.login) != before {
			t.Errorf("%s: a refused enrollment changed the login", c.provider)
		}
	}
	f.enroll(t, Codex, " Third@Example.com ", codex("THIRD@example.com"))
	f.enroll(t, Antigravity, "third@example.com", agy("Third@Example.com"))
	if row(Codex, "third@example.com") == "" || row(Antigravity, "third@example.com") == "" {
		t.Error("a sign-in whose email differs only in case was not enrolled")
	}
}

// A server without agy's Google OAuth client cannot refresh an Antigravity login, so it refuses
// to enroll one, saying what to set, rather than take the upload and fail at its first refresh
// (at once, when the access token has under 15 minutes left). Claude and Codex need no client.
func TestEnrollAntigravityNeedsTheGoogleClient(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	f.broker.Endpoints.GoogleClientID, f.broker.Endpoints.GoogleClientSecret = "", ""
	now := f.clock.Now()
	file := `{"token":{"access_token":"agy-access-9","refresh_token":"agy-refresh-9","expiry":"` + now.Add(10*time.Minute).Format(time.RFC3339) + `"}}`
	_, err := f.broker.Enroll(ctx, f.acct, "h", Antigravity, "new@example.com", []byte(file))
	if !errors.As(err, new(*InvalidError)) || !strings.Contains(err.Error(), "BROKER_ANTIGRAVITY_CLIENT_ID") {
		t.Fatalf("enroll without the client: %v", err)
	}
	var n int
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM broker_provider_logins WHERE login = 'new@example.com'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("stored %d (%v)", n, err)
	}
	if err := f.broker.Endpoints.CanRefresh(Antigravity); err == nil {
		t.Fatal("CanRefresh(antigravity) without the client")
	}
	for _, p := range []string{Claude, Codex} {
		if err := f.broker.Endpoints.CanRefresh(p); err != nil {
			t.Fatalf("CanRefresh(%s): %v", p, err)
		}
	}
	f.broker.Endpoints.GoogleClientID, f.broker.Endpoints.GoogleClientSecret = "g", "s"
	if err := f.broker.Endpoints.CanRefresh(Antigravity); err != nil {
		t.Fatalf("CanRefresh(antigravity) with the client: %v", err)
	}
	f.enroll(t, Antigravity, "new@example.com", file)
}

// Each provider refreshes on its own cadence: Claude every 6 h, Codex every 7 d, Antigravity
// every 40 min.
func TestRefreshCadence(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	refresh := func() int {
		t.Helper()
		n, err := f.broker.RefreshDue(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := refresh(); n != 0 {
		t.Fatalf("refreshed %d right after enrolling", n)
	}
	f.clock.add(40 * time.Minute)
	if n := refresh(); n != 1 || f.google.calls != 1 {
		t.Fatalf("at 40 min: %d refreshed, google %d", n, f.google.calls)
	}
	f.clock.add(6*time.Hour - 40*time.Minute)
	refresh()
	if f.claudeA.calls != 1 || f.codex.calls != 0 {
		t.Fatalf("at 6 h: claude %d codex %d", f.claudeA.calls, f.codex.calls)
	}
	for end := f.start.Add(7 * 24 * time.Hour); f.clock.Now().Before(end); {
		f.clock.add(20 * time.Minute)
		refresh()
	}
	if f.codex.calls != 1 {
		t.Fatalf("codex refreshed %d times in 7 days", f.codex.calls)
	}
	// 7 days of Claude every 6 h, with no refresh token replayed: the fake refuses a reused one
	if f.claudeA.calls != 28 || len(f.claudeA.used) != 28 {
		t.Fatalf("claude refreshed %d times (%d rotated)", f.claudeA.calls, len(f.claudeA.used))
	}
	if f.google.calls < 240 { // every 40 min but for the first 6 h, which jumped ahead
		t.Fatalf("antigravity refreshed %d times in 7 days", f.google.calls)
	}
	var status, lastErr string
	var refreshes int
	if err := f.reader.QueryRow(ctx, `SELECT l.status, l.last_error, (SELECT count(*) FROM broker_refreshes r WHERE r.login_id = l.id AND r.ok)
		FROM broker_provider_logins l WHERE provider='claude'`).Scan(&status, &lastErr, &refreshes); err != nil {
		t.Fatal(err)
	}
	if status != "active" || lastErr != "" || refreshes != 28 {
		t.Fatalf("claude: %s %q, %d refreshes recorded", status, lastErr, refreshes)
	}
}

// Two server instances refreshing at once refresh each login once: a rotating refresh token used
// twice would end the login.
func TestRefreshIsSerialized(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.clock.add(7 * 24 * time.Hour)
	second := *f.broker
	second.DB = dbtest.Pool(t, f.d)
	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := range errs {
		b := f.broker
		if i%2 == 1 {
			b = &second
		}
		wg.Go(func() { _, errs[i] = b.RefreshDue(context.Background()) })
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if f.claudeA.calls != 1 || f.codex.calls != 1 || f.google.calls != 1 {
		t.Fatalf("calls: claude %d codex %d google %d", f.claudeA.calls, f.codex.calls, f.google.calls)
	}
}

// The gateway records a login's requests while the broker refreshes that login: a refresh keeps the
// login's row locked until the provider answers, and the gateway's rows have foreign keys to it.
func TestRefreshLetsTheGatewayRecord(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	asked, answer := make(chan struct{}), make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(asked)
		<-answer
		f.claudeA.serve(w, r)
	}))
	t.Cleanup(slow.Close)
	release := sync.OnceFunc(func() { close(answer) })
	t.Cleanup(release)
	f.broker.Endpoints.ClaudeTokenURL = slow.URL
	var id string
	if err := f.d.Owner.QueryRow(ctx, `SELECT id::text FROM broker_provider_logins WHERE provider = 'claude' AND login = $1`, claudeA).Scan(&id); err != nil {
		t.Fatal(err)
	}
	var refreshed bool
	var refreshErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		refreshed, refreshErr = f.broker.RefreshIfStale(ctx, f.acct, id, "claude-access-0")
	}()
	select {
	case <-asked:
	case <-done:
		t.Fatalf("the refresh never reached the provider: %v %v", refreshed, refreshErr)
	}
	for table, insert := range map[string]string{
		"gateway_requests": `INSERT INTO gateway_requests (account_id, host, provider, login_id, status, started_at)
			VALUES ($1, 'devbox-1', 'claude', $2, 200, now())`,
		"gateway_affinity": `INSERT INTO gateway_affinity (account_id, host, provider, login_id, session_key, expires_at)
			VALUES ($1, 'devbox-1', 'claude', $2, 'session-1', now() + interval '1 hour')`,
	} {
		if err := pgx.BeginFunc(ctx, f.d.Owner, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `SET LOCAL lock_timeout = '500ms'`); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, insert, f.acct, id)
			return err
		}); err != nil {
			t.Errorf("%s during a refresh: %v", table, err)
		}
	}
	release()
	<-done
	if !refreshed || refreshErr != nil {
		t.Fatalf("refresh: %v %v", refreshed, refreshErr)
	}
	if c, err := f.broker.open(ctx, f.d.Owner, Claude, claudeA, f.acct); err != nil || c.AccessToken != "access-1" {
		t.Fatalf("stored token %q (%v), want the refreshed one", c.AccessToken, err)
	}
}

func TestRefreshFailures(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	f.google.fail = 2
	f.clock.add(40 * time.Minute)
	if _, err := f.broker.RefreshDue(ctx); err != nil {
		t.Fatal(err)
	}
	var status, lastErr string
	var failures int
	var next *time.Time
	q := `SELECT status, last_error, refresh_failures, next_refresh_at FROM broker_provider_logins WHERE provider = $1`
	if err := f.d.Owner.QueryRow(ctx, q, Antigravity).Scan(&status, &lastErr, &failures, &next); err != nil {
		t.Fatal(err)
	}
	if status != "refresh_failing" || failures != 1 || lastErr == "" || next == nil || !next.Equal(f.clock.Now().Add(5*time.Minute)) {
		t.Fatalf("after a 503: %s %q %d next %v", status, lastErr, failures, next)
	}
	f.clock.add(5 * time.Minute)
	_, _ = f.broker.RefreshDue(ctx)
	f.clock.add(10 * time.Minute)
	_, _ = f.broker.RefreshDue(ctx)
	if err := f.d.Owner.QueryRow(ctx, q, Antigravity).Scan(&status, &lastErr, &failures, &next); err != nil {
		t.Fatal(err)
	}
	if status != "active" || failures != 0 || lastErr != "" {
		t.Fatalf("after recovering: %s %q %d", status, lastErr, failures)
	}

	// a refused grant (revoked, past its limit, or replayed) stops refreshing until re-enrolled
	f.claudeA.live = "something-else"
	f.clock.add(6 * time.Hour)
	_, _ = f.broker.RefreshDue(ctx)
	calls := f.claudeA.calls
	f.clock.add(24 * time.Hour)
	_, _ = f.broker.RefreshDue(ctx)
	if f.claudeA.calls != calls {
		t.Fatalf("kept refreshing a refused login: %d then %d calls", calls, f.claudeA.calls)
	}
	if err := f.d.Owner.QueryRow(ctx, q, Claude).Scan(&status, &lastErr, &failures, &next); err != nil {
		t.Fatal(err)
	}
	if status != "needs_enroll" || next != nil {
		t.Fatalf("refused login: %s %q next %v", status, lastErr, next)
	}
	// it shows as a broken login, fixed by enrolling again
	var kind, command string
	if err := f.reader.QueryRow(ctx, `SELECT kind, command FROM login_alerts WHERE provider='claude' AND host='broker'`).Scan(&kind, &command); err != nil {
		t.Fatal(err)
	}
	if kind != "broken" || !strings.Contains(command, "intelligence broker enroll claude --login '"+claudeA+"'") {
		t.Fatalf("alert %s %q", kind, command)
	}
	now := f.clock.Now()
	f.claudeA.live = "claude-a-refresh-9"
	f.enroll(t, Claude, claudeA, claudeFile("claude-a-refresh-9", now.Add(8*time.Hour), now.Add(29*24*time.Hour)))
	if err := f.d.Owner.QueryRow(ctx, q, Claude).Scan(&status, &lastErr, &failures, &next); err != nil || status != "active" {
		t.Fatalf("re-enrolled: %s %v", status, err)
	}
}

// A broker login whose sign-in ends within 5 days shows in login_alerts, once, with the command
// that renews it.
func TestExpiryAlert(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	f.enroll(t, Claude, claudeB, claudeFile("b", f.clock.Now().Add(8*time.Hour), f.clock.Now().Add(4*24*time.Hour)))
	// a devbox using the leased login reports the same expiry: still one alert
	rec := fleet.New(f.d.Owner)
	if err := rec.RecordUsage(ctx, "devbox-1", usage.Report{CollectedAt: time.Now(), Sources: []usage.Source{{Provider: usage.Claude, Accounts: []usage.Account{
		{ID: claudeB, Label: claudeB, Slot: 2, Active: false, AuthSource: usage.AuthBroker, ObservedAt: time.Now(), LoginExpiresAt: f.clock.Now().Add(4 * 24 * time.Hour)},
	}}}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	rows, err := f.reader.Query(ctx, `SELECT kind, host, login, command FROM login_alerts`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var alerts []string
	for rows.Next() {
		var kind, host, login, command string
		if err := rows.Scan(&kind, &host, &login, &command); err != nil {
			t.Fatal(err)
		}
		alerts = append(alerts, kind+" "+host+" "+login+" "+command)
	}
	if len(alerts) != 1 || alerts[0] != "expiring broker "+claudeB+" intelligence broker enroll claude --login '"+claudeB+"'" {
		t.Fatalf("alerts %q", alerts)
	}
}

func TestLeases(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	f.enroll(t, Claude, claudeB, claudeFile("claude-b-refresh-0", f.clock.Now().Add(8*time.Hour), f.clock.Now().Add(29*24*time.Hour)))
	// the second Claude login has the higher pace, so the devbox starts on it
	now := time.Now()
	for _, r := range []struct {
		login string
		used  float64
	}{{claudeA, 90}, {claudeB, 10}} {
		if _, err := f.d.Owner.Exec(ctx, `INSERT INTO usage_accounts (provider, account, label, first_seen, last_seen) VALUES ('claude', $1, $1, $2, $2)`, r.login, now); err != nil {
			t.Fatal(err)
		}
		if _, err := f.d.Owner.Exec(ctx, `INSERT INTO usage_readings (provider, account, window_id, window_seconds, used_pct, resets_at, first_observed, last_observed)
			VALUES ('claude', $1, '7d', 604800, $2, $3, $4, $4)`, r.login, r.used, now.Add(3*24*time.Hour).Truncate(time.Minute), now); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.broker.Issue(ctx, f.acct, "someone-elses-host", f.clock.Now().Add(8*time.Hour)); !errors.Is(err, ErrNotYours) {
		t.Fatalf("leased to another account's host: %v", err)
	}
	leases, err := f.broker.Issue(ctx, f.acct, "devbox-1", f.clock.Now().Add(8*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(leases) != 4 {
		t.Fatalf("%d leases", len(leases))
	}
	files, err := f.broker.Sync(ctx, f.acct, "devbox-1")
	if err != nil {
		t.Fatal(err)
	}
	var active []string
	slots := map[string]int{}
	for _, l := range files {
		if bytes.Contains(l.File, []byte("refresh-0")) {
			t.Fatalf("%s lease has a refresh token: %s", l.Provider, l.File)
		}
		c, err := ParseLeaseFile(l.Provider, l.File)
		if err != nil || c.AccessToken == "" || c.RefreshToken != "" {
			t.Fatalf("%s lease %+v %v", l.Provider, c, err)
		}
		if l.Provider == Claude {
			slots[l.Login] = l.Slot
			if l.Active {
				active = append(active, l.Login)
			}
			if l.LoginExpiresAt.IsZero() {
				t.Fatalf("claude lease without its sign-in's end")
			}
		}
	}
	if len(active) != 1 || active[0] != claudeB || slots[claudeA] == slots[claudeB] || slots[claudeA] == 0 {
		t.Fatalf("active %v slots %v", active, slots)
	}
	// issuing again extends the leases rather than adding more
	if again, err := f.broker.Issue(ctx, f.acct, "devbox-1", f.clock.Now().Add(9*time.Hour)); err != nil || len(again) != 4 {
		t.Fatalf("again: %d %v", len(again), err)
	}
	// a refresh reaches the devbox on its next sync; the devbox never refreshes
	f.clock.add(40 * time.Minute)
	if _, err := f.broker.RefreshDue(ctx); err != nil {
		t.Fatal(err)
	}
	files, _ = f.broker.Sync(ctx, f.acct, "devbox-1")
	for _, l := range files {
		if l.Provider == Antigravity && !bytes.Contains(l.File, []byte(`"access-1"`)) {
			t.Fatalf("antigravity lease not refreshed: %s", l.File)
		}
	}
	var synced int
	if err := f.reader.QueryRow(ctx, `SELECT count(*) FROM devbox_credential_leases WHERE host='devbox-1' AND last_synced_at IS NOT NULL AND revoked_at IS NULL`).Scan(&synced); err != nil || synced != 4 {
		t.Fatalf("synced leases %d %v", synced, err)
	}

	// teardown revokes them all: the next sync gets nothing
	if n, err := f.broker.Revoke(ctx, f.acct, "devbox-1", "teardown"); err != nil || n != 4 {
		t.Fatalf("revoked %d %v", n, err)
	}
	if files, err := f.broker.Sync(ctx, f.acct, "devbox-1"); err != nil || len(files) != 0 {
		t.Fatalf("after revoke: %d %v", len(files), err)
	}
	if _, err := f.broker.Revoke(ctx, f.acct, "devbox-1", "whenever"); err == nil {
		t.Fatal("revoked with an unknown reason")
	}

	// a lease past its end expires
	if _, err := f.broker.Issue(ctx, f.acct, "devbox-1", f.clock.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	f.clock.add(61 * time.Minute)
	if files, _ := f.broker.Sync(ctx, f.acct, "devbox-1"); len(files) != 0 {
		t.Fatalf("expired leases synced: %d", len(files))
	}
	if n, err := f.broker.ExpireLeases(ctx); err != nil || n != 4 {
		t.Fatalf("expired %d %v", n, err)
	}
	var reasons []string
	rows, _ := f.reader.Query(ctx, `SELECT DISTINCT revoke_reason FROM devbox_credential_leases ORDER BY 1`)
	for rows.Next() {
		var r string
		_ = rows.Scan(&r)
		reasons = append(reasons, r)
	}
	rows.Close()
	if strings.Join(reasons, ",") != "expired,teardown" {
		t.Fatalf("reasons %v", reasons)
	}
}

// A host reporting its leased Claude logins with auth_source 'broker' has every one of them active
// at once (each agent picks its login at spawn, in its own credential directory) and none
// switchable, so model groups never rank a broker login 'Needs login switch'.
func TestBrokerLoginsAreAllActive(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	now := time.Now()
	rec := fleet.New(f.d.Owner)
	if err := rec.RecordUsage(ctx, "devbox-1", usage.Report{CollectedAt: now, Sources: []usage.Source{{Provider: usage.Claude, Accounts: []usage.Account{
		{ID: claudeA, Label: claudeA, Slot: 1, Active: true, AuthSource: usage.AuthBroker, ObservedAt: now},
		{ID: claudeB, Label: claudeB, Slot: 2, Active: false, AuthSource: usage.AuthBroker, ObservedAt: now},
	}}}}, now); err != nil {
		t.Fatal(err)
	}
	rows, err := f.reader.Query(ctx, `SELECT account, status, switchable, auth_source FROM plan_host_auth WHERE host='devbox-1' ORDER BY account`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var account, status, source string
		var switchable bool
		if err := rows.Scan(&account, &status, &switchable, &source); err != nil {
			t.Fatal(err)
		}
		got = append(got, account+" "+status+" "+source+" "+map[bool]string{true: "switchable", false: "fixed"}[switchable])
	}
	want := []string{claudeA + " active broker fixed", claudeB + " active broker fixed"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("plan_host_auth %q", got)
	}
	var active int
	if err := f.reader.QueryRow(ctx, `SELECT count(*) FROM plan_host_auth WHERE host='devbox-1' AND active`).Scan(&active); err != nil || active != 2 {
		t.Fatalf("%d active %v", active, err)
	}
}

// A Claude login that joins a devbox's leases later (re-enrolled, or enrolled after the leases
// were issued) gets the next free slot: two leases on one slot would make every sync fail.
func TestLeaseSlotsStayDistinct(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	f.enroll(t, Claude, claudeB, claudeFile("claude-b-refresh-0", f.clock.Now().Add(8*time.Hour), f.clock.Now().Add(29*24*time.Hour)))
	// the first Claude login (which sorts first) is refused, so only the second is leased
	if _, err := f.d.Owner.Exec(ctx, `UPDATE broker_provider_logins SET status = 'needs_enroll' WHERE login = $1 AND provider = 'claude'`, claudeA); err != nil {
		t.Fatal(err)
	}
	if _, err := f.broker.Issue(ctx, f.acct, "devbox-1", f.clock.Now().Add(8*time.Hour)); err != nil {
		t.Fatal(err)
	}
	now := f.clock.Now()
	f.enroll(t, Claude, claudeA, claudeFile("claude-a-refresh-0", now.Add(8*time.Hour), now.Add(29*24*time.Hour)))
	if _, err := f.broker.Issue(ctx, f.acct, "devbox-1", f.clock.Now().Add(9*time.Hour)); err != nil {
		t.Fatal(err)
	}
	files, err := f.broker.Sync(ctx, f.acct, "devbox-1")
	if err != nil {
		t.Fatal(err)
	}
	slots := map[string]int{}
	active := 0
	var leases []devboxsecrets.Lease
	for _, l := range files {
		if l.Provider == Claude {
			slots[l.Login] = l.Slot
			if l.Active {
				active++
			}
		}
		leases = append(leases, devboxsecrets.Lease{Provider: l.Provider, Login: l.Login, Slot: l.Slot, Active: l.Active, File: l.File})
	}
	if slots[claudeB] != 1 || slots[claudeA] != 2 || active != 1 {
		t.Fatalf("slots %v, %d active", slots, active)
	}
	if _, err := (devboxsecrets.Dir{Path: t.TempDir()}).Apply(leases, time.Now()); err != nil {
		t.Fatalf("devbox cannot apply its leases: %v", err)
	}
}

func TestRefreshLockShardedPerLoginID(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)

	// Block Claude's OAuth endpoint so login A holds its refresh advisory lock across the HTTP call.
	inClaude := make(chan struct{}, 1)
	releaseClaude := make(chan struct{})
	defer close(releaseClaude)
	origClaude := f.claudeA.srv.Config.Handler
	f.claudeA.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case inClaude <- struct{}{}:
		default:
		}
		<-releaseClaude
		origClaude.ServeHTTP(w, r)
	})

	var claudeID, codexID string
	if err := f.d.Owner.QueryRow(ctx, `SELECT id::text FROM broker_provider_logins WHERE account_id = $1 AND provider = 'claude' AND login = $2`, f.acct, claudeA).Scan(&claudeID); err != nil {
		t.Fatal(err)
	}
	if err := f.d.Owner.QueryRow(ctx, `SELECT id::text FROM broker_provider_logins WHERE account_id = $1 AND provider = 'codex' AND login = $2`, f.acct, codexL).Scan(&codexID); err != nil {
		t.Fatal(err)
	}

	// Start refreshing Claude (login A) and wait until it holds its transaction lock inside OAuth.
	claudeDone := make(chan error, 1)
	go func() {
		_, err := f.broker.RefreshNow(ctx, f.acct, claudeID)
		claudeDone <- err
	}()
	select {
	case <-inClaude:
	case <-time.After(5 * time.Second):
		t.Fatal("claude refresh never reached OAuth endpoint")
	}

	// Refreshing Codex (login B) MUST NOT block behind Claude's lock!
	codexCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if _, err := f.broker.RefreshNow(codexCtx, f.acct, codexID); err != nil {
		t.Fatalf("codex refresh blocked behind claude refresh: %v", err)
	}

	// Meanwhile, RefreshIfStale for the SAME Claude login MUST wait for Claude's lock.
	staleCtx, staleCancel := context.WithTimeout(ctx, 150*time.Millisecond)
	defer staleCancel()
	if _, err := f.broker.RefreshIfStale(staleCtx, f.acct, claudeID, "access"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("same-login RefreshIfStale did not serialize behind active refresh: %v", err)
	}
}
