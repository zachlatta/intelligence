package pdwtokens

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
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
	"github.com/zachlatta/intelligence/internal/secretbox"
)

func TestMain(m *testing.M) {
	os.Exit(dbtest.RunWithTemplate(m))
}

const issuerToken = "pdw_issuer01_made-up-issuer-secret-for-tests"

// fakePDW is PDW's delegated-issuer API (/api/tokens/children), checking what PDW checks: the
// issuer's bearer, a body with no unknown field, the name's prefix and length, agent scope, the TTL
// and idle limits, and exactly the three labels. Every other path is refused, as PDW refuses an
// issuer there.
type fakePDW struct {
	srv     *httptest.Server
	mu      sync.Mutex
	n       int
	minted  []childRequest // each accepted mint request's body
	revoked []string
	live    map[string]bool
	failing bool
}

func newFakePDW(t *testing.T) *fakePDW {
	t.Helper()
	f := &fakePDW{live: map[string]bool{}}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer intelligence:"+issuerToken {
			http.Error(w, "invalid bearer token", http.StatusUnauthorized)
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.failing {
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		switch {
		case r.URL.Path == "/api/tokens/children" && r.Method == http.MethodPost:
			var body childRequest
			dec := json.NewDecoder(r.Body)
			dec.DisallowUnknownFields()
			if err := dec.Decode(&body); err != nil {
				http.Error(w, "invalid JSON body", http.StatusBadRequest)
				return
			}
			ttl, err1 := time.ParseDuration(body.TTL)
			idle, err2 := time.ParseDuration(body.IdleTimeout)
			if !strings.HasPrefix(body.Name, "intelligence-run-") || len(body.Name) > 64 || body.Scope != "agent" ||
				err1 != nil || ttl <= 0 || ttl > 24*time.Hour || err2 != nil || idle < 5*time.Minute || idle > time.Hour ||
				len(body.Labels) != 3 || body.Labels["run_id"] == "" || body.Labels["workflow_id"] == "" || body.Labels["host"] == "" {
				http.Error(w, "outside a child's limits", http.StatusBadRequest)
				return
			}
			f.minted = append(f.minted, body)
			f.n++
			id := fmt.Sprintf("tok%d", f.n)
			f.live[id] = true
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token": "pdw_" + id + "_secret" + fmt.Sprint(f.n),
				"info":  map[string]any{"id": id, "scope": body.Scope, "expires_at": time.Now().Add(ttl).UTC()},
			})
		case strings.HasPrefix(r.URL.Path, "/api/tokens/children/") && r.Method == http.MethodDelete:
			id := strings.TrimPrefix(r.URL.Path, "/api/tokens/children/")
			if !f.live[id] {
				http.Error(w, "this issuer has no child "+id, http.StatusNotFound)
				return
			}
			delete(f.live, id)
			f.revoked = append(f.revoked, id)
			_ = json.NewEncoder(w).Encode(map[string]any{"revoked": id})
		default:
			http.Error(w, "an issuer reaches only /api/tokens/children", http.StatusForbidden)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakePDW) counts() (minted, revoked int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.minted), len(f.revoked)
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

