package db_test

import (
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
)

// Gateway token caps: each igt_ carries cap_tokens; a run's token counts the whole run, a
// host-scoped token itself; the views show use against the cap, and each workflow's baseline.
func TestGatewayBudgetViews(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	_, ann, bob := twoAccounts(t, d)
	r := seedGateway(t, d, 1, "ann")
	seedGateway(t, d, 2, "bob")
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := d.Owner.Exec(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	// A second request of the run, on no credential: the run's cap counts it all the same.
	exec(`INSERT INTO gateway_requests (account_id, run_id, host, provider, status, cache_read_tokens, input_tokens, started_at)
		VALUES (1, $1, 'ann-host', 'claude', 200, 3000000, 500, now())`, r.run)
	// A host-scoped token with its own cap, and one request on it.
	var hostTok string
	if err := d.Owner.QueryRow(ctx, `INSERT INTO derived_credentials (account_id, kind, host, token_hash, delivery, providers, cap_tokens, cap_source, expires_at)
		VALUES (1, 'gateway', 'ann-host', sha256(convert_to('host-igt', 'UTF8')), 'exec_env', '{claude}', 100, 'requested', now() + interval '1 hour')
		RETURNING id::text`).Scan(&hostTok); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO gateway_requests (account_id, credential_id, host, provider, status, output_tokens, started_at)
		VALUES (1, $1, 'ann-host', 'claude', 200, 150, now())`, hostTok)

	var scope, source string
	var capTokens, used, remaining int64
	var over bool
	if err := ann.QueryRow(ctx, `SELECT scope, cap_tokens, cap_source, used_tokens, remaining_tokens, over_cap
		FROM gateway_token_budgets WHERE credential_id = $1`, r.gateway).Scan(&scope, &capTokens, &source, &used, &remaining, &over); err != nil {
		t.Fatal(err)
	}
	// seedGateway's request: 1M in + 1M out; this one 3M cache reads + 500 in.
	if scope != "run" || capTokens != 5_000_000 || source != "default" || used != 5_000_500 || remaining != 0 || !over {
		t.Errorf("run token budget = %s cap %d (%s) used %d remaining %d over %v", scope, capTokens, source, used, remaining, over)
	}
	if err := ann.QueryRow(ctx, `SELECT scope, cap_tokens, used_tokens, remaining_tokens, over_cap
		FROM gateway_token_budgets WHERE credential_id = $1`, hostTok).Scan(&scope, &capTokens, &used, &remaining, &over); err != nil {
		t.Fatal(err)
	}
	if scope != "credential" || capTokens != 100 || used != 150 || remaining != 0 || !over {
		t.Errorf("host token budget = %s cap %d used %d remaining %d over %v", scope, capTokens, used, remaining, over)
	}

	var live int
	var hard bool
	if err := ann.QueryRow(ctx, `SELECT cap_tokens, used_tokens, over_cap, live_credentials, gateway_revoked_hard
		FROM run_gateway_budgets WHERE run_id = $1`, r.run).Scan(&capTokens, &used, &over, &live, &hard); err != nil {
		t.Fatal(err)
	}
	if capTokens != 5_000_000 || used != 5_000_500 || !over || live != 1 || hard {
		t.Errorf("run_gateway_budgets = cap %d used %d over %v live %d hard %v", capTokens, used, over, live, hard)
	}
	if got := strings1(t, bob, "SELECT credential_id::text FROM gateway_token_budgets WHERE credential_id = '"+hostTok+"'"); len(got) != 0 {
		t.Errorf("bob reads ann's token budget %v", got)
	}

	// The baseline: three succeeded runs of ann's workflow with 10, 20 and 90 tokens: median 20,
	// default cap 60. A running run does not count; under three runs there is no default cap.
	var wf string
	if err := d.Owner.QueryRow(ctx, `SELECT workflow_id::text FROM workflow_runs WHERE id = $1`, r.run).Scan(&wf); err != nil {
		t.Fatal(err)
	}
	addRun := func(tokens int64) {
		t.Helper()
		var id string
		if err := d.Owner.QueryRow(ctx, `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at)
			VALUES (1, $1, 1, 'ann-host', 'Run', 'in', 'succeeded', now(), now()) RETURNING id::text`, wf).Scan(&id); err != nil {
			t.Fatal(err)
		}
		exec(`INSERT INTO gateway_requests (account_id, run_id, host, provider, status, output_tokens, started_at)
			VALUES (1, $1, 'ann-host', 'claude', 200, $2, now())`, id, tokens)
	}
	addRun(10)
	addRun(90)
	var runs, median int64
	var def *int64
	if err := ann.QueryRow(ctx, `SELECT runs, median_tokens, default_cap_tokens FROM workflow_token_baselines WHERE workflow_id = $1`, wf).
		Scan(&runs, &median, &def); err != nil {
		t.Fatal(err)
	}
	if runs != 2 || def != nil {
		t.Errorf("two runs: %d runs, default cap %v, want none", runs, def)
	}
	addRun(20)
	if err := ann.QueryRow(ctx, `SELECT runs, median_tokens, default_cap_tokens FROM workflow_token_baselines WHERE workflow_id = $1`, wf).
		Scan(&runs, &median, &def); err != nil {
		t.Fatal(err)
	}
	if runs != 3 || median != 20 || def == nil || *def != 60 {
		t.Errorf("baseline = %d runs, median %d, default cap %v; want 3, 20, 60", runs, median, def)
	}
	if got := strings1(t, bob, "SELECT workflow_id::text FROM workflow_token_baselines"); len(got) != 0 {
		t.Errorf("bob reads baselines %v", got)
	}
}

// The gateway sums a host-scoped or session token's use by credential_id on every request it
// checks against a cap, so gateway_requests has an index that leads with it.
func TestGatewayRequestsIndexedByCredential(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	var n int
	if err := d.Owner.QueryRow(ctx, `SELECT count(*) FROM pg_index i
		JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = i.indkey[0]
		WHERE i.indrelid = 'gateway_requests'::regclass AND a.attname = 'credential_id'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n == 0 {
		t.Error("no index on gateway_requests leads with credential_id")
	}
}

func TestGatewayBudgetConstraints(t *testing.T) {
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
	works("a run waits on its budget", `UPDATE workflow_runs SET status = 'waiting_budget' WHERE id = $1`, r.run)
	fails("a zero cap", `UPDATE derived_credentials SET cap_tokens = 0 WHERE id = $1`, r.gateway)
	fails("an unknown cap source", `UPDATE derived_credentials SET cap_source = 'guess' WHERE id = $1`, r.gateway)
	fails("a second event for the same run and cap", `INSERT INTO gateway_budget_events (account_id, credential_id, run_id, action, used_tokens, cap_tokens)
		VALUES (1, $1, $2, 'waiting_budget', 1, 5000000)`, r.gateway, r.run)
	works("an event for a raised cap", `INSERT INTO gateway_budget_events (account_id, credential_id, run_id, action, used_tokens, cap_tokens)
		VALUES (1, $1, $2, 'waiting_budget', 1, 9000000)`, r.gateway, r.run)
	fails("an unknown action", `INSERT INTO gateway_budget_events (account_id, credential_id, action, used_tokens, cap_tokens)
		VALUES (1, $1, 'shrug', 1, 1)`, r.gateway)
}
