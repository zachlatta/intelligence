package web

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/workflow"
)

func commandsOf(t *testing.T, d dbtest.DB, kind string) []json.RawMessage {
	t.Helper()
	rows, err := d.Owner.Query(context.Background(), `SELECT args FROM commands WHERE kind = $1 ORDER BY id`, kind)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []json.RawMessage
	for rows.Next() {
		var a json.RawMessage
		if err := rows.Scan(&a); err != nil {
			t.Fatal(err)
		}
		out = append(out, a)
	}
	return out
}

// A container run is checkpointed at every next and back, and when it ends its container is
// collected and removed; a V1 run's moves queue neither.
func TestContainerRunMovesCheckpointAndEndRemoves(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	steps := []workflow.Step{
		{ID: "build", Kind: workflow.KindStep, Title: "Build", Instructions: "build"},
		{ID: "review", Kind: workflow.KindStep, Title: "Review", Instructions: "review"},
		{ID: "land", Kind: workflow.KindStep, Title: "Land", Instructions: "land"},
	}
	key, run := setupRunningWorkflowWith(t, h, d, steps[0])
	if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_versions SET definition = jsonb_set(definition, '{steps}', $2::jsonb)
		WHERE workflow_id = (SELECT workflow_id FROM workflow_runs WHERE id = $1)`, run, mustJSON(t, steps)); err != nil {
		t.Fatal(err)
	}

	// V1: nothing for containers.
	if code, msg := moveAny(t, h, key, run, map[string]string{"move": "next", "summary": "built"}); code != http.StatusOK {
		t.Fatalf("next: %d %s", code, msg)
	}
	if n := len(commandsOf(t, d, hostclient.RunContainerCheckpointKind)); n != 0 {
		t.Fatalf("a V1 run queued %d checkpoints", n)
	}

	if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET runtime = 'container' WHERE id = $1`, run); err != nil {
		t.Fatal(err)
	}
	// A container run's moves carry its agents, as the host's agent socket adds them: without them
	// it does not leave a work step.
	if code, _ := moveAny(t, h, key, run, map[string]string{"move": "back", "step": "build", "why": "missing tests"}); code != http.StatusConflict {
		t.Fatalf("back with no agent list: %d", code)
	}
	hostMove := func(t *testing.T, h http.Handler, key, run string, m any) (int, string) {
		t.Helper()
		body, _ := json.Marshal(m)
		rec := call(t, anon(h), http.MethodPost, "/api/workflow-runs/"+run+"/moves", string(body), map[string]string{"Authorization": "Bearer " + key,
			runner.AgentsHeader: runner.EncodeRunAgents([]runner.RunAgent{{ID: "agent-1"}})})
		var out struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out.Message
	}
	if code, msg := hostMove(t, h, key, run, map[string]string{"move": "back", "step": "build", "why": "missing tests"}); code != http.StatusOK {
		t.Fatalf("back: %d %s", code, msg)
	}
	if code, msg := hostMove(t, h, key, run, map[string]string{"move": "next", "summary": "tests added"}); code != http.StatusOK {
		t.Fatalf("next: %d %s", code, msg)
	}
	var cps []hostclient.RunContainerCheckpointArgs
	for _, raw := range commandsOf(t, d, hostclient.RunContainerCheckpointKind) {
		var a hostclient.RunContainerCheckpointArgs
		_ = json.Unmarshal(raw, &a)
		cps = append(cps, a)
	}
	// created_at can tie, so they are compared in reason order: back left step 1, next left step 0.
	slices.SortFunc(cps, func(a, b hostclient.RunContainerCheckpointArgs) int { return strings.Compare(a.Reason, b.Reason) })
	if len(cps) != 2 || cps[0].Reason != "back" || cps[1].Reason != "next" || cps[0].RunID != run || cps[0].Step == nil || *cps[0].Step != 1 ||
		cps[1].Step == nil || *cps[1].Step != 0 {
		t.Fatalf("checkpoints %+v", cps)
	}
	// A refused move queues nothing.
	if code, _ := hostMove(t, h, key, run, map[string]string{"move": "back", "step": "land", "why": "x"}); code == http.StatusOK {
		t.Fatal("back to a later step was accepted")
	}
	if n := len(commandsOf(t, d, hostclient.RunContainerCheckpointKind)); n != 2 {
		t.Fatalf("%d checkpoints after a refused move", n)
	}

	// A caller's word that it landed does not end a run with a land step: with no HEAD from the
	// host and no land by the service, the run's work is not shown delivered.
	if code, msg := hostMove(t, h, key, run, map[string]string{"move": "done", "summary": "landed"}); code != http.StatusConflict {
		t.Fatalf("done on the caller's word: %d %s", code, msg)
	}
	if n := len(commandsOf(t, d, hostclient.RunContainerRemoveKind)); n != 0 {
		t.Fatalf("a refused done queued %d removals", n)
	}
	// The run ends with nothing to deliver (the host reads no commit past the base branch): its
	// container is collected and removed.
	body, _ := json.Marshal(map[string]string{"move": "done", "summary": "nothing changed"})
	rec := call(t, anon(h), http.MethodPost, "/api/workflow-runs/"+run+"/moves", string(body), map[string]string{"Authorization": "Bearer " + key,
		runner.AgentsHeader: runner.EncodeRunAgents([]runner.RunAgent{{ID: "agent-1"}}),
		runner.HeadHeader:   strings.Repeat("ab", 20), runner.AheadHeader: "0", runner.UncommittedHeader: "0"})
	if rec.Code != http.StatusOK {
		t.Fatalf("done: %d %s", rec.Code, rec.Body)
	}
	rm := commandsOf(t, d, hostclient.RunContainerRemoveKind)
	var a hostclient.RunContainerRemoveArgs
	if len(rm) != 1 || json.Unmarshal(rm[0], &a) != nil || a.RunID != run || !a.Collect {
		t.Fatalf("removals %s", rm)
	}
	if n := len(commandsOf(t, d, hostclient.ArchiveWorkspaceKind)); n != 0 {
		t.Fatalf("a container run archived %d Paseo workspaces on its host", n)
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