func TestClientMintAndRevoke(t *testing.T) {
	t.Parallel()
	pdw := newFakePDW(t)
	c := &Client{BaseURL: pdw.srv.URL, IssuerToken: issuerToken}
	m, err := c.Mint(t.Context(), Request{Host: "devbox-1", TTL: 24 * time.Hour, IdleTimeout: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if m.ID != "tok1" || !strings.HasPrefix(m.Secret, "pdw_tok1_") || m.ClientName != "intelligence-run-devbox-1" || m.ExpiresAt.IsZero() {
		t.Fatalf("minted id %s as %s until %s", m.ID, m.ClientName, m.ExpiresAt)
	}
	if body := pdw.minted[0]; body.Name != m.ClientName || body.TTL != "24h0m0s" || body.IdleTimeout != "1h0m0s" || body.Labels["host"] != "devbox-1" {
		t.Fatalf("mint request %+v", body)
	}
	// the longest host name (a DNS label) still fits PDW's 64 characters, and stays distinct
	long := strings.Repeat("a", 62)
	one, err := c.Mint(t.Context(), Request{Host: long + "1", TTL: time.Hour, IdleTimeout: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if two, err := c.Mint(t.Context(), Request{Host: long + "2", TTL: time.Hour, IdleTimeout: time.Hour}); err != nil || one.ClientName == two.ClientName {
		t.Fatalf("two long host names share %q (%v)", one.ClientName, err)
	}
	if err := c.Revoke(t.Context(), m.ID); err != nil {
		t.Fatal(err)
	}
	// already gone in PDW, or minted by an earlier issuer: still revoked
	if err := c.Revoke(t.Context(), m.ID); err != nil {
		t.Fatalf("revoking a token PDW no longer has: %v", err)
	}
	bad := &Client{BaseURL: pdw.srv.URL, IssuerToken: "wrong-" + issuerToken}
	_, err = bad.Mint(t.Context(), Request{Host: "devbox-1", TTL: time.Hour, IdleTimeout: time.Hour})
	if err == nil || strings.Contains(err.Error(), issuerToken) {
		t.Fatalf("a refused mint: %v", err)
	}
}

func TestParseConfig(t *testing.T) {
	t.Parallel()
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	c, err := ParseConfig(env(map[string]string{}))
	if err != nil || c != nil {
		t.Fatalf("unset: %v %v", c, err)
	}
	c, err = ParseConfig(env(map[string]string{"PDW_URL": "https://pdw.example.com", "DEVBOXES_PDW_ISSUER_TOKEN": issuerToken}))
	if err != nil || c == nil {
		t.Fatalf("set: %v", err)
	}
	if c.BaseURL != "https://pdw.example.com" || c.TTL != DefaultTTL || c.IdleTimeout != DefaultIdleTimeout {
		t.Fatalf("defaults: %s %s %s", c.BaseURL, c.TTL, c.IdleTimeout)
	}
	c, err = ParseConfig(env(map[string]string{"DEVBOXES_PDW_URL": "https://other.example.com/", "PDW_URL": "https://pdw.example.com",
		"DEVBOXES_PDW_ISSUER_TOKEN": issuerToken, "DEVBOXES_PDW_TOKEN_TTL": "8h", "DEVBOXES_PDW_IDLE_TIMEOUT": "30m"}))
	if err != nil || c.BaseURL != "https://other.example.com" || c.TTL != 8*time.Hour || c.IdleTimeout != 30*time.Minute {
		t.Fatalf("override: %v", err)
	}
	const master = "a-bare-secret-like-the-master-one"
	for name, m := range map[string]map[string]string{
		"no url":                {"DEVBOXES_PDW_ISSUER_TOKEN": issuerToken},
		"http":                  {"PDW_URL": "http://pdw.example.com", "DEVBOXES_PDW_ISSUER_TOKEN": issuerToken},
		"short idle":            {"PDW_URL": "https://pdw.example.com", "DEVBOXES_PDW_ISSUER_TOKEN": issuerToken, "DEVBOXES_PDW_IDLE_TIMEOUT": "4m"},
		"long idle":             {"PDW_URL": "https://pdw.example.com", "DEVBOXES_PDW_ISSUER_TOKEN": issuerToken, "DEVBOXES_PDW_IDLE_TIMEOUT": "2h"},
		"long ttl":              {"PDW_URL": "https://pdw.example.com", "DEVBOXES_PDW_ISSUER_TOKEN": issuerToken, "DEVBOXES_PDW_TOKEN_TTL": "25h"},
		"a client":              {"PDW_URL": "https://pdw.example.com", "DEVBOXES_PDW_ISSUER_TOKEN": "who:" + issuerToken},
		"the master":            {"PDW_URL": "https://pdw.example.com", "DEVBOXES_PDW_ISSUER_TOKEN": master},
		"the old admin setting": {"PDW_URL": "https://pdw.example.com", "DEVBOXES_PDW_ADMIN_TOKEN": master},
	} {
		if _, err := ParseConfig(env(m)); err == nil {
			t.Errorf("%s: no error", name)
		} else if strings.Contains(err.Error(), issuerToken) || strings.Contains(err.Error(), master) {
			t.Errorf("%s: the error carries the secret: %v", name, err)
		}
	}
}

type fixture struct {
	owner  *pgxpool.Pool
	reader *pgxpool.Pool
	acct   int64
	clock  *clock
	pdw    *fakePDW
	is     *Issuer
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	d := dbtest.New(t)
	f := &fixture{owner: d.Owner, clock: &clock{t: time.Now().UTC().Truncate(time.Second)}, pdw: newFakePDW(t)}
	f.reader = dbtest.Reader(t, d, "devbox-1")
	if err := d.Owner.QueryRow(t.Context(), `SELECT account_id FROM host_keys WHERE host = 'devbox-1'`).Scan(&f.acct); err != nil {
		t.Fatal(err)
	}
	f.is = &Issuer{DB: d.Owner, Box: newBox(t), Now: f.clock.Now, Logf: t.Logf,
		Client: &Client{BaseURL: f.pdw.srv.URL, IssuerToken: issuerToken},
		TTL:    24 * time.Hour, IdleTimeout: time.Hour}
	return f
}

func (f *fixture) leaseHost(t *testing.T, host, kind string, pdw bool) {
	t.Helper()
	if _, err := f.owner.Exec(t.Context(), `INSERT INTO broker_lease_hosts (account_id, host, kind, providers, lease_hours, enabled, pdw, created_at, updated_at)
		VALUES ($1, $2, $3, '{}', 24, true, $4, now(), now())
		ON CONFLICT (account_id, host) DO UPDATE SET pdw = EXCLUDED.pdw`, f.acct, host, kind, pdw); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) rows(t *testing.T) []string {
	t.Helper()
	rows, err := f.reader.Query(t.Context(), `SELECT state->>'token_id' || ' ' || revoke_reason || ' ' || (state ? 'remote_revoked_at')::text
		FROM credentials WHERE kind = 'host_pdw' ORDER BY created_at, state->>'token_id'`)
	if err != nil {
		t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// A host the broker does not lease to gets nothing; a devbox it does gets one token, minted once,
// sealed in the database, and the same token on every sync.
func TestDeliverMintsOnceAndSeals(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	d, err := f.is.Deliver(ctx, f.acct, "devbox-1")
	if err != nil || d != nil {
		t.Fatalf("not a lease host: %+v %v", d, err)
	}
	f.leaseHost(t, "devbox-1", "devbox", true)
	d, err = f.is.Deliver(ctx, f.acct, "devbox-1")
	if err != nil || d == nil {
		t.Fatalf("deliver: %+v %v", d, err)
	}
	if d.BasePath != RoutePrefix || d.ClientName != "devbox-1" || d.TokenID != "tok1" || !strings.HasPrefix(d.Token, KeyPrefix) {
		t.Fatalf("delivery %s as %s, PDW's %s", d.BasePath, d.ClientName, d.TokenID)
	}
	// PDW cannot make its child read-only, so the host never holds it: only a key to the server
	if b, err := json.Marshal(d); err != nil || bytes.Contains(b, []byte("secret1")) {
		t.Fatalf("the delivery carries PDW's own token (%v)", err)
	}
	again, err := f.is.Deliver(ctx, f.acct, "devbox-1")
	if err != nil || again == nil || again.Token != d.Token {
		t.Fatalf("second delivery %+v %v", again, err)
	}
	if n, _ := f.pdw.counts(); n != 1 {
		t.Fatalf("minted %d times", n)
	}
	var sealed []byte
	var syncs int
	if err := f.reader.QueryRow(ctx, `SELECT sealed, (state->>'syncs')::int FROM credentials WHERE host = 'devbox-1'`).Scan(&sealed, &syncs); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(sealed, []byte(d.Token)) || bytes.Contains(sealed, []byte("secret")) || syncs != 2 {
		t.Fatalf("sealed row: syncs %d, plaintext visible %v", syncs, bytes.Contains(sealed, []byte("secret")))
	}
	// a long-lived host takes PDW access only when turned on for it
	f.leaseHost(t, "linux-2", "host", false)
	if _, err := f.owner.Exec(ctx, `INSERT INTO host_keys (host, account_id, key_hash, created_at) VALUES ('linux-2', $1, 'linux-2-hash', now())`, f.acct); err != nil {
		t.Fatal(err)
	}
	if d, err := f.is.Deliver(ctx, f.acct, "linux-2"); err != nil || d != nil {
		t.Fatalf("pdw off: %+v %v", d, err)
	}
}

// A token is replaced before it could idle out or end, and the old one is revoked in PDW after a
// grace period, so an agent mid-request on it is not cut off.
func TestDeliverRotates(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	f.leaseHost(t, "devbox-1", "devbox", true)
	first, err := f.is.Deliver(ctx, f.acct, "devbox-1")
	if err != nil {
		t.Fatal(err)
	}
	f.clock.add(31 * time.Minute) // half the 1h idle limit
	second, err := f.is.Deliver(ctx, f.acct, "devbox-1")
	if err != nil || second == nil || second.Token == first.Token {
		t.Fatalf("rotation: %+v %v", second, err)
	}
	if _, err := f.is.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if _, revoked := f.pdw.counts(); revoked != 0 {
		t.Fatal("the rotated token was revoked before its grace period")
	}
	f.clock.add(RotateGrace + time.Second)
	if _, err := f.is.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if got := f.rows(t); strings.Join(got, ",") != "tok1 rotated true,tok2  false" {
		t.Fatalf("rows %v", got)
	}
}

// Teardown (subbroker.RevokeHostTx calls RevokeHostTx in its transaction) revokes the token here at
// once and in PDW on the next sweep; the host gets nothing after.
func TestTeardownRevokes(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	f.leaseHost(t, "devbox-1", "devbox", true)
	if _, err := f.is.Deliver(ctx, f.acct, "devbox-1"); err != nil {
		t.Fatal(err)
	}
	err := pgx.BeginFunc(ctx, f.owner, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `DELETE FROM broker_lease_hosts WHERE host = 'devbox-1'`); err != nil {
			return err
		}
		n, err := RevokeHostTx(ctx, tx, "devbox-1", "teardown", f.clock.Now())
		if n != 1 {
			t.Errorf("revoked %d", n)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	// PDW down: the revoke waits and records why
	f.pdw.mu.Lock()
	f.pdw.failing = true
	f.pdw.mu.Unlock()
	if _, err := f.is.Sweep(ctx); err == nil {
		t.Fatal("a failed revoke was not reported")
	}
	var remoteErr string
	if err := f.reader.QueryRow(ctx, `SELECT state->>'remote_error' FROM credentials`).Scan(&remoteErr); err != nil || remoteErr == "" || strings.Contains(remoteErr, issuerToken) {
		t.Fatalf("remote_error %q %v", remoteErr, err)
	}
	f.pdw.mu.Lock()
	f.pdw.failing = false
	f.pdw.mu.Unlock()
	if _, err := f.is.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if got := f.rows(t); strings.Join(got, ",") != "tok1 teardown true" {
		t.Fatalf("rows %v", got)
	}
	if d, err := f.is.Deliver(ctx, f.acct, "devbox-1"); err != nil || d != nil {
		t.Fatalf("after teardown: %+v %v", d, err)
	}
	if n, _ := f.pdw.counts(); n != 1 {
		t.Fatalf("minted %d", n)
	}
}

// A host that stops taking PDW access loses its token on the sweep even if it never syncs again;
// one past its end is marked expired without a call to PDW.
func TestSweepPolicyAndExpiry(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	f.leaseHost(t, "devbox-1", "devbox", true)
	if _, err := f.is.Deliver(ctx, f.acct, "devbox-1"); err != nil {
		t.Fatal(err)
	}
	f.leaseHost(t, "devbox-1", "devbox", false)
	if _, err := f.is.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if got := f.rows(t); strings.Join(got, ",") != "tok1 policy true" {
		t.Fatalf("rows %v", got)
	}
	f.leaseHost(t, "devbox-1", "devbox", true)
	if _, err := f.is.Deliver(ctx, f.acct, "devbox-1"); err != nil {
		t.Fatal(err)
	}
	f.clock.add(25 * time.Hour)
	if _, err := f.is.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if got := f.rows(t); strings.Join(got, ",") != "tok1 policy true,tok2 expired true" {
		t.Fatalf("rows %v", got)
	}
	if _, revoked := f.pdw.counts(); revoked != 1 {
		t.Fatalf("revoked %d in PDW; an expired token needs no call", revoked)
	}
}

// PDW down when a token is due to be replaced: the host keeps the one it holds until it ends.
func TestDeliverKeepsTheHeldTokenWhenRotationFails(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	f.leaseHost(t, "devbox-1", "devbox", true)
	first, err := f.is.Deliver(ctx, f.acct, "devbox-1")
	if err != nil {
		t.Fatal(err)
	}
	f.clock.add(45 * time.Minute)
	f.pdw.mu.Lock()
	f.pdw.failing = true
	f.pdw.mu.Unlock()
	d, err := f.is.Deliver(ctx, f.acct, "devbox-1")
	if err != nil || d == nil || d.Token != first.Token {
		t.Fatalf("PDW down at rotation: %+v %v", d, err)
	}
	if got := f.rows(t); strings.Join(got, ",") != "tok1  false" {
		t.Fatalf("rows %v", got)
	}
}

// access is whether key opens host's PDW access, and as which of PDW's tokens.
func (f *fixture) access(t *testing.T, key string) string {
	t.Helper()
	a, err := f.is.Access(t.Context(), key)
	if errors.Is(err, ErrNoAccess) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	if a.Host != "devbox-1" || a.Account != f.acct || !strings.HasPrefix(a.Authorization(), "Bearer intelligence-run-devbox-1:pdw_"+a.TokenID+"_") {
		t.Fatalf("access for %s, account %d, token %s", a.Host, a.Account, a.TokenID)
	}
	return a.TokenID
}

// A host's key opens its PDW access while its token is live, and for the grace period after a
// rotation; teardown and losing access end it at once, before PDW hears of it.
func TestAccessFollowsTheToken(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	f.leaseHost(t, "devbox-1", "devbox", true)
	first, err := f.is.Deliver(ctx, f.acct, "devbox-1")
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"", "nope", KeyPrefix, first.Token + "x", "pdw_tok1_secret1"} {
		if got := f.access(t, bad); got != "" {
			t.Errorf("a wrong key opened %s", got)
		}
	}
	if got := f.access(t, first.Token); got != "tok1" {
		t.Fatalf("the live key opened %q", got)
	}
	var used bool
	if err := f.reader.QueryRow(ctx, `SELECT last_used_at = $1 FROM credentials`, f.clock.Now()).Scan(&used); err != nil || !used {
		t.Fatalf("its use was not recorded (%v)", err)
	}
	f.clock.add(31 * time.Minute)
	second, err := f.is.Deliver(ctx, f.acct, "devbox-1")
	if err != nil {
		t.Fatal(err)
	}
	if a, b := f.access(t, first.Token), f.access(t, second.Token); a != "tok1" || b != "tok2" {
		t.Fatalf("just after a rotation: %q %q", a, b)
	}
	f.clock.add(RotateGrace + time.Second)
	if a, b := f.access(t, first.Token), f.access(t, second.Token); a != "" || b != "tok2" {
		t.Fatalf("after the grace period: %q %q", a, b)
	}
	f.leaseHost(t, "devbox-1", "devbox", false)
	if got := f.access(t, second.Token); got != "" {
		t.Fatalf("a host without PDW access opened %q", got)
	}
	f.leaseHost(t, "devbox-1", "devbox", true)
	if err := pgx.BeginFunc(ctx, f.owner, func(tx pgx.Tx) error {
		_, err := RevokeHostTx(ctx, tx, "devbox-1", ReasonTeardown, f.clock.Now())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if got := f.access(t, second.Token); got != "" {
		t.Fatalf("a torn-down host opened %q", got)
	}
}

// A teardown right after a rotation ends the replaced key too, not only the live one.
func TestTeardownEndsARotatedKeyInItsGrace(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	f.leaseHost(t, "devbox-1", "devbox", true)
	first, err := f.is.Deliver(ctx, f.acct, "devbox-1")
	if err != nil {
		t.Fatal(err)
	}
	f.clock.add(31 * time.Minute)
	if _, err := f.is.Deliver(ctx, f.acct, "devbox-1"); err != nil {
		t.Fatal(err)
	}
	if err := pgx.BeginFunc(ctx, f.owner, func(tx pgx.Tx) error {
		_, err := RevokeHostTx(ctx, tx, "devbox-1", ReasonTeardown, f.clock.Now())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if got := f.access(t, first.Token); got != "" {
		t.Fatalf("the replaced key still opens %q", got)
	}
	if _, err := f.is.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if got := f.rows(t); strings.Join(got, ",") != "tok1 teardown true,tok2 teardown true" {
		t.Fatalf("rows %v", got)
	}
}

// A token PDW refuses (its issuer was revoked, or it idled out) is replaced on the next sync.
func TestARefusedTokenIsReplaced(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	f.leaseHost(t, "devbox-1", "devbox", true)
	first, err := f.is.Deliver(ctx, f.acct, "devbox-1")
	if err != nil {
		t.Fatal(err)
	}
	a, err := f.is.Access(ctx, first.Token)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.is.Refused(ctx, a); err != nil {
		t.Fatal(err)
	}
	second, err := f.is.Deliver(ctx, f.acct, "devbox-1")
	if err != nil || second == nil || second.TokenID != "tok2" {
		t.Fatalf("after a refusal: %v", err)
	}
	if err := f.is.Refused(ctx, a); err != nil { // a late answer about the old one
		t.Fatal(err)
	}
	if again, err := f.is.Deliver(ctx, f.acct, "devbox-1"); err != nil || again.TokenID != "tok2" {
		t.Fatalf("the new token was dropped for the old one's refusal (%v)", err)
	}
}
