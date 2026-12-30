package hostclient

import (
	"testing"

	"github.com/zachlatta/intelligence/internal/paseo/paseotest"
)

func TestCancelStallChecksLiveAgent(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name  string
		extra string
		seq   int
		stop  bool
	}{
		{"unchanged", "", 2, true},
		{"new entry", "", 1, false},
		{"new status", "changed", 2, false},
		{"pending question", "waitingOn", 2, false},
		{"permission", "requiresAttention", 2, false},
		{"child", "child", 2, false},
		{"idle", "idle", 2, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			root := runAgent("one", "w1", "running", botLabel, "11111111-2222-4333-8444-555555555555")
			agents := []map[string]any{root}
			switch c.extra {
			case "changed":
				root["updatedAt"] = "2026-11-08T11:02:00.000Z"
			case "idle":
				root["status"] = "idle"
			case "child":
				agents = append(agents, runAgent("child", "w1", "running", parentLabel, "one"))
			case "waitingOn":
				root["waitingOn"] = 1
			case "requiresAttention":
				root["requiresAttention"] = true
			}
			d, w := doneDaemon(t, agents...)
			d.SetTimeline("one", "e1", paseotest.Entry(1, 1, paseotest.Message("user_message", "Please check.")), paseotest.Entry(2, 2, paseotest.Message("reasoning", "Checking.")))
			args := `{"agentId":"one","ifStalled":{"epoch":"e1","seq":2,"updatedAt":"2026-11-08T11:00:00Z"}}`
			if c.seq == 1 {
				args = `{"agentId":"one","ifStalled":{"epoch":"e1","seq":1,"updatedAt":"2026-11-08T11:00:00Z"}}`
			}
			_, err := execute(t, w, CancelAgentKind, args)
			if err != nil || (len(d.Requests("cancel_agent_request")) == 1) != c.stop {
				t.Fatalf("cancel=%v, err=%v", d.Requests("cancel_agent_request"), err)
			}
		})
	}
}
