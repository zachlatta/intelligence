package pdwtokens

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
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

const adminSecret = "admin-secret-value"

// fakePDW is PDW's token API (/api/auth/tokens): it mints agent-scope tokens and revokes them,
// and refuses any caller without the admin bearer.
type fakePDW struct {
	srv     *httptest.Server
	mu      sync.Mutex
	n       int
	minted  []map[string]any // each mint request's body
	revoked []string
	live    map[string]bool
	failing bool
}

func newFakePDW(t *testing.T) *fakePDW {
	t.Helper()
	f := &fakePDW{live: map[string]bool{}}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer intelligence:"+adminSecret {
			http.Error(w, "this endpoint requires the master secret", http.StatusForbidden)
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.failing {
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		switch {
		case r.URL.Path == "/api/auth/tokens" && r.Method == http.MethodPost:
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				http.Error(w, "invalid JSON body", http.StatusBadRequest)
				return
			}
			f.minted = append(f.minted, body)
			f.n++
			id := fmt.Sprintf("tok%d", f.n)
			f.live[id] = true
			ttl, _ := time.ParseDuration(body["ttl"].(string))
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token": "pdw_" + id + "_secret" + fmt.Sprint(f.n),
				"info":  map[string]any{"id": id, "scope": body["scope"], "expires_at": time.Now().Add(ttl).UTC()},
			})
		case strings.HasPrefix(r.URL.Path, "/api/auth/tokens/") && r.Method == http.MethodDelete:
			id := strings.TrimPrefix(r.URL.Path, "/api/auth/tokens/")
			if !f.live[id] {
				http.Error(w, "no token "+id, http.StatusNotFound)
				return
			}
			delete(f.live, id)
			f.revoked = append(f.revoked, id)
			_ = json.NewEncoder(w).Encode(map[string]any{"revoked": id})
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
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
	c := &Client{BaseURL: pdw.srv.URL, AdminToken: adminSecret}
	m, err := c.Mint(t.Context(), Request{ClientName: "devbox-1", Label: "Intelligence devbox devbox-1", TTL: 24 * time.Hour, IdleTimeout: 4 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if m.ID != "tok1" || !strings.HasPrefix(m.Secret, "pdw_tok1_") || m.ExpiresAt.IsZero() {
		t.Fatalf("minted %+v", m)
	}
	body := pdw.minted[0]
	if body["scope"] != "agent" || body["client_name"] != "devbox-1" || body["ttl"] != "24h0m0s" || body["idle_timeout"] != "4h0m0s" {
		t.Fatalf("mint request %v", body)
	}
	if err := c.Revoke(t.Context(), m.ID); err != nil {
		t.Fatal(err)
	}
	// already gone in PDW: still revoked
	if err := c.Revoke(t.Context(), m.ID); err != nil {
		t.Fatalf("revoking a token PDW no longer has: %v", err)
	}
	bad := &Client{BaseURL: pdw.srv.URL, AdminToken: "wrong-" + adminSecret}
	_, err = bad.Mint(t.Context(), Request{ClientName: "devbox-1", TTL: time.Hour, IdleTimeout: time.Hour})
	if err == nil || strings.Contains(err.Error(), adminSecret) {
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
	c, err = ParseConfig(env(map[string]string{"PDW_URL": "https://pdw.example.com", "DEVBOXES_PDW_ADMIN_TOKEN": adminSecret}))
	if err != nil || c == nil {
		t.Fatalf("set: %v", err)
	}
	if c.BaseURL != "https://pdw.example.com" || c.TTL != DefaultTTL || c.IdleTimeout != DefaultIdleTimeout {
		t.Fatalf("defaults %+v", c)
	}
	c, err = ParseConfig(env(map[string]string{"DEVBOXES_PDW_URL": "https://other.example.com/", "PDW_URL": "https://pdw.example.com",
		"DEVBOXES_PDW_ADMIN_TOKEN": adminSecret, "DEVBOXES_PDW_TOKEN_TTL": "8h", "DEVBOXES_PDW_IDLE_TIMEOUT": "2h"}))
	if err != nil || c.BaseURL != "https://other.example.com" || c.TTL != 8*time.Hour || c.IdleTimeout != 2*time.Hour {
		t.Fatalf("override %+v %v", c, err)
	}
	for name, m := range map[string]map[string]string{
		"no url":     {"DEVBOXES_PDW_ADMIN_TOKEN": adminSecret},
		"http":       {"PDW_URL": "http://pdw.example.com", "DEVBOXES_PDW_ADMIN_TOKEN": adminSecret},
		"short idle": {"PDW_URL": "https://pdw.example.com", "DEVBOXES_PDW_ADMIN_TOKEN": adminSecret, "DEVBOXES_PDW_IDLE_TIMEOUT": "30m"},
		"long ttl":   {"PDW_URL": "https://pdw.example.com", "DEVBOXES_PDW_ADMIN_TOKEN": adminSecret, "DEVBOXES_PDW_TOKEN_TTL": "200d"},
		"colon":      {"PDW_URL": "https://pdw.example.com", "DEVBOXES_PDW_ADMIN_TOKEN": "who:" + adminSecret},
	} {
		if _, err := ParseConfig(env(m)); err == nil {
			t.Errorf("%s: no error", name)
		} else if strings.Contains(err.Error(), adminSecret) {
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
		Client: &Client{BaseURL: f.pdw.srv.URL, AdminToken: adminSecret},
		TTL:    24 * time.Hour, IdleTimeout: 4 * time.Hour}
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
	rows, err := f.reader.Query(t.Context(), `SELECT token_id || ' ' || coalesce(revoke_reason, '') || ' ' || (remote_revoked_at IS NOT NULL)::text
		FROM host_pdw_tokens ORDER BY issued_at, token_id`)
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
	if d.BaseURL != f.pdw.srv.URL || d.ClientName != "devbox-1" || d.TokenID != "tok1" || !strings.HasPrefix(d.Token, "pdw_tok1_") {
		t.Fatalf("delivery %+v", d)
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
	if err := f.reader.QueryRow(ctx, `SELECT sealed, syncs FROM host_pdw_tokens WHERE host = 'devbox-1'`).Scan(&sealed, &syncs); err != nil {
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
	f.clock.add(2*time.Hour + time.Minute) // half the 4h idle limit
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
	if err := f.reader.QueryRow(ctx, `SELECT remote_error FROM host_pdw_tokens`).Scan(&remoteErr); err != nil || remoteErr == "" || strings.Contains(remoteErr, adminSecret) {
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
	f.clock.add(3 * time.Hour)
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
