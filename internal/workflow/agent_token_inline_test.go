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
		if got := agentTokenScopeWithin(c.reqScope, c.reqValue, nil, c.scope, c.value, nil, c.runWorkflow, c.runRepo); got != c.want {
			t.Errorf("%s: within = %v, want %v", c.name, got, c.want)
		}
	}
}

// TestAgentTokenSelectionScopeWithin: a selection of workflows is narrowed inline by keeping a
// subset of it, one of its workflows, or a run of one; never by adding a workflow or widening.
func TestAgentTokenSelectionScopeWithin(t *testing.T) {
	t.Parallel()
	a, b, c := "aaaaaaaa-0000-4000-8000-000000000001", "aaaaaaaa-0000-4000-8000-000000000002", "aaaaaaaa-0000-4000-8000-000000000003"
	run := "bbbbbbbb-0000-4000-8000-000000000001"
	asked := []string{a, b}
	cases := []struct {
		name         string
		scope, value string
		workflows    []string
		runWorkflow  string
		want         bool
	}{
		{"as asked", AgentTokenScopeWorkflows, "", []string{a, b}, "", true},
		{"a subset", AgentTokenScopeWorkflows, "", []string{b}, "", true},
		{"one more", AgentTokenScopeWorkflows, "", []string{a, b, c}, "", false},
		{"another", AgentTokenScopeWorkflows, "", []string{c}, "", false},
		{"empty", AgentTokenScopeWorkflows, "", nil, "", false},
		{"one of them", AgentTokenScopeWorkflow, a, nil, "", true},
		{"one outside", AgentTokenScopeWorkflow, c, nil, "", false},
		{"a run of one", AgentTokenScopeRun, run, nil, b, true},
		{"a run of another", AgentTokenScopeRun, run, nil, c, false},
		{"every run", AgentTokenScopeAll, "", nil, "", false},
		{"a repo", AgentTokenScopeRepo, "github.com/alpha/widget", nil, "", false},
	}
	for _, x := range cases {
		if got := agentTokenScopeWithin(AgentTokenScopeWorkflows, "", asked, x.scope, x.value, x.workflows, x.runWorkflow, ""); got != x.want {
			t.Errorf("%s: within = %v, want %v", x.name, got, x.want)
		}
	}
	if !agentTokenScopeWithin(AgentTokenScopeAll, "", nil, AgentTokenScopeWorkflows, "", []string{c}, "", "") {
		t.Error("every run narrowed to a selection should be within")
	}
	if !agentTokenScopeWithin(AgentTokenScopeWorkflow, a, nil, AgentTokenScopeWorkflows, "", []string{a}, "", "") ||
		agentTokenScopeWithin(AgentTokenScopeWorkflow, a, nil, AgentTokenScopeWorkflows, "", []string{a, b}, "", "") {
		t.Error("a workflow scope is within itself as a one-workflow selection, and nothing wider")
	}
}

