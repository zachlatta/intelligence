package web

import (
	"encoding/json"
	"strings"
	"testing"
)

// Synthetic Antigravity sessions: native canonical UUIDs as agy names them in its requestIds.
const (
	geminiOrch     = "5a5a5a5a-1b1b-4c2c-8d3d-4e4e4e4e4e4e"
	geminiWorker   = "6b6b6b6b-2c2c-4d3d-9e4e-5f5f5f5f5f5f"
	geminiUnlisted = "7c7c7c7c-3d3d-4e4e-af5f-606060606060"
)

// A V2 run's Antigravity agents, reported by its host with their native session UUIDs (what the
// runner sends once it reads Paseo's plugin handle), reconcile with the gateway's agent calls by
// that UUID; a checkpoint keeps its own charge with no agent; an agent call whose session no agent
// of the run reported stays unknown. The server never stores or echoes a raw plugin handle a host
// sends instead of a UUID, and never decodes one: that is the runner's to do.
func TestGeminiNativeSessionsReconcileThroughTheRoute(t *testing.T) {
	t.Parallel()
	f := newStallFixture(t)
	l := newLivenessRun(t, f)
	ctx := t.Context()
	var acct int64
	if err := f.d.Owner.QueryRow(ctx, `UPDATE workflow_runs SET orchestrator_id = 'orch-1' WHERE id = $1 RETURNING account_id`, l.id).Scan(&acct); err != nil {
		t.Fatal(err)
	}
	handle := `plugin:{"version":1,"data":{"sessionId":"` + geminiUnlisted + `"}}`
	out := l.reportSessions(t, 200,
		reportedAgent{"orch-1", "", "antigravity", geminiOrch},
		reportedAgent{"worker-1", "orch-1", "antigravity", geminiWorker}, // an archived worker, listed with the rest
		reportedAgent{"plugin-1", "orch-1", "antigravity", handle})
	if out["recorded"] != 2.0 {
		t.Fatalf("answer %v", out)
	}
	if b, _ := json.Marshal(out); strings.Contains(string(b), "plugin") || strings.Contains(string(b), geminiUnlisted) {
		t.Fatalf("the answer echoes the handle: %v", out)
	}
	var stored int
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM run_agent_sessions WHERE run_id = $1 AND (session_id = $2 OR agent_id = 'plugin-1')`,
		l.id, geminiUnlisted).Scan(&stored); err != nil || stored != 0 {
		t.Fatalf("a plugin handle was stored (%d, %v)", stored, err)
	}

	ins := `INSERT INTO gateway_requests (account_id, run_id, host, provider, path, status, started_at, input_tokens, output_tokens,
		client_session, client_session_state, generation_kind)
		VALUES ($1, $2::uuid, 'host-1', 'antigravity', '/v1internal:streamGenerateContent', 200, now(), $3, 1, $4, $5, $6)`
	for _, r := range []struct {
		tokens            int
		sess, state, kind string
	}{
		{10, geminiOrch, "uuid", "agent"},
		{20, geminiWorker, "uuid", "agent"},
		{40, "", "absent", "checkpoint"},
		{80, geminiUnlisted, "uuid", "agent"},
		{160, "", "malformed", "unclassified"},
		{320, "", "absent", "unrecorded"}, // the deployed gateway's row
	} {
		if _, err := f.d.Owner.Exec(ctx, ins, acct, l.id, r.tokens, r.sess, r.state, r.kind); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := f.d.Owner.Query(ctx, `SELECT generation_kind, agent_evidence, coalesce(agent_id, ''), unknown_reason, total_tokens
		FROM gateway_request_agents WHERE run_id = $1 ORDER BY request_id`, l.id)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for rows.Next() {
		var kind, ev, agent, reason string
		var tokens int64
		if err := rows.Scan(&kind, &ev, &agent, &reason, &tokens); err != nil {
			t.Fatal(err)
		}
		got = append(got, rowText([]any{kind, ev, agent, reason, tokens}))
	}
	want := []string{
		rowText([]any{"agent", "guest_reported", "orch-1", "", int64(11)}),
		rowText([]any{"agent", "guest_reported", "worker-1", "", int64(21)}),
		rowText([]any{"checkpoint", "unknown", "", "checkpoint", int64(41)}),
		rowText([]any{"agent", "unknown", "", "session_not_reported", int64(81)}),
		rowText([]any{"unclassified", "unknown", "", "unclassified_generation", int64(161)}),
		rowText([]any{"unrecorded", "unknown", "", "no_session", int64(321)}),
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("gateway_request_agents\n got %v\nwant %v", got, want)
	}
	var total, usage, ckpt int64
	if err := f.d.Owner.QueryRow(ctx, `SELECT (SELECT sum(total_tokens) FROM gateway_attribution_totals WHERE run_id = $1),
		(SELECT sum(total_tokens) FROM run_gateway_agent_usage WHERE run_id = $1),
		(SELECT sum(tokens_checkpoint) FROM gateway_attribution_totals WHERE run_id = $1)`, l.id).Scan(&total, &usage, &ckpt); err != nil ||
		total != 11+21+41+81+161+321 || usage != total || ckpt != 41 {
		t.Fatalf("totals %d, usage %d, checkpoints %d (%v)", total, usage, ckpt, err)
	}
}
