package web

import (
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// homeBenchSeed is 13 bots with a history (3,900 messages, 1,300 turns, 1,000 runs) and 40 asks:
// 10 waiting goals, 10 pending proposals, 10 waiting runs, 5 permission requests and 5 messages a
// bot failed to answer.
const homeBenchSeed = `
INSERT INTO bots (account_id, slug, name, role, provider, model, bg_provider, bg_model, is_primary, created_by)
SELECT a.id, 'bench-' || n, 'Bench ' || n, 'Example bot', 'claude', 'm', 'claude', 'm', n = 1, 'seed'
FROM accounts a, generate_series(1, 13) n;
INSERT INTO bot_threads (account_id, bot_id, title, is_default, created_by) SELECT account_id, id, '', true, 'seed' FROM bots;
INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, model_class, status, host, outcome, replied, created_by, created_at, finished_at)
SELECT t.account_id, t.bot_id, t.id, 'message', 'foreground', 'succeeded', 'host-1', 'replied', true, 'seed', now() - n * interval '1 hour', now() - n * interval '1 hour'
FROM bot_threads t, generate_series(1, 100) n;
INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, created_at, turn_id)
SELECT u.account_id, u.bot_id, u.thread_id, CASE WHEN n = 1 THEN 'user' ELSE 'bot' END, CASE WHEN n = 1 THEN 'owner' ELSE 'bot' END, 'seed',
	repeat('Example words. ', 40), u.created_at + n * interval '1 minute', u.id
FROM bot_turns u, generate_series(1, 3) n ORDER BY u.created_at, n;
INSERT INTO workflows (account_id, name, version, created_at, updated_at) SELECT id, 'Example task', 1, now(), now() FROM accounts;
INSERT INTO workflow_versions (workflow_id, account_id, version, definition, created_at)
SELECT id, account_id, 1, '{"host":"host-1","steps":[{"id":"a","title":"Do it","prompt":"Do it"}]}', now() FROM workflows;
INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, note, created_at, updated_at)
SELECT w.account_id, w.id, 1, 'host-1', 'Run ' || n, 'in', CASE WHEN n <= 10 THEN 'waiting' ELSE 'succeeded' END, 'Which colour?', now() - n * interval '1 hour', now() - n * interval '1 hour'
FROM workflows w, generate_series(1, 1000) n;
INSERT INTO workflow_run_events (run_id, account_id, at, kind, text)
SELECT r.id, r.account_id, r.created_at, k, 'Example' FROM workflow_runs r, unnest(ARRAY['start', 'ask', 'reply', 'next', 'done']) k;
INSERT INTO workflow_proposals (account_id, proposer, operation, workflow_id, summary, input, host, before_state, created_at, expires_at)
SELECT w.account_id, 'host:host-1', 'run', w.id, 'Proposal ' || n, 'in', 'host-1',
	jsonb_build_object('name', w.name, 'description', w.description, 'version', w.version, 'isDefault', w.is_default, 'deleted', w.deleted_at IS NOT NULL, 'definition', v.definition),
	now() - n * interval '1 hour', now() + interval '7 days'
FROM workflows w JOIN workflow_versions v ON v.workflow_id = w.id, generate_series(1, 10) n;
INSERT INTO agent_approval_tokens (account_id, requested_host, reason, requested_scope, requested_actions, requested_ttl_seconds, claim_hash, request_expires_at)
SELECT id, 'host-1', 'Answer runs', 'all', ARRAY['approve'], 3600, 'bench-' || n, now() + interval '1 day' FROM accounts, generate_series(1, 5) n;
INSERT INTO bot_goals (account_id, bot_id, thread_id, title, objective, status, blocked_reason, created_by, updated_at)
SELECT t.account_id, t.bot_id, t.id, 'Goal', 'Plan it', 'needs_input', 'Which day?', 'owner', now()
FROM bot_threads t JOIN bots b ON b.id = t.bot_id WHERE substr(b.slug, 7)::int <= 10;
WITH f AS (INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, model_class, status, outcome, error, created_by, created_at, finished_at)
	SELECT t.account_id, t.bot_id, t.id, 'message', 'foreground', 'failed', 'failed', 'Example error', 'seed', now(), now()
	FROM bot_threads t JOIN bots b ON b.id = t.bot_id WHERE substr(b.slug, 7)::int <= 5 RETURNING *)
INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, created_at, turn_id)
SELECT account_id, bot_id, thread_id, 'user', 'owner', 'seed', 'Can you check the example?', now(), id FROM f;
UPDATE bot_threads t SET last_message_at = (SELECT max(created_at) FROM bot_messages m WHERE m.thread_id = t.id);
ANALYZE;`

// homeBenchLarge adds years of use to it, none of which waits: 5,000 more runs with 25,000 events,
// 4,000 decided proposals with a 4 kB prompt, 500 decided permissions, and a week's worth of failed
// messages in each chat that the owner has written after. Its workflow's definition grows to 30 kB.
const homeBenchLarge = `
UPDATE workflow_versions SET definition = jsonb_set(definition, '{steps,0,prompt}', to_jsonb((SELECT string_agg(md5(n::text), ' ') FROM generate_series(1, 900) n)));
UPDATE workflow_proposals p SET before_state = jsonb_set(before_state, '{definition}', v.definition) FROM workflow_versions v WHERE v.workflow_id = p.workflow_id;
WITH r AS (INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, note, created_at, updated_at)
	SELECT w.account_id, w.id, 1, 'host-1', 'Old run ' || n, 'in', (ARRAY['succeeded', 'failed', 'canceled'])[1 + n % 3], 'Which colour?', now() - n * interval '2 hours', now() - n * interval '2 hours'
	FROM workflows w, generate_series(1, 5000) n RETURNING *)
INSERT INTO workflow_run_events (run_id, account_id, at, kind, text)
SELECT r.id, r.account_id, r.created_at, k, 'Example' FROM r, unnest(ARRAY['start', 'ask', 'reply', 'next', 'done']) k;
INSERT INTO workflow_proposals (account_id, proposer, operation, workflow_id, summary, input, host, before_state, created_at, expires_at, status, decided_at, asker_told_at)
SELECT p.account_id, p.proposer, 'run', p.workflow_id, 'Old proposal ' || n, (SELECT string_agg(md5((n * i)::text), ' ') FROM generate_series(1, 120) i), p.host, p.before_state,
	now() - n * interval '2 hours', now() - n * interval '2 hours' + interval '7 days', 'rejected', now() - n * interval '2 hours', now()
FROM (SELECT * FROM workflow_proposals LIMIT 1) p, generate_series(1, 4000) n;
UPDATE workflow_proposals SET proposed_by = 'bot/bench-2 turn ' || (SELECT id FROM bot_turns ORDER BY id LIMIT 1) WHERE status = 'pending';
INSERT INTO agent_approval_tokens (account_id, requested_host, reason, requested_scope, requested_actions, requested_ttl_seconds, claim_hash, request_expires_at, status, decided_at, asker_told_at)
SELECT id, 'host-1', 'Answer runs', 'all', ARRAY['approve'], 3600, 'old-' || n, now() - interval '1 day', 'denied', now() - interval '1 day', now() FROM accounts, generate_series(1, 500) n;
UPDATE bot_turns SET status = 'failed', outcome = 'failed', error = 'Example error' WHERE status = 'succeeded' AND created_at > now() - interval '30 hours' AND created_at < now() - interval '2 hours';
DELETE FROM bot_messages m USING bot_turns t WHERE t.id = m.turn_id AND t.status = 'failed' AND m.role = 'bot';
ANALYZE;`

// homeBenchBots makes it 20 bots and 20,000 messages.
const homeBenchBots = `
INSERT INTO bots (account_id, slug, name, role, provider, model, bg_provider, bg_model, created_by)
SELECT a.id, 'more-' || n, 'More ' || n, 'Example bot', 'claude', 'm', 'claude', 'm', 'seed' FROM accounts a, generate_series(1, 7) n;
INSERT INTO bot_threads (account_id, bot_id, title, is_default, created_by) SELECT account_id, id, '', true, 'seed' FROM bots WHERE slug LIKE 'more-%';
INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, created_at)
SELECT t.account_id, t.bot_id, t.id, CASE WHEN n % 2 = 1 THEN 'user' ELSE 'bot' END, CASE WHEN n % 2 = 1 THEN 'owner' ELSE 'bot' END, 'seed', repeat('Example words. ', 40), now() - interval '1 day' + n * interval '1 second'
FROM generate_series(1, 3000) n, bot_threads t JOIN bots b ON b.id = t.bot_id WHERE b.slug LIKE 'more-%' ORDER BY n, t.id LIMIT 20000 - (SELECT count(*) FROM bot_messages);
UPDATE bot_threads t SET last_message_at = (SELECT max(created_at) FROM bot_messages m WHERE m.thread_id = t.id);
INSERT INTO bot_reads (account_id, bot_id, last_read_message_id) SELECT account_id, bot_id, max(id) FROM bot_messages GROUP BY 1, 2;
ANALYZE;`

// serverRole has tx read as the server's own role does: the tables' owner, whom no row policy
// limits, but no superuser. (The test database's own is one.)
const serverRole = `CREATE ROLE bench_server NOSUPERUSER BYPASSRLS;
GRANT SELECT ON ALL TABLES IN SCHEMA public TO bench_server;
SET LOCAL ROLE bench_server`

// TestBotsHomeSpeed says how long GET /bots and what its stream reads take with homeBenchSeed, and
// with homeBenchLarge and homeBenchBots as well: the median and 95th percentile of 200 of each, or
// of what fits in 5 seconds. The page and its stream
// read as the account's role, whose rows policies choose; the list is also timed as the server's own.
// BOTS_HOME_SPEED=1 scripts/with-test-postgres go test -count=1 -v -run TestBotsHomeSpeed ./internal/web
func TestBotsHomeSpeed(t *testing.T) {
	t.Parallel()
	if os.Getenv("BOTS_HOME_SPEED") == "" {
		t.Skip("BOTS_HOME_SPEED not set")
	}
	h, d := dbServer(t)
	ts := h.(*testServer)
	pool, err := ts.store.Reader(t.Context(), ts.acct)
	if err != nil {
		t.Fatal(err)
	}
	for _, size := range []struct{ name, seed string }{{"40 asks", homeBenchSeed}, {"40 asks and years of use", homeBenchLarge}, {"20 bots, 20,000 messages", homeBenchBots}} {
		if _, err := d.Owner.Exec(t.Context(), size.seed); err != nil {
			t.Fatal(err)
		}
		measure := func(what string, fn func()) {
			fn() // the first plans and connects
			var took []time.Duration
			for start := time.Now(); len(took) < 200 && (len(took) < 20 || time.Since(start) < 5*time.Second); {
				began := time.Now()
				fn()
				took = append(took, time.Since(began))
			}
			slices.Sort(took)
			t.Logf("%s: %s: median %v, p95 %v", size.name, what, took[len(took)/2].Round(10*time.Microsecond), took[len(took)*95/100].Round(10*time.Microsecond))
		}
		bytes := 0
		measure("GET /bots", func() {
			rec := get(t, h, "/bots", nil)
			if rec.Code != http.StatusOK {
				t.Fatal(rec.Code)
			}
			bytes = rec.Body.Len()
		})
		t.Logf("%s: GET /bots: %d bytes", size.name, bytes)
		measure("GET /bots/{slug}", func() {
			if rec := get(t, h, "/bots/bench-1", nil); rec.Code != http.StatusOK {
				t.Fatal(rec.Code)
			}
		})
		for what, q := range map[string]string{"bot_status": `SELECT * FROM bot_status`, "bot_status, one bot": `SELECT * FROM bot_status WHERE slug = 'bench-1'`} {
			measure(what, func() {
				if _, err := pool.Exec(t.Context(), q); err != nil {
					t.Fatal(err)
				}
			})
		}
		// who asked is looked up for each row it lists, never for every proposal there ever was
		measure("GET /workflow-proposals", func() {
			if rec := get(t, h, "/workflow-proposals", nil); rec.Code != http.StatusOK {
				t.Fatal(rec.Code)
			}
		})
		measure("roster read", func() {
			if _, err := readBotRoster(t.Context(), pool); err != nil {
				t.Fatal(err)
			}
		})
		measure("needs you read", func() {
			if n, err := readNeedsYou(t.Context(), pool); err != nil || n.Total != 40 {
				t.Fatalf("%d asks, %v", n.Total, err)
			}
		})
		count := func(tx pgx.Tx) {
			var n int
			if err := tx.QueryRow(t.Context(), `SELECT count(*) FROM (SELECT * FROM needs_you ORDER BY older, asked_at DESC, id LIMIT 200) x`).Scan(&n); err != nil || n != 40 {
				t.Fatalf("%d asks, %v", n, err)
			}
		}
		for _, as := range []struct {
			what, setup string
			pool        *pgxpool.Pool
		}{{"the list's query as the account's role", `SELECT 1`, pool}, {"the list's query as the server's role", serverRole, d.Owner}} {
			tx, err := as.pool.Begin(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(t.Context(), as.setup); err != nil {
				t.Fatal(err)
			}
			measure(as.what, func() { count(tx) })
			rows, err := tx.Query(t.Context(), `EXPLAIN (ANALYZE, BUFFERS) SELECT * FROM needs_you ORDER BY older, asked_at DESC, id LIMIT 200`)
			if err != nil {
				t.Fatal(err)
			}
			plan, err := pgx.CollectRows(rows, pgx.RowTo[string])
			if err != nil {
				t.Fatal(err)
			}
			if file := os.Getenv("BOTS_HOME_PLANS"); file != "" {
				name := file + "/" + strings.ReplaceAll(size.name+" "+as.what, " ", "-") + ".txt"
				if err := os.WriteFile(name, []byte(strings.Join(plan, "\n")), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := tx.Rollback(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
	}
}
