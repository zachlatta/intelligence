package webtest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// BrowserEnv, set, makes the tests that skip without uv, Playwright or Chromium fail instead.
const BrowserEnv = "BOT_CHAT_MCP_APP_BROWSER"

// UseBrowserHelp makes Python load testdata/sitecustomize.py for both direct uv
// commands and PlaywrightRunner. Call it once in TestMain, before tests run.
func UseBrowserHelp(dir string) {
	path, err := filepath.Abs(dir)
	if err != nil {
		panic(err)
	}
	if old := os.Getenv("PYTHONPATH"); old != "" {
		path += string(os.PathListSeparator) + old
	}
	if err := os.Setenv("PYTHONPATH", path); err != nil {
		panic(err)
	}
}

// BrowserRequired is whether val, BrowserEnv's value, turns it on.
func BrowserRequired(val string) bool {
	switch strings.ToLower(strings.TrimSpace(val)) {
	case "", "0", "false", "no", "off":
		return false
	default:
		return true
	}
}

// PlaywrightRunner runs a Python browser driver under uv, offline.
type PlaywrightRunner struct {
	UVBin   string   // the uv to run ("uv" when empty)
	Env     []string // its environment (this process's when nil)
	Require bool     // fail, rather than skip, where a part is missing
}

func (r PlaywrightRunner) bin() (string, error) {
	uvBin := r.UVBin
	if uvBin == "" {
		uvBin = "uv"
	}
	return exec.LookPath(uvBin)
}

func (r PlaywrightRunner) cmdEnv() []string {
	if r.Env != nil {
		return r.Env
	}
	return os.Environ()
}

// defaultPlaywrightCheck caches the default runner's offline probe once per test binary
// so parallel browser tests do not each cold-spawn `uv run ... python -c "import playwright"`.
var (
	defaultPlaywrightCheckOnce sync.Once
	defaultPlaywrightCheckRes  struct {
		uvMissing bool
		probeOut  string
		probeErr  error
	}
)

// Check verifies uv and an offline-cached Playwright package are available without
// downloading anything from PyPI or fetching Python.
func (r PlaywrightRunner) Check(ctx context.Context) (skipped bool, reason string, err error) {
	if r.UVBin == "" && r.Env == nil {
		if testing.Short() {
			return true, "skipping browser test in -short mode", nil
		}
		defaultPlaywrightCheckOnce.Do(func() {
			uvPath, lookErr := r.bin()
			if lookErr != nil {
				defaultPlaywrightCheckRes.uvMissing = true
				defaultPlaywrightCheckRes.probeErr = lookErr
				return
			}
			probe := exec.CommandContext(context.Background(), uvPath, "run", "--offline", "--no-python-downloads", "--with", "playwright", "python", "-c", "import playwright")
			probe.Env = os.Environ()
			out, runErr := probe.CombinedOutput()
			defaultPlaywrightCheckRes.probeOut = strings.TrimSpace(string(out))
			defaultPlaywrightCheckRes.probeErr = runErr
		})
		if defaultPlaywrightCheckRes.uvMissing {
			if r.Require {
				return false, "", fmt.Errorf("uv not available (%s set): %w", BrowserEnv, defaultPlaywrightCheckRes.probeErr)
			}
			return true, "uv not available", nil
		}
		if defaultPlaywrightCheckRes.probeErr != nil {
			msg := defaultPlaywrightCheckRes.probeOut
			if r.Require {
				return false, msg, fmt.Errorf("playwright not cached offline for uv (%s set; provision with 'uv run --with playwright playwright install chromium'): %w\n%s",
					BrowserEnv, defaultPlaywrightCheckRes.probeErr, msg)
			}
			return true, fmt.Sprintf("playwright not cached offline for uv: %s", msg), nil
		}
		return false, "", nil
	}
	uvPath, err := r.bin()
	if err != nil {
		if r.Require {
			return false, "", fmt.Errorf("uv not available (%s set): %w", BrowserEnv, err)
		}
		return true, "uv not available", nil
	}
	probe := exec.CommandContext(ctx, uvPath, "run", "--offline", "--no-python-downloads", "--with", "playwright", "python", "-c", "import playwright")
	probe.Env = r.cmdEnv()
	out, err := probe.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if r.Require {
			return false, msg, fmt.Errorf("playwright not cached offline for uv (%s set; provision with 'uv run --with playwright playwright install chromium'): %w\n%s",
				BrowserEnv, err, msg)
		}
		return true, fmt.Sprintf("playwright not cached offline for uv: %s", msg), nil
	}
	return false, "", nil
}

// RunDriver runs script under uv offline with Playwright. Exit 77 skips unless Require is set;
// any other non-zero exit always fails so broken approvals or drivers are never hidden.
func (r PlaywrightRunner) RunDriver(ctx context.Context, script string, args ...string) (skipped bool, output string, err error) {
	if r.UVBin == "" && r.Env == nil && testing.Short() {
		return true, "skipping browser test in -short mode", nil
	}
	uvPath, err := r.bin()
	if err != nil {
		if r.Require {
			return false, "", fmt.Errorf("uv not available (%s set): %w", BrowserEnv, err)
		}
		return true, "uv not available", nil
	}
	cmdArgs := append([]string{"run", "--offline", "--no-python-downloads", "--with", "playwright", "python", script}, args...)
	cmd := exec.CommandContext(ctx, uvPath, cmdArgs...)
	cmd.Env = r.cmdEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 77 {
			msg := strings.TrimSpace(string(out))
			if r.Require {
				return false, string(out), fmt.Errorf("playwright/chromium unavailable (%s set; provision with 'uv run --with playwright playwright install chromium'): %s",
					BrowserEnv, msg)
			}
			return true, fmt.Sprintf("playwright/chromium unavailable: %s", msg), nil
		}
		return false, string(out), fmt.Errorf("bot chat MCP app browser test failed: %w\n%s", err, out)
	}
	return false, string(out), nil
}

// Run is RunDriver after Check.
func (r PlaywrightRunner) Run(ctx context.Context, script string, args ...string) (skipped bool, output string, err error) {
	if skipped, reason, err := r.Check(ctx); err != nil || skipped {
		return skipped, reason, err
	}
	return r.RunDriver(ctx, script, args...)
}
