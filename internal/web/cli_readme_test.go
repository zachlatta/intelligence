package web

import (
	"strings"
	"testing"
)

// TestCLIReadmeIsTheSQLGuideForTheCommandLine: `intelligence readme` is the MCP readme (where
// things live, example queries, what waits on the owner) with the CLI's commands for its tools.
func TestCLIReadmeIsTheSQLGuideForTheCommandLine(t *testing.T) {
	t.Parallel()
	got := CLIReadme("https://intelligence.example")
	for _, want := range []string{
		"intelligence sql", "intelligence schema", "intelligence describe", "intelligence workflow input",
		"# Intelligence: the SQL guide", "## Where to look", "workflow_run_events",
		"https://intelligence.example/workflow-runs/<id>", "bot_status", "bot_files", "bot_routine_status",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("readme lacks %q", want)
		}
	}
	if strings.Contains(got, ownerInputPlaceholder) {
		t.Error("readme keeps the owner-input placeholder")
	}
}
