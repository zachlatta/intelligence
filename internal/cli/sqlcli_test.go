package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// sqlServer answers /api/sql with answer, and records each request's query, limit and key.
type sqlSent struct {
	Path, Auth, Agent, Query string
	Limit                    int
}

func sqlServer(t *testing.T, code int, answer string) (*httptest.Server, *[]sqlSent) {
	t.Helper()
	var sent []sqlSent
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Query string `json:"query"`
			Limit int    `json:"limit"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		sent = append(sent, sqlSent{r.Method + " " + r.URL.Path, r.Header.Get("Authorization"), r.Header.Get(workflow.AgentHeader), body.Query, body.Limit})
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_, _ = io.WriteString(w, answer)
	}))
	t.Cleanup(s.Close)
	return s, &sent
}

func runSQLCLI(t *testing.T, home, stdin, cmd string, args ...string) (int, string, string) {
	t.Helper()
	var out, errb bytes.Buffer
	env := map[string]string{"HOME": home, "PASEO_AGENT_ID": "agent-7"}
	code := SQLCLI(t.Context(), cmd, args, func(k string) string { return env[k] }, strings.NewReader(stdin), &out, &errb, http.DefaultClient)
	return code, out.String(), errb.String()
}

const twoRows = `{"columns":[{"name":"id","type":"uuid"},{"name":"status","type":"text"},{"name":"n","type":"int8"},{"name":"meta","type":"jsonb"},{"name":"note","type":"text"}],
	"rows":[["r1","running",3,{"a":[1,2]},null],["r2","waiting",12345678901234,null,"a, \"quoted\"\nline"]],"rowCount":2,"truncated":false}`

func TestSQLCLISendsTheQueryWithTheHostsKey(t *testing.T) {
	t.Parallel()
	s, sent := sqlServer(t, http.StatusOK, twoRows)
	home := boxHome(t, s.URL)

	code, out, errOut := runSQLCLI(t, home, "", "sql", "SELECT id, status FROM workflow_runs", "LIMIT 2")
	if code != 0 || errOut != "" {
		t.Fatalf("sql: %d %q %q", code, out, errOut)
	}
	got := (*sent)[0]
	if got.Path != "POST /api/sql" || got.Auth != "Bearer host-key" || got.Agent != "agent-7" || got.Query != "SELECT id, status FROM workflow_runs LIMIT 2" || got.Limit != 1000 {
		t.Fatalf("sent %+v", got)
	}
	// CSV, as pdw sql prints it: a header, NULL as nothing, JSON as JSON, big integers exact.
	want := "id,status,n,meta,note\nr1,running,3,\"{\"\"a\"\":[1,2]}\",\nr2,waiting,12345678901234,,\"a, \"\"quoted\"\"\nline\"\n"
	if out != want {
		t.Fatalf("csv:\n%s\nwant:\n%s", out, want)
	}

	// The query from standard input or a file, and --limit.
	if code, _, errOut := runSQLCLI(t, home, "SELECT 1\n", "sql", "--limit", "5", "-"); code != 0 || (*sent)[1].Query != "SELECT 1" || (*sent)[1].Limit != 5 {
		t.Fatalf("stdin: %d %q %+v", code, errOut, (*sent)[1])
	}
	file := filepath.Join(t.TempDir(), "q.sql")
	if err := os.WriteFile(file, []byte("SELECT 2 -- from a file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, errOut := runSQLCLI(t, home, "", "sql", "@"+file); code != 0 || (*sent)[2].Query != "SELECT 2 -- from a file" {
		t.Fatalf("@file: %d %q %+v", code, errOut, (*sent)[2])
	}

	// --json prints the server's answer; --table aligns it for reading.
	code, out, _ = runSQLCLI(t, home, "", "sql", "--json", "SELECT 1")
	var res struct {
		RowCount int `json:"rowCount"`
	}
	if code != 0 || json.Unmarshal([]byte(out), &res) != nil || res.RowCount != 2 {
		t.Fatalf("--json: %d %q", code, out)
	}
	code, out, _ = runSQLCLI(t, home, "", "sql", "--table", "SELECT 1")
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if code != 0 || len(lines) != 5 || !strings.HasPrefix(lines[0], "id | status  | n ") || !strings.HasPrefix(lines[1], "---+---------+---") ||
		!strings.Contains(lines[3], `a, "quoted"\nline`) || lines[4] != "(2 rows)" {
		t.Fatalf("--table:\n%s", out)
	}
}

func TestSQLCLIRefusesAndReports(t *testing.T) {
	t.Parallel()
	s, sent := sqlServer(t, http.StatusOK, twoRows)
	home := boxHome(t, s.URL)
	for _, args := range [][]string{
		{},                           // no query
		{"   "},                      // blank
		{"--limit", "0", "SELECT 1"}, // out of range
		{"--limit", "10001", "SELECT 1"},
		{"--json", "--table", "SELECT 1"},
		{"@"},
		{"@" + filepath.Join(t.TempDir(), "missing.sql")},
		{"-", "SELECT 1"}, // - is the whole query
	} {
		if code, _, errOut := runSQLCLI(t, home, "", "sql", args...); code != 2 || !strings.Contains(errOut, "usage: intelligence sql") {
			t.Errorf("%q: %d %q, want usage", args, code, errOut)
		}
	}
	if len(*sent) != 0 {
		t.Fatalf("sent %d bad queries", len(*sent))
	}

	// The database's refusal, and a truncated answer's warning, go to standard error.
	bad, _ := sqlServer(t, http.StatusBadRequest, `{"error":"cannot execute DELETE in a read-only transaction (SQLSTATE 25006)"}`)
	if code, out, errOut := runSQLCLI(t, boxHome(t, bad.URL), "", "sql", "DELETE FROM hosts"); code != 1 || out != "" || !strings.Contains(errOut, "read-only transaction") {
		t.Fatalf("refusal: %d %q %q", code, out, errOut)
	}
	hinted, _ := sqlServer(t, http.StatusBadRequest, `{"error":"column \"nope\" does not exist (SQLSTATE 42703)","hint":"columns:\nbots: id, slug"}`)
	if code, out, errOut := runSQLCLI(t, boxHome(t, hinted.URL), "", "sql", "SELECT nope FROM bots"); code != 1 || out != "" || errOut != "column \"nope\" does not exist (SQLSTATE 42703) (400 Bad Request)\ncolumns:\nbots: id, slug\n" {
		t.Fatalf("hint: %d %q %q", code, out, errOut)
	}
	unauth, _ := sqlServer(t, http.StatusUnauthorized, `{"message":"bad or missing host key"}`)
	if code, _, errOut := runSQLCLI(t, boxHome(t, unauth.URL), "", "sql", "SELECT 1"); code != 1 || !strings.Contains(errOut, "bad or missing host key") {
		t.Fatalf("401: %d %q", code, errOut)
	}
	trunc, _ := sqlServer(t, http.StatusOK, `{"columns":[{"name":"n","type":"int4"}],"rows":[[1]],"rowCount":1,"truncated":true}`)
	if code, out, errOut := runSQLCLI(t, boxHome(t, trunc.URL), "", "sql", "--limit", "1", "SELECT 1"); code != 0 || out != "n\n1\n" || !strings.Contains(errOut, "truncated") {
		t.Fatalf("truncated: %d %q %q", code, out, errOut)
	}
}

func TestSQLOverBotTurnSocket(t *testing.T) {
	t.Parallel()
	sock := filepath.Join(t.TempDir(), "sql.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	s, sent := sqlServer(t, http.StatusOK, `{"columns":[{"name":"name"}],"rows":[["example"]],"rowCount":1}`)
	srv := &http.Server{Handler: s.Config.Handler}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	env := map[string]string{runner.EnvAgentSock: sock, "INTELLIGENCE_BOT_TURN_ID": testTurn, "PASEO_AGENT_ID": "agent-1"}
	getenv := func(k string) string { return env[k] }
	for _, tc := range []struct {
		cmd     string
		args    []string
		queries []string
		limit   int
	}{
		{"sql", []string{"--limit", "3", "SELECT 1"}, []string{"SELECT 1"}, 3},
		{"schema", []string{"bots"}, []string{"ILIKE '%bots%'"}, 10000},
		{"describe", []string{"bots"}, []string{"c.relname = 'bots'"}, 10000},
		{"bot", []string{"ls"}, []string{"FROM bot_status"}, 1000},
		{"bot", []string{"list"}, []string{"FROM bot_status"}, 1000},
		{"bot", []string{"show", "example"}, []string{"FROM bot_status", "FROM bot_files", "FROM bot_routine_status"}, 1000},
	} {
		var out, errb bytes.Buffer
		before := len(*sent)
		var code int
		if tc.cmd == "bot" {
			code = BotCLI(t.Context(), tc.args, getenv, nil, &out, &errb, nil)
		} else {
			code = SQLCLI(t.Context(), tc.cmd, tc.args, getenv, nil, &out, &errb, nil)
		}
		if code != 0 || strings.Count(out.String(), "example") != len(tc.queries) || len(*sent)-before != len(tc.queries) {
			t.Errorf("%s %v: exit %d, output %q, error %q", tc.cmd, tc.args, code, out.String(), errb.String())
			continue
		}
		for i, req := range (*sent)[before:] {
			if req.Path != "POST /v2/bot-turns/"+testTurn+"/sql" || req.Auth != "" || req.Agent != "agent-1" ||
				!strings.Contains(req.Query, tc.queries[i]) || req.Limit != tc.limit {
				t.Errorf("%s %v: unexpected socket request %+v", tc.cmd, tc.args, req)
			}
		}
	}
	delete(env, runner.EnvAgentSock)
	env["INTELLIGENCE_AGENT_SOCKET"] = sock
	if code := SQLCLI(t.Context(), "sql", []string{"SELECT 1"}, getenv, nil, io.Discard, io.Discard, nil); code != 0 {
		t.Error("sql did not use INTELLIGENCE_AGENT_SOCKET")
	}
	if code := BotCLI(t.Context(), []string{"ls"}, getenv, nil, io.Discard, io.Discard, nil); code != 0 {
		t.Error("bot ls did not use INTELLIGENCE_AGENT_SOCKET")
	}
	delete(env, "INTELLIGENCE_AGENT_SOCKET")
	env[runner.EnvAgentSock] = sock
	before := len(*sent)
	for _, id := range []string{"", "not-a-uuid", testTurn + "/../other"} {
		env["INTELLIGENCE_BOT_TURN_ID"] = id
		for _, cmd := range []string{"sql", "schema", "describe"} {
			var errb bytes.Buffer
			code := SQLCLI(t.Context(), cmd, []string{"bots"}, getenv, nil, io.Discard, &errb, nil)
			if code != 1 || errb.String() != "intelligence "+cmd+" does not work inside a run's container: its agent socket serves only the run's own moves\n" {
				t.Errorf("%s with turn %q: exit %d, error %q", cmd, id, code, errb.String())
			}
		}
		if code := BotCLI(t.Context(), []string{"ls"}, getenv, nil, io.Discard, io.Discard, nil); code != 1 {
			t.Errorf("bot ls with turn %q: exit %d", id, code)
		}
	}
	if len(*sent) != before {
		t.Error("a missing or malformed turn ID reached the socket")
	}
}

// In a container bot's routine gate the socket carries its SQL, by the gate's id and with no host key.
func TestSQLOverBotGateSocket(t *testing.T) {
	t.Parallel()
	sock := filepath.Join(t.TempDir(), "sql.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	s, sent := sqlServer(t, http.StatusOK, `{"columns":[{"name":"name"}],"rows":[["example"]],"rowCount":1}`)
	srv := &http.Server{Handler: s.Config.Handler}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	env := map[string]string{runner.EnvAgentSock: sock, runner.EnvBotGateID: testTurn}
	getenv := func(k string) string { return env[k] }
	for i, cmd := range []string{"sql", "schema", "describe"} {
		var out, errb bytes.Buffer
		if code := SQLCLI(t.Context(), cmd, []string{"bots"}, getenv, nil, &out, &errb, nil); code != 0 || out.String() != "name\nexample\n" {
			t.Fatalf("%s: exit %d, output %q, error %q", cmd, code, out.String(), errb.String())
		}
		if r := (*sent)[i]; r.Path != "POST /v2/bot-gates/"+testTurn+"/sql" || r.Auth != "" {
			t.Fatalf("%s: unexpected socket request %+v", cmd, r)
		}
	}
	for _, id := range []string{"", "nope", testTurn + "/../other"} {
		env[runner.EnvBotGateID] = id
		if code := SQLCLI(t.Context(), "sql", []string{"SELECT 1"}, getenv, nil, io.Discard, io.Discard, nil); code != 1 || len(*sent) != 3 {
			t.Errorf("gate %q: exit %d, %d requests", id, code, len(*sent))
		}
	}
}

func TestSchemaAndDescribeCLI(t *testing.T) {
	t.Parallel()
	s, sent := sqlServer(t, http.StatusOK, `{"columns":[{"name":"name","type":"text"}],"rows":[["workflow_runs"]],"rowCount":1,"truncated":false}`)
	home := boxHome(t, s.URL)

	if code, out, errOut := runSQLCLI(t, home, "", "schema"); code != 0 || out != "name\nworkflow_runs\n" {
		t.Fatalf("schema: %d %q %q", code, out, errOut)
	}
	if q := (*sent)[0].Query; !strings.Contains(q, "nspname = 'public'") || !strings.Contains(q, "obj_description") || strings.Contains(q, "ILIKE") {
		t.Fatalf("schema query = %s", q)
	}
	if code, _, _ := runSQLCLI(t, home, "", "schema", "run_events"); code != 0 || !strings.Contains((*sent)[1].Query, "ILIKE '%run_events%'") {
		t.Fatalf("schema filter: %d %s", code, (*sent)[1].Query)
	}
	if code, _, _ := runSQLCLI(t, home, "", "describe", "public.workflow_runs"); code != 0 ||
		!strings.Contains((*sent)[2].Query, "c.relname = 'workflow_runs'") || !strings.Contains((*sent)[2].Query, "col_description") {
		t.Fatalf("describe: %d %s", code, (*sent)[2].Query)
	}
	for _, c := range []struct {
		cmd  string
		args []string
	}{
		{"describe", nil},
		{"describe", []string{"x'; DROP TABLE hosts; --"}},
		{"describe", []string{"a", "b"}},
		{"schema", []string{"it's"}},
	} {
		if code, _, errOut := runSQLCLI(t, home, "", c.cmd, c.args...); code != 2 || !strings.Contains(errOut, "usage:") {
			t.Errorf("%s %q: %d %q, want usage", c.cmd, c.args, code, errOut)
		}
	}
	if len(*sent) != 3 {
		t.Fatalf("sent %d queries, want 3", len(*sent))
	}

	empty, _ := sqlServer(t, http.StatusOK, `{"columns":[{"name":"column","type":"text"}],"rows":[],"rowCount":0,"truncated":false}`)
	if code, _, errOut := runSQLCLI(t, boxHome(t, empty.URL), "", "describe", "nope"); code != 1 || !strings.Contains(errOut, "intelligence schema nope") {
		t.Fatalf("describe a missing relation: %d %q", code, errOut)
	}
}

func TestCLIInputSendsARunMoreInput(t *testing.T) {
	t.Parallel()
	var paths, texts, agents []string
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		paths, texts, agents = append(paths, r.URL.Path), append(texts, body["text"]), append(agents, r.Header.Get(workflow.AgentHeader))
		_ = json.NewEncoder(w).Encode(map[string]string{"message": "Sent to run r1", "runId": "r1", "status": "running"})
	}))
	t.Cleanup(s.Close)
	home := boxHome(t, s.URL)
	file := filepath.Join(t.TempDir(), "input.md")
	if err := os.WriteFile(file, []byte("## From a file\n\nCosts $569.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		stdin string
		args  []string
		want  string
	}{
		{"", []string{"input", "--run", "r1", "--text", "Add a shortcuts section."}, "Add a shortcuts section."},
		{"## From stdin\n", []string{"input", "--run", "r1", "--text", "-"}, "## From stdin"},
		{"", []string{"input", "--text", "@" + file, "--run", "r1"}, "## From a file\n\nCosts $569."},
	} {
		code, out, errOut := runCLI(t, home, c.stdin, c.args...)
		if code != 0 || out != "Sent to run r1\n" {
			t.Fatalf("%v: %d %q %q", c.args, code, out, errOut)
		}
		if p, txt := paths[len(paths)-1], texts[len(texts)-1]; p != "/api/workflow-runs/r1/input" || txt != c.want {
			t.Fatalf("%v: sent %s %q, want %q", c.args, p, txt, c.want)
		}
	}
	for _, args := range [][]string{
		{"input", "--text", "hi"},              // no run
		{"input", "--run", "r1"},               // no text
		{"input", "--run", "r1", "--text", ""}, // empty text
		{"input", "--run", "r1/../x", "--text", "hi"},
		{"input", "--run", "r1", "--text", "hi", "extra"},
	} {
		if code, _, errOut := runCLI(t, home, "", args...); code != 2 || !strings.Contains(errOut, "usage: intelligence workflow") {
			t.Errorf("%v: %d %q, want usage", args, code, errOut)
		}
	}
	if len(paths) != 3 {
		t.Fatalf("sent %d inputs, want 3", len(paths))
	}
	if !strings.Contains(CLIUsage, "input     --run <id> --text <text>|@<file>|-") {
		t.Fatal("workflow help does not list input")
	}
}
