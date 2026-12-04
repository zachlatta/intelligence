package subbroker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/devboxsecrets"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// CLIUsage is `intelligence broker`'s help.
const CLIUsage = `usage: intelligence broker <enroll|wipe> ...

  enroll <claude|codex|antigravity> --login <email> [--from-file <path>]
      Give Intelligence's subscription broker its own login of the provider, for devboxes to
      lease. Run it on an enrolled host (it reaches the server with the host's key), never on a
      devbox. It signs in inside a throwaway directory, so no login a host's tools use is
      touched, sends the credential file it produced to the server, which seals it, and wipes
      the directory. From then on only the broker refreshes that login. Enroll each login apart
      from every host's own sign-in: a grant two holders refresh dies.
        claude       claude auth login --claudeai --email <email>, in a throwaway CLAUDE_CONFIG_DIR
        codex        codex login, in a throwaway CODEX_HOME
        antigravity  agy, with a throwaway HOME: sign in with Google, then quit agy
      --from-file sends a credential file made some other way (never the live file of a host).
      Enrolling a login again replaces its grant; devboxes get it on their next lease sync.

  wipe [--dir /run/devbox-secrets]
      On a devbox at teardown: zero and unlink every leased credential file.
`

// Runner runs a sign-in command with env and the terminal attached.
type Runner func(ctx context.Context, env []string, name string, args ...string) error

// CLI is `intelligence broker`. run is nil for the real commands.
func CLI(ctx context.Context, args []string, getenv func(string) string, stdin io.Reader, stdout, stderr io.Writer, client *http.Client, run Runner) int {
	usage := func(err error) int {
		fmt.Fprintf(stderr, "%v\n\n%s", err, CLIUsage)
		return 2
	}
	if len(args) == 0 {
		return usage(errors.New("want enroll or wipe"))
	}
	if run == nil {
		run = func(ctx context.Context, env []string, name string, args ...string) error {
			cmd := exec.CommandContext(ctx, name, args...)
			cmd.Env, cmd.Stdin, cmd.Stdout, cmd.Stderr = env, stdin, stdout, stderr
			return cmd.Run()
		}
	}
	switch args[0] {
	case "wipe":
		fs := flag.NewFlagSet("broker wipe", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		dir := fs.String("dir", devboxsecrets.DefaultDir, "")
		if err := fs.Parse(args[1:]); err != nil {
			return usage(err)
		}
		if err := (devboxsecrets.Dir{Path: *dir}).Wipe(); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		fmt.Fprintf(stderr, "wiped %s\n", *dir)
		return 0
	case "enroll":
	default:
		return usage(fmt.Errorf("unknown command %q", args[0]))
	}
	if len(args) < 2 || strings.HasPrefix(args[1], "-") {
		return usage(errors.New("enroll needs a provider: claude, codex or antigravity"))
	}
	provider := args[1]
	if provider != Claude && provider != Codex && provider != Antigravity {
		return usage(fmt.Errorf("the broker holds no %q logins: want claude, codex or antigravity", provider))
	}
	fs := flag.NewFlagSet("broker enroll", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	login := fs.String("login", "", "")
	fromFile := fs.String("from-file", "", "")
	if err := fs.Parse(args[2:]); err != nil {
		return usage(err)
	}
	if *login = NormalizeLogin(*login); *login == "" || !strings.Contains(*login, "@") {
		return usage(errors.New("--login <email> is required"))
	}
	server, key, err := workflow.HostConfig(getenv)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	var file []byte
	if *fromFile != "" {
		file, err = readEnrollFile(getenv, *fromFile)
	} else {
		file, err = signIn(ctx, getenv, run, stderr, provider, *login)
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer clear(file)
	c, err := ParseFile(provider, file)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if c.Email != "" && c.Email != *login {
		fmt.Fprintf(stderr, "that sign-in is %s, not %s: not enrolling it\n", c.Email, *login)
		return 1
	}
	l, err := postEnroll(ctx, workflow.HostClient(getenv, client), server, key, provider, *login, file)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	fmt.Fprintf(stdout, "enrolled %s %s: %s; access token ends %s, next refresh %s", l.Provider, l.Login, l.Status,
		l.AccessExpiresAt.UTC().Format(time.RFC3339), l.NextRefreshAt.UTC().Format(time.RFC3339))
	if !l.LoginExpiresAt.IsZero() {
		fmt.Fprintf(stdout, "; sign-in ends %s (renew before then)", l.LoginExpiresAt.UTC().Format(time.RFC3339))
	}
	fmt.Fprintln(stdout)
	return 0
}

// liveFiles are where a host's own tools keep their logins. Enrolling one would make the broker
// refresh a grant the host refreshes too.
func liveFiles(getenv func(string) string) []string {
	home := getenv("HOME")
	out := []string{
		filepath.Join(home, ".claude", ".credentials.json"),
		filepath.Join(home, ".codex", "auth.json"),
		filepath.Join(home, ".gemini", "antigravity-cli", "antigravity-oauth-token"),
	}
	if d := getenv("CLAUDE_CONFIG_DIR"); d != "" {
		out = append(out, filepath.Join(d, ".credentials.json"))
	}
	if d := getenv("CODEX_HOME"); d != "" {
		out = append(out, filepath.Join(d, "auth.json"))
	}
	return out
}

func readEnrollFile(getenv func(string) string, path string) ([]byte, error) {
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, err
	}
	for _, live := range liveFiles(getenv) {
		if r, err := filepath.EvalSymlinks(live); err == nil && r == real {
			return nil, fmt.Errorf("%s is this host's live login: sign in again for the broker (drop --from-file) rather than share it", path)
		}
	}
	if strings.HasPrefix(real, devboxsecrets.DefaultDir+string(filepath.Separator)) {
		return nil, fmt.Errorf("%s is a devbox's lease, which holds no refresh token", path)
	}
	return os.ReadFile(real)
}

// signIn runs the provider's own sign-in in a throwaway directory (in RAM where the host has
// XDG_RUNTIME_DIR) and returns the credential file it wrote. The directory is wiped either way.
func signIn(ctx context.Context, getenv func(string) string, run Runner, stderr io.Writer, provider, login string) ([]byte, error) {
	dir, err := os.MkdirTemp(getenv("XDG_RUNTIME_DIR"), "intelligence-broker-enroll-")
	if err != nil {
		return nil, err
	}
	defer wipeTree(dir)
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, err
	}
	env := os.Environ()
	set := func(k, v string) {
		out := env[:0:0]
		for _, kv := range env {
			if !strings.HasPrefix(kv, k+"=") {
				out = append(out, kv)
			}
		}
		env = append(out, k+"="+v)
	}
	set("HOME", getenv("HOME"))
	var name, file string
	var args []string
	switch provider {
	case Claude:
		cfg := filepath.Join(dir, "claude")
		set("CLAUDE_CONFIG_DIR", cfg)
		name, args, file = "claude", []string{"auth", "login", "--claudeai", "--email", login}, filepath.Join(cfg, ".credentials.json")
	case Codex:
		home := filepath.Join(dir, "codex")
		set("CODEX_HOME", home)
		name, args, file = "codex", []string{"login", "-c", `cli_auth_credentials_store="file"`}, filepath.Join(home, "auth.json")
	case Antigravity:
		home := filepath.Join(dir, "home")
		set("HOME", home)
		name, file = "agy", filepath.Join(home, ".gemini", "antigravity-cli", "antigravity-oauth-token")
		fmt.Fprintf(stderr, "Sign in to Antigravity with Google as %s, then quit agy.\n", login)
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return nil, err
	}
	if err := run(ctx, env, name, args...); err != nil {
		return nil, fmt.Errorf("%s sign-in: %w", name, err)
	}
	b, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%s left no credential file in its throwaway directory (on macOS it keeps logins in the Keychain): enroll from a Linux host, or use --from-file", name)
	}
	return b, err
}

