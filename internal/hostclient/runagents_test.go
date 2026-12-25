package hostclient

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/sandbox"
)

// The workspaces that hold a workflow run's agents: the workspace of each live agent labelled with
// its run, and of each live agent started (paseo.parent-agent-id) from one of those, however deep,
// so a sub-agent's own sub-agents in a workspace of their own count too. Archived agents and
// everything else (Zach's own agents) do not.
func TestRunWorkspaces(t *testing.T) {
	t.Parallel()
	w := &Watcher{agents: map[string]paseo.Agent{}}
	for _, a := range []paseo.Agent{
		{ID: "orch", WorkspaceID: "wks_run", Labels: map[string]string{"intelligence.run": "r1", "intelligence.role": "orchestrator"}},
		{ID: "sub", WorkspaceID: "wks_run", Labels: map[string]string{"paseo.parent-agent-id": "orch"}},
		{ID: "subsub", WorkspaceID: "wks_side", Labels: map[string]string{"paseo.parent-agent-id": "sub"}},
		{ID: "mine", WorkspaceID: "wks_mine"},
		{ID: "mine-child", WorkspaceID: "wks_mine2", Labels: map[string]string{"paseo.parent-agent-id": "mine"}},
		{ID: "old", WorkspaceID: "wks_old", ArchivedAt: time.Now(), Labels: map[string]string{"intelligence.run": "r0"}},
	} {
		w.agents[a.ID] = a
	}
	if got := w.RunWorkspaces(); !slices.Equal(got, []string{"wks_run", "wks_side"}) {
		t.Fatalf("run workspaces %v", got)
	}
}

// The host client keeps the wrapper's note current: the run workspaces, and gateway mode's agent
// env and relay when it points new agents at the relay (none otherwise, so the wrapper changes
// nothing).
func TestRunAgentsSyncWritesTheNote(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "run-agents.json")
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	env, err := GatewayAgentEnv("127.0.0.1:13128", "https://server.example", nil)
	if err != nil {
		t.Fatal(err)
	}
	s := &RunAgentsSync{Path: path, Workspaces: func() []string { return []string{"wks_run"} }, Env: env,
		Relay: "127.0.0.1:13128", Providers: []string{"claude", "codex"}, BotProviders: []string{"antigravity"}, Now: func() time.Time { return now }}
	if err := s.WriteOnce(); err != nil {
		t.Fatal(err)
	}
	ra, err := sandbox.ReadRunAgents(path)
	if err != nil || !ra.UpdatedAt.Equal(now) || !slices.Equal(ra.Workspaces, []string{"wks_run"}) ||
		ra.Env["ANTHROPIC_BASE_URL"] != "http://127.0.0.1:13128/anthropic" || ra.Relay != "127.0.0.1:13128" ||
		!slices.Equal(ra.Providers, []string{"claude", "codex"}) || !slices.Equal(ra.BotProviders, []string{"antigravity"}) {
		t.Fatalf("note %+v %v", ra, err)
	}
	off := &RunAgentsSync{Path: path, Workspaces: func() []string { return []string{"wks_run"} }, Now: func() time.Time { return now }}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	off.Run(ctx) // writes once even when it is told to stop at once
	if ra, err := sandbox.ReadRunAgents(path); err != nil || len(ra.Env) != 0 || ra.Relay != "" || len(ra.BotProviders) != 0 {
		t.Fatalf("gateway mode off still routes: %+v %v", ra, err)
	}
}
