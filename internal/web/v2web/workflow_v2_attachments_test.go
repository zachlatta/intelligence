package v2web

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/attachment"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// Files given with a V2 run and with a later message are in its agents' working directory under the paths their
// text names: the project finder's, then the orchestrator's in the next container. No checkpoint has them, and they go
// with the container.
func TestV2RunAttachmentsReachItsAgents(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	upload := func(name, text string) (reference string, file attachment.Image) {
		t.Helper()
		body, err := json.Marshal(map[string]any{"name": name, "data": []byte(text)})
		if err != nil {
			t.Fatal(err)
		}
		rec := call(t, g.h, http.MethodPost, "/api/attachments", string(body), sameOriginFetch)
		var out struct{ ID, Reference string }
		if err := json.Unmarshal(rec.Body.Bytes(), &out); rec.Code != http.StatusCreated || err != nil {
			t.Fatalf("upload: %d %s", rec.Code, rec.Body)
		}
		return out.Reference, attachment.Image{ID: out.ID, Name: name, MediaType: "text/plain"}
	}
	given, givenFile := upload("error.log", "it broke\n")
	later, laterFile := upload("more.txt", "and again\n")

	wf := g.workflow("Find it", v2Definition(workflow.Project{Mode: workflow.ProjectMatch, Provider: "claude", Instructions: "Pick the repository."}))
	run := g.start(wf, "Fix what this says: "+given)
	work := filepath.Join(g.state, strings.ReplaceAll(run, "-", "")[:12], "work")
	has := func(dir string, file attachment.Image, want string) {
		t.Helper()
		if b, err := os.ReadFile(filepath.Join(work, dir, file.Path())); err != nil || string(b) != want {
			t.Fatalf("%s in %s: %q %v", file.Name, dir, b, err)
		}
	}
	// names checks the text of the run's latest command of kind: a path in place of the reference.
	names := func(kind string, file attachment.Image) {
		t.Helper()
		var args string
		if err := g.d.Owner.QueryRow(t.Context(), `SELECT args::text FROM commands WHERE kind = $1 AND args->>'runContainer' = $2 ORDER BY created_at DESC LIMIT 1`,
			kind, run).Scan(&args); err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
		if !strings.Contains(args, file.Path()) || strings.Contains(args, "[attachment:") {
			t.Fatalf("%s does not name %s", kind, file.Path())
		}
	}

	g.pass()
	if kinds := g.deliver(); strings.Join(kinds, ",") != "run_container_create,create_agent" {
		t.Fatalf("host-a ran %v", kinds)
	}
	if status, _, _ := g.run(run); status != workflow.FindingProject {
		t.Fatalf("with a file for its finder the run is %s", status)
	}
	names("create_agent", givenFile)
	has("home", givenFile, "it broke\n")

	g.move(run, `{"move":"project","directory":"`+g.repo+`"}`)
	if kinds := g.deliver(); strings.Join(kinds, ",") != "run_container_create,create_workspace" {
		t.Fatalf("after the project host-a ran %v", kinds)
	}
	if status, _, _ := g.run(run); status != workflow.Running {
		t.Fatalf("with a file for its orchestrator the run is %s", status)
	}
	names("create_workspace", givenFile)
	has("app", givenFile, "it broke\n")
	if _, err := os.Stat(filepath.Join(work, "home", attachment.Dir)); !os.IsNotExist(err) {
		t.Fatalf("the finder's files outlived its container: %v", err)
	}

	body, err := json.Marshal(map[string]string{"text": "See also " + later})
	if err != nil {
		t.Fatal(err)
	}
	if rec := call(t, g.h, http.MethodPost, "/api/workflow-runs/"+run+"/input", string(body), sameOriginFetch); rec.Code/100 != 2 {
		t.Fatalf("input: %d %s", rec.Code, rec.Body)
	}
	if kinds := g.deliver(); strings.Join(kinds, ",") != "send_message" {
		t.Fatalf("after the input host-a ran %v", kinds)
	}
	names("send_message", laterFile)
	has("app", laterFile, "and again\n")
	if n := g.count(`SELECT count(*) FROM commands WHERE kind = 'send_message' AND status = 'succeeded'`); n != 1 {
		t.Fatalf("%d messages delivered", n)
	}

	// Only the files are new in the checkout, so there is nothing to keep.
	var orchestrator string
	if err := g.d.Owner.QueryRow(t.Context(), `SELECT orchestrator_id FROM workflow_runs WHERE id = $1`, run).Scan(&orchestrator); err != nil {
		t.Fatal(err)
	}
	if code, msg := g.sockMove(run, orchestrator, `{"move":"next","summary":"read them"}`); code != http.StatusOK {
		t.Fatalf("next: %d %s", code, msg)
	}
	if kinds := g.deliver(); strings.Join(kinds, ",") != "run_container_checkpoint" {
		t.Fatalf("after next host-a ran %v", kinds)
	}
	if n := g.count(`SELECT count(*) FROM run_artifacts WHERE run_id = $1`, run); n != 0 {
		t.Fatalf("the checkpoint kept %d files", n)
	}
	if rec := call(t, g.h, http.MethodPost, "/api/workflow-runs/"+run+"/cancel", `{}`, sameOriginFetch); rec.Code/100 != 2 {
		t.Fatalf("cancel: %d %s", rec.Code, rec.Body)
	}
	if kinds := g.deliver(); strings.Join(kinds, ",") != "run_container_remove" {
		t.Fatalf("after cancel host-a ran %v", kinds)
	}
	if _, err := os.Stat(work); !os.IsNotExist(err) {
		t.Fatalf("the files outlived the container: %v", err)
	}
}
