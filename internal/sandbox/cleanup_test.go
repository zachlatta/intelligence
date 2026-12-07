package sandbox

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

type call struct {
	name string
	args []string
}

// Cleanup removes every container labelled as a sandbox and the sandboxes' state directory, and
// leaves other containers alone.
func TestCleanupRemovesSandboxContainersAndState(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	state := filepath.Join(home, ".intelligence", "sandboxes", "11111111-2222-3333-4444-555555555555")
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "meta.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var calls []call
	run := func(_ context.Context, name string, args ...string) ([]byte, error) {
		calls = append(calls, call{name, args})
		if args[0] == "ps" {
			return []byte("aaa111\nbbb222\n"), nil
		}
		return nil, nil
	}
	n, err := Cleanup(context.Background(), run, home)
	if err != nil || n != 2 {
		t.Fatalf("Cleanup = %d, %v", n, err)
	}
	want := []call{
		{"docker", []string{"ps", "-aq", "--filter", "label=" + LabelSandbox}},
		{"docker", []string{"rm", "-f", "aaa111", "bbb222"}},
	}
	if !slices.EqualFunc(calls, want, func(a, b call) bool { return a.name == b.name && slices.Equal(a.args, b.args) }) {
		t.Fatalf("calls = %v, want %v", calls, want)
	}
	if _, err := os.Lstat(filepath.Join(home, ".intelligence", "sandboxes")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("state directory kept: %v", err)
	}
}

// With nothing to remove, Cleanup removes nothing; without Docker it is a no-op.
func TestCleanupWithNothingOrNoDocker(t *testing.T) {
	t.Parallel()
	var calls int
	empty := func(_ context.Context, _ string, args ...string) ([]byte, error) {
		calls++
		return nil, nil
	}
	if n, err := Cleanup(context.Background(), empty, t.TempDir()); err != nil || n != 0 || calls != 1 {
		t.Fatalf("nothing: %d, %v, %d calls", n, err, calls)
	}
	missing := func(context.Context, string, ...string) ([]byte, error) {
		return nil, &os.PathError{Op: "exec", Path: "docker", Err: os.ErrNotExist}
	}
	if n, err := Cleanup(context.Background(), missing, t.TempDir()); err != nil || n != 0 {
		t.Fatalf("no docker: %d, %v", n, err)
	}
	failing := func(_ context.Context, _ string, args ...string) ([]byte, error) {
		if args[0] == "ps" {
			return []byte("ccc333\n"), nil
		}
		return []byte("daemon is down"), errors.New("exit status 1")
	}
	if _, err := Cleanup(context.Background(), failing, t.TempDir()); err == nil || !strings.Contains(err.Error(), "daemon is down") {
		t.Fatalf("a failed rm: %v", err)
	}
}
