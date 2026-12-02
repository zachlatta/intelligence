package db_test

import (
	"regexp"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

// The server's pools turn JIT compilation off. On production's small tables, the planner's
// estimates for the app's correlated subqueries pass jit_above_cost, and compiling a query that
// reads a few thousand buffers took 0.8 s of its 0.83 s (2026-12-01, ReconcileDependencies' scan,
// which every workflow move ran twice). The account pools are made from the read-only pool's
// config, so they inherit it.
func TestOpenPoolTurnsJITOff(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	owner, err := db.OpenPool(ctx, d.Owner.Config().ConnString())
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	ro, err := db.OpenPool(ctx, d.Readonly.Config().ConnString())
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	for name, got := range map[string]string{
		"owner":     strings1(t, owner, "SHOW jit")[0],
		"read-only": strings1(t, ro, "SHOW jit")[0],
	} {
		if got != "off" {
			t.Errorf("%s pool: jit = %q, want off", name, got)
		}
	}
	roles := db.NewAccountRoles(owner, ro)
	defer roles.Close()
	role, err := roles.RoleName(1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, `INSERT INTO accounts (id, username, password_hash, role_name) VALUES (1, 'ann', 'x', $1)`, role); err != nil {
		t.Fatal(err)
	}
	p, err := roles.Pool(ctx, role)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings1(t, p, "SHOW jit"); got[0] != "off" {
		t.Errorf("account pool: jit = %q, want off", got[0])
	}
	if got := strings1(t, p, "SELECT username FROM accounts"); len(got) != 1 || got[0] != "ann" {
		t.Errorf("account pool reads %v, want [ann]", got)
	}
}

var (
	accountCall        = regexp.MustCompile(`current_account_id\(\)`)
	accountCallOnce    = regexp.MustCompile(`SELECT\s+current_account_id\(\)`)
	accountCallMessage = "calls current_account_id() for every row: write (SELECT current_account_id()), which Postgres runs once per query"
)

// Every row-level-security policy, and every view, reads the account once per query. A bare
// current_account_id() in a policy is a SECURITY DEFINER function call (never inlined) on every
// row it filters: counting production's 28,201 workflow_run_events as an account took 86 ms that
// way and 3.9 ms with the call in a scalar subquery (2026-12-01), and every page and /api/sql
// read pays it on every table it touches.
func TestPoliciesReadTheAccountOncePerQuery(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	rows, err := d.Owner.Query(ctx, `SELECT tablename || '.' || policyname, coalesce(qual, '') || ' ' || coalesce(with_check, '')
		FROM pg_policies WHERE schemaname = 'public'
		UNION ALL
		SELECT viewname, definition FROM pg_views WHERE schemaname = 'public'`)
	if err != nil {
		t.Fatal(err)
	}
	type rel struct{ name, text string }
	rels, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (rel, error) {
		var x rel
		return x, r.Scan(&x.name, &x.text)
	})
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, r := range rels {
		all := len(accountCall.FindAllString(r.text, -1))
		if all == 0 {
			continue
		}
		checked++
		if once := len(accountCallOnce.FindAllString(r.text, -1)); once != all {
			t.Errorf("%s %s: %s", r.name, accountCallMessage, strings.Join(strings.Fields(r.text), " "))
		}
	}
	if checked < 50 {
		t.Fatalf("checked %d policies and views that read the account; want the schema's (50 or more)", checked)
	}
}

// The plan says it too: an account's scan of its rows evaluates the account once (an InitPlan),
// not as a per-row filter.
func TestAnAccountScanReadsTheAccountOnce(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	_, ann, _ := twoAccounts(t, d)
	for _, q := range []string{
		"EXPLAIN SELECT count(*) FROM workflow_run_events",
		"EXPLAIN SELECT count(*) FROM workflow_runs",
		"EXPLAIN SELECT count(*) FROM http_requests",
		"EXPLAIN SELECT count(*) FROM transcript_entries",
	} {
		plan := strings.Join(strings1(t, ann, q), "\n")
		if strings.Contains(plan, "= current_account_id())") {
			t.Errorf("%s filters every row on current_account_id():\n%s", q, plan)
		}
		if !strings.Contains(plan, "InitPlan") {
			t.Errorf("%s has no InitPlan reading the account once:\n%s", q, plan)
		}
	}
}

// A lookup of one host's agent or workspace in the recorded views (live plus archived) reaches
// workflow_run_agents as a condition on its own columns, so Postgres reads that host's (and
// agent's or workspace's) captures alone. Before, the views built every column from the captured
// JSON, so a filter on host or id rebuilt every capture first: production's agent pages read all
// 6,246 captures, sorted on disk, for each (2026-12-01).
func TestRecordedViewsFilterArchivedAgentsOnTheirOwnColumns(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	for q, want := range map[string][]string{
		"EXPLAIN SELECT * FROM recorded_agents WHERE host = 'h' AND id = 'a'":                  {"agent_id = 'a'", "host = 'h'"},
		"EXPLAIN SELECT * FROM recorded_workspaces WHERE host = 'h' AND id = 'w'":              {"(workspace ->> 'id'::text) = 'w'", "host = 'h'"},
		"EXPLAIN SELECT * FROM recorded_workspace_status WHERE host = 'h' AND id = 'w'":        {"host = 'h'"},
		"EXPLAIN SELECT * FROM recorded_agents WHERE host = 'h' AND workspace_id = 'w'":        {"host = 'h'"},
		"EXPLAIN SELECT count(*) FROM recorded_agents WHERE host = 'h' AND workspace_id = 'w'": {"host = 'h'"},
	} {
		plan := strings.Join(strings1(t, d.Owner, q), "\n")
		var scans []string
		lines := strings.Split(plan, "\n")
		for i, l := range lines {
			if !strings.Contains(l, "on workflow_run_agents") {
				continue
			}
			scan := l
			for _, next := range lines[i+1:] {
				if !strings.Contains(next, "Cond:") && !strings.Contains(next, "Filter:") {
					break
				}
				scan += "\n" + next
			}
			scans = append(scans, scan)
		}
		if len(scans) == 0 {
			t.Errorf("%s reads no workflow_run_agents:\n%s", q, plan)
			continue
		}
		for _, scan := range scans {
			for _, w := range want {
				if !strings.Contains(scan, w) {
					t.Errorf("%s: a scan of workflow_run_agents lacks %q, so it reads every capture:\n%s", q, w, plan)
				}
			}
		}
		if strings.Contains(plan, "jsonb_populate_record") && strings.Contains(plan, "Filter: ((jsonb_populate_record") {
			t.Errorf("%s filters on rebuilt JSON:\n%s", q, plan)
		}
	}
}

