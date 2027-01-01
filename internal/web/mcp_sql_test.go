package web

import (
	"encoding/json"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

func TestMCPOnlySQLReadSurface(t *testing.T) {
	t.Parallel()
	want := map[string]bool{"readme": true, "schema_overview": true, "describe_table": true, "query": true,
		"propose_mutation": true, "withdraw_mutation": true, "propose_mutation_help": true, "comment_proposal": true,
		"workflow_input": true, "workflow_prefill": true, "suggest_model": true,
		"show_proposal": true, "show_schedule": true, "show_agent_token": true, "show_signoff": true,
		"show_devbox": true, "show_run_access": true, "show_standing_input": true}
	for _, tool := range mcpTools() {
		if !want[tool.Name] {
			t.Errorf("unexpected tool %s", tool.Name)
		}
		readOnly := tool.Name != "propose_mutation" && tool.Name != "withdraw_mutation" && tool.Name != "comment_proposal" &&
			tool.Name != "workflow_input" && tool.Name != "workflow_prefill" && tool.Name != "suggest_model"
		if tool.Annotations["readOnlyHint"] != readOnly {
			t.Errorf("wrong read-only annotation for %s", tool.Name)
		}
		delete(want, tool.Name)
	}
	if len(want) != 0 {
		t.Errorf("missing tools: %v", want)
	}
	for _, name := range []string{"schema", "list_agents", "read_transcript", "list_runs", "read_run"} {
		if _, _, _, err := mcpQuery(name, json.RawMessage(`{}`)); err == nil {
			t.Errorf("removed tool %s still callable", name)
		}
	}
}

func TestMCPReadmeGuidesSQL(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	_, token := mintMCP(t, h)
	got := rpc(t, h, token, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"readme","arguments":{}}}`)
	for _, term := range []string{"schema_overview", "describe_table", "workflow_runs", "workflow_run_answers", "workflow_run_answer_status", "requested_at", "answer_expected", "workflow_run_events", "recorded_agents", "transcripts", "seq_start", "epoch", "synced_at", "LIMIT", "SQL"} {
		if !strings.Contains(got, term) {
			t.Errorf("readme missing %s: %s", term, got)
		}
	}
}

func TestMCPProposalGuidance(t *testing.T) {
	t.Parallel()
	for _, term := range []string{"propose_mutation", "withdraw_mutation", "propose_mutation_help", "browser", "workflow_proposals"} {
		if !strings.Contains(mcpReadme, term) {
			t.Errorf("guide missing %s", term)
		}
	}
	if !strings.Contains(mcpInstructions, "propose_mutation") || !strings.Contains(mcpInstructions, "browser") {
		t.Fatal("initialization omits reviewed proposals")
	}
	if strings.Contains(mcpReadme, "MCP credentials cannot write") {
		t.Fatal("guide denies supported proposal writes")
	}
}

// propose_mutation decodes into workflow.ProposalRequest, so its schema lists every field the
// request takes: a field missing from the schema is one a schema-following client cannot send.
func TestProposalSchemaListsEveryRequestField(t *testing.T) {
	t.Parallel()
	var schema struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if err := json.Unmarshal(proposalSchema, &schema); err != nil {
		t.Fatal(err)
	}
	typ := reflect.TypeFor[workflow.ProposalRequest]()
	for i := range typ.NumField() {
		name, _, _ := strings.Cut(typ.Field(i).Tag.Get("json"), ",")
		if name == "" || name == "-" {
			continue
		}
		if _, ok := schema.Properties[name]; !ok {
			t.Errorf("proposalSchema has no %q property", name)
		}
	}
}

// Where to look names only tables, views and columns that exist.
func TestMCPGuideNamesWhatExists(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	_, table, _ := strings.Cut(mcpReadme, "## Where to look\n")
	table, _, _ = strings.Cut(table, "\n\nHost and agent IDs")
	var names []string
	for _, m := range regexp.MustCompile("`([a-z]+(?:_[a-z0-9]+)+)\\b").FindAllStringSubmatch(table, -1) {
		names = append(names, m[1])
	}
	var missing []string
	if err := d.Owner.QueryRow(t.Context(), `SELECT coalesce(array_agg(DISTINCT n), '{}') FROM unnest($1::text[]) n
		WHERE n NOT IN (SELECT relname FROM pg_class WHERE relnamespace = 'public'::regnamespace)
		  AND n NOT IN (SELECT attname FROM pg_attribute JOIN pg_class c ON c.oid = attrelid WHERE c.relnamespace = 'public'::regnamespace)`, names).Scan(&missing); err != nil {
		t.Fatal(err)
	}
	if len(names) < 50 || len(missing) > 0 {
		t.Errorf("of %d names, the guide sends agents to these that are not there: %v", len(names), missing)
	}
}

