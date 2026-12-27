package hostclient

import (
	"cmp"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// The tools of a routine's gate (README, Bots: Routines).

// gateShell runs a gate, on Linux and macOS alike, whatever the service's PATH.
const gateShell = "/bin/sh"

// systemDirs end every gate's PATH: its own commands (cat, grep) are there.
var systemDirs = []string{"/usr/local/bin", "/usr/bin", "/bin", "/usr/sbin", "/sbin"}

// gatePath is the PATH of a gate. A turn's agent has the Paseo daemon's, with ~/.local/bin first, and this service may
// have been started with a bare one. So a gate's is the service's own after ~/.local/bin and the directory of the
// running binary, and before the system's directories, which it may lack. No login shell is asked: what its profile sets may be secret.
func gatePath() string {
	var dirs []string
	add := func(dir string) {
		if filepath.IsAbs(dir) && !slices.Contains(dirs, dir) {
			dirs = append(dirs, dir)
		}
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		add(filepath.Join(home, ".local", "bin"))
	}
	if exe, err := os.Executable(); err == nil {
		add(filepath.Dir(exe))
	}
	for _, dir := range append(filepath.SplitList(os.Getenv("PATH")), systemDirs...) {
		add(dir)
	}
	return strings.Join(dirs, string(os.PathListSeparator))
}

// errNoIntelligence is why a host runs no gate. It names no PATH: nothing of the service's environment is reported.
var errNoIntelligence = errors.New("the gate did not run: `intelligence` was not found on this computer, in ~/.local/bin, beside the host client, on its service's PATH or in the system's directories. Install it there")

// checkGateTools refuses a gate whose PATH has no `intelligence`.
func checkGateTools(path string) error {
	for _, dir := range filepath.SplitList(path) {
		if _, err := exec.LookPath(filepath.Join(dir, "intelligence")); err == nil {
			return nil
		}
	}
	return errNoIntelligence
}

// missedRe is a line in which a shell, or env, says that it did not find a command to run. A false alarm is worse than a miss: a
// line that a program may print as well ("page: 404: x: not found") counts only when it starts with a shell's name or a script's like gate.sh.
// After any other name it needs a shell's own words. A probe (command -v, type, hash, which) never counts.
var missedRe = func() *regexp.Regexp {
	const (
		sh      = `(?:ba|da|a|z|k|mk)?sh`
		shell   = `(?:[^\s:]*/)?` + sh
		script  = `[^\s:]+\.` + sh
		name    = `[^\s:]+`
		command = `([^\s:]+)`
	)
	return regexp.MustCompile(`(?m)^(?:` + strings.Join([]string{
		// dash "sh: 4: x: not found", BusyBox "sh: x: not found" and "gate.sh: line 4: x: not found", bash "sh: x: command not found"
		`(?:` + shell + `|(?:` + shell + `|` + script + `):(?: line)? \d+): ` + command + `: (?:command )?not found`,
		// bash "gate: line 4: x: command not found"
		name + `: line \d+: ` + command + `: command not found`,
		// dash "gate: 4: exec: x: not found", bash "gate: line 4: exec: x: not found", BusyBox "gate: exec: line 4: x: not found"
		name + `: (?:(?:line )?\d+: exec|exec: line \d+): ` + command + `: not found`,
		// zsh "gate:4: command not found: x", and with no number "zsh: command not found: x"
		`(?:` + shell + `|` + name + `:\d+): command not found: ` + command,
		// "env: 'x': No such file or directory", BusyBox "env: can't execute 'x': ..."
		`(?:[^\s:]*/)?env: (?:can't execute )?['‘]?([^\s:'‘’]+)['’]?: No such file or directory`,
	}, `|`) + `)\s*$`)
}()

// missedCommand is the first command that stderr says a shell did not find, or "".
func missedCommand(stderr string) string {
	m := missedRe.FindStringSubmatch(stderr)
	if m == nil {
		return ""
	}
	return cmp.Or(m[1:]...)
}
