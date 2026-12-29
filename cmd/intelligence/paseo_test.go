package main

import (
	"bytes"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// `intelligence paseo reconcile-workspaces` merges what a rollback wrote to workspaces.json into
// Paseo 0.22's workspaces.v2.json. --check only reports, and exits 1 when they differ, so an
// updater can ask before it returns a host to 0.22.
func TestPaseoReconcileWorkspacesCommand(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, ".paseo", "projects")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("workspaces.v2.json", `[{"workspaceId":"wks_a","updatedAt":"2026-12-19T10:00:00Z"}]`)
	write("workspaces.json", `[{"workspaceId":"wks_a","updatedAt":"2026-12-19T10:00:00Z"},{"workspaceId":"wks_b","updatedAt":"2026-12-19T19:00:00Z"}]`)
	getenv := func(k string) string {
		if k == "HOME" {
			return home
		}
		return ""
	}
	run := func(args ...string) (int, string) {
		var out bytes.Buffer
		code := runPaseo(t.Context(), args, getenv, &out, &out, http.DefaultClient)
		return code, out.String()
	}

	if code, out := run("reconcile-workspaces", "--check"); code != 1 || !strings.Contains(out, "1 to add") {
		t.Errorf("check = %d %q, want 1 and the count", code, out)
	}
	if code, out := run("reconcile-workspaces"); code != 0 || !strings.Contains(out, "added 1") || !strings.Contains(out, "before-reconcile") {
		t.Errorf("apply = %d %q", code, out)
	}
	if code, out := run("reconcile-workspaces", "--check", "--home", filepath.Join(home, ".paseo")); code != 0 || !strings.Contains(out, "nothing to do") {
		t.Errorf("check after = %d %q", code, out)
	}
	if code, _ := run("bogus"); code != 2 {
		t.Errorf("an unknown subcommand = %d, want 2", code)
	}
	write("workspaces.v2.json", `{`)
	if code, out := run("reconcile-workspaces"); code != 1 || out == "" {
		t.Errorf("an unreadable registry = %d %q", code, out)
	}

	// A home that Paseo 0.23 has moved into paseo.db: no "nothing to do", and exit 1.
	write("workspaces.v2.json", `[]`)
	write("workspaces.v2.json.sqlite-migrated", `{"migratedToSqlite":true}`)
	for _, args := range [][]string{{"reconcile-workspaces"}, {"reconcile-workspaces", "--check"}} {
		if code, out := run(args...); code != 1 || !strings.Contains(out, "paseo.db") || strings.Contains(out, "nothing to do") {
			t.Errorf("%q on a moved home = %d %q, want a refusal", args, code, out)
		}
	}
	if code, out := run("proven-version", "--bogus"); code != 2 || !strings.Contains(out, "proven-version") {
		t.Errorf("proven-version --bogus = %d %q, want its usage", code, out)
	}
}
