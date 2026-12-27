package db_test

import (
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

// The V2 run-credential and gateway tables: run_credentials (the irt_ root), derived_credentials
// (everything minted from it, igt_ included), secret_events (the broker's append-only audit), the
// gateway's request, login-state, affinity and egress tables, and model_prices; with the usage and
// health views over them. Nothing in the app writes them yet.

var gatewayTables = []string{
	"run_credentials", "derived_credentials", "secret_events", "gateway_requests",
	"gateway_login_state", "gateway_affinity", "gateway_egress", "gateway_budget_events", "gateway_revocations",
	"gateway_login_holds",
}

var gatewayViews = []string{"run_llm_usage", "workflow_llm_usage", "login_llm_usage_hourly", "gateway_health",
	"gateway_token_budgets", "run_gateway_budgets", "gateway_holds"}

type gatewayRows struct {
	run, login, credential, gateway string
}

// seedGateway writes one row in every V2 table for account id (hosts are name-host), as the owner.
func seedGateway(t *testing.T, d dbtest.DB, id int64, name string) gatewayRows {
	t.Helper()
	host := name + "-host"
	var r gatewayRows
	var wf string
	one := func(q string, dst *string, args ...any) {
		t.Helper()
		if dst == nil {
			if _, err := d.Owner.Exec(ctx, q, args...); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
			return
		}
		if err := d.Owner.QueryRow(ctx, q, args...).Scan(dst); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	one(`INSERT INTO workflows (account_id, name, version, created_at, updated_at) VALUES ($1, $2 || ' task', 1, now(), now()) RETURNING id::text`, &wf, id, name)
	one(`INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at) VALUES ($1, 1, $2, '{"steps":[]}'::jsonb, now())`, nil, wf, id)
	one(`INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at)
		VALUES ($1, $2, 1, $3, 'Run', 'in', 'running', now(), now()) RETURNING id::text`, &r.run, id, wf, host)
	one(`INSERT INTO broker_provider_logins (account_id, provider, login, sealed, access_expires_at, enrolled_at, updated_at)
		VALUES ($1, 'claude', $2 || '@example.com', '\x00'::bytea, now() + interval '1 hour', now(), now()) RETURNING id::text`, &r.login, id, name)
	one(`INSERT INTO run_credentials (account_id, run_id, host, container_id, generation, token_hash, scopes, hard_expires_at)
		VALUES ($1, $2, $3, 'c-' || $4, 1, sha256(convert_to('irt-' || $4, 'UTF8')), '{workflow,secret}', now() + interval '24 hours') RETURNING id::text`,
		&r.credential, id, r.run, host, name)
	one(`INSERT INTO derived_credentials (account_id, run_credential_id, kind, host, token_hash, delivery, providers, routes, expires_at,
		cap_tokens, cap_source)
		VALUES ($1, $2, 'gateway', $3, sha256(convert_to('igt-' || $4, 'UTF8')), 'exec_env', '{claude}', '{pdw}', now() + interval '1 hour',
		5000000, 'default') RETURNING id::text`,
		&r.gateway, id, r.credential, host, name)
	one(`INSERT INTO secret_events (account_id, kind, run_id, run_credential_id, host, container_id, secret_name, delivery)
		VALUES ($1, 'fetch', $2, $3, $4, 'c-' || $5, 'example/API_KEY', 'tmpfs_file')`, nil, id, r.run, r.credential, host, name)
	one(`INSERT INTO gateway_requests (account_id, run_id, agent_id, host, provider, login_id, model, path, status,
		input_tokens, cache_write_tokens, cache_read_tokens, output_tokens, reasoning_tokens, bytes_up, bytes_down, started_at, ttfb_ms, duration_ms)
		VALUES ($1, $2, 'agent', $3, 'claude', $4, 'claude-test', '/v1/messages', 200, 1000000, 0, 0, 1000000, 0, 10, 20, now(), 100, 900)`,
		nil, id, r.run, host, r.login)
	one(`INSERT INTO gateway_login_state (login_id, account_id, cooling_until, last_headers, last_seen_at)
		VALUES ($1, $2, NULL, '{"anthropic-ratelimit-unified-5h-utilization":"0.2"}'::jsonb, now())`, nil, r.login, id)
	one(`INSERT INTO gateway_login_holds (login_id, account_id, scope, name, held_until, source) VALUES ($1, $2, 'model', 'gemini-x', now(), 'default')`, nil, r.login, id)
	one(`INSERT INTO gateway_affinity (account_id, provider, run_id, session_key, login_id, expires_at)
		VALUES ($1, 'claude', $2, 'session-1', $3, now() + interval '1 day')`, nil, id, r.run, r.login)
	one(`INSERT INTO gateway_egress (account_id, run_id, host, host_sni, minute, bytes_up, bytes_down, connections)
		VALUES ($1, $2, $3, 'registry.npmjs.org', date_trunc('minute', now()), 5, 50, 1)`, nil, id, r.run, host)
	one(`INSERT INTO gateway_budget_events (account_id, credential_id, run_id, host, provider, action, used_tokens, cap_tokens)
		VALUES ($1, $2, $3, $4, 'claude', 'waiting_budget', 2000000, 5000000)`, nil, id, r.gateway, r.run, host)
	one(`INSERT INTO gateway_revocations (account_id, run_id, hard, credentials) VALUES ($1, $2, false, 1)`, nil, id, r.run)
	return r
}

func TestGatewaySchemaIsAccountScoped(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	_, ann, bob := twoAccounts(t, d)
	seedGateway(t, d, 1, "ann")
	seedGateway(t, d, 2, "bob")
	if _, err := d.Owner.Exec(ctx, `INSERT INTO model_prices (provider, model, effective_from, input_usd_per_mtok, output_usd_per_mtok)
		VALUES ('claude', 'claude-test', now() - interval '1 day', 3, 15)`); err != nil {
		t.Fatal(err)
	}
	if err := db.CheckContract(ctx, d.Owner, d.Readonly); err != nil {
		t.Fatalf("contract: %v", err)
	}
	for _, acct := range []struct {
		name string
		id   string
		pool *pgxpool.Pool
	}{{"ann", "1", ann}, {"bob", "2", bob}} {
		for _, rel := range append(append([]string{}, gatewayTables...), gatewayViews...) {
			got := strings1(t, acct.pool, "SELECT DISTINCT account_id::text FROM "+rel)
			if len(got) != 1 || got[0] != acct.id {
				t.Errorf("%s reads account ids %v from %s, want only [%s]", acct.name, got, rel, acct.id)
			}
		}
		// Prices are list prices, the same for everyone.
		if got := strings1(t, acct.pool, "SELECT model FROM model_prices WHERE model = 'claude-test'"); len(got) != 1 {
			t.Errorf("%s reads model_prices %v, want the one row", acct.name, got)
		}
		// And no account writes any of it.
		for _, q := range []string{
			"DELETE FROM secret_events",
			"UPDATE run_credentials SET revoked_at = now(), revoke_reason = 'manual'",
			"INSERT INTO model_prices (provider, model, effective_from) VALUES ('x', 'y', now())",
		} {
			if _, err := acct.pool.Exec(ctx, q); err == nil {
				t.Errorf("%s ran %q", acct.name, q)
			}
		}
	}
	// The shared read-only role reads as no account.
	for _, rel := range append(append([]string{}, gatewayTables...), gatewayViews...) {
		if got := strings1(t, d.Readonly, "SELECT account_id::text FROM "+rel); len(got) != 0 {
			t.Errorf("read-only role reads %v from %s, want none", got, rel)
		}
	}
}

// No table stores a request or response body, or a token's value: tokens are SHA-256 hashes, and
// every other column named for tokens is a count.
func TestGatewaySchemaStoresNoBodiesOrTokens(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	tables := append(append([]string{}, gatewayTables...), "model_prices")
	rows, err := d.Owner.Query(ctx, `SELECT table_name, column_name, data_type FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name = ANY ($1) ORDER BY 1, 2`, tables)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	seen := map[string]bool{}
	for rows.Next() {
		var table, column, typ string
		if err := rows.Scan(&table, &column, &typ); err != nil {
			t.Fatal(err)
		}
		seen[table] = true
		c := strings.ToLower(column)
		switch {
		case strings.Contains(c, "body"), strings.Contains(c, "secret_value"), strings.Contains(c, "ciphertext"),
			strings.Contains(c, "sealed"), c == "token", c == "value", c == "password":
			t.Errorf("%s.%s may hold a body or a secret", table, column)
		case c == "token_hash":
			if typ != "bytea" {
				t.Errorf("%s.token_hash is %s, want bytea", table, typ)
			}
		case strings.Contains(c, "token") && !strings.HasSuffix(c, "_tokens"):
			t.Errorf("%s.%s names a token but is not a count or a hash", table, column)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	for _, table := range tables {
		if !seen[table] {
			t.Errorf("table %s missing", table)
		}
	}
	// A token hash is a SHA-256, never a token.
	if _, err := d.Owner.Exec(ctx, `INSERT INTO derived_credentials (account_id, kind, host, token_hash, delivery)
		VALUES (1, 'gateway', 'h', convert_to('igt_plaintext', 'UTF8'), 'exec_env')`); err == nil {
		t.Error("derived_credentials took a token_hash that is not 32 bytes")
	}
}

func TestSecretEventsAreAppendOnly(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	twoAccounts(t, d)
	seedGateway(t, d, 1, "ann")
	for _, q := range []string{
		"UPDATE secret_events SET secret_name = 'other'",
		"DELETE FROM secret_events",
		"TRUNCATE secret_events",
	} {
		if _, err := d.Owner.Exec(ctx, q); err == nil {
			t.Errorf("owner ran %q on the append-only audit", q)
		}
	}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO secret_events (account_id, kind, secret_name, delivery, destination, use_count, first_use_at, last_use_at)
		VALUES (1, 'proxy_use', 'example/API_KEY', 'proxy', 'api.example.com', 12, now() - interval '1 minute', now())`); err != nil {
		t.Fatalf("append: %v", err)
	}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO secret_events (account_id, kind) VALUES (1, 'peek')`); err == nil {
		t.Error("secret_events took an unknown kind")
	}
	var n int
	if err := d.Owner.QueryRow(ctx, `SELECT count(*) FROM secret_events WHERE account_id = 1`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("ann has %d secret events (%v), want 2", n, err)
	}
	// An account that is deleted takes its audit with it.
	if _, err := d.Owner.Exec(ctx, `DELETE FROM accounts WHERE id = 1`); err != nil {
		t.Fatalf("delete account: %v", err)
	}
	if err := d.Owner.QueryRow(ctx, `SELECT count(*) FROM secret_events WHERE account_id = 1`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("deleted account keeps %d secret events (%v)", n, err)
	}
}

func TestRunCredentialConstraints(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	twoAccounts(t, d)
	r := seedGateway(t, d, 1, "ann")
	fails := func(what, q string, args ...any) {
		t.Helper()
		if _, err := d.Owner.Exec(ctx, q, args...); err == nil {
			t.Errorf("%s: %q succeeded", what, q)
		}
	}
	works := func(what, q string, args ...any) {
		t.Helper()
		if _, err := d.Owner.Exec(ctx, q, args...); err != nil {
			t.Errorf("%s: %v", what, err)
		}
	}
	mint := `INSERT INTO run_credentials (account_id, run_id, host, container_id, generation, token_hash, hard_expires_at)
		VALUES (1, $1, 'ann-host', $2, $3, sha256(convert_to($2, 'UTF8')), now() + interval '1 hour')`
	fails("a second live credential for the run", mint, r.run, "c-other", 2)
	fails("a revoke without a reason", `UPDATE run_credentials SET revoked_at = now() WHERE id = $1`, r.credential)
	fails("an unknown revoke reason", `UPDATE run_credentials SET revoked_at = now(), revoke_reason = 'bored' WHERE id = $1`, r.credential)
	works("revoke on a new generation", `UPDATE run_credentials SET revoked_at = now(), revoke_reason = 'generation' WHERE id = $1`, r.credential)
	works("mint the next generation once the old is revoked", mint, r.run, "c-next", 2)
	fails("a token hash used twice", mint, r.run, "c-next", 3)

	for _, kind := range []string{"gateway", "pdw_token", "github_installation", "vault_secret", "human_secret", "provider_access", "pg_role", "ssh_cert"} {
		works("derived kind "+kind, `INSERT INTO derived_credentials (account_id, run_credential_id, kind, upstream_ref, delivery)
			VALUES (1, $1, $2, 'ref', 'proxy')`, r.credential, kind)
	}
	fails("an unknown derived kind", `INSERT INTO derived_credentials (account_id, run_credential_id, kind, delivery) VALUES (1, $1, 'magic', 'proxy')`, r.credential)
	fails("an unknown delivery", `INSERT INTO derived_credentials (account_id, run_credential_id, kind, delivery) VALUES (1, $1, 'pdw_token', 'postcard')`, r.credential)
	works("a host-scoped gateway token, no run", `INSERT INTO derived_credentials (account_id, kind, host, token_hash, delivery, budget_usd)
		VALUES (1, 'gateway', 'ann-host', sha256(convert_to('host-igt', 'UTF8')), 'exec_env', 5)`)
	fails("a host-scoped token of another kind", `INSERT INTO derived_credentials (account_id, kind, host, delivery) VALUES (1, 'pdw_token', 'ann-host', 'proxy')`)
	fails("a gateway token with neither run nor host", `INSERT INTO derived_credentials (account_id, kind, delivery) VALUES (1, 'gateway', 'exec_env')`)
	works("a static secret is marked exposed, not revoked", `UPDATE derived_credentials SET revoked_at = now(), revoke_result = 'exposed' WHERE kind = 'vault_secret'`)
	works("a failed upstream revoke says why", `UPDATE derived_credentials SET revoked_at = now(), revoke_result = 'failed:timeout' WHERE kind = 'pdw_token'`)
	fails("an unknown revoke result", `UPDATE derived_credentials SET revoked_at = now(), revoke_result = 'meh' WHERE kind = 'pg_role'`)
	fails("a revoke result with no revoke", `UPDATE derived_credentials SET revoke_result = 'ok' WHERE kind = 'ssh_cert'`)

	works("a second affinity binding for another session", `INSERT INTO gateway_affinity (account_id, provider, run_id, session_key, login_id, expires_at)
		VALUES (1, 'claude', $1, 'session-2', $2, now() + interval '1 day')`, r.run, r.login)
	fails("a session bound twice", `INSERT INTO gateway_affinity (account_id, provider, run_id, session_key, login_id, expires_at)
		VALUES (1, 'claude', $1, 'session-2', $2, now() + interval '1 day')`, r.run, r.login)
	fails("an affinity with neither run nor host", `INSERT INTO gateway_affinity (account_id, provider, session_key, login_id, expires_at)
		VALUES (1, 'claude', 's', $1, now())`, r.login)
	fails("an egress row off the minute", `INSERT INTO gateway_egress (account_id, run_id, host, host_sni, minute) VALUES (1, $1, 'ann-host', 'x.example', '2026-12-04 10:00:30+00')`, r.run)
	fails("a negative token count", `INSERT INTO gateway_requests (account_id, host, provider, status, input_tokens, started_at) VALUES (1, 'ann-host', 'claude', 200, -1, now())`)
}

func TestGatewayUsageViews(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	_, ann, _ := twoAccounts(t, d)
	r := seedGateway(t, d, 1, "ann")
	seedGateway(t, d, 2, "bob")
	for _, q := range []string{
		// The old price, then the one in effect.
		`INSERT INTO model_prices (provider, model, effective_from, input_usd_per_mtok, cache_write_usd_per_mtok, cache_read_usd_per_mtok, output_usd_per_mtok)
		 VALUES ('claude', 'claude-test', now() - interval '30 days', 100, 100, 100, 100),
		        ('claude', 'claude-test', now() - interval '1 day', 3, 3.75, 0.3, 15)`,
		// A second request on the same run and model: a 429 with half a million cache reads.
		`INSERT INTO gateway_requests (account_id, run_id, host, provider, login_id, model, path, status, error_type,
		  cache_read_tokens, started_at, ttfb_ms, duration_ms)
		 SELECT 1, $1::uuid, 'ann-host', 'claude', $2::uuid, 'claude-test', '/v1/messages', 429, 'rate_limited', 500000, now(), 300, 300`,
		// A model with no price.
		`INSERT INTO gateway_requests (account_id, run_id, host, provider, login_id, model, status, output_tokens, started_at, ttfb_ms)
		 SELECT 1, $1::uuid, 'ann-host', 'claude', $2::uuid, 'claude-unpriced', 200, 10, now(), 100`,
	} {
		args := []any{}
		if strings.Contains(q, "$1") {
			args = []any{r.run, r.login}
		}
		if _, err := d.Owner.Exec(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}

	var requests, errors, input, cacheRead, output int64
	var cost float64
	if err := ann.QueryRow(ctx, `SELECT requests, errors, input_tokens, cache_read_tokens, output_tokens, est_cost_usd
		FROM run_llm_usage WHERE run_id = $1 AND provider = 'claude' AND model = 'claude-test'`, r.run).
		Scan(&requests, &errors, &input, &cacheRead, &output, &cost); err != nil {
		t.Fatal(err)
	}
	// 1M input at $3 + 1M output at $15 + 0.5M cache reads at $0.30 = $18.15.
	if requests != 2 || errors != 1 || input != 1_000_000 || cacheRead != 500_000 || output != 1_000_000 || math.Abs(cost-18.15) > 1e-6 {
		t.Errorf("run_llm_usage = %d requests, %d errors, %d in, %d cache read, %d out, $%v", requests, errors, input, cacheRead, output, cost)
	}
	var unpriced *float64
	if err := ann.QueryRow(ctx, `SELECT est_cost_usd FROM run_llm_usage WHERE run_id = $1 AND model = 'claude-unpriced'`, r.run).Scan(&unpriced); err != nil {
		t.Fatal(err)
	}
	if unpriced != nil {
		t.Errorf("an unpriced model costs %v, want NULL", *unpriced)
	}

	var runs int64
	var name string
	if err := ann.QueryRow(ctx, `SELECT workflow_name, runs, requests, est_cost_usd FROM workflow_llm_usage WHERE model = 'claude-test'`).
		Scan(&name, &runs, &requests, &cost); err != nil {
		t.Fatal(err)
	}
	if name != "ann task" || runs != 1 || requests != 2 || math.Abs(cost-18.15) > 1e-6 {
		t.Errorf("workflow_llm_usage = %q, %d runs, %d requests, $%v", name, runs, requests, cost)
	}

	var login string
	var rateLimited int64
	if err := ann.QueryRow(ctx, `SELECT login, sum(requests)::bigint, sum(rate_limited)::bigint FROM login_llm_usage_hourly
		WHERE login_id = $1 GROUP BY login`, r.login).Scan(&login, &requests, &rateLimited); err != nil {
		t.Fatal(err)
	}
	if login != "ann@example.com" || requests != 3 || rateLimited != 1 {
		t.Errorf("login_llm_usage_hourly = %q, %d requests, %d rate limited", login, requests, rateLimited)
	}

	var p50, p95 float64
	var rate float64
	var cooling bool
	if err := ann.QueryRow(ctx, `SELECT requests_1h, errors_1h, error_rate_1h, ttfb_p50_ms, ttfb_p95_ms, cooling
		FROM gateway_health WHERE login_id = $1`, r.login).Scan(&requests, &errors, &rate, &p50, &p95, &cooling); err != nil {
		t.Fatal(err)
	}
	if requests != 3 || errors != 1 || math.Abs(rate-1.0/3) > 1e-6 || p50 != 100 || p95 < 279 || cooling {
		t.Errorf("gateway_health = %d requests, %d errors, rate %v, p50 %v, p95 %v, cooling %v", requests, errors, rate, p50, p95, cooling)
	}
	if _, err := d.Owner.Exec(ctx, `UPDATE gateway_login_state SET cooling_until = now() + interval '5 minutes' WHERE login_id = $1`, r.login); err != nil {
		t.Fatal(err)
	}
	if err := ann.QueryRow(ctx, `SELECT cooling FROM gateway_health WHERE login_id = $1`, r.login).Scan(&cooling); err != nil || !cooling {
		t.Errorf("a cooling login reads cooling = %v (%v)", cooling, err)
	}
	holds := func() string {
		t.Helper()
		var s string
		if err := ann.QueryRow(ctx, `SELECT coalesce(string_agg(concat_ws(' ', g->>'scope', g->>'name', g->>'source'), ', '), '')
			FROM gateway_health, jsonb_array_elements(holds) g WHERE login_id = $1`, r.login).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	if got := holds(); got != "" {
		t.Errorf("an ended hold shows as %q", got)
	}
	for _, q := range []string{
		`UPDATE gateway_login_holds SET held_until = now() + interval '5 minutes' WHERE login_id = $1`,
		// No reading confirms this one, so it is not in force.
		`INSERT INTO gateway_login_holds (login_id, account_id, scope, name, held_until, source, window_id)
			SELECT id, account_id, 'group', 'gemini', now() + interval '1 hour', 'meter', 'gemini/5h' FROM broker_provider_logins WHERE id = $1`,
	} {
		if _, err := d.Owner.Exec(ctx, q, r.login); err != nil {
			t.Fatal(err)
		}
	}
	if got := holds(); got != "model gemini-x default" {
		t.Errorf("gateway_health's holds = %q", got)
	}
	// A group is held by the meter alone, and a model never is.
	for _, bad := range []string{`'group', 'claude-gpt', now(), 'default', ''`, `'model', 'm', now(), 'meter', 'gemini/5h'`, `'group', 'claude-gpt', now(), 'meter', ''`} {
		if _, err := d.Owner.Exec(ctx, `INSERT INTO gateway_login_holds (login_id, account_id, scope, name, held_until, source, window_id)
			SELECT id, account_id, `+bad+` FROM broker_provider_logins WHERE id = $1`, r.login); err == nil {
			t.Errorf("a hold of %s was taken", bad)
		}
	}
	if got := strings1(t, ann, fmt.Sprintf(`SELECT login FROM gateway_health WHERE login_id <> '%s'`, r.login)); len(got) != 0 {
		t.Errorf("ann's gateway_health shows other logins %v", got)
	}
}
