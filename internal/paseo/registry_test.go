package paseo_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	. "github.com/zachlatta/intelligence/internal/paseo"
)

func writeRegistry(t *testing.T, home, name string, records ...map[string]any) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(home, "projects"), 0o755); err != nil {
		t.Fatal(err)
	}
	if records == nil {
		records = []map[string]any{}
	}
	b, _ := json.Marshal(records)
	if err := os.WriteFile(filepath.Join(home, "projects", name), b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func readRegistry(t *testing.T, home, name string) []map[string]any {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(home, "projects", name))
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func ws(id, updated string, extra ...string) map[string]any {
	r := map[string]any{"workspaceId": id, "projectId": "prj_1", "cwd": "/w/" + id, "kind": "worktree",
		"createdAt": "2026-12-01T00:00:00.000Z", "updatedAt": updated, "archivedAt": nil, "metadata": map[string]any{}}
	for i := 0; i+1 < len(extra); i += 2 {
		r[extra[i]] = extra[i+1]
	}
	return r
}

// Paseo 0.22 copies workspaces.json into workspaces.v2.json once and never reads the old file
// again. A daemon rolled back to 0.21 writes only workspaces.json, so on the return to 0.22 the
// workspaces made or changed during the rollback are gone. ReconcileWorkspaces merges them back
// into the v2 file while the daemon is stopped.
func TestReconcileWorkspacesMergesTheRollbacksChanges(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	writeRegistry(t, home, "workspaces.v2.json",
		ws("wks_same", "2026-12-19T10:00:00.000Z", "head", "abc"),
		ws("wks_changed_on_v2", "2026-12-19T12:00:00.000Z", "title", "v2 title"),
		ws("wks_changed_in_rollback", "2026-12-19T10:00:00.000Z", "title", "old", "head", "def"),
		ws("wks_made_on_v2", "2026-12-19T11:00:00.000Z"),
	)
	writeRegistry(t, home, "workspaces.json",
		ws("wks_same", "2026-12-19T10:00:00.000Z"),
		ws("wks_changed_on_v2", "2026-12-19T10:00:00.000Z", "title", "legacy title"),
		ws("wks_changed_in_rollback", "2026-12-19T20:00:00.000Z", "title", "archived in rollback", "archivedAt", "2026-12-19T20:00:00.000Z"),
		ws("wks_made_in_rollback", "2026-12-19T19:00:00.000Z"),
	)

	got, err := ReconcileWorkspaces(home, true)
	if err != nil {
		t.Fatal(err)
	}
	if got.Added != 1 || got.Updated != 1 || got.Changed() != true || got.Wrote {
		t.Errorf("check = %+v, want 1 added and 1 updated, nothing written", got)
	}
	if n := len(readRegistry(t, home, "workspaces.v2.json")); n != 4 {
		t.Fatalf("a check wrote the registry: %d records", n)
	}

	got, err = ReconcileWorkspaces(home, false)
	if err != nil {
		t.Fatal(err)
	}
	if got.Added != 1 || got.Updated != 1 || !got.Wrote || got.Backup == "" {
		t.Errorf("apply = %+v", got)
	}
	byID := map[string]map[string]any{}
	for _, r := range readRegistry(t, home, "workspaces.v2.json") {
		byID[r["workspaceId"].(string)] = r
	}
	if len(byID) != 5 {
		t.Fatalf("records = %d, want 5: %v", len(byID), byID)
	}
	if byID["wks_same"]["head"] != "abc" {
		t.Errorf("an unchanged record lost its v2 fields: %v", byID["wks_same"])
	}
	if byID["wks_changed_on_v2"]["title"] != "v2 title" {
		t.Errorf("the newer v2 record was replaced: %v", byID["wks_changed_on_v2"])
	}
	r := byID["wks_changed_in_rollback"]
	if r["title"] != "archived in rollback" || r["archivedAt"] != "2026-12-19T20:00:00.000Z" || r["head"] != "def" {
		t.Errorf("the rollback's newer change = %v, want its fields over the v2 record's", r)
	}
	if byID["wks_made_on_v2"] == nil || byID["wks_made_in_rollback"] == nil {
		t.Errorf("a workspace was dropped: %v", byID)
	}
	backup, err := os.ReadFile(got.Backup)
	if err != nil || !strings.Contains(string(backup), "wks_made_on_v2") || strings.Contains(string(backup), "wks_made_in_rollback") {
		t.Errorf("backup %s = %q, %v; want the v2 file as it was", got.Backup, backup, err)
	}
	if legacy := readRegistry(t, home, "workspaces.json"); len(legacy) != 4 {
		t.Errorf("the legacy registry changed: %d records", len(legacy))
	}

	// a second run has nothing to do
	if again, err := ReconcileWorkspaces(home, false); err != nil || again.Changed() || again.Wrote {
		t.Errorf("second run = %+v, %v", again, err)
	}
}

// Before any 0.22 start there is no v2 file: 0.22 migrates workspaces.json itself.
func TestReconcileWorkspacesLeavesAHomeWithoutAV2File(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	writeRegistry(t, home, "workspaces.json", ws("wks_a", "2026-12-19T10:00:00.000Z"))
	got, err := ReconcileWorkspaces(home, false)
	if err != nil || got.Changed() || got.Wrote {
		t.Errorf("got %+v, %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(home, "projects", "workspaces.v2.json")); err == nil {
		t.Error("a v2 file was created")
	}
	if got, err := ReconcileWorkspaces(t.TempDir(), false); err != nil || got.Changed() {
		t.Errorf("an empty home: %+v, %v", got, err)
	}
}

// The daemon rewrites its registry: merging under a running daemon would be overwritten, or
// overwrite it.
func TestReconcileWorkspacesRefusesARunningDaemon(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	writeRegistry(t, home, "workspaces.v2.json", ws("wks_a", "2026-12-19T10:00:00.000Z"))
	writeRegistry(t, home, "workspaces.json", ws("wks_b", "2026-12-19T10:00:00.000Z"))
	writeHome(t, home, "paseo.pid", `{"pid": `+itoa(os.Getpid())+`, "listen": "127.0.0.1:6767"}`)
	if _, err := ReconcileWorkspaces(home, false); err == nil || !strings.Contains(err.Error(), "stop") {
		t.Fatalf("err = %v, want a refusal while the daemon runs", err)
	}
	if _, err := ReconcileWorkspaces(home, true); err != nil {
		t.Errorf("a check runs beside the daemon: %v", err)
	}
	gone := exec.Command("true")
	if err := gone.Run(); err != nil {
		t.Skip("no true:", err)
	}
	writeHome(t, home, "paseo.pid", `{"pid": `+itoa(gone.Process.Pid)+`, "listen": "127.0.0.1:6767"}`)
	if got, err := ReconcileWorkspaces(home, false); err != nil || got.Added != 1 {
		t.Errorf("a stale lock: %+v, %v", got, err)
	}
}

// An unreadable registry is left alone: Paseo refuses to start on one rather than lose it.
func TestReconcileWorkspacesRefusesAnUnreadableRegistry(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	writeRegistry(t, home, "workspaces.json", ws("wks_b", "2026-12-19T10:00:00.000Z"))
	if err := os.WriteFile(filepath.Join(home, "projects", "workspaces.v2.json"), []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ReconcileWorkspaces(home, false); err == nil {
		t.Fatal("an unreadable v2 registry was accepted")
	}
	writeRegistry(t, home, "workspaces.v2.json", map[string]any{"projectId": "prj_1"})
	if _, err := ReconcileWorkspaces(home, false); err == nil {
		t.Fatal("a record with no workspaceId was accepted")
	}
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }
