package web

import (
	"encoding/json"
	"net/http"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// renamedTier is frontierGroup after its ID changed: s_tier_model now, frontier_models_model before.
func renamedTier(t *testing.T) (*testServer, workflow.ModelGroup) {
	t.Helper()
	h, g := frontierGroup(t)
	ts := h.(*testServer)
	if _, err := ts.d.Owner.Exec(t.Context(), `UPDATE model_groups SET name = 'S Tier', token = 's_tier_model', token_aliases = ARRAY[token] WHERE id = $1`, g.ID); err != nil {
		t.Fatal(err)
	}
	return ts, g
}

// A group's old ID works wherever its new one does: in saved workflows, in runs in progress and
// for an agent outside any run.
func TestModelGroupOldTokenStillWorks(t *testing.T) {
	t.Parallel()
	h, g := renamedTier(t)
	def := workflow.Starting
	def.Steps = append([]workflow.Step(nil), def.Steps...)
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	def.Steps[0].Instructions = "Build with {{frontier_models_model}}, then check with {{s_tier_model}}. Task: {{input}}"
	wf := createWorkflow(t, h, def)
	stream := openStream(t, h, "host-1")
	run := startRun(t, h, wf, "Fix the widget")
	cmd := stream.command()
	var ws hostclient.CreateWorkspaceArgs
	if err := json.Unmarshal(cmd.Args, &ws); err != nil {
		t.Fatal(err)
	}
	const inline = "Claude Opus 5.5 (Medium) via claude/opus --thinking medium on one"
	if !strings.Contains(ws.Agent.Prompt, "Build with "+inline+", then check with "+inline+".") {
		t.Fatalf("prompt: %s", ws.Agent.Prompt)
	}
	// Both IDs are one group, so they share one suggestion, as a repeated ID does.
	code, r := sqlPost(t, h, q(`SELECT count(*) FROM workflow_model_suggestions`))
	if code != 200 || r.Rows[0][0] != float64(1) {
		t.Fatalf("suggestions: %d %+v", code, r)
	}
	succeed(t, stream, cmd, `{"workspaceId":"work","agentId":"orch"}`)

	asHost := map[string]string{"Authorization": "Bearer " + keyOf(t, h, "host-1")}
	for _, token := range []string{"frontier_models_model", "s_tier_model"} {
		rec := call(t, anon(h), "POST", "/api/workflow-runs/"+run+"/suggestions", `{"token":"`+token+`"}`, asHost)
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), "Launch settings:") {
			t.Errorf("suggest --run %s: %d %s", token, rec.Code, rec.Body)
		}
		for _, ref := range []string{token, "{{" + token + "}}"} {
			rec = call(t, anon(h), "POST", "/api/model-suggestions", `{"group":"`+ref+`"}`, asHost)
			if c := decodeChoice(t, rec.Body.Bytes()); rec.Code != 200 || !c.Eligible || c.GroupID != g.ID || c.Token != "s_tier_model" {
				t.Errorf("suggest %s: %d %+v", ref, rec.Code, c)
			}
		}
	}
	if rec := call(t, anon(h), "POST", "/api/workflow-runs/"+run+"/suggestions", `{"token":"a_tier_model"}`, asHost); rec.Code != 400 || !strings.Contains(rec.Body.String(), "unknown model token") {
		t.Errorf("unknown ID: %d %s", rec.Code, rec.Body)
	}
}