// wipeTree zeroes every file under dir, then removes it.
func wipeTree(dir string) {
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			if st, err := os.Lstat(p); err == nil && st.Size() > 0 {
				if f, err := os.OpenFile(p, os.O_WRONLY, 0); err == nil {
					_, _ = f.WriteAt(make([]byte, st.Size()), 0)
					_ = f.Sync()
					_ = f.Close()
				}
			}
		}
		return nil
	})
	_ = os.RemoveAll(dir)
}

func postEnroll(ctx context.Context, client *http.Client, server, key, provider, login string, file []byte) (Login, error) {
	if client == nil {
		client = noRedirects
	}
	body, err := json.Marshal(map[string]string{"provider": provider, "login": login, "file": string(file)})
	if err != nil {
		return Login{}, err
	}
	defer clear(body)
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(server, "/")+"/api/broker/logins", bytes.NewReader(body))
	if err != nil {
		return Login{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	res, err := client.Do(req)
	if err != nil {
		return Login{}, err
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode != http.StatusCreated {
		var m struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(raw, &m)
		if m.Message == "" {
			m.Message = strings.TrimSpace(string(raw))
		}
		return Login{}, fmt.Errorf("the server refused the enrollment (%s): %s", res.Status, m.Message)
	}
	var l Login
	if err := json.Unmarshal(raw, &l); err != nil {
		return Login{}, fmt.Errorf("unreadable answer: %w", err)
	}
	return l, nil
}
