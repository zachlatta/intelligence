package sandbox

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/devboxsecrets"
)

// OverrideEnv are variables that make a provider CLI use another credential than its login's
// files: an API key, or a token of its own. A spawn bound to a broker login runs without them, so
// it can never quietly run on another account.
var OverrideEnv = []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN_FILE_DESCRIPTOR",
	"CLAUDE_CODE_OAUTH_REFRESH_TOKEN", "OPENAI_API_KEY", "CODEX_API_KEY", "CODEX_ACCESS_TOKEN", "GEMINI_API_KEY", "GOOGLE_API_KEY"}

// LeaseWait is how long a spawn bound to a broker login waits for its lease file: after a reboot
// Paseo resumes agents (resumeOnStartup) before the host's first lease sync writes the RAM
// directory.
const LeaseWait = 30 * time.Second

// credentialFiles are the files a login's directory may hold, one per provider.
var credentialFiles = []string{".credentials.json", "auth.json", "antigravity-oauth-token"}

func envValue(env []string, key string) string {
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && k == key {
			return v
		}
	}
	return ""
}

// PrepareCredentials readies env for a provider CLI. With no broker login bound
// (INTELLIGENCE_CREDENTIALS_DIR unset) it is env unchanged. Bound, it waits up to wait for the
// login's lease file in that directory and fails, naming the login, if it never comes; then it
// drops every OverrideEnv variable.
func PrepareCredentials(env []string, wait time.Duration) ([]string, error) {
	dir := envValue(env, "INTELLIGENCE_CREDENTIALS_DIR")
	if dir == "" {
		return env, nil
	}
	login := envValue(env, "INTELLIGENCE_LOGIN")
	if !filepath.IsAbs(dir) {
		return nil, fmt.Errorf("login %s: credential directory %q is not absolute", login, dir)
	}
	deadline := time.Now().Add(wait)
	for {
		if hasCredentialFile(dir) {
			break
		}
		if !time.Now().Before(deadline) {
			return nil, fmt.Errorf("login %s is not leased to this host: no credential file in %s after %s (is `intelligence host` syncing broker leases, and is the login enabled for this host on the Credentials page?)",
				login, dir, wait)
		}
		time.Sleep(min(250*time.Millisecond, time.Until(deadline)+time.Millisecond))
	}
	out := make([]string, 0, len(env))
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		if slices.Contains(OverrideEnv, k) {
			continue
		}
		out = append(out, kv)
	}
	return out, nil
}

func hasCredentialFile(dir string) bool {
	for _, f := range credentialFiles {
		if st, err := os.Stat(filepath.Join(dir, f)); err == nil && st.Mode().IsRegular() && st.Size() > 0 {
			return true
		}
	}
	return false
}

// checkCredentialsMounted refuses to run a spawn bound to a broker login in a sandbox that does
// not mount the host's lease directory: inside it the login's files would not exist.
func checkCredentialsMounted(meta Meta, env []string) error {
	dir := envValue(env, "INTELLIGENCE_CREDENTIALS_DIR")
	if dir == "" {
		return nil
	}
	if meta.CredentialsDir == "" || !isSubpath(meta.CredentialsDir, dir) {
		return errors.New("sandbox " + meta.ContainerName + " was made without this host's broker lease directory, so login " +
			envValue(env, "INTELLIGENCE_LOGIN") + " cannot reach its credentials in it: remove the sandbox and make it again")
	}
	return nil
}

// mirrorLogin, in a sandbox with a login mirror (HOST_SANDBOX_AGENT_SOCK), copies the login a
// spawn is bound to, and only it, into the mirror the container sees at the lease directory's
// path. The spawn is the agent's own (Paseo runs `intelligence sandbox exec` on the host with the
// env its hire got), so every agent finds its own login and no other.
func mirrorLogin(meta Meta, env []string) error {
	dir := envValue(env, "INTELLIGENCE_CREDENTIALS_DIR")
	if dir == "" || meta.LoginMirror == "" || meta.CredentialsDir == "" {
		return nil
	}
	rel, err := filepath.Rel(meta.CredentialsDir, filepath.Clean(dir))
	if err != nil || !isSubpath(meta.CredentialsDir, dir) {
		return nil // checkCredentialsMounted refuses it
	}
	parts := strings.Split(rel, string(filepath.Separator))
	if len(parts) < 2 {
		return fmt.Errorf("login %s: %s is not a login's directory", envValue(env, "INTELLIGENCE_LOGIN"), dir)
	}
	if err := (devboxsecrets.Dir{Path: meta.CredentialsDir}).MirrorLogin(meta.LoginMirror, parts[0]+"/"+parts[1]); err != nil {
		return fmt.Errorf("login %s cannot reach sandbox %s: %w", envValue(env, "INTELLIGENCE_LOGIN"), meta.ContainerName, err)
	}
	return nil
}
