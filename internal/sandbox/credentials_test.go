package sandbox

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// A spawn bound to a broker login waits (up to its limit) for the login's lease file, which the
// host writes within a minute of boot (Paseo resumes agents first), then starts without any
// variable that would override the login: an API key or token would quietly run on another
// account.
func TestPrepareCredentialsWaitsAndScrubs(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "claude", "someone@example.com")
	env := []string{"PATH=/bin", "CLAUDE_SECURESTORAGE_CONFIG_DIR=" + dir, "INTELLIGENCE_CREDENTIALS_DIR=" + dir,
		"INTELLIGENCE_LOGIN=claude:someone@example.com", "ANTHROPIC_API_KEY=x", "CLAUDE_CODE_OAUTH_TOKEN=y", "OPENAI_API_KEY=z", "GOOGLE_API_KEY=w"}
	go func() {
		time.Sleep(150 * time.Millisecond)
		_ = os.MkdirAll(dir, 0o700)
		_ = os.WriteFile(filepath.Join(dir, ".credentials.json"), []byte(`{}`), 0o600)
	}()
	got, err := PrepareCredentials(env, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	for _, kv := range got {
		k, _, _ := strings.Cut(kv, "=")
		if slices.Contains(OverrideEnv, k) {
			t.Fatalf("kept %s", k)
		}
	}
	if !slices.Contains(got, "CLAUDE_SECURESTORAGE_CONFIG_DIR="+dir) || !slices.Contains(got, "PATH=/bin") {
		t.Fatalf("env %v", got)
	}
}

// A login whose lease never arrives fails loudly, naming the login, rather than starting on
// whatever login the host has.
func TestPrepareCredentialsFailsLoudWhenUnleased(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "codex", "someone@example.com")
	_, err := PrepareCredentials([]string{"CODEX_HOME=" + dir, "INTELLIGENCE_CREDENTIALS_DIR=" + dir, "INTELLIGENCE_LOGIN=codex:someone@example.com"}, 200*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "codex:someone@example.com") || !strings.Contains(err.Error(), "not leased") {
		t.Fatalf("err %v", err)
	}
	// no login bound: nothing to wait for, nothing scrubbed
	env := []string{"ANTHROPIC_API_KEY=x"}
	if got, err := PrepareCredentials(env, 0); err != nil || !slices.Equal(got, env) {
		t.Fatalf("unbound: %v %v", got, err)
	}
}

// A sandbox made on a host with a lease directory mounts it, and a sandboxed spawn gets its
// login's pointers; one made without it refuses a spawn bound to a login.
func TestSandboxMountsTheLeaseDir(t *testing.T) {
	t.Parallel()
	creds := t.TempDir()
	login := filepath.Join(creds, "claude", "someone@example.com")
	_ = os.MkdirAll(login, 0o700)
	_ = os.WriteFile(filepath.Join(login, ".credentials.json"), []byte(`{}`), 0o600)
	r := &fakeRunner{runFunc: func(_ context.Context, _ string, args ...string) ([]byte, error) {
		if args[0] == "inspect" {
			return nil, errors.New("not found")
		}
		return []byte("cid\n"), nil
	}}
	m := &Manager{StateDir: t.TempDir(), HomeDir: t.TempDir(), Runner: r, CredentialsDir: creds}
	work := t.TempDir()
	if _, err := m.Create(context.Background(), CreateOpts{SessionID: "11111111-2222-3333-4444-555555555555", WorkDir: work}); err != nil {
		t.Fatal(err)
	}
	run := ""
	for _, c := range r.calls {
		if c.args[0] == "run" {
			run = strings.Join(c.args, " ")
		}
	}
	if !strings.Contains(run, "-v "+creds+":"+creds+":rw") {
		t.Fatalf("docker run %s", run)
	}
	env := []string{"CLAUDE_SECURESTORAGE_CONFIG_DIR=" + login, "INTELLIGENCE_CREDENTIALS_DIR=" + login, "INTELLIGENCE_LOGIN=claude:someone@example.com"}
	var out, errb bytes.Buffer
	if _, err := m.Exec(context.Background(), work, "claude", nil, env, nil, &out, &errb); err != nil {
		t.Fatal(err)
	}
	exec := strings.Join(r.execCalls[len(r.execCalls)-1].args, " ")
	if !strings.Contains(exec, "-e CLAUDE_SECURESTORAGE_CONFIG_DIR="+login) {
		t.Fatalf("docker exec %s", exec)
	}

	bare := &Manager{StateDir: t.TempDir(), HomeDir: t.TempDir(), Runner: r}
	work2 := t.TempDir()
	if _, err := bare.Create(context.Background(), CreateOpts{SessionID: "66666666-2222-3333-4444-555555555555", WorkDir: work2}); err != nil {
		t.Fatal(err)
	}
	if _, err := bare.Exec(context.Background(), work2, "claude", nil, env, nil, &out, &errb); err == nil || !strings.Contains(err.Error(), "lease directory") {
		t.Fatalf("sandbox without the lease directory: %v", err)
	}
}
