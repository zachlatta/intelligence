package hostclient

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"testing"

	"github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/sandbox"
)

type fakeSandboxRunner struct {
	calls [][]string
}

func (f *fakeSandboxRunner) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	f.calls = append(f.calls, append([]string{name}, args...))
	if len(args) > 0 && args[0] == "inspect" {
		return nil, os.ErrNotExist
	}
	if len(args) > 0 && args[0] == "run" {
		return []byte("cid-1234567890ab\n"), nil
	}
	return nil, nil
}

func (f *fakeSandboxRunner) ExecInteractive(_ context.Context, _ io.Reader, _, _ io.Writer, _ string, _ ...string) (int, error) {
	return 0, nil
}

func TestParseSandboxCommands(t *testing.T) {
	t.Parallel()
	validCreate := `{"sessionId":"11111111-2222-3333-4444-555555555555","workspaceId":"ws-1","image":"intelligence-sandbox:latest"}`
	if _, err := ParseCommand(SandboxCreateKind, json.RawMessage(validCreate)); err != nil {
		t.Fatalf("ParseCommand valid sandbox_create: %v", err)
	}
	for _, bad := range []string{
		`{}`,
		`{"sessionId":"11111111-2222-3333-4444-555555555555"}`,
		`{"sessionId":"11111111-2222-3333-4444-555555555555","workDir":"relative/path"}`,
		`{"sessionId":"11111111-2222-3333-4444-555555555555","workspaceId":"ws-1","image":"bad image;rm"}`,
	} {
		if _, err := ParseCommand(SandboxCreateKind, json.RawMessage(bad)); err == nil {
			t.Errorf("ParseCommand(sandbox_create, %s) expected error", bad)
		}
	}

	validRemove := `{"sessionId":"11111111-2222-3333-4444-555555555555"}`
	if _, err := ParseCommand(SandboxRemoveKind, json.RawMessage(validRemove)); err != nil {
		t.Fatalf("ParseCommand valid sandbox_remove: %v", err)
	}
	if _, err := ParseCommand(SandboxRemoveKind, json.RawMessage(`{}`)); err == nil {
		t.Fatal("ParseCommand(sandbox_remove, {}) expected error")
	}
}

func TestExecuteSandboxCreateAndRemove(t *testing.T) {
	t.Parallel()
	workDir := t.TempDir()
	runner := &fakeSandboxRunner{}
	mgr := &sandbox.Manager{
		StateDir:     t.TempDir(),
		HomeDir:      t.TempDir(),
		DefaultImage: "intelligence-sandbox:latest",
		Runner:       runner,
	}
	w := &Watcher{
		Sandbox: mgr,
		workspaces: map[string]paseo.Workspace{
			"ws-1": {ID: "ws-1", Directory: workDir},
		},
	}

	sid := "11111111-2222-3333-4444-555555555555"
	createArgs, _ := json.Marshal(SandboxCreateArgs{SessionID: sid, WorkspaceID: "ws-1"})
	res, err := w.Execute(context.Background(), Command{ID: "cmd-1", Kind: SandboxCreateKind, Args: createArgs})
	if err != nil {
		t.Fatalf("Execute sandbox_create: %v", err)
	}
	if res.ContainerID != "cid-1234567890ab" || res.SandboxID != "intelligence-sbx-111111112222" || res.SandboxImage != "intelligence-sandbox:latest" {
		t.Fatalf("unexpected create result: %+v", res)
	}

	// Remove works even when Paseo daemon client is nil.
	removeArgs, _ := json.Marshal(SandboxRemoveArgs{SessionID: sid, ContainerID: res.ContainerID})
	rres, err := w.Execute(context.Background(), Command{ID: "cmd-2", Kind: SandboxRemoveKind, Args: removeArgs})
	if err != nil {
		t.Fatalf("Execute sandbox_remove: %v", err)
	}
	if rres.SandboxID != "intelligence-sbx-111111112222" {
		t.Fatalf("unexpected remove result: %+v", rres)
	}
}
