package web

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// orchestratorPrompt is the prompt of the newest orchestrator started in run's container.
func (g *v2Rig) orchestratorPrompt(run string) string {
	g.t.Helper()
	var raw json.RawMessage
	if err := g.d.Owner.QueryRow(g.t.Context(), `SELECT args FROM commands WHERE kind = 'create_workspace' AND args->>'runContainer' = $1
		ORDER BY created_at DESC LIMIT 1`, run).Scan(&raw); err != nil {
		g.t.Fatal(err)
	}
	var ws hostclient.CreateWorkspaceArgs
	if err := json.Unmarshal(raw, &ws); err != nil || ws.Agent == nil {
		g.t.Fatalf("create_workspace %s: %v", raw, err)
	}
	return ws.Agent.Prompt
}

// A V2 run past its first step whose container and checkout are gone is restored by Resume: its
// next generation restores the last checkpoint (the reviewed HEAD and an untracked edit), the old
// generation's credential is revoked, and the new orchestrator starts at the step the run is on,
// with that step's model tokens filled, not at Step 1.
func TestV2RestoreOnALaterStepStartsTheOrchestratorThere(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	ctx := t.Context()
	if rec := call(t, g.h, http.MethodPost, "/api/model-groups", `{"name":"Frontier Models","members":[]}`, sameOriginFetch); rec.Code != http.StatusCreated {
		t.Fatalf("model group: %d %s", rec.Code, rec.Body)
	}
	d := v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo})
	d.Steps = append(d.Steps, workflow.Step{ID: "second-check", Kind: workflow.KindStep, Title: "Check it again",
		Instructions: "Check it again with {{frontier_models_model}}."})
	wf := g.workflow("Restore it", d)
	run, work := g.startedRun(wf, "Add a feature")
	if p := g.orchestratorPrompt(run); !strings.Contains(p, "Step 1 of 3: Do the work") {
		t.Fatalf("the first orchestrator does not start at step 1:\n%s", p)
	}
	g.commit(work, "feature.go", "package app\n")
	g.workMove(run, `{"move":"next","summary":"built"}`)
	g.deliver()
	if err := os.WriteFile(filepath.Join(work, "notes.txt"), []byte("untracked\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	g.workMove(run, `{"move":"next","summary":"checked"}`)
	if kinds := g.deliver(); strings.Join(kinds, ",") != "run_container_checkpoint" {
		t.Fatalf("after the second next host-a ran %v", kinds)
	}
	head := e2eGit(t, work, "rev-parse", "HEAD")
	if _, _, step := g.run(run); step != 2 {
		t.Fatalf("step %d, want 2", step)
	}

	// The container and its checkout go (as when its host restarts without them); the watchdog
	// stalls the run, and Resume puts it back in its pool.
	if _, err := g.m.Remove(ctx, run, false); err != nil {
		t.Fatal(err)
	}
	if _, err := g.d.Owner.Exec(ctx, `UPDATE workflow_runs SET status = 'stalled', error = 'Stalled: test' WHERE id = $1`, run); err != nil {
		t.Fatal(err)
	}
	if rec := call(t, g.h, http.MethodPost, "/api/workflow-runs/"+run+"/resume", `{}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("resume: %d %s", rec.Code, rec.Body)
	}
	g.pass()
	if kinds := g.deliver(); strings.Join(kinds, ",") != "run_container_create,create_workspace" {
		t.Fatalf("after resume host-a ran %v", kinds)
	}
	status, _, step := g.run(run)
	var gen int
	var restored string
	if err := g.d.Owner.QueryRow(ctx, `SELECT generation, restored FROM run_containers WHERE run_id = $1`, run).Scan(&gen, &restored); err != nil {
		t.Fatal(err)
	}
	if status != workflow.Running || step != 2 || gen != 1 || restored != head {
		t.Fatalf("restored run %s at step %d, generation %d restored %q (want %s)", status, step, gen, restored, head)
	}
	if got := e2eGit(t, work, "rev-parse", "HEAD"); got != head {
		t.Fatalf("HEAD %s, want %s", got, head)
	}
	if b, err := os.ReadFile(filepath.Join(work, "notes.txt")); err != nil || string(b) != "untracked\n" {
		t.Fatalf("the untracked edit: %q %v", b, err)
	}
	var liveOld, liveNew int
	if err := g.d.Owner.QueryRow(ctx, `SELECT count(*) FILTER (WHERE generation = 0 AND revoked_at IS NULL),
		count(*) FILTER (WHERE generation = 1 AND revoked_at IS NULL) FROM run_credentials WHERE run_id = $1`, run).Scan(&liveOld, &liveNew); err != nil {
		t.Fatal(err)
	}
	if liveOld != 0 || liveNew != 1 {
		t.Fatalf("live credentials: generation 0 %d, generation 1 %d", liveOld, liveNew)
	}

	p := g.orchestratorPrompt(run)
	if !strings.Contains(p, "Step 3 of 3: Check it again") || strings.Contains(p, "Step 1 of 3") {
		t.Fatalf("the restored orchestrator does not start at step 3:\n%s", p)
	}
	if strings.Contains(p, "{{frontier_models_model}}") || !strings.Contains(p, "Model suggestions:") {
		t.Fatalf("step 3's model token is not filled:\n%s", p)
	}
	var suggested int
	if err := g.d.Owner.QueryRow(ctx, `SELECT count(*) FROM workflow_model_suggestions WHERE run_id = $1 AND step = 2`, run).Scan(&suggested); err != nil || suggested == 0 {
		t.Fatalf("no model suggestion for step 3 (%v)", err)
	}
}
