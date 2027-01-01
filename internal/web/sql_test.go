package web

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
)

type sqlResult struct {
	Columns []struct {
		Name string `json:"name"`
		Type string `json:"type"`
	} `json:"columns"`
	Rows      [][]any `json:"rows"`
	RowCount  int     `json:"rowCount"`
	Truncated bool    `json:"truncated"`
	Error     string  `json:"error"`
	Hint      string  `json:"hint"`
}

func sqlPost(t *testing.T, h http.Handler, body string) (int, sqlResult) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/sql", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	signedIn(h, req)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var r sqlResult
	if err := json.Unmarshal(rec.Body.Bytes(), &r); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	return rec.Code, r
}

func q(query string) string {
	b, _ := json.Marshal(map[string]string{"query": query})
	return string(b)
}

func TestSQLReadsAppState(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, sampleReport)
	code, r := sqlPost(t, h, q("SELECT name, paseo_version, online, running_agents::text AS running FROM host_status"))
	if code != http.StatusOK {
		t.Fatalf("status %d: %s", code, r.Error)
	}
	if len(r.Columns) != 4 || r.Columns[0].Name != "name" || r.Columns[2].Type != "bool" {
		t.Errorf("columns = %+v", r.Columns)
	}
	if r.RowCount != 1 || len(r.Rows) != 1 || r.Rows[0][0] != "host-1" || r.Rows[0][1] != "0.15.3" || r.Rows[0][2] != true || r.Rows[0][3] != "1" {
		t.Errorf("rows = %+v", r.Rows)
	}
}

