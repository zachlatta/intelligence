package db_test

import (
	"regexp"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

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
// workflow_run_agents and bot_turn_agents as a condition on their own leakproof columns (so it works under the account
// RLS role as well as owner), reading only that host's and agent's or workspace's captures.
func TestRecordedViewsFilterArchivedAgentsOnTheirOwnColumns(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	for q, want := range map[string][]string{
		"EXPLAIN SELECT * FROM recorded_agents WHERE host = 'h' AND id = 'a'":                  {"agent_id = 'a'", "host = 'h'"},
		"EXPLAIN SELECT * FROM recorded_workspaces WHERE host = 'h' AND id = 'w'":              {"workspace_id = 'w'", "host = 'h'"},
		"EXPLAIN SELECT * FROM recorded_workspace_status WHERE host = 'h' AND id = 'w'":        {"host = 'h'"},
		"EXPLAIN SELECT * FROM recorded_agents WHERE host = 'h' AND workspace_id = 'w'":        {"agent_workspace_id = 'w'", "host = 'h'"},
		"EXPLAIN SELECT count(*) FROM recorded_agents WHERE host = 'h' AND workspace_id = 'w'": {"agent_workspace_id = 'w'", "host = 'h'"},
	} {
		plan := strings.Join(strings1(t, d.Owner, q), "\n")
		lines := strings.Split(plan, "\n")
		for _, table := range []string{"workflow_run_agents", "bot_turn_agents"} {
			var scans []string
			for i, l := range lines {
				if !strings.Contains(l, "on "+table) {
					continue
				}
				// Skip the anti-join lookup for newer captures of the matched (host, agent_id);
				// it is already driven by each outer matched row's (host, agent_id).
				if strings.Contains(l, "newer") {
					continue
				}
				scan := l
				for _, next := range lines[i+1:] {
					if !strings.Contains(next, "Cond:") && !strings.Contains(next, "Filter:") {
						break
					}
					scan += "\n" + next
				}
				// Likewise the lookup of a run's capture of a bot's kept agent, driven by that agent's id.
				if keptAgentLookup(lines, i, scan) {
					if !strings.Contains(scan, "host = 'h'") {
						t.Errorf("%s: the lookup of a kept agent's captures reads every host's:\n%s", q, plan)
					}
					continue
				}
				scans = append(scans, scan)
			}
			if len(scans) == 0 {
				t.Errorf("%s reads no %s:\n%s", q, table, plan)
				continue
			}
			for _, scan := range scans {
				for _, w := range want {
					if table == "bot_turn_agents" { // its agent's workspace is its workspace
						w = strings.ReplaceAll(w, "agent_workspace_id", "workspace_id")
					}
					if !strings.Contains(scan, w) {
						t.Errorf("%s: a scan of %s lacks %q, so it reads every capture:\n%s", q, table, w, plan)
					}
				}
			}
		}
		if strings.Contains(plan, "jsonb_populate_record") && strings.Contains(plan, "Filter: ((jsonb_populate_record") {
			t.Errorf("%s filters on rebuilt JSON:\n%s", q, plan)
		}
	}
}

// keptAgentLookup says whether the scan at lines[i] of a plan looks up the captures (h_1) of a bot's
// kept agent (k) by that agent's id. The planner tests the id in the scan, or in a join around it.
func keptAgentLookup(lines []string, i int, scan string) bool {
	if strings.Contains(scan, "agent_id = k.agent_id") {
		return true
	}
	if !strings.Contains(lines[i], " on workflow_run_agents h_1 ") {
		return false
	}
	inner := strings.Index(lines[i], "->")
	for j := i - 1; j >= 0; j-- {
		node := strings.Index(lines[j], "->")
		if node < 0 || node >= inner {
			continue
		}
		inner = node
		for _, l := range lines[j+1 : i] {
			if strings.Contains(l, "->") {
				break
			}
			if strings.Contains(l, "(h_1.agent_id = k.agent_id)") {
				return true
			}
		}
	}
	return false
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
			 '{"host":"g","id":"g-w","name":"G","kind":"directory","status":"done","directory":"/g"}', '2026-12-01T08:00:00Z', true),
			-- an agent captured in w1 earlier and moved to w2 later (must produce only 1 row, in w2)
			('00000000-0000-4000-8000-000000000004', 'h', 'moved-a',
			 '{"host":"h","id":"moved-a","workspace_id":"moved-w1","title":"Before move","provider":"codex","status":"idle","created_at":"2026-11-30T09:00:00Z"}',
			 '{"host":"h","id":"moved-w1","name":"Moved W1","kind":"worktree","status":"done","directory":"/w/m1"}', '2026-12-01T09:00:00Z', true),
			('00000000-0000-4000-8000-000000000005', 'h', 'moved-a',
			 '{"host":"h","id":"moved-a","workspace_id":"moved-w2","title":"After move","provider":"claude","status":"idle","created_at":"2026-11-30T09:00:00Z"}',
			 '{"host":"h","id":"moved-w2","name":"Moved W2","kind":"worktree","status":"done","directory":"/w/m2"}', '2026-12-01T11:00:00Z', true),
			-- same captured_at tie: smaller run_id wins (matching ORDER BY captured_at DESC, run_id)
			('00000000-0000-4000-8000-000000000006', 'h', 'tie-a',
			 '{"host":"h","id":"tie-a","workspace_id":"tie-w1","title":"Smaller run_id wins","provider":"claude","status":"idle"}',
			 '{"host":"h","id":"tie-w1","name":"Tie W1","kind":"worktree","status":"done","directory":"/w/t1"}', '2026-12-01T12:00:00Z', true),
			('00000000-0000-4000-8000-000000000007', 'h', 'tie-a',
			 '{"host":"h","id":"tie-a","workspace_id":"tie-w2","title":"Larger run_id loses","provider":"codex","status":"idle"}',
			 '{"host":"h","id":"tie-w2","name":"Tie W2","kind":"worktree","status":"done","directory":"/w/t2"}', '2026-12-01T12:00:00Z', true)`,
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

	// Moved agent must appear once (in moved-w2 only), recorded_workspace_status must count it
	// only in moved-w2, and scalar subqueries by (host, id) must return a single row.
	var movedCount int
	var movedWS, movedProvider string
	if err := conn.QueryRow(ctx, `SELECT count(*), min(workspace_id), (SELECT provider FROM recorded_agents WHERE host = 'h' AND id = 'moved-a')
		FROM recorded_agents WHERE host = 'h' AND id = 'moved-a'`).Scan(&movedCount, &movedWS, &movedProvider); err != nil {
		t.Fatalf("moved-a lookup failed (duplicate rows?): %v", err)
	}
	if movedCount != 1 || movedWS != "moved-w2" || movedProvider != "claude" {
		t.Errorf("moved-a = count %d ws %q provider %q, want 1, moved-w2, claude", movedCount, movedWS, movedProvider)
	}
	var w1Count, w2Count int
	if err := conn.QueryRow(ctx, `SELECT
		(SELECT agents FROM recorded_workspace_status WHERE host = 'h' AND id = 'moved-w1'),
		(SELECT agents FROM recorded_workspace_status WHERE host = 'h' AND id = 'moved-w2')`).Scan(&w1Count, &w2Count); err != nil {
		t.Fatal(err)
	}
	if w1Count != 0 || w2Count != 1 {
		t.Errorf("recorded_workspace_status agent counts for moved-w1/moved-w2 = %d/%d, want 0/1", w1Count, w2Count)
	}
}

// Naming who wrote a message looks its turn, its token, the turn the token's agent ran and its bot up
// by index, as an account's role.
// Under row-level security a condition with a regex in it (substring is not leakproof) cannot use
// one: bot_message_senders then read all of bot_turns for each message, which gets slower as turns
// add up. The database's owner has no policies to keep, so only a role that has them shows it.
func TestMessageSendersAreLookedUpByIndex(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	_, ann, _ := twoAccounts(t, d)
	if _, err := d.Owner.Exec(ctx, `
		INSERT INTO bots (account_id, slug, name, provider, model, bg_provider, bg_model) SELECT 1, 'bot-' || n, 'Bot ' || n, 'claude', 'opus', 'claude', 'haiku' FROM generate_series(1, 5) n;
		INSERT INTO bot_threads (account_id, bot_id, is_default) SELECT 1, id, true FROM bots;
		INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, host, agent_id) SELECT 1, bot_id, id, 'message', 'ann-host', CASE WHEN n % 10 > 0 THEN bot_id || '-' || n / 3 ELSE '' END FROM bot_threads, generate_series(1, 1000) n;
		INSERT INTO agent_approval_tokens (account_id, requested_host, requested_agent_id, requested_scope, requested_actions, requested_ttl_seconds, claim_hash, request_expires_at, bot_id)
			SELECT 1, 'ann-host', b.id || '-' || n % 300, 'all', '{input}', 3600, b.slug || '-' || n, now(), CASE WHEN n % 2 = 0 THEN b.id END FROM bots b, generate_series(1, 400) n;
		INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body)
			SELECT 1, th.bot_id, th.id, 'user', 'bot', x.author, 'hi' FROM bot_threads th CROSS JOIN LATERAL (
				(SELECT 'turn:' || id AS author FROM bot_turns LIMIT 70) UNION ALL (SELECT 'bot:bot-1:turn:' || id FROM bot_turns LIMIT 70)
				UNION ALL (SELECT 'agent-token:' || id FROM agent_approval_tokens LIMIT 70)) x;
		ANALYZE`); err != nil {
		t.Fatal(err)
	}
	var bypass bool
	if err := ann.QueryRow(ctx, `SELECT rolsuper OR rolbypassrls OR pg_has_role(current_user, (SELECT relowner FROM pg_class WHERE oid = 'bot_turns'::regclass), 'MEMBER')
		FROM pg_roles WHERE rolname = current_user`).Scan(&bypass); err != nil || bypass {
		t.Fatalf("the role skips row-level security (%v)", err)
	}
	for name, q := range map[string]string{
		"a thread's newest 100 messages": `SELECT m.id, s.sender FROM (SELECT * FROM bot_messages WHERE thread_id = (SELECT min(id::text)::uuid FROM bot_threads) ORDER BY id DESC LIMIT 100) m
			JOIN bot_message_senders s ON s.message_id = m.id ORDER BY m.id`,
		"bot_status": `SELECT * FROM bot_status`,
	} {
		plan := strings.Join(strings1(t, ann, "EXPLAIN (ANALYZE, COSTS OFF, TIMING OFF, SUMMARY OFF) "+q), "\n")
		for _, table := range []string{"bot_turns", "agent_approval_tokens"} {
			// a filter that computes the id from the message's author, on every row of the table
			if regexp.MustCompile(`Scan[^\n]* on ` + table + `\b[^\n]*\n\s+Filter: [^\n]*substring`).MatchString(plan) {
				t.Errorf("%s: all of %s is read for each message:\n%s", name, table, plan)
			}
			if !strings.Contains(plan, "Index Scan using "+table+"_pkey on "+table) {
				t.Errorf("%s: %s is not looked up by its id:\n%s", name, table, plan)
			}
			if table == "bot_turns" && !strings.Contains(plan, "Index Scan using bot_turns_agent on bot_turns") {
				t.Errorf("%s: a token's agent's turn is not looked up by its agent:\n%s", name, plan)
			}
			if name != "bot_status" && strings.Contains(plan, "Seq Scan on "+table) { // bot_status counts a bot's turns too
				t.Errorf("%s: all of %s is read:\n%s", name, table, plan)
			}
		}
	}
}

// host_current looks up each host's newest minute by index via LATERAL rather than scanning and
// sorting every historical row of host_minutes.
func TestHostCurrentUsesPerHostIndexLookup(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	_, ann, _ := twoAccounts(t, d)
	if _, err := d.Owner.Exec(ctx, `
		INSERT INTO host_keys (host, account_id, key_hash, created_at) VALUES
			('ann-h1', 1, 'k1', now()),
			('ann-h2', 1, 'k2', now()),
			('ann-archived', 1, 'k3', now()),
			('ann-laptop', 1, 'k4', now()),
			('ann-empty', 1, 'k5', now()),
			('bob-h1', 2, 'k6', now());
		INSERT INTO hosts (name, last_seen, stream_id, online_since, intermittent, archived_at) VALUES
			('ann-h1', now(), gen_random_uuid(), now() - interval '10 minutes', false, NULL),
			('ann-h2', now(), gen_random_uuid(), now() - interval '10 minutes', false, NULL),
			('ann-archived', now(), gen_random_uuid(), now() - interval '10 minutes', false, now() - interval '1 hour'),
			('ann-laptop', now(), NULL, NULL, true, NULL),
			('ann-empty', now(), gen_random_uuid(), now() - interval '10 minutes', false, NULL),
			('bob-h1', now(), gen_random_uuid(), now() - interval '10 minutes', false, NULL);
		INSERT INTO host_minutes (host, minute, samples, cpus, cpu_avg_pct, cpu_steal_avg_pct, load1, mem_total, mem_available_min, disk_total, disk_available_min)
			SELECT h, date_trunc('minute', now()) - (n || ' minutes')::interval, 12, 8, 25.0, 5.0, 2.0, 16000, 8000, 100000, 40000
			FROM unnest(ARRAY['ann-h1', 'ann-h2', 'ann-archived', 'ann-laptop', 'bob-h1']) h, generate_series(1, 600) n;
		ANALYZE hosts, host_keys, host_minutes`); err != nil {
		t.Fatal(err)
	}

	for name, q := range map[string]string{
		"all hosts": `SELECT * FROM host_current`,
		"one host":  `SELECT * FROM host_current WHERE host = 'ann-h1'`,
	} {
		for role, pool := range map[string]*pgxpool.Pool{"owner": d.Owner, "account": ann} {
			plan := strings.Join(strings1(t, pool, "EXPLAIN (ANALYZE, COSTS OFF, TIMING OFF, SUMMARY OFF) "+q), "\n")
			if strings.Contains(plan, "Seq Scan on host_minutes") {
				t.Errorf("%s (%s): host_current seq-scanned host_minutes:\n%s", name, role, plan)
			}
			if strings.Contains(plan, "Sort") {
				t.Errorf("%s (%s): host_current sorted host_minutes:\n%s", name, role, plan)
			}
			if !strings.Contains(plan, "host_minutes_pkey") {
				t.Errorf("%s (%s): host_current did not use host_minutes_pkey:\n%s", name, role, plan)
			}
		}
	}

	// Row equality against the reference DISTINCT ON + host_status definition, including archived,
	// intermittent, and hosts with no minutes.
	const reference = `
		SELECT c.host, c.minute, c.samples, c.cpus, c.cpu_avg_pct, c.cpu_max_pct,
		       c.load1, c.load5, c.load15,
		       c.mem_total, c.mem_available_min, c.swap_total, c.swap_used_max,
		       c.disk_total, c.disk_available_min,
		       c.psi_cpu_some, c.psi_mem_some, c.psi_mem_full, c.psi_io_some, c.psi_io_full,
		       c.oom_kills, c.paseo_mem_max, c.paseo_mem_peak, c.paseo_oom_kills,
		       c.disk_read_bps, c.disk_write_bps, c.disk_iops,
		       c.disk_read_bps_max, c.disk_write_bps_max, c.disk_busy_avg_pct, c.disk_busy_max_pct,
		       c.mem_used_frac, c.disk_used_frac, c.fresh, c.load1_per_cpu,
		       coalesce(s.intermittent, false) AS intermittent,
		       coalesce(s.available, false) AS available,
		       coalesce(s.availability, 'offline') AS availability,
		       c.cpu_steal_avg_pct,
		       c.cpu_steal_max_pct,
		       CASE WHEN c.cpu_avg_pct IS NOT NULL AND c.cpu_steal_avg_pct IS NOT NULL
		            THEN greatest(c.cpu_avg_pct - c.cpu_steal_avg_pct, 0) END AS cpu_exec_avg_pct
		FROM (
		    SELECT DISTINCT ON (host) h.*,
		           CASE WHEN mem_total > 0 THEN 1 - mem_available_min::double precision / mem_total END AS mem_used_frac,
		           CASE WHEN disk_total > 0 THEN 1 - disk_available_min::double precision / disk_total END AS disk_used_frac,
		           minute > now() - interval '3 minutes' AS fresh,
		           CASE WHEN cpus > 0 THEN load1::double precision / cpus END AS load1_per_cpu
		    FROM host_minutes h
		    ORDER BY host, minute DESC
		) c
		LEFT JOIN host_status s ON s.name = c.host`
	var got, want string
	if err := ann.QueryRow(ctx, `SELECT coalesce(jsonb_agg(to_jsonb(v) ORDER BY v.host), '[]')::text FROM host_current v`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if err := ann.QueryRow(ctx, `SELECT coalesce(jsonb_agg(to_jsonb(v) ORDER BY v.host), '[]')::text FROM (`+reference+`) v`).Scan(&want); err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Errorf("host_current mismatch:\n got %s\nwant %s", got, want)
	}
	if strings.Contains(got, `"ann-empty"`) || strings.Contains(got, `"bob-h1"`) {
		t.Errorf("host_current included empty or other-account host: %s", got)
	}
	if !strings.Contains(got, `"availability": "archived"`) || !strings.Contains(got, `"availability": "away"`) {
		t.Errorf("host_current missing archived or away availability: %s", got)
	}
}

// Looking up one workspace's recorded agents or status pushes (host, workspace_id) into
// workflow_run_agents via leakproof text columns and indexes under the account RLS role (the pool
// that serves the agent page), with no Seq Scan or sort over all captures.
func TestRecordedAgentsWorkspaceLookupUsesIndexScan(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	_, ann, _ := twoAccounts(t, d)
	// An earlier test's rows were deleted from this database, but their pages stay until a vacuum, and
	// the planner counts pages. Thousands of dead runs made reading every run, as the policy on
	// workflow_run_agents does, look dearer for each lookup than one pass over all the captures.
	if _, err := d.Owner.Exec(ctx, "VACUUM workflow_runs, workflow_run_agents"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, `
		INSERT INTO host_keys (host, account_id, key_hash, created_at) VALUES
			('h1', 1, 'k-h1', now()),
			('h2', 1, 'k-h2', now()),
			('b1', 2, 'k-b1', now());
		INSERT INTO hosts (name, last_seen) VALUES ('h1', now()), ('h2', now()), ('b1', now());
		INSERT INTO workflows (id, account_id, name, version, created_at, updated_at) VALUES
			('00000000-0000-4000-8000-0000000000a1', 1, 'Ann Flow', 1, now(), now()),
			('00000000-0000-4000-8000-0000000000b1', 2, 'Bob Flow', 1, now(), now());
		INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at) VALUES
			('00000000-0000-4000-8000-0000000000a1', 1, 1, '{}'::jsonb, now()),
			('00000000-0000-4000-8000-0000000000b1', 1, 2, '{}'::jsonb, now());
		INSERT INTO workflow_runs (id, account_id, workflow_id, version, host, title, input, status, created_at, updated_at)
			SELECT ('00000000-0000-4000-8000-' || lpad(to_hex(n), 12, '0'))::uuid,
			       CASE WHEN n % 3 = 0 THEN 2 ELSE 1 END,
			       CASE WHEN n % 3 = 0 THEN '00000000-0000-4000-8000-0000000000b1'::uuid ELSE '00000000-0000-4000-8000-0000000000a1'::uuid END,
			       1,
			       CASE WHEN n % 3 = 0 THEN 'b1' WHEN n % 2 = 0 THEN 'h1' ELSE 'h2' END,
			       'Run ' || n, 'task', 'succeeded', now(), now()
			FROM generate_series(1, 3000) n;
		INSERT INTO workflow_run_agents (run_id, host, agent_id, agent, workspace, captured_at, archived)
			SELECT ('00000000-0000-4000-8000-' || lpad(to_hex(n), 12, '0'))::uuid,
			       CASE WHEN n % 3 = 0 THEN 'b1' WHEN n % 2 = 0 THEN 'h1' ELSE 'h2' END,
			       'ag-' || n,
			       jsonb_build_object('host', CASE WHEN n % 3 = 0 THEN 'b1' WHEN n % 2 = 0 THEN 'h1' ELSE 'h2' END, 'id', 'ag-' || n, 'workspace_id', 'ws-' || (n % 300), 'title', 'Agent ' || n, 'provider', 'claude', 'status', 'idle'),
			       jsonb_build_object('host', CASE WHEN n % 3 = 0 THEN 'b1' WHEN n % 2 = 0 THEN 'h1' ELSE 'h2' END, 'id', 'ws-' || (n % 300), 'name', 'WS ' || (n % 300), 'kind', 'worktree', 'status', 'done', 'directory', '/w/' || (n % 300)),
			       now() - (n || ' seconds')::interval,
			       true
			FROM generate_series(1, 3000) n;
		ANALYZE hosts, host_keys, workspaces, agents, workflow_runs, workflow_run_agents`); err != nil {
		t.Fatal(err)
	}
	var bypass bool
	if err := ann.QueryRow(ctx, `SELECT rolsuper OR rolbypassrls OR pg_has_role(current_user, (SELECT relowner FROM pg_class WHERE oid = 'workflow_run_agents'::regclass), 'MEMBER')
		FROM pg_roles WHERE rolname = current_user`).Scan(&bypass); err != nil || bypass {
		t.Fatalf("account role skips row-level security (%v)", err)
	}

	for name, q := range map[string]string{
		"recorded_agents by id":        `SELECT * FROM recorded_agents WHERE host = 'h1' AND id = 'ag-2'`,
		"recorded_agents by workspace": `SELECT * FROM recorded_agents WHERE host = 'h1' AND workspace_id = 'ws-2'`,
		"recorded_workspace_status":    `SELECT * FROM recorded_workspace_status WHERE host = 'h1' AND id = 'ws-2'`,
	} {
		for role, pool := range map[string]*pgxpool.Pool{"owner": d.Owner, "account": ann} {
			plan := strings.Join(strings1(t, pool, "EXPLAIN (ANALYZE, COSTS OFF, TIMING OFF, SUMMARY OFF) "+q), "\n")
			if strings.Contains(plan, "Seq Scan on workflow_run_agents") {
				t.Errorf("%s (%s): seq-scanned workflow_run_agents:\n%s", name, role, plan)
			}
			if !strings.Contains(plan, "Index Scan") && !strings.Contains(plan, "Bitmap Index Scan") && !strings.Contains(plan, "Index Only Scan") {
				t.Errorf("%s (%s): did not use an index scan on workflow_run_agents:\n%s", name, role, plan)
			}
			if name == "recorded_agents by workspace" || name == "recorded_workspace_status" {
				if !strings.Contains(plan, "agent_workspace_id = 'ws-2'") {
					t.Errorf("%s (%s): did not push down agent_workspace_id into workflow_run_agents:\n%s", name, role, plan)
				}
			}
			if name == "recorded_workspace_status" && !strings.Contains(plan, "workspace_id = 'ws-2'") {
				t.Errorf("%s (%s): did not push down workspace_id into workflow_run_agents:\n%s", name, role, plan)
			}
		}
	}
}

// workspace_status counts every workspace's agents in one pass over agents, and one workspace's by
// index, with the rows its correlated counts gave: an account's own, zero for a workspace without
// agents.
func TestWorkspaceStatusCountsAgentsInOnePass(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	_, ann, _ := twoAccounts(t, d)
	if _, err := d.Owner.Exec(ctx, `
		INSERT INTO host_keys (host, account_id, key_hash, created_at) VALUES
			('ann-h1', 1, 'k1', now()), ('ann-h2', 1, 'k2', now()), ('bob-h1', 2, 'k3', now());
		INSERT INTO hosts (name, last_seen) VALUES ('ann-h1', now()), ('ann-h2', now()), ('bob-h1', now());
		INSERT INTO workspaces (host, id, listed, tags)
			SELECT h, 'w' || n, n % 5 <> 0, CASE WHEN n % 2 = 0 THEN '{Paseo GUI}'::text[] ELSE '{}' END
			FROM unnest(ARRAY['ann-h1', 'ann-h2', 'bob-h1']) h, generate_series(1, 100) n;
		INSERT INTO agents (host, id, workspace_id, status)
			SELECT h, 'a' || n, 'w' || (n % 80 + 1), CASE WHEN n % 7 = 0 THEN 'running' ELSE 'idle' END
			FROM unnest(ARRAY['ann-h1', 'ann-h2', 'bob-h1']) h, generate_series(1, 1000) n;
		ANALYZE hosts, host_keys, workspaces, agents`); err != nil {
		t.Fatal(err)
	}
	const reference = `SELECT w.*,
		(SELECT count(*) FROM agents a WHERE a.host = w.host AND a.workspace_id = w.id)::int AS agents,
		(SELECT count(*) FROM agents a WHERE a.host = w.host AND a.workspace_id = w.id AND a.status = 'running')::int AS running_agents
		FROM workspaces w`
	loops := regexp.MustCompile(`on agents\b.*loops=(\d+)`)
	for role, c := range map[string]struct {
		pool *pgxpool.Pool
		rows int
	}{"owner": {d.Owner, 302}, "account": {ann, 201}} {
		var got, want string
		var n int
		const all = `SELECT count(*), coalesce(json_agg(v ORDER BY v.host, v.id), '[]')::text FROM `
		if err := c.pool.QueryRow(ctx, all+`workspace_status v`).Scan(&n, &got); err != nil {
			t.Fatal(err)
		}
		if err := c.pool.QueryRow(ctx, all+`(`+reference+`) v`).Scan(new(int), &want); err != nil {
			t.Fatal(err)
		}
		if n != c.rows || got != want {
			t.Errorf("%s: workspace_status has %d rows, want %d the same as the correlated counts:\n got %.600s\nwant %.600s", role, n, c.rows, got, want)
		}
		plan := strings.Join(strings1(t, c.pool, "EXPLAIN (ANALYZE, COSTS OFF, TIMING OFF, SUMMARY OFF) SELECT * FROM workspace_status"), "\n")
		reads := loops.FindAllStringSubmatch(plan, -1)
		if len(reads) != 1 || reads[0][1] != "1" {
			t.Errorf("%s: workspace_status read agents more than once:\n%s", role, plan)
		}
		plan = strings.Join(strings1(t, c.pool, "EXPLAIN (COSTS OFF) SELECT * FROM workspace_status WHERE host = 'ann-h1' AND id = 'w3'"), "\n")
		if !strings.Contains(plan, "agents_workspace") {
			t.Errorf("%s: one workspace's status does not look its agents up by index:\n%s", role, plan)
		}
	}
}
