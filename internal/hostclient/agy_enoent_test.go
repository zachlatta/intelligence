package hostclient

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/paseo"
)

func TestTranscriptSyncSkipsAgentsWithMissingCwd(t *testing.T) {
	t.Parallel()
	existingDir := t.TempDir()
	missingDir := filepath.Join(t.TempDir(), "deleted-worktree")
	_ = os.RemoveAll(missingDir)

	var synced []string
	ts := &TranscriptSync{
		Host:      "host-1",
		DirExists: DirExists,
		Cursors: func(context.Context) (map[string]TranscriptCursor, error) {
			return map[string]TranscriptCursor{}, nil
		},
		Timeline: func(_ context.Context, agentID string, _ *paseo.Cursor) (paseo.Timeline, error) {
			synced = append(synced, agentID)
			return paseo.Timeline{Epoch: "e1"}, nil
		},
		Send: func(context.Context, TranscriptBatch) error { return nil },
	}

	agents := []Agent{
		{ID: "ag-gone", Status: "idle", Cwd: missingDir, UpdatedAt: time.Now()},
		{ID: "ag-here", Status: "idle", Cwd: existingDir, UpdatedAt: time.Now()},
		{ID: "ag-nocwd", Status: "idle", Cwd: "", UpdatedAt: time.Now()},
	}
	if err := ts.Sync(t.Context(), agents); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	for _, id := range synced {
		if id == "ag-gone" {
			t.Fatalf("Sync called Timeline for agent with missing cwd: synced=%v", synced)
		}
	}
	if len(synced) != 2 {
		t.Fatalf("synced = %v, want [ag-here ag-nocwd]", synced)
	}
}

func TestWatcherRunsProviderDiagnosticWhenProviderInError(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	w := watcher(t, d)
	eventually(t, w, "connected", func(s PaseoStatus) bool { return s.Connected })

	// Put antigravity into an error state in the watcher's status.
	w.mu.Lock()
	w.status.Providers = []paseo.Provider{
		{Provider: "antigravity", Available: false, Error: "spawn agy ENOENT"},
	}
	w.mu.Unlock()

	var diagCalls atomic.Int32
	w.DiagnoseProvider = func(_ context.Context, provider string) error {
		if provider != "antigravity" {
			t.Errorf("DiagnoseProvider called with %q, want antigravity", provider)
		}
		diagCalls.Add(1)
		return nil
	}

	// Executing CreateWorkspace with an orchestrator on antigravity must run diagnostic once,
	// refresh status from the daemon (where antigravity is available), and succeed.
	args, _ := json.Marshal(CreateWorkspaceArgs{
		Cwd:   "/w/app",
		Title: "Orchestrator",
		Agent: &CreateAgentArgs{
			Provider: "antigravity",
			Model:    "gemini-4-neon-medium",
			Prompt:   "run",
			Labels:   map[string]string{"intelligence.run": "r1", "intelligence.role": "orchestrator"},
		},
	})
	if _, err := w.Execute(t.Context(), Command{ID: "cmd-diag", Kind: CreateWorkspaceKind, Args: args}); err != nil {
		t.Fatalf("Execute after diagnostic recovery failed: %v", err)
	}
	if got := diagCalls.Load(); got != 1 {
		t.Fatalf("DiagnoseProvider calls = %d, want 1", got)
	}
}

// TestTranscriptSyncStopsWhenItsPassRunsOutOfTime: a pass whose deadline passed reads no more
// timelines; the agents left wait for the next pass.
func TestTranscriptSyncStopsWhenItsPassRunsOutOfTime(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	var read []string
	ts := &TranscriptSync{
		Host:    "host-1",
		Cursors: func(context.Context) (map[string]TranscriptCursor, error) { return map[string]TranscriptCursor{}, nil },
		Timeline: func(_ context.Context, agentID string, _ *paseo.Cursor) (paseo.Timeline, error) {
			read = append(read, agentID)
			cancel()
			return paseo.Timeline{Epoch: "e1"}, nil
		},
		Send: func(context.Context, TranscriptBatch) error { return nil },
	}
	agents := []Agent{
		{ID: "a1", Status: "idle", UpdatedAt: time.Now()},
		{ID: "a2", Status: "idle", UpdatedAt: time.Now()},
		{ID: "a3", Status: "idle", UpdatedAt: time.Now()},
	}
	if err := ts.Sync(ctx, agents); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want the pass's own context error", err)
	}
	if len(read) != 1 {
		t.Errorf("timelines read = %v, want only the first", read)
	}
}
