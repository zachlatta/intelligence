package web

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/workflow"
)

func qlimit(query string, limit int) string {
	b, _ := json.Marshal(map[string]any{"query": query, "limit": limit})
	return string(b)
}

func TestMCPOnlySQLReadSurface(t *testing.T) {
	t.Parallel()
	want := map[string]bool{"readme": true, "schema_overview": true, "describe_table": true, "query": true,
		"propose_mutation": true, "withdraw_mutation": true, "propose_mutation_help": true, "comment_proposal": true,
		"workflow_input": true, "workflow_prefill": true}
	for _, tool := range mcpTools() {
		if !want[tool.Name] {
			t.Errorf("unexpected tool %s", tool.Name)
		}
		readOnly := tool.Name != "propose_mutation" && tool.Name != "withdraw_mutation" && tool.Name != "comment_proposal" &&
			tool.Name != "workflow_input" && tool.Name != "workflow_prefill"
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
	for _, term := range []string{"schema_overview", "describe_table", "workflow_runs", "workflow_run_answers", "workflow_runs_unanswered", "requested_at", "answer_expected", "workflow_run_events", "recorded_agents", "transcripts", "seq_start", "epoch", "synced_at", "LIMIT", "SQL"} {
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
	if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET requested_at='2020-01-01T12:00:00Z' WHERE id=$1 OR id=$2`, run, overdue); err != nil {
		t.Fatal(err)
	}
	rec := call(t, anon(h), "POST", "/api/workflow-runs/"+run+"/answers", `{"channel":"email","messageId":"guide-reply","sentAt":"2020-01-01T12:15:00Z","checked":true}`, map[string]string{"Authorization": "Bearer " + keyOf(t, h, "host-1")})
	if rec.Code != 200 {
		t.Fatal(rec.Body)
	}
	sendBatch(t, h, batch(true, "guide-epoch", tentry(0, `{"type":"user_message","text":"guide message"}`)))
	_, token := mintMCP(t, h)
	parts := strings.Split(mcpReadme, "```sql\n")
	if len(parts) != 9 {
		t.Fatalf("expected eight SQL examples, got %d", len(parts)-1)
	}
	for _, part := range parts[1:] {
		query := strings.SplitN(part, "```", 2)[0]
		query = strings.NewReplacer("example-host", "host-1", "example-agent", agentA1,
			"00000000-0000-4000-8000-000000000001", run, "lower('task')", "lower('')").Replace(query)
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
