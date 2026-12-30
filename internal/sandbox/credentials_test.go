package sandbox

import (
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
	if err == nil || !strings.Contains(err.Error(), "codex:someone@example.com") || !strings.Contains(err.Error(), "not leased") || !strings.Contains(err.Error(), "Plans") {
		t.Fatalf("err %v", err)
	}
	// no login bound: nothing to wait for, nothing scrubbed
	env := []string{"ANTHROPIC_API_KEY=x"}
	if got, err := PrepareCredentials(env, 0); err != nil || !slices.Equal(got, env) {
		t.Fatalf("unbound: %v %v", got, err)
	}
}
