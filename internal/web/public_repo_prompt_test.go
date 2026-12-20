package web

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// A fresh run's orchestrator is told up front to use invented examples in a public repository,
// so the public gate does not have to send the work back for it.
func TestFreshRunOrchestratorPromptCarriesThePublicRepoExamplesRule(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, wfReport())
	s := openStream(t, h, "host-1")
	def := workflow.Starting
	def.Steps = append([]workflow.Step(nil), def.Steps...)
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	wf := createWorkflow(t, h, def)
	startRun(t, h, wf, "Fix the widget")

	cmd := s.command()
	if cmd.Kind != hostclient.CreateWorkspaceKind {
		t.Fatalf("command = %s, want %s", cmd.Kind, hostclient.CreateWorkspaceKind)
	}
	var ws hostclient.CreateWorkspaceArgs
	if err := json.Unmarshal(cmd.Args, &ws); err != nil {
		t.Fatal(err)
	}
	if ws.Agent == nil {
		t.Fatal("create_workspace has no orchestrator agent")
	}
	const want = "In tests, fixtures, examples, comments, docs and commit messages, use invented generic values " +
		"(example.com, Example Portal, user@example.com, synthetic UUIDs); never copy people, sites, hostnames, ids, tokens, " +
		"counts, dates or wording from the task, from Zach or from production data."
	if !strings.Contains(ws.Agent.Prompt, want) {
		t.Fatalf("fresh run's orchestrator prompt misses the examples rule:\n%s", ws.Agent.Prompt)
	}
}
