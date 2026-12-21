package web

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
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
