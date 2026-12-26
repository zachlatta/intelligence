package db_test

import (
	"math"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
)

// Cache writes read by TTL in gateway_requests and in each usage view, and an hour's cost their
// list price, 1.6 times the 5-minute write's (2 and 1.25 times the input price).
func TestCacheWritesByTTL(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	_, ann, _ := twoAccounts(t, d)
	r := seedGateway(t, d, 1, "ann")
	for _, q := range []string{
		`INSERT INTO model_prices (provider, model, effective_from, input_usd_per_mtok, cache_write_usd_per_mtok, output_usd_per_mtok)
			VALUES ('claude', 'claude-cache-test', now() - interval '1 day', 4, 5, 20)`,
		`INSERT INTO gateway_requests (account_id, run_id, host, provider, login_id, model, path, status, cache_write_tokens,
			cache_write_5m_tokens, cache_write_1h_tokens, started_at)
			SELECT account_id, run_id, host, provider, login_id, 'claude-cache-test', path, 200, 3000000, 1000000, 2000000, started_at FROM gateway_requests`,
	} {
		if _, err := d.Owner.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	for _, rel := range []string{"run_llm_usage", "workflow_llm_usage"} {
		var all, m5, h1 int64
		var cost float64
		if err := ann.QueryRow(ctx, `SELECT cache_write_tokens, cache_write_5m_tokens, cache_write_1h_tokens, est_cost_usd::float8 FROM `+rel+
			` WHERE model = 'claude-cache-test'`).Scan(&all, &m5, &h1, &cost); err != nil {
			t.Fatalf("%s: %v", rel, err)
		}
		if all != 3000000 || m5 != 1000000 || h1 != 2000000 || math.Abs(cost-(5+2*8)) > 1e-6 {
			t.Errorf("%s: writes %d = %d + %d, cost %v, want 3000000 = 1000000 + 2000000, 21", rel, all, m5, h1, cost)
		}
	}
	for _, q := range []string{
		`SELECT cache_write_5m_tokens, cache_write_1h_tokens FROM login_llm_usage_hourly WHERE login_id = '` + r.login + `'`,
		`SELECT cache_write_5m_tokens, cache_write_1h_tokens FROM gateway_request_agents WHERE model = 'claude-cache-test'`,
	} {
		var m5, h1 int64
		if err := ann.QueryRow(ctx, q).Scan(&m5, &h1); err != nil || m5 != 1000000 || h1 != 2000000 {
			t.Errorf("%s: %d, %d (%v)", q, m5, h1, err)
		}
	}
	if _, err := ann.Exec(ctx, `SELECT cache_write_5m_tokens, cache_write_1h_tokens FROM bot_llm_usage`); err != nil {
		t.Errorf("bot_llm_usage: %v", err)
	}
	if _, err := d.Owner.Exec(ctx, `UPDATE gateway_requests SET cache_write_1h_tokens = -1`); err == nil {
		t.Error("a negative count was stored")
	}
}
