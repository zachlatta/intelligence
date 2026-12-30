package hostsweb

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/cli"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// hostSQL posts query to /api/sql with a host's key and no session, as `intelligence sql` does.
func hostSQL(t *testing.T, h http.Handler, key, query string) (int, sqlResult) {
	t.Helper()
	rec := callAPI(t, h, http.MethodPost, "/api/sql", key, q(query))
	var r sqlResult
	if err := json.Unmarshal(rec.Body.Bytes(), &r); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	return rec.Code, r
}

// TestSQLAcceptsAHostKey: an enrolled host's agents read the account's state with SQL through
// its key (`intelligence sql`), under the same read-only, account-scoped role as a session.
func TestSQLAcceptsAHostKey(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, sampleReport)
	key := keyOf(t, h, "host-1")
	bobKey := joinHost(t, h.(*testServer).Store, extraAccountFor(t, h, "bob"), "bob-host")

	code, r := hostSQL(t, h, key, "SELECT name FROM host_status ORDER BY name")
	if code != http.StatusOK || r.RowCount != 1 || r.Rows[0][0] != "host-1" {
		t.Fatalf("host key SQL = %d %+v", code, r)
	}
	// Another account's key reads only its own rows.
	if code, r := hostSQL(t, h, bobKey, "SELECT name FROM host_status ORDER BY name"); code != http.StatusOK || r.RowCount != 0 {
		t.Fatalf("bob's key reads %d %+v, want none of the other account's hosts", code, r)
	}
	// Read-only, as for a session.
	for _, query := range []string{
		"DELETE FROM hosts",
		"UPDATE host_keys SET host = 'x'",
		"SELECT set_config('role', 'postgres', false)",
		"SELECT 1; DELETE FROM hosts",
	} {
		if code, r := hostSQL(t, h, key, query); code != http.StatusBadRequest || r.Error == "" {
			t.Errorf("%q with a host key: %d %q, want 400", query, code, r.Error)
		}
	}
	// GET takes the key too.
	rec := callAPI(t, h, http.MethodGet, "/api/sql?q="+url.QueryEscape("SELECT 1 + 1 AS two"), key, "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "[[2]]") {
		t.Fatalf("GET /api/sql with a host key = %d %s", rec.Code, rec.Body)
	}
	// A bad key is refused, never read as anonymous.
	if rec := callAPI(t, h, http.MethodPost, "/api/sql", "not-a-key", q("SELECT 1")); rec.Code != http.StatusUnauthorized {
		t.Fatalf("bad key = %d %s, want 401", rec.Code, rec.Body)
	}
	if rec := callAPI(t, h, http.MethodPost, "/api/sql", "", q("SELECT 1")); rec.Code != http.StatusUnauthorized {
		t.Fatalf("no key, no session = %d %s, want 401", rec.Code, rec.Body)
	}
	// The browser's session still works.
	if code, _ := sqlPost(t, h, q("SELECT 1")); code != http.StatusOK {
		t.Fatalf("session SQL = %d", code)
	}
}

