package db_test

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

// TestModelGroupCandidatesMatchesReference proves that the single-CTE model_group_candidates view
// produces identical rows, columns, and values to the reference eval_plan_candidate definition
// across all eligibility branches, Fable/shared/5h gates, rolling deadlines, elapsed windows,
// suggestion penalties, login incidents, and RLS account scoping.
func TestModelGroupCandidatesMatchesReference(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	ctx := context.Background()

	readerA, readerB := seedQuotaEquivalenceFixture(t, d)

	checkReader := func(label string, reader *pgxpool.Pool) []map[string]any {
		t.Helper()
		// Freeze now() in a single read-only transaction so time-dependent calculations match exactly.
		tx, err := reader.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx) //nolint:errcheck

		gotRows := queryJSONRows(t, ctx, tx, `
			SELECT row_to_json(t)::text
			FROM (SELECT * FROM model_group_candidates ORDER BY id, host) t`)

		wantRows := queryJSONRows(t, ctx, tx, `
			SELECT row_to_json(t)::text
			FROM (
				SELECT m.id, m.account_id, m.group_id, m.position, m.provider, m.model, m.thinking,
				       m.login, m.long_window, m.eligible_until, m.enabled, ev.penalty,
				       g.token, g.name AS group_name, g.revision, h.name AS host,
				       ev.remaining_pct, ev.last_observed, ev.resets_at,
				       ev.expected_remaining_pct, ev.score, ev.host_auth_status,
				       ev.reason, ev.eligible, ev.needs_switch
				FROM model_group_members m
				JOIN model_groups g ON g.id = m.group_id AND g.account_id = m.account_id AND g.deleted_at IS NULL
				JOIN host_keys k ON k.account_id = m.account_id
				JOIN hosts h ON h.name = k.host
				CROSS JOIN LATERAL eval_plan_candidate(
					m.account_id, h.name, m.provider, m.model, m.thinking, m.login, m.long_window, m.enabled, m.eligible_until
				) ev
				ORDER BY m.id, h.name
			) t`)

		if !reflect.DeepEqual(gotRows, wantRows) {
			t.Fatalf("%s model_group_candidates mismatch:\ngot  (%d rows): %v\nwant (%d rows): %v",
				label, len(gotRows), gotRows, len(wantRows), wantRows)
		}
		return gotRows
	}

	gotA := checkReader("readerA", readerA)
	gotB := checkReader("readerB", readerB)

	if len(gotA) < 15 {
		t.Fatalf("fixture produced only %d candidate rows for readerA, expected rich coverage (>=15)", len(gotA))
	}
	if len(gotB) != 1 || gotB[0]["host"] != "host-other" || gotB[0]["login"] != "other@example.com" {
		t.Fatalf("readerB RLS mismatch: got %v, want 1 row for host-other/other@example.com", gotB)
	}
	for _, r := range gotA {
		if r["host"] == "host-other" || r["login"] == "other@example.com" {
			t.Fatalf("readerA saw account B row: %v", r)
		}
	}

	// Verify we actually exercised every reason branch in model_group_candidates.
	reasons := map[string]bool{}
	for _, r := range gotA {
		if s, ok := r["reason"].(string); ok {
			reasons[s] = true
		}
	}
	for _, wantReason := range []string{
		"",
		"Provider disabled",
		"Disabled",
		"Plan ended",
		"Host not connected to Paseo",
		"Provider unavailable",
		"Model or thinking unavailable",
		"Login broken",
		"Inactive login",
		"Meter unknown or stale",
		"Fable or shared weekly meter unknown or stale",
		"Quota reserve",
		"Short-window quota unavailable",
		"Quota reserved for recent suggestions",
		"Needs login switch",
	} {
		if !reasons[wantReason] {
			t.Errorf("fixture did not exercise reason %q (got reasons: %v)", wantReason, reasons)
		}
	}
}