// A workflow that names a group by its old ID uses that group: it counts in the group editor and
// stops the group's deletion. A new group never takes an old ID.
func TestModelGroupOldTokenStaysTheGroups(t *testing.T) {
	t.Parallel()
	h, g := renamedTier(t)
	def := workflow.Starting
	def.Steps = append([]workflow.Step(nil), def.Steps...)
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	def.Steps[0].Instructions = "Build with {{frontier_models_model}}. Task: {{input}}"
	createWorkflow(t, h, def)

	if rec := call(t, h, "DELETE", "/api/model-groups/"+g.ID, "", sameOriginFetch); rec.Code != http.StatusConflict {
		t.Errorf("delete a group used by its old ID: %d %s", rec.Code, rec.Body)
	}
	rec := call(t, h, "POST", "/api/model-groups", `{"name":"Frontier Models","members":[]}`, sameOriginFetch)
	if rec.Code != http.StatusCreated || !strings.Contains(rec.Body.String(), `"token":"frontier_models_2_model"`) {
		t.Errorf("new group: %d %s", rec.Code, rec.Body)
	}

	// The queries the pages send, as they send them.
	query := func(file, pattern string) string {
		t.Helper()
		src, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		m := regexp.MustCompile(pattern).FindSubmatch(src)
		if m == nil {
			t.Fatalf("no query in %s", file)
		}
		return string(m[1])
	}
	code, r := sqlPost(t, h, q("SELECT used_by FROM ("+query("model-groups.js", `"(SELECT g\.id,g\.name,g\.token.*)"`)+") x WHERE token = 's_tier_model'"))
	if code != 200 || len(r.Rows) != 1 || r.Rows[0][0] != float64(1) {
		t.Errorf("used by: %d %+v", code, r)
	}
	// The bot forms preselect the first group, still this one.
	code, r = sqlPost(t, h, q(query("ts/bots_next/workspace_data.ts", "GROUPS_QUERY = `([^`]*)`")))
	if code != 200 || len(r.Rows) != 2 || r.Rows[0][1] != "S Tier" {
		t.Errorf("bot form groups: %d %+v", code, r)
	}
}

// A run waiting for a model when its group's ID changes resumes when quota returns, and a model it
// then got under the new ID ends its block under the old one: a later question reaches the human.
func TestModelQuotaWaitOutlivesATokenChange(t *testing.T) {
	t.Parallel()
	h, d, clock, e, b, wfID, token := setupModelQuotaFixture(t)
	waiting := startRun(t, h, wfID, "Fix the widget")
	succeed(t, b, b.command(), `{"workspaceId":"w-1","agentId":"orch-1"}`)
	asking := startRun(t, h, wfID, "Fix the other widget")
	succeed(t, b, b.command(), `{"workspaceId":"w-2","agentId":"orch-2"}`)
	for _, sql := range []string{
		`UPDATE model_groups SET token = 'new_model', token_aliases = ARRAY[token]`,
		`UPDATE usage_readings SET used_pct = 10, last_observed = now()`,
	} {
		if _, err := d.Owner.Exec(t.Context(), sql); err != nil {
			t.Fatal(err)
		}
	}
	key := keyOf(t, h, "host-1")
	rec := call(t, anon(h), "POST", "/api/workflow-runs/"+asking+"/suggestions", `{"token":"new_model"}`, map[string]string{"Authorization": "Bearer " + key})
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "Launch settings:") {
		t.Fatalf("suggest by the new ID: %d %s", rec.Code, rec.Body)
	}
	if status, msg := move(t, h, key, asking, map[string]string{"move": "ask", "note": "Which model group should the page describe?"}); status != 200 || strings.Contains(msg, "Not asked") {
		t.Errorf("a question after the block ended: %d %s", status, msg)
	}

	// Commands made at the same time go out in any order, so the resume comes after the ask's own.
	clock.Add(time.Second)
	if err := e.ReconcileModelWaits(t.Context()); err != nil {
		t.Fatal(err)
	}
	if c := b.command(); c.Kind != hostclient.ParkAgentsKind {
		t.Fatalf("the ask queued %s, want %s", c.Kind, hostclient.ParkAgentsKind)
	}
	var args hostclient.AgentArgs
	if err := json.Unmarshal(b.command().Args, &args); err != nil {
		t.Fatal(err)
	}
	if args.AgentID != "orch-1" || !strings.Contains(args.Text, "an eligible model is available in "+token+" again") {
		t.Errorf("run %s was not resumed: %+v", waiting, args)
	}
}