// The rewritten recorded views give exactly the rows the JSON-rebuilt ones did: live agents and
// workspaces, and each archived one's latest capture.
func TestRecordedViewsMatchTheirJSONDefinitions(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	conn, err := d.Owner.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	// captures reference runs; this test is about the views alone
	if _, err := conn.Exec(ctx, "SET session_replication_role = replica"); err != nil {
		t.Fatal(err)
	}
	defer conn.Exec(ctx, "RESET session_replication_role") //nolint:errcheck
	for _, q := range []string{
		`INSERT INTO hosts (name, last_seen) VALUES ('h', now()), ('g', now())`,
		`INSERT INTO workspaces (host, id, name, kind, status, directory) VALUES ('h', 'live-w', 'Live', 'worktree', 'running', '/w/live')`,
		`INSERT INTO agents (host, id, workspace_id, title, provider, status, created_at) VALUES
			('h', 'live-a', 'live-w', 'Live agent', 'claude', 'running', '2026-12-01T10:00:00Z')`,
		// an archived agent captured twice (the later capture wins), one captured while live, one on another host
		`INSERT INTO workflow_run_agents (run_id, host, agent_id, agent, workspace, captured_at, archived) VALUES
			('00000000-0000-4000-8000-000000000001', 'h', 'old-a',
			 '{"host":"h","id":"old-a","workspace_id":"old-w","title":"First title","provider":"codex","status":"idle","created_at":"2026-11-30T09:00:00Z"}',
			 '{"host":"h","id":"old-w","name":"Old","kind":"worktree","status":"running","directory":"/w/old","tags":["x"]}', '2026-12-01T09:00:00Z', true),
			('00000000-0000-4000-8000-000000000002', 'h', 'old-a',
			 '{"host":"h","id":"old-a","workspace_id":"old-w","title":"Later title","provider":"codex","status":"running","requires_attention":true,"created_at":"2026-11-30T09:00:00Z"}',
			 '{"host":"h","id":"old-w","name":"Old renamed","kind":"worktree","status":"running","directory":"/w/old"}', '2026-12-01T11:00:00Z', false),
			('00000000-0000-4000-8000-000000000001', 'h', 'live-a',
			 '{"host":"h","id":"live-a","workspace_id":"live-w","title":"Captured","provider":"claude","status":"running"}',
			 '{"host":"h","id":"live-w","name":"Live","kind":"worktree","status":"running","directory":"/w/live"}', '2026-12-01T10:30:00Z', false),
			('00000000-0000-4000-8000-000000000003', 'g', 'g-a',
			 '{"host":"g","id":"g-a","workspace_id":"g-w","title":"Elsewhere","provider":"claude","status":"idle"}',
			 '{"host":"g","id":"g-w","name":"G","kind":"directory","status":"done","directory":"/g"}', '2026-12-01T08:00:00Z', true)`,
	} {
		if _, err := conn.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	for view, reference := range map[string]string{
		"recorded_agents": `SELECT a.* FROM agents a
			UNION ALL
			SELECT (jsonb_populate_record(NULL::agents,
			    h.agent || '{"status":"closed","requires_attention":false,"attention_reason":""}'::jsonb)).*
			FROM (SELECT DISTINCT ON (host, agent_id) * FROM workflow_run_agents
			      ORDER BY host, agent_id, captured_at DESC, run_id) h
			WHERE NOT EXISTS (SELECT 1 FROM agents a WHERE a.host = h.host AND a.id = h.agent_id)`,
		"recorded_workspaces": `SELECT w.* FROM workspaces w
			UNION ALL
			SELECT (jsonb_populate_record(NULL::workspaces,
			    h.workspace || '{"listed":false,"status":"archived"}'::jsonb)).*
			FROM (SELECT DISTINCT ON (host, workspace->>'id') * FROM workflow_run_agents
			      ORDER BY host, workspace->>'id', captured_at DESC, run_id) h
			WHERE NOT EXISTS (SELECT 1 FROM workspaces w WHERE w.host = h.host AND w.id = h.workspace->>'id')`,
	} {
		var got, want string
		if err := conn.QueryRow(ctx, `SELECT coalesce(jsonb_agg(to_jsonb(v) ORDER BY v.host, v.id), '[]')::text FROM `+view+` v`).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if err := conn.QueryRow(ctx, `SELECT coalesce(jsonb_agg(to_jsonb(v) ORDER BY v.host, v.id), '[]')::text FROM (`+reference+`) v`).Scan(&want); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("%s:\n got %s\nwant %s", view, got, want)
		}
		if !strings.Contains(got, "old-") || !strings.Contains(got, `"g"`) {
			t.Errorf("%s lacks the archived captures: %s", view, got)
		}
	}
}
