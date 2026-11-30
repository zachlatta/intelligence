package web

import (
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/workflow"
)

func TestTheSubmitKeysScriptIsServed(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	rec := get(t, h, "/submitkeys.js", nil)
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/javascript") {
		t.Fatalf("submitkeys.js: %d %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	if rec.Body.String() != string(submitKeysJS) || rec.Header().Get("Cache-Control") != "no-cache" {
		t.Errorf("submitkeys.js should be served whole and revalidated on each load")
	}
}

// Every page loads the shared ⌘/Ctrl Enter handler from the layout, so a new text box gets it too.
func TestEveryPageLoadsTheSubmitKeys(t *testing.T) {
	t.Parallel()
	h, _ := cmdServer(t)
	c := signInAs(t, h)
	sendBatch(t, h, batch(true, "ep1", tentry(1, `{"type":"user_message","text":"go"}`)))
	wf := createWorkflow(t, h, workflow.Starting)
	prop := proposalForQuestion(t, h)
	for _, path := range []string{"/", "/usage", "/resources", "/login", "/account", "/schedules", "/hosts/host-1/schedules/new", "/workflows/email", "/gmail/callback", "/workflows", "/workflows/" + wf,
		"/workflow-proposals", "/workflow-proposals/" + prop,
		newAgentPath, "/hosts/host-1/workspaces/new", "/hosts/host-1/agents/" + agentA1} {
		rec := call(t, h, http.MethodGet, path, "", nil, c)
		if rec.Code != http.StatusOK {
			t.Errorf("%s: %d", path, rec.Code)
			continue
		}
		if n := strings.Count(rec.Body.String(), `<script src="/submitkeys.js" defer></script>`); n != 1 {
			t.Errorf("%s loads submitkeys.js %d times, want 1", path, n)
		}
	}
}

// A text box outside a form names the button ⌘/Ctrl Enter presses, with data-submit on an ancestor.
func TestTextBoxesOutsideAFormNameTheirSendButton(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, wfReport())
	wf := createWorkflow(t, h, workflow.Starting)
	list := get(t, h, "/workflows", nil).Body.String()
	if !strings.Contains(list, `<section class="composer" data-submit="#submit-task"`) {
		t.Error("the new task box should send with #submit-task")
	}
	ed := get(t, h, "/workflows/"+wf, nil).Body.String()
	for _, want := range []string{`<main class="container page" data-submit="#save">`, `src="/workflows_editor.js"`} {
		if !strings.Contains(ed, want) {
			t.Errorf("the editor misses %q", want)
		}
	}
	if !strings.Contains(string(workflowsEditorJS), `<div class="card" data-submit="#json-apply">`) {
		t.Error("workflows_editor.js misses JSON apply data-submit")
	}
	email, err := os.ReadFile("email.html")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`class="owners" data-submit="#save-owners"`, `id="paste" data-submit="#paste-go"`} {
		if !strings.Contains(string(email), want) {
			t.Errorf("email text box misses %q", want)
		}
	}

	// the reply box only shows while a run waits on Zach, so check its template
	src, err := os.ReadFile("workflows.html")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(src), `<div class="reply-host" data-submit="#send"`) {
		t.Error("the reply box should send with #send")
	}
}

// The handler itself, exercised under Bun + happy-dom.
func TestSubmitKeysBehaviour(t *testing.T) {
	t.Parallel()
	runBunTest(t, "ts/submitkeys.test.ts", "")
}