// Keep the shipped guide executable, and verify its reads use the same SQL API path.
func TestMCPGuideExamples(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	def := workflow.Starting
	def.Trigger = workflow.TriggerEmail
	def.Email = &workflow.EmailFilter{From: []string{"requester@example.com"}}
	wf := createWorkflow(t, h, def)
	run := startRun(t, h, wf, "Guide fixture")
	overdue := startRun(t, h, wf, "Overdue guide fixture")
	if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET status='canceled', finished_at=now() WHERE id=$1`, startRun(t, h, wf, "Ended guide fixture")); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET requested_at='2020-01-01T12:00:00Z' WHERE id=$1 OR id=$2`, run, overdue); err != nil {
		t.Fatal(err)
	}
	rec := call(t, anon(h), "POST", "/api/workflow-runs/"+run+"/answers", `{"channel":"email","messageId":"guide-reply","sentAt":"2020-01-01T12:15:00Z","checked":true}`, map[string]string{"Authorization": "Bearer " + keyOf(t, h, "host-1")})
	if rec.Code != 200 {
		t.Fatal(rec.Body)
	}
	sendBatch(t, h, batch(true, "guide-epoch", tentry(0, `{"type":"user_message","text":"guide message"}`),
		tentry(1, `{"type":"tool_call","name":"Bash","status":"completed","detail":{"type":"shell","command":"ls","output":"README.md"}}`)))
	_, token := mintMCP(t, h)
	call(t, h, "DELETE", "/api/hosts/not-mine", "", sameOriginFetch) // refused, for the audit log's examples
	parts := strings.Split(mcpReadme, "```sql\n")
	if len(parts) != 15 {
		t.Fatalf("expected fourteen SQL examples, got %d", len(parts)-1)
	}
	for _, part := range parts[1:] {
		query := strings.SplitN(part, "```", 2)[0]
		query = strings.NewReplacer("example-host", "host-1", "example-agent", agentA1,
			"00000000-0000-4000-8000-000000000001", run, "lower('task')", "lower('')",
			"example-user", h.(*testServer).acct.Username, "2024-01-02T03:04:05Z", "2020-01-01T00:00:00Z", "2024-01-03T03:04:05Z", "2100-01-01T00:00:00Z").Replace(query)
		code, api := sqlPost(t, h, q(query))
		if code != 200 || api.RowCount == 0 {
			t.Fatalf("guide SQL: %s: %d %+v", query, code, api)
		}
		got := rpc(t, h, token, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"query","arguments":`+q(query)+`}}`)
		var msg struct {
			Result struct {
				StructuredContent sqlResult `json:"structuredContent"`
			} `json:"result"`
		}
		if err := json.Unmarshal([]byte(got), &msg); err != nil {
			t.Fatal(err)
		}
		mcpJSON, _ := json.Marshal(msg.Result.StructuredContent)
		apiJSON, _ := json.Marshal(api)
		if string(mcpJSON) != string(apiJSON) {
			t.Fatalf("guide SQL differs from API: %s: %s vs %s", query, mcpJSON, apiJSON)
		}
	}
}

// Sibling SQL tools take `sql`, so agents often send it here; the query tool accepts it as an
// alias for `query`, but never both at once and never neither.
func TestMCPQueryAcceptsSQLAlias(t *testing.T) {
	t.Parallel()
	for args, want := range map[string]string{
		`{"query":"SELECT 1"}`:                  "",
		`{"sql":"SELECT 1"}`:                    "",
		`{"sql":"SELECT 1","limit":5}`:          "",
		`{"query":"SELECT 1","sql":"SELECT 1"}`: "invalid argument: use either query or sql, not both",
		`{"query":"SELECT 1","sql":""}`:         "invalid argument: use either query or sql, not both",
		`{"query":"SELECT 1","sql":"   "}`:      "invalid argument: use either query or sql, not both",
		`{"query":"","sql":"SELECT 1"}`:         "invalid argument: use either query or sql, not both",
		`{}`:                                    "required argument: query (or sql)",
		`{"limit":5}`:                           "required argument: query (or sql)",
		`{"sql":"   "}`:                         "required argument: query (or sql)",
		`{"query":"   "}`:                       "required argument: query (or sql)",
		`{"sql":null}`:                          "null argument: sql",
		`{"sql":123}`:                           "expected string: sql",
		`{"SQL":"SELECT 1"}`:                    "unknown argument: SQL",
		`{"sql":"SELECT 1","statement":"x"}`:    "unknown argument: statement",
		`{"sql":"SELECT 1","limit":0}`:          "invalid integer: limit",
		`{"sql":"SELECT 1","limit":10001}`:      "invalid integer: limit",
	} {
		query, params, limit, err := mcpQuery("query", json.RawMessage(args))
		if want != "" {
			if err == nil || err.Error() != want {
				t.Errorf("%s: err %v, want %q", args, err, want)
			}
			continue
		}
		wantLimit := defaultSQLLimit
		if strings.Contains(args, "limit") {
			wantLimit = 5
		}
		if err != nil || query != "SELECT 1" || params != nil || limit != wantLimit {
			t.Errorf("%s: %q %v %d %v", args, query, params, limit, err)
		}
	}
	for _, tool := range mcpTools() {
		if tool.Name != "query" {
			continue
		}
		props := tool.InputSchema["properties"].(map[string]any)
		for _, k := range []string{"query", "sql", "limit"} {
			if props[k] == nil {
				t.Errorf("query schema lacks %s", k)
			}
		}
		if len(props) != 3 || props["sql"].(map[string]any)["type"] != "string" {
			t.Errorf("query schema properties: %v", props)
		}
		if _, ok := tool.InputSchema["required"]; ok {
			t.Errorf("query schema requires %v; either query or sql suffices", tool.InputSchema["required"])
		}
		if !strings.Contains(tool.Description, "sql") {
			t.Errorf("query description does not mention the sql alias: %s", tool.Description)
		}
	}
	// The other tools keep their required arguments.
	if _, _, _, err := mcpQuery("describe_table", json.RawMessage(`{}`)); err == nil || err.Error() != "required argument: table" {
		t.Errorf("describe_table without table: %v", err)
	}
	if _, _, _, err := mcpQuery("describe_table", json.RawMessage(`{"sql":"SELECT 1"}`)); err == nil || err.Error() != "unknown argument: sql" {
		t.Errorf("describe_table with sql: %v", err)
	}
}

func TestMCPQuerySQLAliasRunsLikeQuery(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, sampleReport)
	_, token := mintMCP(t, h)
	call := func(args string) string {
		return rpc(t, h, token, `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"query","arguments":`+args+`}}`)
	}
	byQuery := call(`{"query":"SELECT name FROM hosts ORDER BY name","limit":10}`)
	bySQL := call(`{"sql":"SELECT name FROM hosts ORDER BY name","limit":10}`)
	if strings.Contains(byQuery, `"isError":true`) || !strings.Contains(byQuery, `"structuredContent"`) || strings.Contains(byQuery, `"rowCount":0`) {
		t.Fatalf("query: %s", byQuery)
	}
	if bySQL != byQuery {
		t.Fatalf("sql alias differs from query:\n%s\n%s", bySQL, byQuery)
	}
	if got := call(`{"sql":"DELETE FROM hosts"}`); !strings.Contains(got, `"isError":true`) {
		t.Errorf("write allowed through sql: %s", got)
	}
	for args, want := range map[string]string{
		`{"query":"SELECT 1","sql":"SELECT 1"}`: "use either query or sql, not both",
		`{}`:                                    "required argument: query (or sql)",
		`{"sql":"   "}`:                         "required argument: query (or sql)",
		`{"sql":"SELECT 1","bogus":1}`:          "unknown argument: bogus",
	} {
		got := call(args)
		if !strings.Contains(got, `"code":-32602`) || !strings.Contains(got, want) {
			t.Errorf("%s: %s", args, got)
		}
	}
	list := rpc(t, h, token, `{"jsonrpc":"2.0","id":8,"method":"tools/list"}`)
	var resp struct {
		Result struct {
			Tools []mcpTool `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(list), &resp); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, tool := range resp.Result.Tools {
		if tool.Name == "query" {
			found = true
			props := tool.InputSchema["properties"].(map[string]any)
			if props["sql"] == nil || props["query"] == nil || tool.InputSchema["required"] != nil {
				t.Errorf("listed query schema: %v", tool.InputSchema)
			}
		}
	}
	if !found {
		t.Fatalf("tools/list lacks query: %s", list)
	}
}
