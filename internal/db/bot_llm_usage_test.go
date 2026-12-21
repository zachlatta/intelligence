package db_test

import (
	"math"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
)

func TestBotLLMUsageViewAndObservabilityFolding(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	_, ann, bob := twoAccounts(t, d)
	const annID int64 = 1

	var loginID, botID, threadID, routineID, msgTurnID, routineTurnID string
	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := d.Owner.Exec(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	mustRow := func(dst *string, q string, args ...any) {
		t.Helper()
		if err := d.Owner.QueryRow(ctx, q, args...).Scan(dst); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}

	mustRow(&loginID, `INSERT INTO broker_provider_logins (account_id, provider, login, sealed, access_expires_at, enrolled_at, updated_at)
		VALUES ($1, 'claude', 'ann@example.com', '\x00'::bytea, now() + interval '1 hour', now(), now()) RETURNING id::text`, annID)
	mustRow(&botID, `INSERT INTO bots (account_id, slug, name, provider, model, bg_provider, bg_model, runtime)
		VALUES ($1, 'ops-watch', 'Ops Watch', 'claude', 'claude-test', 'claude', 'claude-test', 'paseo') RETURNING id::text`, annID)
	mustRow(&threadID, `INSERT INTO bot_threads (account_id, bot_id, is_default)
		VALUES ($1, $2, true) RETURNING id::text`, annID, botID)
	mustRow(&routineID, `INSERT INTO bot_routines (account_id, bot_id, name, instructions, cron)
		VALUES ($1, $2, 'Morning check', 'Check status', '0 9 * * *') RETURNING id::text`, annID, botID)

	t0 := time.Date(2026, 12, 21, 14, 0, 0, 0, time.UTC)
	mustRow(&msgTurnID, `INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, status, host, runtime, started_at, finished_at)
		VALUES ($1, $2, $3, 'message', 'succeeded', 'host-1', 'paseo', $4, $5) RETURNING id::text`,
		annID, botID, threadID, t0, t0.Add(2*time.Minute))
	mustRow(&routineTurnID, `INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, routine_id, status, host, runtime, started_at, finished_at)
		VALUES ($1, $2, $3, 'routine', $4, 'succeeded', 'host-2', 'container', $5, $6) RETURNING id::text`,
		annID, botID, threadID, routineID, t0.Add(5*time.Minute), t0.Add(6*time.Minute))

	mustExec(`INSERT INTO model_prices (provider, model, effective_from, input_usd_per_mtok, cache_write_usd_per_mtok, cache_read_usd_per_mtok, output_usd_per_mtok, source)
		VALUES ('claude', 'claude-test', $1, 3, 3.75, 0.30, 15, 'test')`, t0.Add(-time.Hour))

	// Two requests on the Paseo message turn (one OK, one 429) and one on the container routine turn.
	mustExec(`INSERT INTO gateway_requests (account_id, bot_id, bot_turn_id, host, provider, login_id, model, path, status, error_type,
			input_tokens, cache_write_tokens, cache_read_tokens, output_tokens, reasoning_tokens, bytes_up, bytes_down, started_at)
		VALUES ($1, $2, $3, 'host-1', 'claude', $4, 'claude-test', '/v1/messages', 200, '', 1000, 200, 5000, 300, 50, 120, 480, $5),
		       ($1, $2, $3, 'host-1', 'claude', $4, 'claude-test', '/v1/messages', 429, 'rate_limited', 0, 0, 0, 0, 0, 40, 20, $6)`,
		annID, botID, msgTurnID, loginID, t0.Add(10*time.Second), t0.Add(20*time.Second))
	mustExec(`INSERT INTO gateway_requests (account_id, bot_id, bot_turn_id, routine_id, host, provider, login_id, model, path, status, error_type,
			input_tokens, cache_write_tokens, cache_read_tokens, output_tokens, reasoning_tokens, bytes_up, bytes_down, started_at)
		VALUES ($1, $2, $3, $4, 'host-2', 'claude', $5, 'claude-test', '/v1/messages', 200, '', 2000, 0, 1000, 400, 0, 200, 600, $6)`,
		annID, botID, routineTurnID, routineID, loginID, t0.Add(5*time.Minute+5*time.Second))

	// Query bot_llm_usage as ann: verify every documented column for both turns.
	var (
		gotBotID, slug, name, turnKind, runtime, provider, model string
		gotRoutineID                                             *string
		requests, errs, rateLimited                              int64
		inTok, cwTok, crTok, outTok, reasonTok, up, down         int64
		firstAt, lastAt, turnStart, turnFinish                   time.Time
		estCost                                                  *float64
	)
	if err := ann.QueryRow(ctx, `SELECT bot_id::text, bot_slug, bot_name, turn_kind, routine_id::text, runtime, provider, model,
			requests, errors, rate_limited, input_tokens, cache_write_tokens, cache_read_tokens, output_tokens, reasoning_tokens,
			bytes_up, bytes_down, first_at, last_at, turn_started_at, turn_finished_at, est_cost_usd::float8
		FROM bot_llm_usage WHERE bot_turn_id = $1`, msgTurnID).
		Scan(&gotBotID, &slug, &name, &turnKind, &gotRoutineID, &runtime, &provider, &model,
			&requests, &errs, &rateLimited, &inTok, &cwTok, &crTok, &outTok, &reasonTok,
			&up, &down, &firstAt, &lastAt, &turnStart, &turnFinish, &estCost); err != nil {
		t.Fatalf("bot_llm_usage message turn: %v", err)
	}
	wantMsgCost := (1000*3.0 + 200*3.75 + 5000*0.30 + 300*15.0) / 1_000_000.0
	if gotBotID != botID || slug != "ops-watch" || name != "Ops Watch" || turnKind != "message" || gotRoutineID != nil ||
		runtime != "paseo" || provider != "claude" || model != "claude-test" ||
		requests != 2 || errs != 1 || rateLimited != 1 ||
		inTok != 1000 || cwTok != 200 || crTok != 5000 || outTok != 300 || reasonTok != 50 ||
		up != 160 || down != 500 || estCost == nil || math.Abs(*estCost-wantMsgCost) > 1e-6 {
		t.Fatalf("unexpected message turn row: bot=%s slug=%s kind=%s routine=%v rt=%s req=%d err=%d rl=%d tok=(%d,%d,%d,%d,%d) cost=%v",
			gotBotID, slug, turnKind, gotRoutineID, runtime, requests, errs, rateLimited, inTok, cwTok, crTok, outTok, reasonTok, estCost)
	}

	if err := ann.QueryRow(ctx, `SELECT turn_kind, routine_id::text, runtime, requests, input_tokens, cache_read_tokens, output_tokens
		FROM bot_llm_usage WHERE bot_turn_id = $1`, routineTurnID).
		Scan(&turnKind, &gotRoutineID, &runtime, &requests, &inTok, &crTok, &outTok); err != nil {
		t.Fatalf("bot_llm_usage routine turn: %v", err)
	}
	if turnKind != "routine" || gotRoutineID == nil || *gotRoutineID != routineID || runtime != "container" ||
		requests != 1 || inTok != 2000 || crTok != 1000 || outTok != 400 {
		t.Fatalf("unexpected routine turn row: kind=%s routine=%v rt=%s req=%d tok=(%d,%d,%d)",
			turnKind, gotRoutineID, runtime, requests, inTok, crTok, outTok)
	}

	// RLS isolation: bob sees 0 rows in bot_llm_usage.
	var bobCount int
	if err := bob.QueryRow(ctx, `SELECT count(*) FROM bot_llm_usage`).Scan(&bobCount); err != nil || bobCount != 0 {
		t.Fatalf("bob saw %d rows in bot_llm_usage (err=%v)", bobCount, err)
	}

	// Folded into gateway_request_agents (trusted_scope = 'bot_turn', bot_id, bot_turn_id, routine_id).
	var scope, gBotID, gTurnID string
	var gRoutineID *string
	if err := ann.QueryRow(ctx, `SELECT trusted_scope, bot_id::text, bot_turn_id::text, routine_id::text
		FROM gateway_request_agents WHERE bot_turn_id = $1`, routineTurnID).
		Scan(&scope, &gBotID, &gTurnID, &gRoutineID); err != nil {
		t.Fatalf("gateway_request_agents: %v", err)
	}
	if scope != "bot_turn" || gBotID != botID || gTurnID != routineTurnID || gRoutineID == nil || *gRoutineID != routineID {
		t.Fatalf("gateway_request_agents got scope=%q bot=%q turn=%q routine=%v", scope, gBotID, gTurnID, gRoutineID)
	}

	// Folded into login_llm_usage_hourly (bot_turns = 2).
	var botTurns int64
	if err := ann.QueryRow(ctx, `SELECT bot_turns FROM login_llm_usage_hourly WHERE login_id = $1`, loginID).Scan(&botTurns); err != nil {
		t.Fatalf("login_llm_usage_hourly: %v", err)
	}
	if botTurns != 2 {
		t.Fatalf("login_llm_usage_hourly.bot_turns = %d, want 2", botTurns)
	}
}
