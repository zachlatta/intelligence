package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/runner"
)

// shellCommand runs `intelligence shell args` with open in place of the host's containers.
func shellCommand(t *testing.T, env map[string]string, open shellHost, args ...string) (int, string, string) {
	t.Helper()
	files := map[string]*os.File{}
	for _, name := range []string{"in", "out", "err"} {
		f, err := os.Create(filepath.Join(t.TempDir(), name))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = f.Close() }()
		files[name] = f
	}
	code := runShell(t.Context(), args, func(k string) string { return env[k] }, files["in"], files["out"], files["err"], open)
	read := func(f *os.File) string {
		b, err := os.ReadFile(f.Name())
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	return code, read(files["out"]), read(files["err"])
}

func TestShellCommand(t *testing.T) {
	var got runner.ShellSpec
	open := func(code int, err error) shellHost {
		return func(_ context.Context, s runner.ShellSpec) (int, error) { got = s; return code, err }
	}
	env := map[string]string{"TERM": "xterm", "COLORTERM": "truecolor"}
	if code, out, errs := shellCommand(t, env, open(3, nil), "--repo", "acme/app", "--secret", "acme/KEY", "--secret=acme/OTHER"); code != 3 || out != "" || errs != "" {
		t.Errorf("shell = %d %q %q", code, out, errs)
	}
	if !slices.Equal(got.Secrets, []string{"acme/KEY", "acme/OTHER"}) || got.Repo != "acme/app" || got.TTY || len(got.Env) != 0 || got.Stdin == nil {
		t.Errorf("spec %+v", got) // files are no terminal
	}
	if code, _, _ := shellCommand(t, env, open(0, nil)); code != 0 || got.Repo != "" {
		t.Errorf("without --repo: %d %+v", code, got)
	}
	if code, _, errs := shellCommand(t, env, open(-1, errors.New("no room"))); code != 1 || !strings.Contains(errs, "no room") {
		t.Errorf("a shell that did not open = %d %q", code, errs)
	}
	if code, _, errs := shellCommand(t, env, open(4, errors.New("cleaning up: busy"))); code != 4 || !strings.Contains(errs, "busy") {
		t.Errorf("one that left something = %d %q", code, errs)
	}
	if code, out, _ := shellCommand(t, env, nil, "-h"); code != 0 || !strings.HasPrefix(out, "usage: intelligence shell") {
		t.Errorf("-h = %d %q", code, out)
	}
	for _, args := range [][]string{{"acme/app"}, {"--repo"}, {"--repo="}, {"--secret"}, {"--secret="}, {"--branch", "x"}} {
		if code, _, errs := shellCommand(t, env, open(0, nil), args...); code != 2 || !strings.Contains(errs, "usage:") {
			t.Errorf("%q = %d %q", args, code, errs)
		}
	}
	if code, _, errs := shellCommand(t, map[string]string{runner.EnvAgentSock: "/x"}, nil); code != 1 || !strings.Contains(errs, "already a V2 container") {
		t.Errorf("in a container = %d %q", code, errs)
	}
	if code, _, errs := shellCommand(t, map[string]string{"HOME": t.TempDir()}, nil); code != 1 || !strings.Contains(errs, "HOST_SERVER") {
		t.Errorf("on a host with no runner = %d %q", code, errs)
	}
}

// A signal ends the shell, waits for its cleanup and gives the status shells give, whichever it is.
func TestShellCommandSignals(t *testing.T) {
	for sig, want := range map[syscall.Signal]int{syscall.SIGHUP: 129, syscall.SIGINT: 130, syscall.SIGTERM: 143} {
		cleaned := false
		code, _, errs := shellCommand(t, nil, func(ctx context.Context, _ runner.ShellSpec) (int, error) {
			if err := syscall.Kill(os.Getpid(), sig); err != nil {
				t.Fatal(err)
			}
			<-ctx.Done()
			_ = syscall.Kill(os.Getpid(), sig) // a second one does not cut the cleanup short
			time.Sleep(50 * time.Millisecond)
			cleaned = true
			return -1, ctx.Err()
		})
		if code != want || !cleaned || errs != "" {
			t.Errorf("%v = %d (cleaned %v) %q, want %d", sig, code, cleaned, errs, want)
		}
	}
}

// The runner's settings are read from the host client's files, which a terminal does not have in its
// environment; what is set there wins.
func TestShellReadsTheRunnersSettings(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, ".config", "intelligence")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("host.env", "HOST_SERVER=https://intelligence.example.com\nHOST_RUNNER_GIT_NAME=\"From Host\"\nHOST_RUNNER=off\n")
	write("runner.env", "# comment\nHOST_RUNNER=on\nHOST_RUNNER_NFT=sudo -n nft\n#HOST_RUNNER_TOOLS_DIR=/x\nHOST_RUNNER_GATEWAY_URL=https://gw.example.com:8443\nHOST_RUNNER_GATEWAY_ADDRS=203.0.113.9\n")
	env := map[string]string{"HOME": home, "HOST_RUNNER_GIT_EMAIL": "me@example.com"}
	getenv := func(k string) string { return env[k] }
	r, err := hostRunnerConfig(withRunnerEnv(getenv, home), func() (string, error) { return "/bin/intelligence", nil })
	if err != nil || r == nil {
		t.Fatalf("%+v %v", r, err)
	}
	if r.GitName != "From Host" || r.GitEmail != "me@example.com" || !slices.Equal(r.NFT, []string{"sudo", "-n", "nft"}) || r.ToolsDir != "" || r.GatewayURL != "https://gw.example.com:8443" {
		t.Errorf("runner %+v", r)
	}
	if _, err := shellManager(getenv); err == nil || !strings.Contains(err.Error(), "key") {
		t.Errorf("without a host key: %v", err)
	}
	write("host.key", "hk_example")
	if _, err := shellManager(getenv); err != nil {
		t.Error(err)
	}
}
