package web

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

// TestEveryWebApprovalHasACard reads the registered handlers directly.
// A new decision family or action must have a real form handler and a read
// tool wired into the shared app. The run reply route includes sign-off.
func TestEveryWebApprovalHasACard(t *testing.T) {
	t.Parallel()
	panels := map[string]struct{ tool, path, actions string }{
		"workflow-proposals":       {"show_proposal", "workflow-proposals", "approve reject undo"},
		"workflow-standing-inputs": {"show_standing_input", "standing_input", "approve withdraw"},
		"workflow-schedules":       {"show_schedule", "workflow-schedules", "approve keep-model approve-host keep-host"},
		"workflow-runs":            {"show_signoff", "signoffs", "reply approve"},
		"devbox/proposals":         {"show_devbox", "devbox", "approve deny"},
		"secret-approvals":         {"show_run_access", "run_access", "approve deny"},
		"agent-tokens":             {"show_agent_token", "agent-tokens", "approve deny revoke"},
	}
	mux := http.NewServeMux()
	new(app).mcpEmbedRoutes(mux)
	tools := map[string]bool{}
	for _, tool := range mcpTools() {
		if ui, ok := tool.Meta["ui"].(map[string]any); ok && ui["resourceUri"] == mcpReviewAppURI && tool.Annotations["readOnlyHint"] == true {
			tools[tool.Name] = true
		}
	}
	decision := regexp.MustCompile(`^(?:POST|PUT|PATCH) /api/(.+?)/(?:\{id\}/)?(approve|reject|deny|decide|accept|decline|withdraw|keep|signoff)([-/].*)?$`)
	seen := map[string]bool{}
	routes, errList := changingRegistrations(webSources(t))
	for _, err := range errList {
		t.Error(err)
	}
	for _, r := range routes {
		route := r.pattern
		if route == "POST /api/workflow-proposals/{id}/withdraw" {
			continue
		} // filer only
		m := decision.FindStringSubmatch(route)
		if m == nil && route != "POST /api/workflow-runs/{id}/reply" {
			continue
		}
		family, action := "workflow-runs", "reply"
		if m != nil {
			family = m[1]
			action = m[2] + strings.TrimSuffix(m[3], "-batch")
		}
		p, ok := panels[family]
		if !ok || !strings.Contains(" "+p.actions+" ", " "+action+" ") {
			t.Errorf("%s needs a review card action", route)
			continue
		}
		seen[family] = true
	}
	for family, p := range panels {
		if !seen[family] || !tools[p.tool] || !strings.Contains(mcpAppJS, p.tool) {
			t.Errorf("%s is missing a decision route or read-only card tool", family)
		}
		for _, action := range strings.Fields(p.actions) {
			path := "/embed/form/" + p.path + "/item/" + action
			if _, pattern := mux.Handler(httptest.NewRequest("POST", path, nil)); pattern == "" {
				t.Errorf("no panel handler for %s", path)
			}
		}
	}
}
