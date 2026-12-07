package paseo_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/paseo/paseotest"
)

func TestDenyPermissionUsesPromptID(t *testing.T) {
	t.Parallel()
	d := paseotest.New(t, token)
	c := dial(t, d)
	if err := c.DenyPermission(ctx5(t), "a", "permission-1", "rewrite"); err != nil {
		t.Fatal(err)
	}
	req := d.Requests("agent_permission_response")[0]
	response := req["response"].(map[string]any)
	if req["requestId"] != "permission-1" || req["agentId"] != "a" || response["behavior"] != "deny" || response["message"] != "rewrite" {
		t.Fatal(req)
	}
}

// An allow answers the same prompt with no message, and the daemon keeps the tool's own input.
func TestAllowPermissionUsesPromptID(t *testing.T) {
	t.Parallel()
	d := paseotest.New(t, token)
	c := dial(t, d)
	if err := c.AllowPermission(ctx5(t), "a", "permission-1"); err != nil {
		t.Fatal(err)
	}
	req := d.Requests("agent_permission_response")[0]
	response := req["response"].(map[string]any)
	if req["requestId"] != "permission-1" || req["agentId"] != "a" || response["behavior"] != "allow" || len(response) != 1 {
		t.Fatal(req)
	}
}

// A pending prompt's file path and command, and the agent's Claude session, are read so the host
// can recognise a read of the agent's own tool output; the rest of the input and the persistence
// metadata are not.
func TestAgentPermissionInputAndSessionAreRead(t *testing.T) {
	t.Parallel()
	f := paseotest.New(t, token)
	a := paseotest.Agent("a1", "w1", "running")
	a["persistence"] = map[string]any{"provider": "claude", "sessionId": "session-1",
		"metadata": map[string]any{"daemonAppendSystemPrompt": "never copied"}}
	a["pendingPermissions"] = []any{map[string]any{"id": "p1", "name": "Read",
		"input": map[string]any{"file_path": "/x/tool-results/b.txt", "command": "cat /x", "content": "never copied"}}}
	f.SetAgents(a)
	c := dial(t, f)
	agents, err := c.Agents(ctx5(t))
	if err != nil {
		t.Fatal(err)
	}
	got := agents[0]
	if got.SessionID() != "session-1" {
		t.Errorf("session = %q", got.SessionID())
	}
	if len(got.PendingPermissions) != 1 || got.PendingPermissions[0].Input.FilePath != "/x/tool-results/b.txt" ||
		got.PendingPermissions[0].Input.Command != "cat /x" {
		t.Errorf("permissions = %+v", got.PendingPermissions)
	}
	if strings.Contains(fmt.Sprintf("%+v", got), "never copied") {
		t.Errorf("agent kept input or metadata it does not need")
	}
}