func TestAgentTokenLaunchReposWithin(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		asked, grant []string
		want         bool
	}{
		{nil, nil, true},
		{nil, []string{"github.com/example/widget"}, true},
		{[]string{"github.com/example/widget"}, []string{"github.com/example/widget"}, true},
		{[]string{"github.com/example/widget"}, nil, false},
		{[]string{"github.com/example/widget"}, []string{"github.com/example/other"}, false},
	} {
		if got := agentTokenLaunchReposWithin(c.asked, c.grant); got != c.want {
			t.Errorf("asked %v grant %v = %v, want %v", c.asked, c.grant, got, c.want)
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
		"workflows": func(t *AgentToken) {
			t.RequestedWorkflowIDs = []string{"66666666-7777-8888-9999-000000000000"}
		},
		"launch repos": func(t *AgentToken) { t.RequestedLaunchRepos = []string{"github.com/alpha/widget"} },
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

// TestUnfamiliarAgentTokenColumns: any column the inline review does not know blocks approval,
// even before the new field has a value.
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
	if err := json.Unmarshal([]byte(`{"budget_ids":[],"can_create":false,"note":"","n":0,"x":null,"o":{}}`), &empties); err != nil {
		t.Fatal(err)
	}
	for k, v := range empties {
		row[k] = v
	}
	if got := unfamiliarAgentTokenColumns(row); len(got) != len(empties) {
		t.Errorf("missing unknown columns: %v", got)
	}
	row = map[string]any{}
	var set map[string]any
	if err := json.Unmarshal([]byte(`{"budget_ids":["a"],"can_launch":true,"projects":{"a":1}}`), &set); err != nil {
		t.Fatal(err)
	}
	for k, v := range set {
		row[k] = v
	}
	got := unfamiliarAgentTokenColumns(row)
	if len(got) != 3 || got[0] != "budget_ids" || got[1] != "can_launch" || got[2] != "projects" {
		t.Errorf("unknown set columns = %v, want budget_ids, can_launch, projects", got)
	}
}

// TestAgentTokenNarrowingConflict: a panel's narrowing is refused when it has a target with no kind of
// scope to give it, or names a workflow, or a run of one, that its own list leaves out.
func TestAgentTokenNarrowingConflict(t *testing.T) {
	t.Parallel()
	a, b := "aaaaaaaa-0000-4000-8000-000000000001", "aaaaaaaa-0000-4000-8000-000000000002"
	run := "bbbbbbbb-0000-4000-8000-000000000001"
	for _, c := range []struct {
		name               string
		asked              string
		d                  AgentTokenInlineDecision
		workflow           string // the one granted, or the granted run's
		wantTarget, wantWF bool
	}{
		{"as asked", AgentTokenScopeAll, AgentTokenInlineDecision{}, "", false, false},
		{"a target alone", AgentTokenScopeAll, AgentTokenInlineDecision{ScopeValue: a}, "", true, false},
		{"only spaces", AgentTokenScopeAll, AgentTokenInlineDecision{ScopeValue: "  "}, "", false, false},
		{"a target for every run", AgentTokenScopeAll, AgentTokenInlineDecision{Scope: "all", ScopeValue: a}, "", true, false},
		{"a target for the selection", AgentTokenScopeWorkflows, AgentTokenInlineDecision{Scope: "Workflows", ScopeValue: a}, "", true, false},
		{"one workflow", AgentTokenScopeAll, AgentTokenInlineDecision{Scope: "workflow", ScopeValue: a}, a, false, false},
		{"one that is checked", AgentTokenScopeWorkflows, AgentTokenInlineDecision{Scope: "workflow", ScopeValue: a, Workflows: []string{" AAAAAAAA-0000-4000-8000-000000000001"}}, a, false, false},
		{"one that is not", AgentTokenScopeWorkflows, AgentTokenInlineDecision{Scope: "workflow", ScopeValue: a, Workflows: []string{b}}, a, false, true},
		{"none checked", AgentTokenScopeWorkflows, AgentTokenInlineDecision{Scope: "workflow", ScopeValue: a, Workflows: []string{}}, a, false, true},
		{"no list shown", AgentTokenScopeWorkflows, AgentTokenInlineDecision{Scope: "workflow", ScopeValue: a}, a, false, false},
		{"a run of one that is not", AgentTokenScopeWorkflows, AgentTokenInlineDecision{Scope: "run", ScopeValue: run, Workflows: []string{b}}, a, false, true},
		{"the selection", AgentTokenScopeWorkflows, AgentTokenInlineDecision{Workflows: []string{b}}, "", false, false},
	} {
		if got := agentTokenStrayTarget(c.d); got != c.wantTarget {
			t.Errorf("%s: stray target = %v, want %v", c.name, got, c.wantTarget)
		}
		if got := agentTokenUncheckedWorkflow(c.asked, c.d, c.workflow); got != c.wantWF {
			t.Errorf("%s: unchecked workflow = %v, want %v", c.name, got, c.wantWF)
		}
	}
}
