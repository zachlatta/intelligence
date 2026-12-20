package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

// Synthetic session ids: each names one Claude session in the fixtures below.
const (
	sessOrch     = "11111111-1111-4111-8111-111111111111"
	sessBuilder  = "22222222-2222-4222-8222-222222222222"
	sessReviewer = "33333333-3333-4333-8333-333333333333"
	sessResumed  = "44444444-4444-4444-8444-444444444444"
	sessOrphan   = "99999999-9999-4999-8999-999999999999"
)

type reportedAgent struct {
	ID, Parent, Provider, Session string
}

func (l *livenessRun) reportSessions(t *testing.T, want int, agents ...reportedAgent) map[string]any {
	t.Helper()
	list := make([]map[string]string, len(agents))
	for i, a := range agents {
		list[i] = map[string]string{"id": a.ID, "parent": a.Parent, "provider": a.Provider, "session_id": a.Session}
	}
	b, _ := json.Marshal(map[string]any{"container_id": l.ctr, "generation": l.gen, "agents": list})
	return l.post(t, "/api/v2/runs/"+l.id+"/container/agent-sessions", string(b), want)
}

// The run's host reports the sessions its Paseo daemon's agents hold: kept per (agent, session),
// first and last seen, with the role the run gave the agent then. Only the run's own host, its
// current container and generation, and a V2 run are taken; an agent with no session yet or a
// session that is not a UUID is left out, never stored.
func TestRunAgentSessionsRoute(t *testing.T) {
	t.Parallel()
	f := newStallFixture(t)
	l := newLivenessRun(t, f)
	ctx := t.Context()
	if _, err := f.d.Owner.Exec(ctx, `UPDATE workflow_runs SET orchestrator_id = 'orch-1' WHERE id = $1`, l.id); err != nil {
		t.Fatal(err)
	}
	out := l.reportSessions(t, http.StatusOK,
		reportedAgent{"orch-1", "", "claude", sessOrch},
		reportedAgent{"builder-1", "orch-1", "claude", strings.ToUpper(sessBuilder)},
		reportedAgent{"fresh-1", "orch-1", "claude", ""},
		reportedAgent{"odd-1", "orch-1", "claude", "token=example-not-a-session"})
	if out["recorded"] != 2.0 {
		t.Fatalf("answer %v", out)
	}
	first := f.clock.Now()
	f.clock.Add(time.Minute)
	l.reportSessions(t, http.StatusOK, reportedAgent{"orch-1", "", "claude", sessOrch})
	// A daemon that lists one agent's session twice (in any case) in one report is taken once,
	// not refused for touching a row twice in one statement.
	if out := l.reportSessions(t, http.StatusOK, reportedAgent{"orch-1", "", "claude", sessOrch},
		reportedAgent{"orch-1", "", "claude", strings.ToUpper(sessOrch)}); out["recorded"] != 1.0 {
		t.Fatalf("duplicate report answer %v", out)
	}

	rows, err := f.d.Owner.Query(ctx, `SELECT agent_id, parent_id, session_id, role_at_report, first_seen_at, last_seen_at, generation
		FROM run_agent_sessions WHERE run_id = $1 ORDER BY agent_id`, l.id)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for rows.Next() {
		var agent, parent, session, role string
		var firstAt, lastAt time.Time
		var gen int
		if err := rows.Scan(&agent, &parent, &session, &role, &firstAt, &lastAt, &gen); err != nil {
			t.Fatal(err)
		}
		if !firstAt.Equal(first) {
			t.Fatalf("%s first seen %v, want %v", agent, firstAt, first)
		}
		got = append(got, fmt.Sprintf("%s<%s %s %s last+%s g%d", agent, parent, session, role, lastAt.Sub(first), gen))
	}
	want := []string{"builder-1<orch-1 " + sessBuilder + "  last+0s g0", "orch-1< " + sessOrch + " orchestrator last+1m0s g0"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("run_agent_sessions\n got %v\nwant %v", got, want)
	}

	// Refusals: a missing agent id, another container, an older generation, another host, a V1 run.
	l.reportSessions(t, http.StatusBadRequest, reportedAgent{"", "", "claude", sessOrch})
	l.reportSessions(t, http.StatusBadRequest, reportedAgent{"a", "", "Not A Provider", sessOrch})
	ctr := l.ctr
	l.ctr = "ir-other-g0"
	l.reportSessions(t, http.StatusConflict, reportedAgent{"orch-1", "", "claude", sessOrch})
	l.ctr = ctr
	l.gen = 1
	l.reportSessions(t, http.StatusConflict, reportedAgent{"orch-1", "", "claude", sessOrch})
	l.gen = 0
	other := keyOf(t, f.h, "host-2")
	rec := call(t, anon(f.h), http.MethodPost, "/api/v2/runs/"+l.id+"/container/agent-sessions",
		`{"container_id":"`+l.ctr+`","generation":0,"agents":[]}`, map[string]string{"Authorization": "Bearer " + other})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("other host: %d %s", rec.Code, rec.Body)
	}
	if _, err := f.d.Owner.Exec(ctx, `UPDATE workflow_runs SET runtime = 'paseo' WHERE id = $1`, l.id); err != nil {
		t.Fatal(err)
	}
	l.reportSessions(t, http.StatusConflict, reportedAgent{"orch-1", "", "claude", sessOrch})
}

