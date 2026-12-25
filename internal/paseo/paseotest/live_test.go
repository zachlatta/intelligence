package paseotest

import "testing"

// A live agent has its first message before it does anything: what a test has it do within the moment before it
// begins is not undone when that moment is over.
func TestALiveAgentHasItsFirstMessageBeforeItWorks(t *testing.T) {
	t.Parallel()
	f := &Daemon{}
	f.Live()
	a := Agent("agent-1", "wks-1", "running")
	f.mu.Lock()
	f.startLocked(a)
	f.agents = append(f.agents, a)
	f.mu.Unlock()

	f.Write("agent-1", Message("assistant_message", "Done."))
	f.MoveAgent("agent-1", "idle")
	f.begin("agent-1") // the moment is over

	var kinds []any
	for _, e := range f.timelines["agent-1"].entries {
		kinds = append(kinds, e["item"].(map[string]any)["type"])
	}
	if len(kinds) != 2 || kinds[0] != "user_message" || kinds[1] != "assistant_message" {
		t.Errorf("timeline = %v, want its first message, then what it said", kinds)
	}
	if got := f.AgentStatus("agent-1"); got != "idle" {
		t.Errorf("status = %s, want idle", got)
	}
}