// TestHostKeyRunInputIsAnAgentsInput: `intelligence workflow input` sends a run more input with
// its host's key. The orchestrator, the run page and SQL read it as an agent's on that host, not
// the human's; it is refused for another account's run, during a human sign-off, and past a per-run
// limit.
func TestHostKeyRunInputIsAnAgentsInput(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	host := sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	bobKey := joinHost(t, h.(*testServer).Store, extraAccountFor(t, h, "bob"), "bob-host")
	run := startRun(t, h, fixedWorkflow(t, h), "Improve the help page")
	succeed(t, host, host.Command(), `{"workspaceId":"w-run","agentId":"orch-1"}`)
	agent := map[string]string{workflow.AgentHeader: "agent-7"}
	input := func(k, ref, text string) *httpResult {
		b, _ := json.Marshal(map[string]string{"text": text})
		rec := callAPI(t, h, http.MethodPost, "/api/workflow-runs/"+ref+"/input", k, string(b), agent)
		return &httpResult{rec.Code, rec.Body.String()}
	}

	if r := input(bobKey, run, "hello"); r.code != http.StatusNotFound {
		t.Fatalf("another account's key = %d %s, want 404", r.code, r.body)
	}
	if r := input("not-a-key", run, "hello"); r.code != http.StatusUnauthorized {
		t.Fatalf("bad key = %d %s, want 401", r.code, r.body)
	}
	if r := input(key, run, "  "); r.code != http.StatusBadRequest {
		t.Fatalf("empty text = %d %s, want 400", r.code, r.body)
	}

	const first = "Please include a keyboard shortcuts section."
	r := input(key, run[:8], first) // a prefix names the run, as on the MCP tool
	if r.code != http.StatusOK || !strings.Contains(r.body, run) {
		t.Fatalf("host input = %d %s", r.code, r.body)
	}
	var out struct{ Message, RunID, Status string }
	if err := json.Unmarshal([]byte(r.body), &out); err != nil || out.RunID != run || out.Message == "" {
		t.Fatalf("host input answer = %s (%v)", r.body, err)
	}
	cmd := host.Command()
	var args hostclient.AgentArgs
	if err := json.Unmarshal(cmd.Args, &args); err != nil {
		t.Fatal(err)
	}
	if cmd.Kind != hostclient.SendMessageKind || args.AgentID != "orch-1" || !strings.Contains(args.Text, first) ||
		!strings.Contains(args.Text, `agent agent-7 on host "host-1"`) || !strings.Contains(args.Text, "not the human") {
		t.Fatalf("input command = %s %+v", cmd.Kind, args)
	}
	succeed(t, host, cmd, `{}`)
	var actorHost, actorAgent, mcp, api string
	if err := d.Owner.QueryRow(t.Context(), `SELECT coalesce(actor_host,''), coalesce(actor_agent_id,''), coalesce(mcp_token_id::text,''), coalesce(api_key_id::text,'')
		FROM workflow_run_events WHERE run_id=$1 AND kind='input'`, run).Scan(&actorHost, &actorAgent, &mcp, &api); err != nil {
		t.Fatal(err)
	}
	if actorHost != "host-1" || actorAgent != "agent-7" || mcp != "" || api != "" {
		t.Fatalf("input attribution = host %q agent %q mcp %q api %q", actorHost, actorAgent, mcp, api)
	}
	if code, res := hostSQL(t, h, key, "SELECT actor_host, actor_agent_id FROM workflow_run_events WHERE kind='input'"); code != http.StatusOK ||
		res.RowCount != 1 || res.Rows[0][0] != "host-1" || res.Rows[0][1] != "agent-7" {
		t.Fatalf("attribution is not readable with SQL: %d %+v", code, res)
	}
	if page := get(t, h, "/workflow-runs/"+run, nil).Body.String(); !strings.Contains(page, "Additional input from agent") || !strings.Contains(page, "host-1") {
		t.Fatal("run page does not attribute the input to the host's agent")
	}

	// A per-run limit stops a runaway agent; it names the limit.
	for i := 1; i < workflow.MaxHostInputsPerRun; i++ {
		if r := input(key, run, "More guidance"); r.code != http.StatusOK {
			t.Fatalf("input %d = %d %s", i, r.code, r.body)
		}
		succeed(t, host, host.Command(), `{}`)
	}
	if r := input(key, run, "One too many"); r.code != http.StatusConflict || !strings.Contains(r.body, "rate limit") {
		t.Fatalf("over the limit = %d %s, want 409 naming the rate limit", r.code, r.body)
	}
	// The human's input is never counted against it.
	if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+run+"/input", `{"text":"Human note"}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("human input = %d %s", rec.Code, rec.Body)
	}
}

func TestHostKeyRunInputRefusedDuringHumanSignoff(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	host := sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	run := startRun(t, h, signoffWorkflow(t, h), "Ship it")
	succeed(t, host, host.Command(), `{"workspaceId":"w-run","agentId":"orch-1"}`)
	if rec := callAPI(t, h, http.MethodPost, "/api/workflow-runs/"+run+"/moves", key, `{"move":"next","summary":"Built"}`); rec.Code != http.StatusOK {
		t.Fatalf("next = %d %s", rec.Code, rec.Body)
	}
	rec := callAPI(t, h, http.MethodPost, "/api/workflow-runs/"+run+"/input", key, `{"text":"approve"}`)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "sign-off") {
		t.Fatalf("input during sign-off = %d %s, want 403", rec.Code, rec.Body)
	}
}

type httpResult struct {
	code int
	body string
}

// TestTheCLIReadsAndSendsInputThroughTheServer: the real `intelligence sql`, `schema`,
// `describe` and `workflow input`, with a host's key, against the server and its read-only role.
func TestTheCLIReadsAndSendsInputThroughTheServer(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	host := sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	run := startRun(t, h, fixedWorkflow(t, h), "Improve the help page")
	succeed(t, host, host.Command(), `{"workspaceId":"w-run","agentId":"orch-1"}`)
	srv := httptest.NewServer(anon(h))
	t.Cleanup(srv.Close)
	keyFile := filepath.Join(t.TempDir(), "host.key")
	if err := os.WriteFile(keyFile, []byte(key+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"HOME": t.TempDir(), "HOST_SERVER": srv.URL, "HOST_KEY_FILE": keyFile, "PASEO_AGENT_ID": "agent-7"}
	getenv := func(k string) string { return env[k] }
	cli := func(cmd string, args ...string) string {
		t.Helper()
		var out, errb bytes.Buffer
		var code int
		if cmd == "workflow" {
			code = cli.CLI(t.Context(), args, getenv, strings.NewReader(""), &out, &errb, srv.Client())
		} else {
			code = cli.SQLCLI(t.Context(), cmd, args, getenv, strings.NewReader(""), &out, &errb, srv.Client())
		}
		if code != 0 {
			t.Fatalf("intelligence %s %q = %d %s", cmd, args, code, errb.String())
		}
		return out.String()
	}

	if got := cli("sql", "SELECT id, status FROM workflow_runs"); got != "id,status\n"+run+",running\n" {
		t.Fatalf("sql = %q", got)
	}
	if got := cli("schema", "workflow_run"); !strings.Contains(got, "\nworkflow_run_events,table,") || !strings.Contains(got, "\nworkflow_runs,") {
		t.Fatalf("schema = %q", got)
	}
	got := cli("describe", "workflow_run_events")
	if !strings.HasPrefix(got, "column,type,nullable,default,description\nid,bigint,false,") || !strings.Contains(got, "\nactor_host,text,true,,\"Enrolled host") {
		t.Fatalf("describe = %q", got)
	}
	if got := cli("workflow", "input", "--run", run[:8], "--text", "Add a shortcuts section."); !strings.Contains(got, "Sent to run "+run) {
		t.Fatalf("workflow input = %q", got)
	}
	if got := cli("sql", "SELECT actor_host, actor_agent_id, text FROM workflow_run_events WHERE kind = 'input'"); got != "actor_host,actor_agent_id,text\nhost-1,agent-7,Add a shortcuts section.\n" {
		t.Fatalf("the input's event = %q", got)
	}
}
