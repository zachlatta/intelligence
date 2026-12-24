package webtest

import (
	_ "embed"
	"net/http"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
)

//go:embed testdata/agent_tokens_demo.sql
var agentTokensSQL string

// SeedAgentTokens runs testdata/agent_tokens_demo.sql on h's database d.
func SeedAgentTokens(t *testing.T, h http.Handler, d dbtest.DB) {
	t.Helper()
	SendReport(t, h, WorkflowReport())
	Exec(t, d, agentTokensSQL)
}
