package web

import (
	"encoding/json"
	"strings"
	"testing"
)

// The examples people and agents copy name the fleet's current Opus, not a retired one.
func TestModelExamplesNameTheCurrentOpus(t *testing.T) {
	t.Parallel()
	if !strings.Contains(string(botsNextJS), `placeholder:"claude/claude-opus-5-6"`) {
		t.Error("the bot model field's placeholder is not claude/claude-opus-5-6")
	}
	b, err := json.Marshal(workflowMCPTools())
	if err != nil {
		t.Fatal(err)
	}
	tools := string(b)
	if !strings.Contains(tools, "such as claude/claude-opus-5-6") {
		t.Error("the MCP exclude example is not claude/claude-opus-5-6")
	}
	if strings.Contains(tools, "claude-opus-5-5") || strings.Contains(string(botsNextJS), "claude-opus-5-5") {
		t.Error("an example still names claude-opus-5-5")
	}
}
