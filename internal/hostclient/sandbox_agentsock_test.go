package hostclient

import (
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/devboxsecrets"
	"github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/sandbox"
)

// recordingRunner records docker run and docker exec.
type recordingRunner struct {
	mu    sync.Mutex
	runs  [][]string
	execs [][]string
}

func (f *recordingRunner) Run(_ context.Context, _ string, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case len(args) > 0 && args[0] == "inspect" && len(f.runs) == 0:
		return nil, os.ErrNotExist
	case len(args) > 0 && args[0] == "inspect":
		return []byte("true\n"), nil
	case len(args) > 0 && args[0] == "run":
		f.runs = append(f.runs, append([]string(nil), args...))
		return []byte("cid-1234567890ab\n"), nil
	}
	return nil, nil
}

func (f *recordingRunner) ExecInteractive(_ context.Context, _ io.Reader, _, _ io.Writer, _ string, args ...string) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.execs = append(f.execs, append([]string(nil), args...))
	return 0, nil
}

func envList(m map[string]string) []string {
	var out []string
	for _, k := range slices.Sorted(maps.Keys(m)) {
		out = append(out, k+"="+m[k])
	}
	return out
}

// files is every regular file under root, relative, with its content.
func files(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	_ = filepath.WalkDir(root, func(p string, e fs.DirEntry, err error) error {
		if err != nil || !e.Type().IsRegular() {
			return nil
		}
		b, _ := os.ReadFile(p)
		rel, _ := filepath.Rel(root, p)
		out[rel] = string(b)
		return nil
	})
	return out
}

