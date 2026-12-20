package web

import (
	"net/http"
	"slices"
	"testing"

	"github.com/zachlatta/intelligence/internal/secretbroker"
)

// pdwReadIntelligenceTools are Intelligence's MCP tools a V2 run with PDW read access reaches
// through PDW's intelligence connection (intelligence__<tool>): its guide's reading order, readme,
// schema_overview and describe_table, then query.
var pdwReadIntelligenceTools = []string{"readme", "schema_overview", "describe_table", "query"}

// TestPDWReadAccessReachesExactlyIntelligencesReads checks the broker's read list against
// Intelligence's own MCP tools: each one the list lets through is one mcpQuery runs as a read
// (fixed SQL on the read-only path, or the guide), annotated read-only, and every other tool
// Intelligence serves (proposals, model picks, workflow inputs and prefills, the show_ cards) is
// refused to read access, and allowed with write access, where PDW's review gate decides.
func TestPDWReadAccessReachesExactlyIntelligencesReads(t *testing.T) {
	t.Parallel()
	served := map[string]bool{}
	for _, tool := range mcpTools() {
		served[tool.Name] = true
		path := "/api/tools/intelligence__" + tool.Name
		err := secretbroker.PDWAllows("read", http.MethodPost, path)
		if !slices.Contains(pdwReadIntelligenceTools, tool.Name) {
			if err == nil {
				t.Errorf("read access reaches intelligence__%s, which is not one of Intelligence's reads", tool.Name)
			}
			if err := secretbroker.PDWAllows("write", http.MethodPost, path); err != nil {
				t.Errorf("write access to intelligence__%s: %v", tool.Name, err)
			}
			continue
		}
		if err != nil {
			t.Errorf("read access to intelligence__%s: %v", tool.Name, err)
		}
		if tool.Annotations["readOnlyHint"] != true || tool.Annotations["destructiveHint"] != false {
			t.Errorf("intelligence__%s is not annotated read-only: %v", tool.Name, tool.Annotations)
		}
		args := `{}`
		switch tool.Name {
		case "describe_table":
			args = `{"table":"workflow_runs"}`
		case "query":
			args = `{"query":"SELECT 1"}`
		}
		if _, _, _, err := mcpQuery(tool.Name, []byte(args)); err != nil {
			t.Errorf("mcpQuery does not run intelligence__%s as a read: %v", tool.Name, err)
		}
	}
	for _, name := range pdwReadIntelligenceTools {
		if !served[name] {
			t.Errorf("the broker lets read access reach intelligence__%s, which Intelligence does not serve", name)
		}
	}
}