func TestSQLGETWithQueryParameter(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	rec := get(t, h, "/api/sql?q="+url.QueryEscape("SELECT 1 + 1 AS two"), nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"two"`) || !strings.Contains(rec.Body.String(), "[[2]]") {
		t.Fatalf("GET /api/sql = %d %s", rec.Code, rec.Body)
	}
}

func TestSQLRefusesWrites(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	for _, query := range []string{
		"INSERT INTO hosts (name, last_seen) VALUES ('x', now())",
		"UPDATE hosts SET daemon = 'x'",
		"DELETE FROM schema_migrations",
		"CREATE TABLE sneaky (x int)",
		"DROP TABLE hosts",
		"SELECT set_config('role', 'postgres', false)",
		"SELECT 1; DELETE FROM hosts",
	} {
		if code, r := sqlPost(t, h, q(query)); code != http.StatusBadRequest || r.Error == "" {
			t.Errorf("%q: status %d error %q, want 400 with the database's error", query, code, r.Error)
		}
	}
}

func TestSQLCapsRows(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	code, r := sqlPost(t, h, `{"query": "SELECT generate_series(1, 50)", "limit": 10}`)
	if code != http.StatusOK || r.RowCount != 10 || !r.Truncated {
		t.Fatalf("status %d rowCount %d truncated %v", code, r.RowCount, r.Truncated)
	}
	if _, r := sqlPost(t, h, `{"query": "SELECT generate_series(1, 5)", "limit": 10}`); r.Truncated || r.RowCount != 5 {
		t.Errorf("5 rows under a limit of 10: rowCount %d truncated %v", r.RowCount, r.Truncated)
	}
}

// A query past its limit stops there: reading the rest held one of the few SQL connections, and the
// caller, until the statement timeout.
func TestSQLStopsAtTheLimit(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.SQLTimeout = 20 * time.Second })
	start := time.Now()
	code, r := sqlPost(t, h, `{"query": "SELECT generate_series(1, 2000000000)", "limit": 3}`)
	if took := time.Since(start); code != http.StatusOK || r.RowCount != 3 || !r.Truncated || took > 10*time.Second {
		t.Fatalf("status %d rowCount %d truncated %v after %v: %s", code, r.RowCount, r.Truncated, took, r.Error)
	}
	for range 5 { // what stopped it reaches no later query on the connection
		if code, r := sqlPost(t, h, q("SELECT count(*)::text FROM hosts")); code != http.StatusOK {
			t.Fatalf("the next query: %d %s", code, r.Error)
		}
	}
}

// A query that names a column or table that is not there is answered with the ones that are, so the
// caller's next query is right without another to look them up.
func TestSQLNamesTheColumnsThereAre(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	for _, c := range []struct {
		name, query string
		want, not   []string
	}{
		{"a column", "SELECT nope FROM bot_routine_firings", []string{"bot_routine_firings: id, ", "routine_id"}, nil},
		{"through an alias", "SELECT m.nope FROM bots b JOIN bot_messages m ON m.bot_id = b.id", []string{"bots: id, ", "bot_messages: id, ", "created_at"}, nil},
		{"a view", `SELECT nope FROM public."host_status"`, []string{"host_status: ", "running_agents"}, nil},
		{"names in text and comments", "SELECT nope /* agents */ FROM bots -- hosts\nWHERE slug <> 'x''workspaces'", []string{"bots: "}, []string{"agents: ", "hosts: ", "workspaces: "}},
		{"a table", "SELECT * FROM workflow_run_steps", []string{"workflow_run_step_visits"}, []string{": id"}},
		{"a table like none", "SELECT * FROM zzqqxx", nil, []string{"zz"}},
		{"a hidden column", "SELECT * FROM accounts", []string{"accounts: id, username, role_name"}, []string{"password_hash"}},
		{"beside a hidden column", "SELECT nope FROM accounts", []string{"accounts: id, username, role_name"}, []string{"password_hash"}},
		{"another mistake", "SELECT slug FROM bots WHERE", nil, []string{"bots"}},
		{"another schema's table", "SELECT nope FROM pg_catalog.pg_authid", nil, []string{"rolpassword"}},
	} {
		code, r := sqlPost(t, h, q(c.query))
		if code != http.StatusBadRequest || !strings.Contains(r.Error, "SQLSTATE 42") {
			t.Errorf("%s: %d %q", c.name, code, r.Error)
		}
		if len(c.want) == 0 && r.Hint != "" {
			t.Errorf("%s: hint %q, want none", c.name, r.Hint)
		}
		for _, w := range c.want {
			if !strings.Contains(r.Hint, w) {
				t.Errorf("%s: hint %q lacks %q", c.name, r.Hint, w)
			}
		}
		for _, n := range c.not {
			if strings.Contains(r.Hint, n) {
				t.Errorf("%s: hint %q has %q", c.name, r.Hint, n)
			}
		}
	}
	// A query of many tables names a few, not a page of them.
	if _, r := sqlPost(t, h, q("SELECT nope FROM bots, hosts, agents, workspaces, workflows, workflow_runs")); strings.Count(r.Hint, "\n") != maxHintRelations {
		t.Errorf("hint of many tables: %q", r.Hint)
	}
}

// A table whose rows moved stays for a release as old_<name>. A query by its name is answered with where they are, never with the copy, which grows old.
func TestSQLNamesWhereATablesRowsWent(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	if _, err := d.Owner.Exec(context.Background(), `CREATE TABLE old_kettle_logs (id bigint);
		COMMENT ON TABLE old_kettle_logs IS 'Its rows are in kettles, with kind = ''log''';
		CREATE TABLE kettle_log_lines (id bigint)`); err != nil {
		t.Fatal(err)
	}
	for query, want := range map[string]string{
		"SELECT id FROM kettle_logs":        "Its rows are in kettles, with kind = 'log'",
		"SELECT id FROM public.kettle_logs": "Its rows are in kettles, with kind = 'log'",
		"SELECT id FROM kettle_log":         "Tables and views with names like it:\nkettle_log_lines",
	} {
		if code, r := sqlPost(t, h, q(query)); code != http.StatusBadRequest || r.Hint != want {
			t.Errorf("%s: %d hint %q, want %q", query, code, r.Hint, want)
		}
	}
}

func TestSQLTimesOut(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.SQLTimeout = 30 * time.Millisecond })
	start := time.Now()
	code, r := sqlPost(t, h, q("SELECT pg_sleep(1)"))
	if code != http.StatusBadRequest || !strings.Contains(r.Error, "timeout") || time.Since(start) > 3*time.Second {
		t.Fatalf("status %d error %q after %v", code, r.Error, time.Since(start))
	}
}

func TestSQLRejectsEmptyQuery(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	if code, _ := sqlPost(t, h, `{"query": "  "}`); code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400", code)
	}
}

// The contract, through the API: every table and view in the app schema can be read with SQL.
func TestEveryTableIsReadableThroughTheSQLAPI(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v")
	rows, err := d.Owner.Query(t.Context(), `SELECT table_name FROM information_schema.tables WHERE table_schema = 'public'`)
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for rows.Next() {
		var n string
		rows.Scan(&n)
		tables = append(tables, n)
	}
	if len(tables) < 3 {
		t.Fatalf("tables = %v, want hosts, host_status and schema_migrations at least", tables)
	}
	for _, tbl := range tables {
		cols := "*"
		if tbl == "accounts" { // the one table with a hidden column
			cols = "id, username, role_name, created_at, password_changed_at"
			if code, r := sqlPost(t, h, q("SELECT password_hash FROM accounts")); code != http.StatusBadRequest || !strings.Contains(r.Error, "42501") {
				t.Errorf("the hash of a password: status %d %q, want permission denied", code, r.Error)
			}
		}
		if code, r := sqlPost(t, h, q(`SELECT `+cols+` FROM "`+tbl+`" LIMIT 1`)); code != http.StatusOK {
			t.Errorf("%s: status %d %s", tbl, code, r.Error)
		}
	}
}

func TestSQLWalksHostsWorkspacesAndAgents(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, sampleReport)
	code, r := sqlPost(t, h, q(`SELECT d.name, w.name, a.title, a.status FROM hosts d JOIN workspaces w ON w.host = d.name
		JOIN agents a ON a.host = w.host AND a.workspace_id = w.id ORDER BY a.id`))
	if code != http.StatusOK || r.RowCount != 3 || r.Rows[0][0] != "host-1" || r.Rows[0][1] != "Login fix" || r.Rows[0][3] != "running" {
		t.Fatalf("status %d rows %+v error %q", code, r.Rows, r.Error)
	}
}

// A session reads SQL only for this site's own pages: not for another origin's request, nor for one
// that opens as a page. A request with no fetch headers (no browser sent it) and any bearer still read.
func TestSQLSessionReadsAreThisSitesOwnFetches(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	ts := h.(*testServer)
	key := joinHost(t, ts.store, ts.acct, "host-2")
	token, err := ts.store.CreateSQLReadToken(t.Context(), ts.acct, "reader", 0)
	if err != nil {
		t.Fatal(err)
	}
	// The same wrapper as the routes, over a handler that counts the queries it is let run.
	ran := 0
	counted := ts.srv.readSQL(func(viewer) http.HandlerFunc {
		return func(http.ResponseWriter, *http.Request) { ran++ }
	})
	for name, c := range map[string]struct {
		headers map[string]string
		session int // the answer to a session; a bearer always reads
	}{
		"cross-site":                 {map[string]string{"Sec-Fetch-Site": "cross-site", "Sec-Fetch-Mode": "cors"}, http.StatusForbidden},
		"same-site":                  {map[string]string{"Sec-Fetch-Site": "same-site", "Sec-Fetch-Mode": "cors"}, http.StatusForbidden},
		"another origin":             {map[string]string{"Origin": "https://other.example.com"}, http.StatusForbidden},
		"cross-site navigation":      {map[string]string{"Sec-Fetch-Site": "cross-site", "Sec-Fetch-Mode": "navigate"}, http.StatusForbidden},
		"same-origin navigation":     {map[string]string{"Sec-Fetch-Site": "same-origin", "Sec-Fetch-Mode": "navigate"}, http.StatusForbidden},
		"typed address":              {map[string]string{"Sec-Fetch-Site": "none", "Sec-Fetch-Mode": "navigate"}, http.StatusForbidden},
		"navigation, no site header": {map[string]string{"Sec-Fetch-Mode": "navigate"}, http.StatusForbidden},
		"same-origin fetch":          {map[string]string{"Sec-Fetch-Site": "same-origin", "Sec-Fetch-Mode": "cors"}, http.StatusOK},
		"no fetch headers":           {nil, http.StatusOK},
	} {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			path, body := "/api/sql?q="+url.QueryEscape("SELECT 1 + 1 AS two"), ""
			if method == http.MethodPost {
				path, body = "/api/sql", q("SELECT 1 + 1 AS two")
			}
			for who, bearer := range map[string]string{"session": "", "SQL token": token.Token, "host key": key} {
				want, headers := http.StatusOK, map[string]string{}
				for k, v := range c.headers {
					headers[k] = v
				}
				if bearer == "" {
					want = c.session
				} else {
					headers["Authorization"] = "Bearer " + bearer
				}
				rec := call(t, h, method, path, body, headers)
				if rec.Code != want || strings.Contains(rec.Body.String(), "[[2]]") != (want == http.StatusOK) {
					t.Errorf("%s, %s, %s: %d %s, want %d", name, method, who, rec.Code, rec.Body, want)
				}
				if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
					t.Errorf("%s, %s, %s: Cache-Control = %q, want no-store", name, method, who, cc)
				}
			}
			before := ran
			req := httptest.NewRequest(method, path, strings.NewReader(body))
			for k, v := range c.headers {
				req.Header.Set(k, v)
			}
			signedIn(h, req)
			counted(httptest.NewRecorder(), req)
			if got := ran - before; got != map[bool]int{true: 1}[c.session == http.StatusOK] {
				t.Errorf("%s, %s: a session's request ran %d queries", name, method, got)
			}
		}
	}
}

const whichPool = "SELECT current_setting('application_name')"

// Heavy SQL queues on a pool of its own: with every connection of it busy and more waiting, a page
// still answers.
func TestPagesAnswerWhileTheSQLPoolIsFull(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.SQLTimeout = 2 * time.Minute })
	key := keyOf(t, h, "host-1")

	// The scans run for as long as the test holds this lock, so nothing here depends on speed.
	lock, err := d.Owner.Acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()
	if _, err := lock.Exec(t.Context(), "SELECT pg_advisory_lock(42)"); err != nil {
		t.Fatal(err)
	}
	scans, stop := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	defer wg.Wait()
	defer stop()
	defer lock.Exec(context.Background(), "SELECT pg_advisory_unlock(42)") //nolint:errcheck
	for range 8 {
		wg.Go(func() {
			req := httptest.NewRequestWithContext(scans, http.MethodPost, "/api/sql", strings.NewReader(q("SELECT pg_advisory_xact_lock_shared(42)")))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+key)
			h.Handler.ServeHTTP(httptest.NewRecorder(), req)
		})
	}
	eventually(t, "the scans to fill their pool", func() bool {
		var busy int
		if err := d.Owner.QueryRow(t.Context(), `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE '%advisory_xact_lock_shared%'`).Scan(&busy); err != nil {
			t.Fatal(err)
		}
		return busy >= 3
	})

	page, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	req := httptest.NewRequestWithContext(page, http.MethodGet, "/workflows", nil)
	signedIn(h, req)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || page.Err() != nil {
		t.Fatalf("GET /workflows with the SQL pool full = %d (%v)", rec.Code, page.Err())
	}
}

func TestSQLCallersUseTheSQLPoolAndPagesTheirOwn(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	_, mcp := mintMCP(t, h)
	var token struct{ Token string }
	if rec := call(t, h, http.MethodPost, "/api/sql-tokens", `{"name":"Example","ttl_days":1}`, sameOriginFetch); json.Unmarshal(rec.Body.Bytes(), &token) != nil || token.Token == "" {
		t.Fatalf("make a SQL token: %d %s", rec.Code, rec.Body)
	}
	bearer := func(tok string) map[string]string { return map[string]string{"Authorization": "Bearer " + tok} }
	for name, c := range map[string]struct{ got, want string }{
		"a page's own query": {call(t, h, http.MethodPost, "/api/sql", q(whichPool), sameOriginFetch).Body.String(), "intelligence-page"},
		"a host key":         {call(t, anon(h), http.MethodPost, "/api/sql", q(whichPool), bearer(keyOf(t, h, "host-1"))).Body.String(), "intelligence-sql"},
		"a SQL token":        {call(t, anon(h), http.MethodPost, "/api/sql", q(whichPool), bearer(token.Token)).Body.String(), "intelligence-sql"},
		"an MCP query": {rpc(t, h, mcp, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"query","arguments":`+q(whichPool)+`}}`),
			"intelligence-sql"},
	} {
		if !strings.Contains(c.got, c.want) {
			t.Errorf("%s ran on another pool than %s: %s", name, c.want, c.got)
		}
	}

	// A bot card makes only the review card's own reads, which cannot name their pool: count what the
	// SQL pool hands out instead. Nothing else in this test asks for one of its connections meanwhile.
	srv := h.(*testServer)
	pool, err := srv.srv.store.SQLReader(t.Context(), srv.acct)
	if err != nil {
		t.Fatal(err)
	}
	read, err := reviewReadFiles.ReadFile("ts/mcp_reads/prefill.sql")
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		query    string
		status   int
		answer   string
		acquired int64
	}{
		"a bot card's own read":  {strings.Replace(string(read), "$ID", "11111111-2222-4333-8444-555555555555", 1), http.StatusOK, `"isError":false`, 1},
		"a bot card's other SQL": {whichPool, http.StatusForbidden, "only the review card's own reads are allowed", 0},
	} {
		before := pool.Stat().AcquireCount()
		rec := call(t, h, http.MethodPost, "/api/bots/mcp/tools/call", `{"server":"intelligence","name":"query","arguments":`+q(c.query)+`}`, sameOriginFetch)
		if rec.Code != c.status || !strings.Contains(rec.Body.String(), c.answer) {
			t.Errorf("%s = %d %s, want %d with %s", name, rec.Code, rec.Body, c.status, c.answer)
		}
		if got := pool.Stat().AcquireCount() - before; got != c.acquired {
			t.Errorf("%s took %d connections of the SQL pool, want %d", name, got, c.acquired)
		}
	}
}
