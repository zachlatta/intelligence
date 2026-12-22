package paseo_test

import (
	"context"
	"testing"
	"time"

	. "github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/paseo/paseotest"
)

// A failed request says whether the daemon can have acted on it.
func TestErrorsSayWhetherTheDaemonActed(t *testing.T) {
	t.Parallel()
	f := paseotest.New(t, token)
	c := dial(t, f)
	good := CreateAgent{Cwd: "/w", Provider: "claude", Prompt: "go"}

	f.RefuseCreateAgent(func(map[string]any) string { return "no such provider" })
	if _, err := c.CreateAgent(ctx5(t), good); !Refused(err) || NotSent(err) {
		t.Errorf("a refusal in the payload: %v", err)
	}
	f.RefuseCreateAgent(nil)
	f.FailRequest("agent.create.request", "daemon busy")
	if _, err := c.CreateAgent(ctx5(t), good); !Refused(err) || NotSent(err) || err.Error() != "agent.create.request: daemon busy" {
		t.Errorf("an rpc_error: %v", err)
	}
	f.FailRequest("agent.create.request", "")

	if _, err := c.CreateAgent(ctx5(t), CreateAgent{Cwd: "/w", Provider: "claude", Env: map[string]string{"ANTHROPIC_AUTH_TOKEN": "x"}}); !NotSent(err) {
		t.Errorf("a refused env: %v", err)
	}
	done, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := c.CreateAgent(done, good); !NotSent(err) || Refused(err) {
		t.Errorf("a finished context: %v", err)
	}

	f.Delay("agent.create.request", 5*time.Second)
	short, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, err := c.CreateAgent(short, good); err == nil || NotSent(err) || Refused(err) {
		t.Errorf("no answer: %v, want neither", err)
	}
	c.Close()
	if _, err := c.CreateAgent(ctx5(t), good); !NotSent(err) {
		t.Errorf("a closed connection: %v", err)
	}
	if NotSent(nil) || Refused(nil) {
		t.Error("nil is neither")
	}
}