// gatewayRow is one forged gateway_requests row of the run (or none).
type gatewayRow struct {
	run      string // "" for a host-scoped token's
	provider string
	session  string
	state    string
	login    string
	status   int
	tokens   int64
	failover bool // the attempt just before this row failed over to it
}

// Reconciling a V2 run's gateway calls with its agents: each call is matched on the session its
// client sent against the sessions the run's daemon reported, and only within the run (the
// gateway's own trusted scope) and provider. One agent: guest_reported, with its role from the
// run's own records; two or more: ambiguous; none: unknown with the reason. Concurrent agents
// (overlap), a retried attempt, a container restart, a request that names a session no agent of
// the run reported, a session another run's agent holds, and requests with no or a malformed
// session are all covered, and every total (by run, by login) equals gateway_requests' own.
func TestGatewayRequestAgentsReconcile(t *testing.T) {
	t.Parallel()
	f := newStallFixture(t)
	l := newLivenessRun(t, f)
	ctx := t.Context()
	var acct int64
	if err := f.d.Owner.QueryRow(ctx, `UPDATE workflow_runs SET orchestrator_id = 'orch-1', step = 0 WHERE id = $1 RETURNING account_id`, l.id).Scan(&acct); err != nil {
		t.Fatal(err)
	}
	logins := map[string]string{}
	for _, name := range []string{"a", "b"} {
		var id string
		if err := f.d.Owner.QueryRow(ctx, `INSERT INTO broker_provider_logins (account_id, provider, login, sealed, access_expires_at, enrolled_at, updated_at)
			VALUES ($1, 'claude', $2, '\x00', now(), now(), now()) RETURNING id::text`, acct, name+"@example.com").Scan(&id); err != nil {
			t.Fatal(err)
		}
		logins[name] = id
	}
	// Another run of the account, whose agent holds the builder's session: a guest sending it from
	// this run must not borrow that agent.
	var otherRun string
	if err := f.d.Owner.QueryRow(ctx, `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, runtime, created_at, updated_at)
		SELECT account_id, workflow_id, version, host, 'other', 'in', 'running', 'container', now(), now() FROM workflow_runs WHERE id = $1
		RETURNING id::text`, l.id).Scan(&otherRun); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.Owner.Exec(ctx, `INSERT INTO run_agent_sessions (run_id, account_id, provider, session_id, agent_id, host, container_id, generation, first_seen_at, last_seen_at)
		VALUES ($1, $2, 'claude', $3, 'elsewhere-1', 'host-1', 'ir-elsewhere-g0', 0, now(), now())`, otherRun, acct, sessOrphan); err != nil {
		t.Fatal(err)
	}

	// Generation 0: the orchestrator, a builder it started and a reviewer report their sessions.
	l.reportSessions(t, http.StatusOK,
		reportedAgent{"orch-1", "", "claude", sessOrch},
		reportedAgent{"orch-1", "", "claude", sessResumed},
		reportedAgent{"builder-1", "orch-1", "claude", sessBuilder},
		reportedAgent{"reviewer-1", "orch-1", "claude", sessReviewer})
	if _, err := f.d.Owner.Exec(ctx, `INSERT INTO workflow_run_step_agents (run_id, account_id, step, agent_id, parent_id) VALUES
		($1, $2, 0, 'orch-1', ''), ($1, $2, 0, 'builder-1', 'orch-1')`, l.id, acct); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.Owner.Exec(ctx, `INSERT INTO gate_attestations (account_id, run_id, step, sha, kind, check_name, result, agent_id)
		VALUES ($1, $2, 1, $3, 'review', 'review', 'pass', 'reviewer-1')`, acct, l.id, strings.Repeat("a", 40)); err != nil {
		t.Fatal(err)
	}
	// The container restarts (generation 1): a new orchestrator resumes a session the old one held.
	l.gen, l.ctr = 1, "ir-"+l.id[:8]+"-g1"
	l.phase(t, "ready", http.StatusOK)
	if _, err := f.d.Owner.Exec(ctx, `UPDATE workflow_runs SET orchestrator_id = 'orch-2' WHERE id = $1`, l.id); err != nil {
		t.Fatal(err)
	}
	l.reportSessions(t, http.StatusOK, reportedAgent{"orch-2", "", "claude", sessResumed})

	rows := []gatewayRow{
		{l.id, "claude", sessOrch, "uuid", "a", 200, 100, false},
		{l.id, "claude", sessBuilder, "uuid", "b", 200, 1000, false}, // overlapping with the orchestrator
		{l.id, "claude", sessOrch, "uuid", "a", 200, 10, false},
		{l.id, "claude", sessBuilder, "uuid", "a", 429, 0, false},   // rate-limited attempt...
		{l.id, "claude", sessBuilder, "uuid", "b", 200, 2000, true}, // ...retried on b
		{l.id, "claude", sessReviewer, "uuid", "a", 200, 300, false},
		{l.id, "claude", sessResumed, "uuid", "b", 200, 40, false}, // after the restart: two agents held it
		{l.id, "claude", sessOrphan, "uuid", "a", 200, 7, false},   // another run's session
		{l.id, "claude", "", "absent", "a", 200, 5, false},         // count_tokens and the like
		{l.id, "claude", "", "malformed", "a", 200, 3, false},
		{l.id, "claude", "", "unrecorded", "b", 200, 11, false}, // an older gateway's row
		{l.id, "claude", "", "conflicting", "b", 200, 2, false}, // several session ids sent at once
		{l.id, "codex", sessOrch, "uuid", "", 200, 13, false},   // a claude agent's session on codex
		{"", "claude", sessOrch, "uuid", "a", 200, 17, false},   // a host-scoped token
		{l.id, "secret:pdw", "", "unrecorded", "", 200, 0, false},
	}
	var prev int64
	for i, r := range rows {
		var login, failover any
		if r.login != "" {
			login = logins[r.login]
		}
		if r.failover {
			failover = prev
		}
		var run any
		if r.run != "" {
			run = r.run
		}
		if err := f.d.Owner.QueryRow(ctx, `INSERT INTO gateway_requests (account_id, run_id, host, provider, login_id, status, input_tokens, output_tokens,
			started_at, client_session, client_session_state, failover_from)
			VALUES ($1, $2, 'host-1', $3, $4, $5, $6, 1, now() + make_interval(secs => $7), $8, $9, $10) RETURNING id`,
			acct, run, r.provider, login, r.status, r.tokens, i, r.session, r.state, failover).Scan(&prev); err != nil {
			t.Fatalf("row %d: %v", i, err)
		}
	}

	code, res := sqlPost(t, f.h, q(`SELECT provider, client_session_state, agent_evidence, coalesce(agent_id, '-'), coalesce(agent_role, '-'),
		array_to_string(candidate_agents, ','), unknown_reason, trusted_scope
		FROM gateway_request_agents ORDER BY request_id`))
	if code != http.StatusOK {
		t.Fatalf("gateway_request_agents: %d %s", code, res.Error)
	}
	var got []string
	for _, r := range res.Rows {
		got = append(got, rowText(r))
	}
	want := []string{
		"claude uuid guest_reported orch-1 orchestrator orch-1  run",
		"claude uuid guest_reported builder-1 builder builder-1  run",
		"claude uuid guest_reported orch-1 orchestrator orch-1  run",
		"claude uuid guest_reported builder-1 builder builder-1  run",
		"claude uuid guest_reported builder-1 builder builder-1  run",
		"claude uuid guest_reported reviewer-1 reviewer reviewer-1  run",
		"claude uuid ambiguous - - orch-1,orch-2  run",
		"claude uuid unknown - -  session_not_reported run",
		"claude absent unknown - -  no_session run",
		"claude malformed unknown - -  malformed_session run",
		"claude unrecorded unknown - -  session_not_recorded run",
		"claude conflicting unknown - -  conflicting_sessions run",
		"codex uuid unknown - -  session_not_reported run",
		"claude uuid unknown - -  not_a_run none",
		"secret:pdw unrecorded unknown - -  not_a_model_call run",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("gateway_request_agents\n got:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	// Totals: by run and by login, the attributed, ambiguous and unknown parts add up to
	// gateway_requests' own.
	code, res = sqlPost(t, f.h, q(`WITH g AS (
			SELECT run_id, login_id, count(*) AS n, sum(input_tokens + cache_write_tokens + cache_read_tokens + output_tokens) AS tok
			FROM gateway_requests GROUP BY run_id, login_id),
		a AS (SELECT run_id, login_id, sum(requests) AS n, sum(total_tokens) AS tok,
			sum(requests_guest_reported + requests_ambiguous + requests_unknown) AS parts,
			sum(tokens_guest_reported + tokens_ambiguous + tokens_unknown) AS tok_parts
			FROM gateway_attribution_totals GROUP BY run_id, login_id)
		SELECT count(*) FILTER (WHERE g.n IS DISTINCT FROM a.n OR g.tok IS DISTINCT FROM a.tok OR a.n <> a.parts OR a.tok <> a.tok_parts),
			count(*) FROM g FULL JOIN a ON coalesce(a.run_id::text, '') = coalesce(g.run_id::text, '') AND coalesce(a.login_id::text, '') = coalesce(g.login_id::text, '')`))
	if code != http.StatusOK || len(res.Rows) != 1 || res.Rows[0][0] != 0.0 || res.Rows[0][1] != 4.0 {
		t.Fatalf("totals do not reconcile: %d %v %s", code, res.Rows, res.Error)
	}

	// The run's use by agent: the builder's retried attempt counts as a request and a failover,
	// and the run's total is whole.
	code, res = sqlPost(t, f.h, q(`SELECT coalesce(agent_id, unknown_reason), requests, failovers, failed_requests, total_tokens
		FROM run_gateway_agent_usage WHERE run_id = '`+l.id+`' AND provider = 'claude' AND agent_evidence = 'guest_reported' ORDER BY 1`))
	if code != http.StatusOK {
		t.Fatalf("run_gateway_agent_usage: %d %s", code, res.Error)
	}
	got = got[:0]
	for _, r := range res.Rows {
		got = append(got, rowText(r))
	}
	if want := "builder-1 3 1 1 3003|orch-1 2 0 0 112|reviewer-1 1 0 0 301"; strings.Join(got, "|") != want {
		t.Fatalf("run_gateway_agent_usage %v, want %s", got, want)
	}
	code, res = sqlPost(t, f.h, q(`SELECT (SELECT sum(total_tokens) FROM run_gateway_agent_usage WHERE run_id = '`+l.id+`')
		= (SELECT sum(input_tokens + output_tokens) FROM gateway_requests WHERE run_id = '`+l.id+`')`))
	if code != http.StatusOK || res.Rows[0][0] != true {
		t.Fatalf("run total: %d %v %s", code, res.Rows, res.Error)
	}

	// Roles survive the restart: orch-1 stays the orchestrator it was when it reported.
	code, res = sqlPost(t, f.h, q(`SELECT agent_id, role FROM run_agent_roles WHERE run_id = '`+l.id+`' ORDER BY agent_id`))
	if code != http.StatusOK {
		t.Fatalf("run_agent_roles: %d %s", code, res.Error)
	}
	got = got[:0]
	for _, r := range res.Rows {
		got = append(got, rowText(r))
	}
	if want := "builder-1 builder|orch-1 orchestrator|orch-2 orchestrator|reviewer-1 reviewer"; strings.Join(got, "|") != want {
		t.Fatalf("run_agent_roles %v, want %s", got, want)
	}
}

// rowText is a SQL result row's cells, space-separated.
func rowText(r []any) string {
	cells := make([]string, len(r))
	for i, c := range r {
		cells[i] = fmt.Sprint(c)
	}
	return strings.Join(cells, " ")
}