// TestGrimmQuotaMatchesReference proves that the rewritten grimm_quota view produces identical
// rows, columns, and values to the original correlated-lateral definition across multiple
// sessions, live-worker spread penalties (starting/running/idle vs finished), deduplication
// across model groups, non-subscription provider filtering, and RLS account scoping.
func TestGrimmQuotaMatchesReference(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	ctx := context.Background()

	readerA, readerB := seedQuotaEquivalenceFixture(t, d)

	var acctA, acctB int64
	if err := d.Owner.QueryRow(ctx, `SELECT account_id FROM host_keys WHERE host = 'host-ok'`).Scan(&acctA); err != nil {
		t.Fatal(err)
	}
	if err := d.Owner.QueryRow(ctx, `SELECT account_id FROM host_keys WHERE host = 'host-other'`).Scan(&acctB); err != nil {
		t.Fatal(err)
	}

	// Add a second active model group with:
	// - a duplicate ineligible entry of an eligible entry (tests eligible DESC)
	// - a duplicate eligible entry with a different eligible_until (tests score DESC)
	// - a duplicate NULL-score entry (elapsed@example.com)
	// - a copilot entry (tests non-subscription provider filtering)
	groupA2 := "55555555-5555-5555-5555-555555555555"
	if _, err := d.Owner.Exec(ctx, `INSERT INTO model_groups (id, account_id, token, name) VALUES ($1::uuid, $2, 'grp_a2_model', 'Group A2')`, groupA2, acctA); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO usage_accounts (provider, account, first_seen, last_seen) VALUES ('copilot', 'cp@example.com', now(), now()) ON CONFLICT DO NOTHING`); err != nil {
		t.Fatal(err)
	}
	soon := time.Now().UTC().Truncate(time.Second).Add(6 * time.Hour)
	for _, m := range []struct {
		pos    int
		prov   string
		model  string
		login  string
		until  *time.Time
		enable bool
	}{
		{1, "claude", "claude-opus-4-6", "a@example.com", nil, false},      // duplicate ineligible of eligible entry in groupA
		{2, "claude", "claude-opus-4-6", "a@example.com", &soon, true},     // duplicate eligible with higher score (capped horizon)
		{3, "claude", "claude-opus-4-6", "elapsed@example.com", nil, true}, // duplicate NULL-score entry
		{4, "copilot", "gpt-4o", "cp@example.com", nil, true},              // filtered out by grimm_quota
	} {
		if _, err := d.Owner.Exec(ctx, `
			INSERT INTO model_group_members (account_id, group_id, position, provider, model, thinking, login, long_window, eligible_until, enabled)
			VALUES ($1, $2::uuid, $3, $4, $5, 'high', $6, '7d', $7, $8)`,
			acctA, groupA2, m.pos, m.prov, m.model, m.login, m.until, m.enable); err != nil {
			t.Fatal(err)
		}
	}

	// Seed Grimm sessions (two for account A on different hosts, one for account B).
	var sessOk, sessDown, sessB string
	if err := d.Owner.QueryRow(ctx, `
		INSERT INTO grimm_sessions (account_id, host, repo, branch, title, status)
		VALUES ($1, 'host-ok', '/repo', 'grimm-ok', 'Session OK', 'active') RETURNING id`, acctA).Scan(&sessOk); err != nil {
		t.Fatal(err)
	}
	if err := d.Owner.QueryRow(ctx, `
		INSERT INTO grimm_sessions (account_id, host, repo, branch, title, status)
		VALUES ($1, 'host-down', '/repo', 'grimm-down', 'Session Down', 'active') RETURNING id`, acctA).Scan(&sessDown); err != nil {
		t.Fatal(err)
	}
	if err := d.Owner.QueryRow(ctx, `
		INSERT INTO grimm_sessions (account_id, host, repo, branch, title, status)
		VALUES ($1, 'host-other', '/repo', 'grimm-b', 'Session B', 'active') RETURNING id`, acctB).Scan(&sessB); err != nil {
		t.Fatal(err)
	}

	// Seed Grimm workers on sessOk: 2 live (starting + running) on claude/a@example.com/7d,
	// 1 live (idle) on claude/a@example.com/fable/7d, and 1 archived (must not count).
	for _, w := range []struct {
		name, status, prov, login, win string
	}{
		{"w1", "starting", "claude", "a@example.com", "7d"},
		{"w2", "running", "claude", "a@example.com", "7d"},
		{"w3", "idle", "claude", "a@example.com", "fable/7d"},
		{"w4", "archived", "claude", "a@example.com", "7d"},
	} {
		if _, err := d.Owner.Exec(ctx, `
			INSERT INTO grimm_workers (session_id, account_id, host, name, role, provider, model, login, long_window, status)
			VALUES ($1::uuid, $2, 'host-ok', $3, 'worker', $4, 'claude-opus-4-6', $5, $6, $7)`,
			sessOk, acctA, w.name, w.prov, w.login, w.win, w.status); err != nil {
			t.Fatal(err)
		}
	}

	checkGrimmReader := func(label string, reader *pgxpool.Pool) []map[string]any {
		t.Helper()
		tx, err := reader.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx) //nolint:errcheck

		gotRows := queryJSONRows(t, ctx, tx, `
			SELECT row_to_json(t)::text
			FROM (
				SELECT * FROM grimm_quota
				ORDER BY session_id, provider, model, thinking, login, long_window
			) t`)

		wantRows := queryJSONRows(t, ctx, tx, `
			SELECT row_to_json(t)::text
			FROM (
				SELECT s.id AS session_id, c.provider, c.model, c.thinking, c.login, c.long_window,
				       c.remaining_pct, c.resets_at, c.last_observed, c.score AS raw_score,
				       c.expected_remaining_pct,
				       live.n AS live_workers, 15.0 * live.n AS spread_penalty, c.score - 15.0 * live.n AS score,
				       c.eligible, c.reason, c.needs_switch, c.host_auth_status
				FROM grimm_sessions s
				CROSS JOIN LATERAL (
					SELECT DISTINCT ON (c.provider, c.model, c.thinking, c.login, c.long_window) c.*
					FROM model_group_candidates c
					WHERE c.account_id = s.account_id AND c.host = s.host
					  AND NOT EXISTS (SELECT 1 FROM provider_plan_settings ps WHERE ps.provider = c.provider AND NOT ps.enabled)
					  AND c.provider NOT IN ('copilot', 'opencode', 'pi', 'omp')
					ORDER BY c.provider, c.model, c.thinking, c.login, c.long_window, c.eligible DESC, c.score DESC NULLS LAST
				) c
				CROSS JOIN LATERAL (
					SELECT count(*)::int AS n FROM grimm_workers w
					WHERE w.session_id = s.id AND w.status IN ('starting', 'running', 'idle')
					  AND w.provider = c.provider AND w.login = c.login AND w.long_window = c.long_window
				) live
				ORDER BY s.id, c.provider, c.model, c.thinking, c.login, c.long_window
			) t`)

		if !reflect.DeepEqual(gotRows, wantRows) {
			t.Fatalf("%s grimm_quota mismatch:\ngot  (%d rows): %v\nwant (%d rows): %v",
				label, len(gotRows), gotRows, len(wantRows), wantRows)
		}
		return gotRows
	}

	gotA := checkGrimmReader("readerA", readerA)
	gotB := checkGrimmReader("readerB", readerB)

	if len(gotA) < 10 {
		t.Fatalf("fixture produced only %d grimm_quota rows for readerA, expected rich coverage (>=10)", len(gotA))
	}
	if len(gotB) != 1 || gotB[0]["session_id"] != sessB || gotB[0]["login"] != "other@example.com" {
		t.Fatalf("readerB grimm_quota RLS mismatch: got %v, want 1 row for sessB/other@example.com", gotB)
	}

	// Sanity-check that spread penalty, copilot filtering, disabled-provider filtering,
	// and RLS isolation all fired.
	sawLive2 := false
	for _, r := range gotA {
		if r["provider"] == "copilot" || r["provider"] == "muse" {
			t.Errorf("provider %v should be excluded from grimm_quota: %v", r["provider"], r)
		}
		if r["session_id"] == sessB || r["login"] == "other@example.com" {
			t.Errorf("readerA saw account B session in grimm_quota: %v", r)
		}
		if r["session_id"] == sessOk && r["login"] == "a@example.com" && r["long_window"] == "7d" {
			if n, ok := r["live_workers"].(float64); ok && n == 2 {
				sawLive2 = true
			}
		}
	}
	if !sawLive2 {
		t.Errorf("expected live_workers=2 for claude/a@example.com/7d on sessOk")
	}
	_ = sessDown
}

// seedQuotaEquivalenceFixture populates two accounts, multiple hosts, model groups, usage readings
// (including elapsed, rolling-deadline, Fable, short-window gate, and stale windows), login
// incidents, recent suggestions, and Grimm sessions/workers.
func seedQuotaEquivalenceFixture(t *testing.T, d dbtest.DB) (readerA, readerB *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	readerA = dbtest.Reader(t, d, "host-ok")
	readerB = dbtest.Reader(t, d, "host-other")

	var acctA, acctB int64
	if err := d.Owner.QueryRow(ctx, `SELECT account_id FROM host_keys WHERE host = 'host-ok'`).Scan(&acctA); err != nil {
		t.Fatal(err)
	}
	if err := d.Owner.QueryRow(ctx, `SELECT account_id FROM host_keys WHERE host = 'host-other'`).Scan(&acctB); err != nil {
		t.Fatal(err)
	}

	// Second host for account A: disconnected with paseo_error.
	if _, err := d.Owner.Exec(ctx, `INSERT INTO host_keys (host, account_id, key_hash, created_at) VALUES ('host-down', $1, md5('host-down'), now())`, acctA); err != nil {
		t.Fatal(err)
	}

	providersJSON := `[
		{"name":"claude","available":true,"models":[
			{"id":"claude-opus-4-6","thinking":["high","medium"]},
			{"id":"claude-fable-5-2","thinking":["high"]}
		]},
		{"name":"codex","available":true,"models":[
			{"id":"gpt-5","thinking":["high"]}
		]}
	]`
	for _, h := range []struct {
		name      string
		connected bool
		errMsg    string
	}{
		{"host-ok", true, ""},
		{"host-down", false, "dial refused"},
		{"host-other", true, ""},
	} {
		if _, err := d.Owner.Exec(ctx, `
			INSERT INTO hosts (name, connected, paseo_error, providers, last_seen)
			VALUES ($1, $2, $3, $4::jsonb, now())`,
			h.name, h.connected, h.errMsg, providersJSON); err != nil {
			t.Fatal(err)
		}
	}

	// Disable muse in provider_plan_settings to exercise "Provider disabled" and grimm_quota filtering.
	if _, err := d.Owner.Exec(ctx, `
		INSERT INTO provider_plan_settings (provider, enabled)
		VALUES ('muse', false)
		ON CONFLICT (provider) DO UPDATE SET enabled = false`); err != nil {
		t.Fatal(err)
	}

	// Usage accounts, sources, and active login (active + switchable + inactive).
	for _, s := range []struct {
		host, provider, acct string
		active               bool
		slot                 *int
	}{
		{"host-ok", "claude", "a@example.com", true, intPtr(1)},
		{"host-ok", "claude", "switch@example.com", false, intPtr(2)},
		{"host-ok", "claude", "broken@example.com", false, intPtr(3)},
		{"host-ok", "claude", "reserve@example.com", false, intPtr(4)},
		{"host-ok", "claude", "shortgate@example.com", false, intPtr(5)},
		{"host-ok", "claude", "penalized@example.com", false, intPtr(6)},
		{"host-ok", "claude", "elapsed@example.com", false, intPtr(7)},
		{"host-ok", "claude", "fablestale@example.com", false, intPtr(8)},
		{"host-ok", "codex", "rolling@example.com", true, nil},
		{"host-ok", "muse", "muse@example.com", true, nil},
		{"host-ok", "antigravity", "ag@example.com", true, nil},
		{"host-other", "claude", "other@example.com", true, intPtr(1)},
	} {
		if _, err := d.Owner.Exec(ctx, `
			INSERT INTO usage_accounts (provider, account, first_seen, last_seen) VALUES ($1, $2, now(), now()) ON CONFLICT DO NOTHING`,
			s.provider, s.acct); err != nil {
			t.Fatal(err)
		}
		if _, err := d.Owner.Exec(ctx, `
			INSERT INTO usage_sources (host, provider, account, ok, slot, received_at)
			VALUES ($1, $2, $3, true, $4, now())`,
			s.host, s.provider, s.acct, s.slot); err != nil {
			t.Fatal(err)
		}
		if s.active {
			if _, err := d.Owner.Exec(ctx, `
				INSERT INTO usage_active (host, provider, account, since, until)
				VALUES ($1, $2, $3, now() - interval '5 minutes', now())`,
				s.host, s.provider, s.acct); err != nil {
				t.Fatal(err)
			}
		}
	}

	// Inactive login with no usage_sources row on host-ok.
	if _, err := d.Owner.Exec(ctx, `INSERT INTO usage_accounts (provider, account, first_seen, last_seen) VALUES ('claude', 'nobody@example.com', now(), now()) ON CONFLICT DO NOTHING`); err != nil {
		t.Fatal(err)
	}

	// Broken login incident.
	if _, err := d.Owner.Exec(ctx, `
		INSERT INTO login_incidents (host, provider, login, reason, source, opened_at, last_seen_at)
		VALUES ('host-ok', 'claude', 'broken@example.com', 'login_expired', 'meter', now(), now())`); err != nil {
		t.Fatal(err)
	}

	// Usage readings: normal, Fable + shared + 5h, reserve, short-window gate, elapsed, rolling deadline.
	insertReading := func(provider, acct, win string, winSec int, usedPct float64, firstObs, lastObs, resetsAt time.Time) {
		t.Helper()
		if _, err := d.Owner.Exec(ctx, `
			INSERT INTO usage_readings (provider, account, window_id, window_seconds, used_pct, first_observed, last_observed, resets_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
			provider, acct, win, winSec, usedPct, firstObs, lastObs, resetsAt); err != nil {
			t.Fatalf("insert reading %s/%s/%s: %v", provider, acct, win, err)
		}
	}
	week := 7 * 24 * 3600
	fiveH := 5 * 3600
	insertReading("claude", "a@example.com", "7d", week, 20, now.Add(-10*time.Minute), now.Add(-2*time.Minute), now.Add(3*24*time.Hour))
	insertReading("claude", "a@example.com", "fable/7d", week, 30, now.Add(-10*time.Minute), now.Add(-2*time.Minute), now.Add(3*24*time.Hour))
	insertReading("claude", "a@example.com", "5h", fiveH, 10, now.Add(-10*time.Minute), now.Add(-2*time.Minute), now.Add(2*time.Hour))
	insertReading("claude", "switch@example.com", "7d", week, 15, now.Add(-10*time.Minute), now.Add(-2*time.Minute), now.Add(4*24*time.Hour))
	insertReading("claude", "reserve@example.com", "7d", week, 96, now.Add(-10*time.Minute), now.Add(-2*time.Minute), now.Add(2*24*time.Hour))
	insertReading("claude", "shortgate@example.com", "7d", week, 10, now.Add(-10*time.Minute), now.Add(-2*time.Minute), now.Add(4*24*time.Hour))
	insertReading("claude", "shortgate@example.com", "5h", fiveH, 97, now.Add(-10*time.Minute), now.Add(-2*time.Minute), now.Add(1*time.Hour))
	insertReading("claude", "penalized@example.com", "7d", week, 93, now.Add(-10*time.Minute), now.Add(-2*time.Minute), now.Add(2*24*time.Hour))
	// Elapsed window (resets_at in the past -> usage_current.elapsed = true -> usage_pace excludes it).
	insertReading("claude", "elapsed@example.com", "7d", week, 10, now.Add(-20*time.Minute), now.Add(-1*time.Minute), now.Add(-5*time.Minute))
	// Fable scoped meter stale/missing while shared 7d meter is fresh (tests scoped.stale/NULL check).
	insertReading("claude", "fablestale@example.com", "7d", week, 20, now.Add(-10*time.Minute), now.Add(-2*time.Minute), now.Add(3*24*time.Hour))
	insertReading("claude", "fablestale@example.com", "fable/7d", week, 20, now.Add(-2*time.Hour), now.Add(-1*time.Hour), now.Add(3*24*time.Hour))
	// Rolling deadline: prior reading within 15m whose resets_at moved forward by >1m.
	insertReading("codex", "rolling@example.com", "7d", week, 15, now.Add(-10*time.Minute), now.Add(-8*time.Minute), now.Add(4*24*time.Hour))
	insertReading("codex", "rolling@example.com", "7d", week, 25, now.Add(-4*time.Minute), now.Add(-2*time.Minute), now.Add(4*24*time.Hour+5*time.Minute))
	// Account B reading.
	insertReading("claude", "other@example.com", "7d", week, 10, now.Add(-10*time.Minute), now.Add(-2*time.Minute), now.Add(4*24*time.Hour))

	// Model groups (active + deleted for A, active for B).
	groupA := "11111111-1111-1111-1111-111111111111"
	groupADel := "22222222-2222-2222-2222-222222222222"
	groupB := "33333333-3333-3333-3333-333333333333"
	if _, err := d.Owner.Exec(ctx, `INSERT INTO model_groups (id, account_id, token, name) VALUES ($1::uuid, $2, 'grp_a_model', 'Group A')`, groupA, acctA); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO model_groups (id, account_id, token, name, deleted_at) VALUES ($1::uuid, $2, 'grp_del_model', 'Deleted', now())`, groupADel, acctA); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO model_groups (id, account_id, token, name) VALUES ($1::uuid, $2, 'grp_b_model', 'Group B')`, groupB, acctB); err != nil {
		t.Fatal(err)
	}

	// Workflow + run for recent suggestions.
	var wfID, runID string
	if err := d.Owner.QueryRow(ctx, `INSERT INTO workflows (account_id, name, version, created_at, updated_at) VALUES ($1, 'Equiv', 1, now(), now()) RETURNING id`, acctA).Scan(&wfID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at) VALUES ($1, 1, $2, '{"trigger":"task"}'::jsonb, now())`, wfID, acctA); err != nil {
		t.Fatal(err)
	}
	if err := d.Owner.QueryRow(ctx, `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at) VALUES ($1, $2, 1, 'host-ok', 'Equiv', 'in', 'running', now(), now()) RETURNING id`, acctA, wfID).Scan(&runID); err != nil {
		t.Fatal(err)
	}

	// Recent suggestions for penalized@example.com (after last_observed so penalty applies).
	for i := 0; i < 6; i++ {
		if _, err := d.Owner.Exec(ctx, `
			INSERT INTO workflow_model_suggestions (account_id, run_id, step, group_id, token, revision, provider, login, long_window, snapshot, message, created_at)
			VALUES ($1, $2::uuid, 1, $3::uuid, 'grp_a_model', 1, 'claude', 'penalized@example.com', '7d', '{}'::jsonb, 'suggested', $4)`,
			acctA, runID, groupA, now.Add(-30*time.Second)); err != nil {
			t.Fatal(err)
		}
	}

	past := now.Add(-1 * time.Hour)
	soon := now.Add(12 * time.Hour)
	members := []struct {
		acct   int64
		group  string
		pos    int
		prov   string
		model  string
		think  string
		login  string
		win    string
		until  *time.Time
		enable bool
	}{
		{acctA, groupA, 1, "claude", "claude-opus-4-6", "high", "a@example.com", "7d", nil, true},
		{acctA, groupA, 2, "claude", "claude-fable-5-2", "high", "a@example.com", "fable/7d", &soon, true},
		{acctA, groupA, 3, "claude", "claude-opus-4-6", "high", "a@example.com", "7d", nil, false},
		{acctA, groupA, 4, "claude", "claude-opus-4-6", "high", "a@example.com", "7d", &past, true},
		{acctA, groupA, 5, "claude", "claude-opus-4-6", "ultra", "a@example.com", "7d", nil, true},
		{acctA, groupA, 6, "claude", "claude-opus-4-6", "high", "broken@example.com", "7d", nil, true},
		{acctA, groupA, 7, "claude", "claude-opus-4-6", "high", "nobody@example.com", "7d", nil, true},
		{acctA, groupA, 8, "claude", "claude-opus-4-6", "high", "switch@example.com", "7d", nil, true},
		{acctA, groupA, 9, "claude", "claude-opus-4-6", "high", "reserve@example.com", "7d", nil, true},
		{acctA, groupA, 10, "claude", "claude-opus-4-6", "high", "shortgate@example.com", "7d", nil, true},
		{acctA, groupA, 11, "claude", "claude-opus-4-6", "high", "penalized@example.com", "7d", nil, true},
		{acctA, groupA, 12, "claude", "claude-opus-4-6", "high", "elapsed@example.com", "7d", nil, true},
		{acctA, groupA, 13, "codex", "gpt-5", "high", "rolling@example.com", "7d", nil, true},
		{acctA, groupA, 14, "muse", "muse-1", "high", "muse@example.com", "7d", nil, true},
		{acctA, groupA, 15, "antigravity", "gemini-3", "high", "ag@example.com", "gemini/7d", nil, true},
		{acctA, groupA, 16, "claude", "claude-fable-5-2", "high", "fablestale@example.com", "7d", nil, true},
		// Deleted group member should not appear.
		{acctA, groupADel, 1, "claude", "claude-opus-4-6", "high", "a@example.com", "7d", nil, true},
		// Account B member should not be visible to Account A.
		{acctB, groupB, 1, "claude", "claude-opus-4-6", "high", "other@example.com", "7d", nil, true},
	}
	for _, m := range members {
		if _, err := d.Owner.Exec(ctx, `
			INSERT INTO model_group_members (account_id, group_id, position, provider, model, thinking, login, long_window, eligible_until, enabled)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
			m.acct, m.group, m.pos, m.prov, m.model, m.think, m.login, m.win, m.until, m.enable); err != nil {
			t.Fatal(err)
		}
	}

	return readerA, readerB
}

func intPtr(v int) *int { return &v }

func queryJSONRows(t *testing.T, ctx context.Context, tx pgx.Tx, sql string) []map[string]any {
	t.Helper()
	rows, err := tx.Query(ctx, sql)
	if err != nil {
		t.Fatalf("query failed: %v\nSQL: %s", err, sql)
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(raw), &m); err != nil {
			t.Fatal(err)
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}
