package db_test

import (
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

func TestModelPricesSeededAndUsedByUsageViews(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	_, ann, bob := twoAccounts(t, d)

	if err := db.CheckContract(ctx, d.Owner, d.Readonly); err != nil {
		t.Fatalf("contract: %v", err)
	}

	type wantPrice struct {
		provider, model              string
		in, cacheWrite, cacheRead, o float64
	}
	want := []wantPrice{
		{"claude", "claude-opus-5-6", 4.0, 5.0, 0.20, 20.0},
		{"claude", "claude-opus-5-5", 4.0, 5.0, 0.20, 20.0},
		{"claude", "claude-sonnet-5-5", 2.0, 2.50, 0.10, 10.0},
		{"claude", "claude-haiku-5-5", 0.10, 0.125, 0.01, 0.50},
		{"codex", "gpt-6.3-astra", 8.0, 10.0, 0.40, 40.0},
		{"codex", "gpt-6.2-sol", 2.0, 2.50, 0.10, 10.0},
		{"antigravity", "gemini-4-neon", 3.0, 0.0, 0.15, 15.0},
		{"antigravity", "gemini-3.5-flash-lite", 0.30, 0.0, 0.03, 2.50},
	}

	effectiveCutoff := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for _, w := range want {
		var eff time.Time
		var in, cw, cr, out float64
		var src string
		err := ann.QueryRow(ctx, `SELECT effective_from, input_usd_per_mtok::float8, cache_write_usd_per_mtok::float8,
				cache_read_usd_per_mtok::float8, output_usd_per_mtok::float8, source
			FROM model_prices
			WHERE provider = $1 AND model = $2
			ORDER BY effective_from DESC LIMIT 1`, w.provider, w.model).
			Scan(&eff, &in, &cw, &cr, &out, &src)
		if err != nil {
			t.Fatalf("missing seeded price for %s/%s: %v", w.provider, w.model, err)
		}
		if eff.After(effectiveCutoff) {
			t.Errorf("%s/%s effective_from = %v, want <= %v", w.provider, w.model, eff, effectiveCutoff)
		}
		if math.Abs(in-w.in) > 1e-6 || math.Abs(cw-w.cacheWrite) > 1e-6 || math.Abs(cr-w.cacheRead) > 1e-6 || math.Abs(out-w.o) > 1e-6 {
			t.Errorf("%s/%s rates = (%v,%v,%v,%v), want (%v,%v,%v,%v)", w.provider, w.model, in, cw, cr, out, w.in, w.cacheWrite, w.cacheRead, w.o)
		}
		if src == "" {
			t.Errorf("%s/%s source is empty", w.provider, w.model)
		}
	}

	// Prices are the same for every account (TestGatewaySchemaIsAccountScoped checks none can write them).
	var bobCount int
	if err := bob.QueryRow(ctx, `SELECT count(*) FROM model_prices`).Scan(&bobCount); err != nil || bobCount < len(want) {
		t.Fatalf("bob read %d model_prices rows (err=%v), want >= %d", bobCount, err, len(want))
	}

	// bot_llm_usage prices requests made before the migration was written, and leaves a request with
	// an unpriced or empty model NULL.
	var botID, threadID, turnID string
	mustRow := func(dst *string, q string, args ...any) {
		t.Helper()
		if err := d.Owner.QueryRow(ctx, q, args...).Scan(dst); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	mustRow(&botID, `INSERT INTO bots (account_id, slug, name, provider, model, bg_provider, bg_model, runtime)
		VALUES (1, 'price-bot', 'Price Bot', 'claude', 'claude-opus-5-6', 'claude', 'claude-opus-5-6', 'paseo') RETURNING id::text`)
	mustRow(&threadID, `INSERT INTO bot_threads (account_id, bot_id, is_default) VALUES (1, $1, true) RETURNING id::text`, botID)
	tHist := time.Date(2026, 12, 5, 2, 0, 0, 0, time.UTC)
	mustRow(&turnID, `INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, status, host, runtime, started_at, finished_at)
		VALUES (1, $1, $2, 'message', 'succeeded', 'host-1', 'paseo', $3, $4) RETURNING id::text`,
		botID, threadID, tHist, tHist.Add(time.Minute))

	for _, r := range []struct {
		provider, model string
		in, cw, cr, out int64
		startedAt       time.Time
		wantCost        *float64
	}{
		{"claude", "claude-opus-5-6", 1_000_000, 100_000, 500_000, 200_000, tHist, ptrFloat(4.0 + 0.5 + 0.1 + 4.0)},
		{"codex", "gpt-6.3-astra", 1_000_000, 0, 1_000_000, 500_000, tHist.Add(time.Second), ptrFloat(8.0 + 0.4 + 20.0)},
		{"antigravity", "gemini-4-neon", 1_000_000, 0, 2_000_000, 100_000, tHist.Add(2 * time.Second), ptrFloat(3.0 + 0.3 + 1.5)},
		{"antigravity", "unpriced-model", 100_000, 0, 0, 10_000, tHist.Add(3 * time.Second), nil},
		{"claude", "", 0, 0, 0, 0, tHist.Add(4 * time.Second), nil},
	} {
		if _, err := d.Owner.Exec(ctx, `INSERT INTO gateway_requests
			(account_id, bot_id, bot_turn_id, host, provider, model, path, status, input_tokens, cache_write_tokens, cache_read_tokens, output_tokens, started_at)
			VALUES (1, $1, $2, 'host-1', $3, $4, '/v1/messages', 200, $5, $6, $7, $8, $9)`,
			botID, turnID, r.provider, r.model, r.in, r.cw, r.cr, r.out, r.startedAt); err != nil {
			t.Fatalf("insert %s/%s: %v", r.provider, r.model, err)
		}
		var got *float64
		if err := ann.QueryRow(ctx, `SELECT est_cost_usd::float8 FROM bot_llm_usage
			WHERE bot_turn_id = $1 AND provider = $2 AND model = $3`, turnID, r.provider, r.model).Scan(&got); err != nil {
			t.Fatalf("bot_llm_usage %s/%s: %v", r.provider, r.model, err)
		}
		if r.wantCost == nil {
			if got != nil {
				t.Errorf("%s/%s est_cost_usd = %v, want NULL", r.provider, r.model, *got)
			}
		} else if got == nil {
			t.Errorf("%s/%s est_cost_usd is NULL, want %v", r.provider, r.model, *r.wantCost)
		} else if math.Abs(*got-*r.wantCost) > 1e-6 {
			t.Errorf("%s/%s est_cost_usd = %v, want %v", r.provider, r.model, *got, *r.wantCost)
		}
	}

	// Running the migration's SQL again adds no rows.
	files, err := filepath.Glob("migrations/*_seed_model_prices.sql")
	if err != nil || len(files) != 1 {
		t.Fatalf("expected one seed_model_prices migration, got %v (err=%v)", files, err)
	}
	sqlBytes, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, string(sqlBytes)); err != nil {
		t.Fatalf("re-running %s: %v", files[0], err)
	}
	var again int
	if err := bob.QueryRow(ctx, `SELECT count(*) FROM model_prices`).Scan(&again); err != nil || again != bobCount {
		t.Errorf("after re-running %s: %d model_prices rows (err=%v), want %d", files[0], again, err, bobCount)
	}
}

func ptrFloat(v float64) *float64 { return &v }
