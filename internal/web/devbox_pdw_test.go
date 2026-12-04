package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/pdwtokens"
)

// A host the broker leases to with PDW access gets an ephemeral PDW token in its lease sync, the
// same one on each sync; any other host gets none.
func TestBrokerSyncDeliversPDWTokenToLeaseHosts(t *testing.T) {
	t.Parallel()
	var minted atomic.Int32
	pdw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/auth/tokens" || r.Header.Get("Authorization") != "Bearer intelligence:pdw-admin" {
			http.Error(w, "no", http.StatusForbidden)
			return
		}
		n := minted.Add(1)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"token": "pdw_tok_secret", "info": map[string]any{"id": "tok", "expires_at": time.Now().Add(time.Duration(n) * time.Hour)}})
	}))
	t.Cleanup(pdw.Close)
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v", func(c *Config) {
		c.SecretBox = testSecretBox(t)
		c.DevboxPDW = &pdwtokens.Config{BaseURL: pdw.URL, AdminToken: "pdw-admin", TTL: 24 * time.Hour, IdleTimeout: 4 * time.Hour}
	})
	boxKey := keyOf(t, h, "pdw-box")
	otherKey := keyOf(t, h, "other-host")
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO broker_lease_hosts (account_id, host, kind, providers, lease_hours, enabled, pdw, created_at, updated_at)
		VALUES ($1, 'pdw-box', 'devbox', '{}', 24, true, true, now(), now())`, h.acct.ID); err != nil {
		t.Fatal(err)
	}
	sync := func(key string) hostclient.LeaseBundle {
		t.Helper()
		rec := call(t, anon(h), http.MethodPost, "/api/broker/leases/sync", `{}`, map[string]string{"Authorization": "Bearer " + key})
		if rec.Code != http.StatusOK {
			t.Fatalf("sync: %d %s", rec.Code, rec.Body)
		}
		var b hostclient.LeaseBundle
		if err := json.Unmarshal(rec.Body.Bytes(), &b); err != nil {
			t.Fatal(err)
		}
		return b
	}
	for range 2 {
		b := sync(boxKey)
		if b.PDW == nil || b.PDW.Token != "pdw_tok_secret" || b.PDW.BaseURL != pdw.URL || b.PDW.ClientName != "pdw-box" {
			t.Fatalf("lease host's PDW = %+v", b.PDW)
		}
	}
	if n := minted.Load(); n != 1 {
		t.Fatalf("minted %d tokens for two syncs", n)
	}
	if b := sync(otherKey); b.PDW != nil {
		t.Fatalf("a host the broker does not lease to got PDW access: %+v", b.PDW)
	}
}

// POST /api/broker/hosts: "pdw" turns a host's PDW access on with its providers kept, and the
// Credentials page's {host, providers} keeps it on.
func TestLeaseHostRouteKeepsOmittedSettings(t *testing.T) {
	t.Parallel()
	h, d := dbServerWithSecrets(t, testSecretBox(t))
	keyOf(t, h, "linux-1")
	read := func() string {
		t.Helper()
		var s string
		if err := d.Owner.QueryRow(t.Context(), `SELECT array_to_string(providers, ',') || ' ' || pdw::text FROM broker_lease_hosts WHERE host = 'linux-1'`).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	for _, step := range []struct{ body, want string }{
		{`{"host":"linux-1","providers":["claude","codex","antigravity"]}`, "claude,codex,antigravity false"},
		{`{"host":"linux-1","pdw":true}`, "claude,codex,antigravity true"},
		{`{"host":"linux-1","providers":["claude","antigravity"]}`, "claude,antigravity true"},
	} {
		rec := call(t, h, http.MethodPost, "/api/broker/hosts", step.body, sameOriginFetch)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", step.body, rec.Code, rec.Body)
		}
		if got := read(); got != step.want {
			t.Fatalf("after %s: %q, want %q", step.body, got, step.want)
		}
	}
}
