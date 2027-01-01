package db_test

import (
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

// costRig writes made-up ended runs and their gateway requests for succeeded_run_costs. Every
// priced model costs $1 per million tokens, so a cost reads as millions of tokens.
type costRig struct {
	t        *testing.T
	d        dbtest.DB
	sessions int
}

func newCostRig(t *testing.T, d dbtest.DB) *costRig {
	t.Helper()
	c := &costRig{t: t, d: d}
	c.exec(`INSERT INTO model_prices (provider, model, effective_from, input_usd_per_mtok, cache_write_usd_per_mtok, cache_read_usd_per_mtok, output_usd_per_mtok)
		SELECT p, m, now() - interval '60 days', 1, 1, 1, 1
		FROM (VALUES ('claude', 'model-a'), ('codex', 'model-b'), ('antigravity', 'model-c')) v(p, m)`)
	return c
}

func (c *costRig) exec(q string, args ...any) {
	c.t.Helper()
	if _, err := c.d.Owner.Exec(ctx, q, args...); err != nil {
		c.t.Fatalf("%s: %v", q, err)
	}
}

func (c *costRig) id(q string, args ...any) string {
	c.t.Helper()
	var id string
	if err := c.d.Owner.QueryRow(ctx, q, args...).Scan(&id); err != nil {
		c.t.Fatalf("%s: %v", q, err)
	}
	return id
}

func (c *costRig) workflow(account int, name string) string {
	c.t.Helper()
	wf := c.id(`INSERT INTO workflows (account_id, name, version, created_at, updated_at) VALUES ($1, $2, 1, now(), now()) RETURNING id::text`, account, name)
	c.exec(`INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at) VALUES ($1, 1, $2, '{"steps":[]}', now())`, wf, account)
	return wf
}

// run is a run that finished ago (a Postgres interval) before now.
func (c *costRig) run(wf, runtime, status, ago string) string {
	c.t.Helper()
	return c.id(`INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, runtime, created_at, updated_at, finished_at)
		SELECT account_id, id, 1, 'host-1', 'Run', 'in', $2, $3, now() - interval '30 days', now(), now() - $4::text::interval
		FROM workflows WHERE id = $1 RETURNING id::text`, wf, status, runtime, ago)
}

// use records one request of a run, made before (an interval) now, with a new client session.
func (c *costRig) use(run, provider, model string, tokens int, before string) (session string) {
	c.t.Helper()
	c.sessions++
	session = fmt.Sprintf("00000000-0000-4000-8000-%012d", c.sessions)
	c.exec(`INSERT INTO gateway_requests (account_id, run_id, host, provider, model, status, input_tokens, started_at, client_session, client_session_state)
		SELECT account_id, id, 'host-1', $2, $3, 200, $4, now() - $5::text::interval, $6, 'uuid' FROM workflow_runs WHERE id = $1`,
		run, provider, model, tokens, before, session)
	return session
}

// agent reports that an agent of the run held the session.
func (c *costRig) agent(run, provider, session, agent, role string) {
	c.t.Helper()
	atReport := ""
	if role == "orchestrator" {
		atReport = role
	}
	c.exec(`INSERT INTO run_agent_sessions (run_id, account_id, provider, session_id, agent_id, host, container_id, generation, role_at_report, first_seen_at, last_seen_at)
		SELECT id, account_id, $2, $3, $4, 'host-1', 'c-1', 1, $5, now(), now() FROM workflow_runs WHERE id = $1`, run, provider, session, agent, atReport)
	if role == "builder" {
		c.exec(`INSERT INTO workflow_run_step_agents (run_id, account_id, agent_id, step)
			SELECT id, account_id, $2, 0 FROM workflow_runs WHERE id = $1 ON CONFLICT DO NOTHING`, run, agent)
	}
}

// builds is a run whose one builder used the tokens.
func (c *costRig) builds(wf, status, ago, provider, model string, tokens int) string {
	c.t.Helper()
	run := c.run(wf, "container", status, ago)
	c.agent(run, provider, c.use(run, provider, model, tokens, ago), "agent-1", "builder")
	return run
}

const million = 1_000_000

func TestSucceededRunCosts(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	_, ann, bob := twoAccounts(t, d)
	c := newCostRig(t, d)
	wf := c.workflow(1, "Paint a fence")

	// Builders: model-a's median is exactly twice model-b's.
	var first string
	for i, n := range []int{1, 2, 6} {
		run := c.builds(wf, "succeeded", fmt.Sprintf("%d hours", i+1), "claude", "model-a", n*million)
		if i == 0 {
			first = run
		}
		c.builds(wf, "succeeded", "2 days", "codex", "model-b", million)
		c.builds(wf, "succeeded", "2 days", "codex", "model-unpriced", 50*million)
	}
	// Two runs of model-c: an even median, and too few to compare others with.
	c.builds(wf, "succeeded", "3 days", "antigravity", "model-c", 5*million)
	c.builds(wf, "succeeded", "3 days", "antigravity", "model-c", 7*million)

	// The first run's other agents: two orchestrator sessions (one role, so one figure for the run),
	// a session nobody reported, and one that two agents did.
	for range 2 {
		c.agent(first, "claude", c.use(first, "claude", "model-a", 2*million, "1 hour"), "agent-lead", "orchestrator")
	}
	c.use(first, "claude", "model-a", 300_000, "1 hour")
	both := c.use(first, "claude", "model-a", 200_000, "1 hour")
	c.agent(first, "claude", both, "agent-2", "")
	c.agent(first, "claude", both, "agent-3", "")
	// Requests without tokens add no row and no unknown price.
	c.use(first, "claude", "", 0, "1 hour")
	c.use(first, "secret:git", "", 0, "1 hour")
	// An hour's cache write costs 1.6 times the 5-minute rate, as in run_llm_usage.
	c.exec(`INSERT INTO gateway_requests (account_id, run_id, host, provider, model, status, cache_write_tokens, cache_write_1h_tokens, cache_read_tokens, output_tokens, started_at)
		VALUES (1, $1, 'host-1', 'claude', 'model-a', 200, 100000, 100000, 200000, 200000, now())`, first)

	// Not in the view: other ends, a run that finished too long ago, and a V1 run.
	for _, status := range []string{"canceled", "failed"} {
		c.builds(wf, status, "1 hour", "claude", "model-a", 90*million)
	}
	c.builds(wf, "succeeded", "169 hours", "claude", "model-a", 90*million)
	c.run(wf, "paseo", "succeeded", "1 hour")
	// Another workflow and another account are compared with nobody here.
	c.builds(c.workflow(1, "Mow a lawn"), "succeeded", "1 hour", "claude", "model-a", 80*million)
	c.builds(c.workflow(2, "Paint a fence"), "succeeded", "1 hour", "claude", "model-a", 70*million)

	want := []string{
		"antigravity model-c builder: 2 runs, median 6000000 $6.000000, highest 7000000 $7.000000, all 12000000 $12.000000, 2 compared $1.500000, outlier true",
		"claude model-a builder: 3 runs, median 2000000 $2.000000, highest 6000000 $6.000000, all 9000000 $9.000000, 1 compared $1.000000, outlier false",
		"claude model-a orchestrator: 1 runs, median 4000000 $4.000000, highest 4000000 $4.000000, all 4000000 $4.000000, 0 compared $-, outlier -",
		"claude model-a unknown: 1 runs, median 1000000 $1.060000, highest 1000000 $1.060000, all 1000000 $1.060000, 0 compared $-, outlier -",
		"codex model-b builder: 3 runs, median 1000000 $1.000000, highest 1000000 $1.000000, all 3000000 $3.000000, 1 compared $2.000000, outlier false",
		"codex model-unpriced builder: 3 runs, median 50000000 $-, highest 50000000 $-, all 150000000 $-, 2 compared $1.500000, outlier -",
	}
	rows := `SELECT format('%s %s %s: %s runs, median %s $%s, highest %s $%s, all %s $%s, %s compared $%s, outlier %s', provider, model, role,
			succeeded_runs, median_tokens, coalesce(median_est_cost_usd::text, '-'), max_tokens, coalesce(max_est_cost_usd::text, '-'),
			tokens, coalesce(est_cost_usd::text, '-'), compared_pairs, coalesce(compared_median_est_cost_usd::text, '-'), coalesce(outlier::text, '-'))
		FROM succeeded_run_costs WHERE workflow_name = 'Paint a fence' ORDER BY provider, model, role`
	sameLines(t, strings1(t, ann, rows), want)
	if got := strings1(t, ann, `SELECT outlier::text FROM succeeded_run_costs WHERE workflow_name = 'Mow a lawn' AND outlier IS NOT NULL`); len(got) != 0 {
		t.Errorf("a workflow with one pair has outlier %v, want NULL", got)
	}
	if got := strings1(t, bob, `SELECT tokens::text FROM succeeded_run_costs`); len(got) != 1 || got[0] != "70000000" {
		t.Errorf("bob reads %v, want only the run of their account", got)
	}

	// A hair over twice is an outlier.
	c.exec(`UPDATE gateway_requests SET input_tokens = input_tokens + 1 WHERE model = 'model-a' AND input_tokens = 2000000`)
	if got := strings1(t, ann, `SELECT outlier::text FROM succeeded_run_costs WHERE workflow_name = 'Paint a fence' AND model = 'model-a' AND role = 'builder'`); len(got) != 1 || got[0] != "true" {
		t.Errorf("one token over twice the others' median: outlier %v, want true", got)
	}

	// The view repeats run_llm_usage's price expression, so a model with a different rate for each kind
	// of token, used before and after its price changed and with another change to come, keeps the two
	// alike.
	c.exec(`INSERT INTO model_prices (provider, model, effective_from, input_usd_per_mtok, cache_write_usd_per_mtok, cache_read_usd_per_mtok, output_usd_per_mtok)
		VALUES ('claude', 'model-rates', now() - interval '30 days', 3, 5, 0.7, 11),
		       ('claude', 'model-rates', now() - interval '2 days', 2, 7, 0.3, 13),
		       ('claude', 'model-rates', now() + interval '30 days', 17, 19, 23, 29)`)
	priced := c.run(c.workflow(1, "Price a shed"), "container", "succeeded", "1 hour")
	c.exec(`INSERT INTO gateway_requests (account_id, run_id, host, provider, model, status, input_tokens, cache_write_tokens,
			cache_write_5m_tokens, cache_write_1h_tokens, cache_read_tokens, output_tokens, started_at)
		SELECT 1, $1::uuid, 'host-1', 'claude', 'model-rates', 200, 1000000, 3000000, 1000000, 2000000, 5000000, 4000000, now() - ago
		FROM (VALUES (interval '3 days'), (interval '2 hours')) v(ago)`, priced)
	// Before: 1*3 + 3*5 + 2*5*0.6 + 5*0.7 + 4*11 = 71.5. After: 1*2 + 3*7 + 2*7*0.6 + 5*0.3 + 4*13 = 84.9.
	if got := strings1(t, ann, `SELECT tokens || ' $' || est_cost_usd FROM succeeded_run_costs WHERE model = 'model-rates'`); len(got) != 1 || got[0] != "26000000 $156.400000" {
		t.Errorf("a run across a price change: %v, want 26000000 $156.400000", got)
	}

	// The roles add up to run_llm_usage for the same runs, unknown agents included.
	if got := strings1(t, ann, `
		WITH v AS (
			SELECT workflow_id, provider, model, sum(tokens) AS tokens, sum(est_cost_usd) AS usd, bool_and(est_cost_usd IS NOT NULL) AS priced
			FROM succeeded_run_costs GROUP BY 1, 2, 3
		), u AS (
			SELECT l.workflow_id, l.provider, l.model, sum(l.input_tokens + l.cache_write_tokens + l.cache_read_tokens + l.output_tokens) AS tokens,
			       sum(l.est_cost_usd) AS usd, bool_and(l.est_cost_usd IS NOT NULL) AS priced
			FROM run_llm_usage l JOIN workflow_runs r ON r.id = l.run_id
			WHERE r.status = 'succeeded' AND r.finished_at >= now() - interval '168 hours'
			GROUP BY 1, 2, 3
		)
		SELECT format('%s %s: %s $%s, want %s $%s', provider, model, v.tokens, v.usd, u.tokens, u.usd)
		FROM v FULL JOIN u USING (workflow_id, provider, model)
		WHERE coalesce(v.tokens, 0) <> coalesce(u.tokens, 0)
		   OR u.tokens > 0 AND (v.priced <> u.priced OR abs(v.usd - u.usd) > 0.00001)`); len(got) != 0 {
		t.Errorf("roles do not add up to run_llm_usage: %v", got)
	}
	if err := db.CheckContract(ctx, d.Owner, d.Readonly); err != nil {
		t.Errorf("contract: %v", err)
	}
}

// A run that finished exactly seven days ago is in succeeded_run_costs, and one a microsecond earlier is not.
func TestRunCostWindowEdges(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	twoAccounts(t, d)
	c := newCostRig(t, d)
	run := c.builds(c.workflow(1, "Paint a fence"), "succeeded", "1 hour", "claude", "model-a", million)
	for _, tc := range []struct {
		ago   string
		costs int
	}{
		{"168 hours", 1},
		{"168 hours 0.000001 seconds", 0},
	} {
		// One transaction, so now() is the same when the run is written and when the view reads it.
		var costs int
		err := pgx.BeginFunc(ctx, d.Owner, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET finished_at = now() - $2::text::interval WHERE id = $1`, run, tc.ago); err != nil {
				return err
			}
			return tx.QueryRow(ctx, `SELECT count(*) FROM succeeded_run_costs`).Scan(&costs)
		})
		if err != nil {
			t.Fatal(err)
		}
		if costs != tc.costs {
			t.Errorf("finished %s ago: %d cost rows, want %d", tc.ago, costs, tc.costs)
		}
	}
}

func sameLines(t *testing.T, got, want []string) {
	t.Helper()
	for i := range max(len(got), len(want)) {
		g, w := "(no row)", "(no row)"
		if i < len(got) {
			g = got[i]
		}
		if i < len(want) {
			w = want[i]
		}
		if g != w {
			t.Errorf("row %d\n got %s\nwant %s", i, g, w)
		}
	}
}
