package web

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/accounts"
)

func TestSQLReadTokenLifecycleAndReadOnlyEnforcement(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	ctx := t.Context()

	// Seed a second account (bob) to verify RLS isolation, and a bot + transcript for ann.
	bob := extraAccountFor(t, h, "bob")
	var ownerID int64
	if err := d.Owner.QueryRow(ctx, `SELECT id FROM accounts WHERE id <> $1 ORDER BY id LIMIT 1`, bob.ID).Scan(&ownerID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO bots (account_id, slug, name, provider, model, bg_provider, bg_model, runtime)
		VALUES ($1, 'ann-bot', 'Ann Bot', 'claude', 'm', 'claude', 'm', 'paseo'),
		       ($2, 'bob-bot', 'Bob Bot', 'claude', 'm', 'claude', 'm', 'paseo')`, ownerID, bob.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO host_keys (host, account_id, key_hash, created_at) VALUES ('host-1', $1, 'h1', now())`, ownerID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO hosts (name, last_seen, connected) VALUES ('host-1', now(), true)`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO transcripts (host, agent_id, epoch, synced_at) VALUES ('host-1', 'ag-1', 'e1', now())`); err != nil {
		t.Fatal(err)
	}

	// 1. Create a read-only SQL token via the browser session route.
	rec := call(t, h, http.MethodPost, "/api/sql-tokens", `{"name":"Analytics sync","ttl_days":90}`, sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /api/sql-tokens: %d %s", rec.Code, rec.Body)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", cc)
	}
	var created struct {
		ID     string `json:"id"`
		Name   string `json:"name"`
		Prefix string `json:"prefix"`
		Token  string `json:"token"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.ID == "" || created.Name != "Analytics sync" || !strings.HasPrefix(created.Token, "isql_") || !strings.HasPrefix(created.Token, created.Prefix) {
		t.Fatalf("unexpected created token: %+v", created)
	}

	// Verify it appears in /account UI and sql_read_token_status (without its hash).
	page := call(t, h, http.MethodGet, "/account", "", nil)
	if page.Code != http.StatusOK || !strings.Contains(page.Body.String(), "Analytics sync") || !strings.Contains(page.Body.String(), created.Prefix) {
		t.Fatalf("/account missing created SQL token (status=%d)", page.Code)
	}
	if strings.Contains(page.Body.String(), created.Token) {
		t.Fatalf("/account leaked raw SQL token")
	}

	bearer := map[string]string{
		"Authorization": "Bearer " + created.Token,
		"Content-Type":  "application/json",
	}

	// 2. Token reads ann's bots, bot_turns, bot_messages, transcripts and bot_llm_usage via POST and GET /api/sql,
	//    and sees only ann's rows (never bob's).
	sqlRec := call(t, anon(h), http.MethodPost, "/api/sql", `{"query":"SELECT slug FROM bots ORDER BY slug"}`, bearer)
	if sqlRec.Code != http.StatusOK {
		t.Fatalf("POST /api/sql with SQL token: %d %s", sqlRec.Code, sqlRec.Body)
	}
	if !strings.Contains(sqlRec.Body.String(), `"ann-bot"`) || strings.Contains(sqlRec.Body.String(), `"bob-bot"`) {
		t.Fatalf("RLS violation or missing row: %s", sqlRec.Body)
	}
	getRec := call(t, anon(h), http.MethodGet, "/api/sql?q=SELECT+agent_id+FROM+transcripts", "", map[string]string{
		"Authorization": "Bearer " + created.Token,
	})
	if getRec.Code != http.StatusOK || !strings.Contains(getRec.Body.String(), `"ag-1"`) {
		t.Fatalf("GET /api/sql transcripts: %d %s", getRec.Code, getRec.Body)
	}

	// 3. SQL writes are refused by Postgres read-only role.
	for _, mut := range []string{
		"DELETE FROM bots",
		"UPDATE bots SET name = 'pwned'",
		"INSERT INTO bots (account_id, slug, name, provider, model, bg_provider, bg_model, runtime) VALUES (1, 'x', 'x', 'claude', 'm', 'claude', 'm', 'paseo')",
		"CREATE TABLE evil (id int)",
	} {
		r := call(t, anon(h), http.MethodPost, "/api/sql", `{"query":`+jsonQuote(mut)+`}`, bearer)
		if r.Code == http.StatusOK {
			t.Errorf("SQL write %q succeeded with read-only SQL token: %s", mut, r.Body)
		}
	}

	// 4. Non-SQL endpoints refuse the read-only SQL token (both read and write routes, host-key routes, token management).
	for _, tc := range []struct {
		method, path, body string
	}{
		{http.MethodGet, "/api/hosts", ""},
		{http.MethodGet, "/api/usage", ""},
		{http.MethodGet, "/api/hosts/resources", ""},
		{http.MethodPost, "/api/sql-tokens", `{"name":"nested"}`},
		{http.MethodPost, "/api/sql-tokens/" + created.ID + "/revoke", `{}`},
		{http.MethodPost, "/api/gateway-tokens", `{"name":"x","host":"host-1","providers":["claude"]}`},
		{http.MethodPost, "/api/v2/hosts/gateway-tokens", `{"providers":["claude"]}`},
		{http.MethodPost, "/api/hosts/host-1/commands", `{}`},
		{http.MethodPost, "/api/bots", `{}`},
		{http.MethodPost, "/api/workflow-runs", `{}`},
	} {
		hdrs := map[string]string{"Authorization": "Bearer " + created.Token}
		if tc.body != "" {
			hdrs["Content-Type"] = "application/json"
		}
		r := call(t, anon(h), tc.method, tc.path, tc.body, hdrs)
		if r.Code != http.StatusUnauthorized {
			t.Errorf("%s %s with SQL token = %d, want 401 (%s)", tc.method, tc.path, r.Code, r.Body)
		}
	}

	// 5. Revoking the token stops it immediately.
	rev := call(t, h, http.MethodPost, "/api/sql-tokens/"+created.ID+"/revoke", `{}`, sameOriginFetch)
	if rev.Code != http.StatusOK {
		t.Fatalf("revoke SQL token: %d %s", rev.Code, rev.Body)
	}
	afterRevoke := call(t, anon(h), http.MethodPost, "/api/sql", `{"query":"SELECT 1"}`, bearer)
	if afterRevoke.Code != http.StatusUnauthorized {
		t.Fatalf("revoked SQL token accepted on /api/sql: %d %s", afterRevoke.Code, afterRevoke.Body)
	}
}

// A new password ends the account's read-only SQL tokens with its sessions and MCP tokens, and the audit
// log says how many. A refused change ends none, and no other account's token is touched.
func TestChangingThePasswordRevokesSQLReadTokens(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	ts := h.(*testServer)
	ctx := t.Context()
	bob := extraAccountFor(t, h, "bob")
	create := func(a accounts.Account, name string) accounts.SQLReadToken {
		t.Helper()
		tok, err := ts.store.CreateSQLReadToken(ctx, a, name, 0)
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	one, two, old, bobs := create(ts.acct, "one"), create(ts.acct, "two"), create(ts.acct, "old"), create(bob, "bobs")
	if ok, err := ts.store.RevokeSQLReadToken(ctx, ts.acct, old.ID); err != nil || !ok {
		t.Fatalf("revoke: %v %v", ok, err)
	}
	const earlier = "2026-01-02 03:04:05+00"
	if _, err := d.Owner.Exec(ctx, "UPDATE sql_read_tokens SET created_at = $2::text::timestamptz, revoked_at = $2::text::timestamptz WHERE id = $1", old.ID, earlier); err != nil {
		t.Fatal(err)
	}
	reads := func(tok accounts.SQLReadToken, want int) {
		t.Helper()
		rec := call(t, anon(h), http.MethodPost, "/api/sql", q("SELECT 1"), map[string]string{"Authorization": "Bearer " + tok.Token})
		if rec.Code != want {
			t.Errorf("token %s reads %d %s, want %d", tok.Name, rec.Code, rec.Body, want)
		}
	}
	change := func(current string, want int) {
		t.Helper()
		rec := call(t, h, http.MethodPut, "/api/account/password", `{"current":"`+current+`","password":"a brand new password"}`, sameOriginFetch)
		if rec.Code != want {
			t.Fatalf("change password: %d %s, want %d", rec.Code, rec.Body, want)
		}
		for _, c := range rec.Result().Cookies() {
			ts.shared.Cookie = c // the browser that changed it stays signed in
		}
	}

	if page := call(t, h, http.MethodGet, "/account", "", nil).Body.String(); !strings.Contains(page, "revokes all MCP tokens and read-only SQL tokens") {
		t.Error("the password form does not say that it revokes SQL tokens")
	}
	change("not the password", http.StatusUnauthorized)
	reads(one, http.StatusOK)
	reads(two, http.StatusOK)

	change(testPassword, http.StatusNoContent)
	reads(one, http.StatusUnauthorized)
	reads(two, http.StatusUnauthorized)
	reads(old, http.StatusUnauthorized)
	reads(bobs, http.StatusOK)

	var kept bool
	if err := d.Owner.QueryRow(ctx, "SELECT revoked_at = $2::text::timestamptz FROM sql_read_tokens WHERE id = $1", old.ID, earlier).Scan(&kept); err != nil || !kept {
		t.Errorf("a token revoked before keeps when it was: %v %v", kept, err)
	}
	var counted string
	if err := d.Owner.QueryRow(ctx, `SELECT coalesce(data->'deleted_counts'->>'sql_read_tokens', 'none') FROM audit
		WHERE account_id = $1 AND action = 'account.password_change' AND result = 'done'`, ts.acct.ID).Scan(&counted); err != nil || counted != "2" {
		t.Errorf("the audit row counts %s SQL tokens, want 2 (%v)", counted, err)
	}
	if page := call(t, h, http.MethodGet, "/audit", "", nil).Body.String(); !strings.Contains(page, "2 read-only SQL tokens") {
		t.Error("/audit does not say how many SQL tokens went")
	}
}