// With HOST_SANDBOX_AGENT_SOCK on, a Grimm session's sandbox is made before any agent's login is
// picked (sandbox_create names none). Each hire bound to a leased login still runs in it: its
// spawn (`intelligence sandbox exec`, with the env LoginEnv gave it) puts that login, and only
// it, in the session's read-only login mirror, which the container sees at the lease directory's
// path. Other logins and the host key stay out of the container; the host keeps the mirror fresh
// and wipes a login whose lease ends.
func TestSandboxedHireOnALeasedLoginRunsWithOnlyItsOwnLogin(t *testing.T) {
	t.Parallel()
	leases := leasedDir(t)
	home := t.TempDir()
	keyDir := filepath.Join(home, ".config", "intelligence")
	if err := os.MkdirAll(keyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(keyDir, "host.key"), []byte("host-secret-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stateDir, err := os.MkdirTemp("", "sbx")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(stateDir) })
	runner := &recordingRunner{}
	mgr := &sandbox.Manager{StateDir: stateDir, HomeDir: home, Runner: runner, CredentialsDir: leases.Path,
		AgentSock: true, Server: "http://127.0.0.1:1", KeyFile: filepath.Join(keyDir, "host.key")}
	t.Cleanup(mgr.Close)
	workDir := t.TempDir()
	w := &Watcher{Sandbox: mgr, workspaces: map[string]paseo.Workspace{"ws-1": {ID: "ws-1", Directory: workDir}}}

	// the supervisor's sandbox_create: no login
	sid := "11111111-2222-3333-4444-555555555555"
	args, _ := json.Marshal(SandboxCreateArgs{SessionID: sid, WorkspaceID: "ws-1"})
	if _, err := w.Execute(context.Background(), Command{ID: "c1", Kind: SandboxCreateKind, Args: args}); err != nil {
		t.Fatal(err)
	}
	if len(runner.runs) != 1 {
		t.Fatalf("docker runs %v", runner.runs)
	}
	var mirror string
	run := runner.runs[0]
	for i := 0; i+1 < len(run); i++ {
		if run[i] != "-v" {
			continue
		}
		src, rest, _ := strings.Cut(run[i+1], ":")
		if src == leases.Path || isUnder(src, keyDir) || isUnder(keyDir, src) {
			t.Fatalf("mount %q exposes the lease directory or the host key", run[i+1])
		}
		if rest == leases.Path+":ro" {
			mirror = src
		}
	}
	if mirror == "" {
		t.Fatalf("docker run %v: want a read-only login mirror at %s", run, leases.Path)
	}
	if got := files(t, mirror); len(got) != 0 {
		t.Fatalf("mirror before any hire: %v", got)
	}

	// a manager hired on Claude login first@: its spawn runs in the sandbox
	env, err := LoginEnv(&leases, "claude", "first@example.com")
	if err != nil {
		t.Fatal(err)
	}
	env["PASEO_AGENT_ID"] = "mgr"
	code, err := mgr.Exec(context.Background(), workDir, "claude", nil, envList(env), strings.NewReader(""), io.Discard, io.Discard)
	if err != nil || code != 0 || len(runner.execs) != 1 {
		t.Fatalf("spawn on a leased login = %d %v (execs %v)", code, err, runner.execs)
	}
	want := map[string]string{filepath.Join("claude", "first@example.com", ".credentials.json"): `{"claudeAiOauth":{"accessToken":"a1"}}`}
	if got := files(t, mirror); !maps.Equal(got, want) {
		t.Fatalf("mirror = %v, want only the hire's own login", got)
	}
	if !slices.Contains(runner.execs[0], "CLAUDE_SECURESTORAGE_CONFIG_DIR="+filepath.Join(leases.Path, "claude", "first@example.com")) {
		t.Fatalf("docker exec %v", runner.execs[0])
	}

	// a worker on Codex login second@ joins it; neither sees any other login
	env, err = LoginEnv(&leases, "codex", "second@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if code, err := mgr.Exec(context.Background(), workDir, "codex", nil, envList(env), strings.NewReader(""), io.Discard, io.Discard); err != nil || code != 0 {
		t.Fatalf("second hire = %d %v", code, err)
	}
	got := files(t, mirror)
	if len(got) != 2 || got[filepath.Join("codex", "second@example.com", "auth.json")] != `{"tokens":{"access_token":"c2"}}` {
		t.Fatalf("mirror = %v", got)
	}
	for rel := range got {
		if strings.Contains(rel, filepath.Join("claude", "second")) || strings.Contains(rel, filepath.Join("codex", "first")) {
			t.Fatalf("mirror holds a login no hire runs on: %s", rel)
		}
	}

	// the broker refreshes first@'s token and ends second@'s Codex lease: the host follows
	if _, err := leases.Apply([]devboxsecrets.Lease{
		{Provider: "claude", Login: "first@example.com", Slot: 1, File: []byte(`{"claudeAiOauth":{"accessToken":"a1-new"}}`)},
		{Provider: "claude", Login: "second@example.com", Slot: 2, File: []byte(`{"claudeAiOauth":{"accessToken":"a2"}}`)},
	}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := mgr.SyncLoginMirrors(); err != nil {
		t.Fatal(err)
	}
	want = map[string]string{filepath.Join("claude", "first@example.com", ".credentials.json"): `{"claudeAiOauth":{"accessToken":"a1-new"}}`}
	if got := files(t, mirror); !maps.Equal(got, want) {
		t.Fatalf("mirror after refresh = %v, want %v", got, want)
	}

	// every lease ends: the files go, the mirror directory the container mounts stays
	if _, err := leases.Apply(nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := mgr.SyncLoginMirrors(); err != nil {
		t.Fatal(err)
	}
	if got := files(t, mirror); len(got) != 0 {
		t.Fatalf("mirror after the leases ended = %v", got)
	}
	if st, err := os.Stat(mirror); err != nil || !st.IsDir() {
		t.Fatalf("mirror directory gone: %v", err)
	}

	// a spawn on a login this host no longer leases is refused, never run on another
	env = map[string]string{"INTELLIGENCE_LOGIN": "claude:first@example.com", "INTELLIGENCE_CREDENTIALS_DIR": filepath.Join(leases.Path, "claude", "first@example.com")}
	if code, err := mgr.Exec(context.Background(), workDir, "claude", nil, envList(env), strings.NewReader(""), io.Discard, io.Discard); err == nil || code == 0 {
		t.Fatalf("spawn on an ended lease = %d %v", code, err)
	}

	// removing the sandbox wipes its mirror
	rargs, _ := json.Marshal(SandboxRemoveArgs{SessionID: sid})
	if _, err := w.Execute(context.Background(), Command{ID: "c2", Kind: SandboxRemoveKind, Args: rargs}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(mirror); !os.IsNotExist(err) {
		t.Fatalf("mirror after remove: %v", err)
	}
}

func isUnder(base, p string) bool {
	return p == base || strings.HasPrefix(p, base+string(filepath.Separator))
}
