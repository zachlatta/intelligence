package workflow

import (
	"encoding/json"
	"testing"
	"time"
)

// TestAgentTokenScopeWithin: an inline decision may keep the scope asked for or narrow it, never
// widen it or move it sideways.
func TestAgentTokenScopeWithin(t *testing.T) {
	t.Parallel()
	wf := "99999999-8888-7777-6666-555555555555"
	otherWF := "99999999-8888-7777-6666-000000000000"
	run := "11111111-2222-3333-4444-555555555555"
	otherRun := "11111111-2222-3333-4444-000000000000"
	cases := []struct {
		name                 string
		reqScope, reqValue   string
		scope, value         string
		runWorkflow, runRepo string // the facts of the run a run scope names
		want                 bool
	}{
		{"all as asked", AgentTokenScopeAll, "", AgentTokenScopeAll, "", "", "", true},
		{"all to a repo", AgentTokenScopeAll, "", AgentTokenScopeRepo, "github.com/alpha/widget", "", "", true},
		{"all to a workflow", AgentTokenScopeAll, "", AgentTokenScopeWorkflow, wf, "", "", true},
		{"all to a run", AgentTokenScopeAll, "", AgentTokenScopeRun, run, wf, "", true},
		{"repo as asked", AgentTokenScopeRepo, "github.com/alpha/widget", AgentTokenScopeRepo, "https://github.com/Alpha/Widget.git", "", "", true},
		{"repo to another repo", AgentTokenScopeRepo, "github.com/alpha/widget", AgentTokenScopeRepo, "github.com/beta/widget", "", "", false},
		{"repo to every run", AgentTokenScopeRepo, "github.com/alpha/widget", AgentTokenScopeAll, "", "", "", false},
		{"repo to a workflow", AgentTokenScopeRepo, "github.com/alpha/widget", AgentTokenScopeWorkflow, wf, "", "", false},
		{"repo to a run in it", AgentTokenScopeRepo, "github.com/alpha/widget", AgentTokenScopeRun, run, wf, "github.com/alpha/widget", true},
		{"repo to a run elsewhere", AgentTokenScopeRepo, "github.com/alpha/widget", AgentTokenScopeRun, run, wf, "github.com/beta/widget", false},
		{"repo to a run with no repo yet", AgentTokenScopeRepo, "github.com/alpha/widget", AgentTokenScopeRun, run, wf, "", false},
		{"workflow as asked", AgentTokenScopeWorkflow, wf, AgentTokenScopeWorkflow, wf, "", "", true},
		{"workflow to another", AgentTokenScopeWorkflow, wf, AgentTokenScopeWorkflow, otherWF, "", "", false},
		{"workflow to every run", AgentTokenScopeWorkflow, wf, AgentTokenScopeAll, "", "", "", false},
		{"workflow to a repo", AgentTokenScopeWorkflow, wf, AgentTokenScopeRepo, "github.com/alpha/widget", "", "", false},
		{"workflow to its run", AgentTokenScopeWorkflow, wf, AgentTokenScopeRun, run, wf, "", true},
		{"workflow to another's run", AgentTokenScopeWorkflow, wf, AgentTokenScopeRun, run, otherWF, "", false},
		{"run as asked", AgentTokenScopeRun, run, AgentTokenScopeRun, run, wf, "", true},
		{"run to another", AgentTokenScopeRun, run, AgentTokenScopeRun, otherRun, wf, "", false},
		{"run to its workflow", AgentTokenScopeRun, run, AgentTokenScopeWorkflow, wf, "", "", false},
		{"run to every run", AgentTokenScopeRun, run, AgentTokenScopeAll, "", "", "", false},
		{"unknown asked scope", "projects", "", AgentTokenScopeRun, run, wf, "", false},
		{"unknown granted scope", AgentTokenScopeAll, "", "projects", "", "", "", false},
	}
	for _, c := range cases {
		if got := agentTokenScopeWithin(c.reqScope, c.reqValue, c.scope, c.value, c.runWorkflow, c.runRepo); got != c.want {
			t.Errorf("%s: within = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestAgentTokenActionsWithin(t *testing.T) {
	t.Parallel()
	asked := []string{AgentTokenApprove, AgentTokenInput}
	for _, c := range []struct {
		grant []string
		want  bool
	}{
		{[]string{AgentTokenApprove, AgentTokenInput}, true},
		{[]string{AgentTokenInput}, true},
		{[]string{AgentTokenDeny}, false},
		{[]string{AgentTokenApprove, AgentTokenDeny}, false},
		{nil, false},
		{[]string{"launch"}, false},
	} {
		if got := agentTokenActionsWithin(asked, c.grant); got != c.want {
			t.Errorf("actions %v within %v = %v, want %v", c.grant, asked, got, c.want)
		}
	}
}

// TestAgentTokenVersion: the version changes with anything the owner reads, so a decision on what
// was shown is refused once the request is not what was shown.
func TestAgentTokenVersion(t *testing.T) {
	t.Parallel()
	base := AgentToken{ID: "11111111-2222-3333-4444-555555555555", Status: "pending", RequestedHost: "host-1",
		RequestedAgentID: "agent-a", Reason: "Ship it", RequestedScope: AgentTokenScopeRepo,
		RequestedScopeValue: "github.com/alpha/widget", RequestedActions: []string{AgentTokenApprove},
		RequestedTTLSeconds: 3600, RequestExpiresAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
	v := AgentTokenVersion(base)
	if v == "" || AgentTokenVersion(base) != v {
		t.Fatalf("version not stable: %q", v)
	}
	changes := map[string]func(*AgentToken){
		"status":  func(t *AgentToken) { t.Status = "approved" },
		"host":    func(t *AgentToken) { t.RequestedHost = "host-2" },
		"agent":   func(t *AgentToken) { t.RequestedAgentID = "agent-b" },
		"reason":  func(t *AgentToken) { t.Reason = "Ship it now" },
		"scope":   func(t *AgentToken) { t.RequestedScope = AgentTokenScopeAll },
		"value":   func(t *AgentToken) { t.RequestedScopeValue = "github.com/alpha/other" },
		"actions": func(t *AgentToken) { t.RequestedActions = []string{AgentTokenApprove, AgentTokenDeny} },
		"ttl":     func(t *AgentToken) { t.RequestedTTLSeconds = 7200 },
		"expiry":  func(t *AgentToken) { t.RequestExpiresAt = t.RequestExpiresAt.Add(time.Second) },
	}
	for name, change := range changes {
		c := base
		c.RequestedActions = append([]string(nil), base.RequestedActions...)
		change(&c)
		if AgentTokenVersion(c) == v {
			t.Errorf("changing %s keeps the version", name)
		}
	}
}

// TestUnfamiliarAgentTokenColumns: any column the inline review does not know, holding anything
// but its empty default, makes it refuse to decide (fail closed).
func TestUnfamiliarAgentTokenColumns(t *testing.T) {
	t.Parallel()
	row := map[string]any{}
	for c := range agentTokenKnownColumns {
		row[c] = "x"
	}
	if got := unfamiliarAgentTokenColumns(row); len(got) != 0 {
		t.Fatalf("known columns flagged: %v", got)
	}
	var empties map[string]any
	if err := json.Unmarshal([]byte(`{"workflow_ids":[],"can_create":false,"note":"","n":0,"x":null,"o":{}}`), &empties); err != nil {
		t.Fatal(err)
	}
	for k, v := range empties {
		row[k] = v
	}
	if got := unfamiliarAgentTokenColumns(row); len(got) != 0 {
		t.Errorf("empty unknown columns flagged: %v", got)
	}
	var set map[string]any
	if err := json.Unmarshal([]byte(`{"workflow_ids":["a"],"can_launch":true,"projects":{"a":1}}`), &set); err != nil {
		t.Fatal(err)
	}
	for k, v := range set {
		row[k] = v
	}
	got := unfamiliarAgentTokenColumns(row)
	if len(got) != 3 || got[0] != "can_launch" || got[1] != "projects" || got[2] != "workflow_ids" {
		t.Errorf("unknown set columns = %v, want can_launch, projects, workflow_ids", got)
	}
}
