package hostclient

import (
	"testing"

	"github.com/zachlatta/intelligence/internal/paseo/paseotest"
)

// archive_agent with onlyIfIdle asks the daemon at the moment it runs, so an agent that got work after the
// server queued it, or whose sub-agent did, is left alone.
func TestArchivingOnlyIfIdleLeavesAnAgentAtWork(t *testing.T) {
	t.Parallel()
	agent := func(id, status, parent string) map[string]any {
		a := paseotest.Agent(id, "w1", status)
		a["labels"] = map[string]any{parentLabel: parent}
		return a
	}
	with := func(a map[string]any, key string, value any) map[string]any {
		a[key] = value
		return a
	}
	archived := func(id, parent string) map[string]any {
		a := agent(id, "closed", parent)
		a["archivedAt"] = "2026-11-08T12:00:00.000Z"
		return a
	}
	for name, c := range map[string]struct {
		agents    []map[string]any
		busy      bool
		gone      bool
		archivals int
	}{
		"idle":                          {agents: []map[string]any{agent("old", "idle", ""), agent("other", "running", "")}, archivals: 1},
		"closed":                        {agents: []map[string]any{agent("old", "closed", "")}, archivals: 1},
		"at work":                       {agents: []map[string]any{agent("old", "running", "")}, busy: true},
		"starting":                      {agents: []map[string]any{agent("old", "initializing", "")}, busy: true},
		"a sub-agent at work":           {agents: []map[string]any{agent("old", "idle", ""), agent("sub", "running", "old")}, busy: true},
		"a sub-agent's at work":         {agents: []map[string]any{agent("old", "idle", ""), agent("sub", "idle", "old"), agent("subsub", "running", "sub")}, busy: true},
		"an archived sub-agent's":       {agents: []map[string]any{agent("old", "idle", ""), archived("sub", "old"), agent("subsub", "running", "sub")}, busy: true},
		"background work":               {agents: []map[string]any{with(agent("old", "idle", ""), "backgroundWork", map[string]any{"count": 1})}, busy: true},
		"a permission to give":          {agents: []map[string]any{with(agent("old", "idle", ""), "attentionReason", "permission")}, busy: true},
		"a sub-agent's background work": {agents: []map[string]any{agent("old", "idle", ""), with(agent("sub", "idle", "old"), "backgroundWork", map[string]any{"count": 1})}, busy: true},
		"its own parent at work":        {agents: []map[string]any{agent("old", "idle", "top"), agent("top", "running", "")}, archivals: 1},
		"another's, of a parent gone":   {agents: []map[string]any{agent("old", "idle", ""), agent("x", "running", "gone")}, archivals: 1},
		"others that name each other":   {agents: []map[string]any{agent("old", "idle", ""), agent("x", "running", "y"), agent("y", "idle", "x")}, archivals: 1},
		"idle, with an idle sub-agent":  {agents: []map[string]any{agent("old", "idle", ""), agent("sub", "idle", "old")}, archivals: 1},
		"archived already":              {agents: []map[string]any{archived("old", "")}},
		"not there":                     {agents: []map[string]any{agent("other", "idle", "")}, gone: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := daemon(t)
			w := watcher(t, d)
			eventually(t, w, "connected", func(s PaseoStatus) bool { return s.Connected })
			d.SetAgents(c.agents...)
			res, err := execute(t, w, ArchiveAgentKind, `{"agentId":"old","onlyIfIdle":true}`)
			if err != nil {
				t.Fatal(err)
			}
			if res.AgentID != "old" || res.AgentBusy != c.busy || res.AgentGone != c.gone {
				t.Errorf("result = %+v, want busy %v, gone %v", res, c.busy, c.gone)
			}
			if n := len(d.Requests("archive_agent_request")); n != c.archivals {
				t.Errorf("%d archivals, want %d", n, c.archivals)
			}
		})
	}
}

// Without it, an agent is archived whatever it does, as a person's click asks.
func TestArchivingAnAgentStaysUnconditional(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	w := watcher(t, d)
	eventually(t, w, "connected", func(s PaseoStatus) bool { return s.Connected })
	d.SetAgents(paseotest.Agent("a1", "w1", "running"))
	if _, err := execute(t, w, ArchiveAgentKind, `{"agentId":"a1"}`); err != nil {
		t.Fatal(err)
	}
	if n := len(d.Requests("archive_agent_request")); n != 1 {
		t.Errorf("%d archivals", n)
	}
	if _, err := ParseCommand(CancelAgentKind, []byte(`{"agentId":"a1","onlyIfIdle":true}`)); err == nil {
		t.Error("cancel_agent took onlyIfIdle")
	}
}
