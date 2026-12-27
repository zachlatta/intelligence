package hostclient

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestMain gives the package's gates an `intelligence` to find, as every host has one: a gate does not run without.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "gate-tools-")
	if err == nil {
		err = os.WriteFile(filepath.Join(dir, "intelligence"), []byte("#!/bin/sh\n"), 0o755)
	}
	if err == nil {
		err = os.Setenv("PATH", os.Getenv("PATH")+string(os.PathListSeparator)+dir)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// bareHost is a host service started with a bare PATH, whose user has fakes of tools in ~/.local/bin.
func bareHost(t *testing.T, tools ...string) func(command string) (CommandResult, error) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", "/usr/bin:/bin")
	bin := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range tools {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\necho \"fake "+name+" $1\"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	w := &Watcher{BotsDir: t.TempDir()}
	return func(command string) (CommandResult, error) {
		args, _ := json.Marshal(BotGateRunArgs{BotID: testBotID, Command: command})
		return w.Execute(context.Background(), Command{ID: "g", Kind: BotGateRunKind, Args: args})
	}
}

func TestAGateFindsATurnsToolsWhateverTheServicesPath(t *testing.T) {
	gate := bareHost(t, "intelligence", "pdw")
	res, err := gate(`intelligence sql && pdw sql && echo '{"wakeAgent": false, "summary": "quiet"}'`)
	if err != nil || res.Gate == nil || !res.Gate.OK() {
		t.Fatalf("gate = %+v (%v)", res.Gate, err)
	}
	for _, want := range []string{"fake intelligence sql", "fake pdw sql"} {
		if !strings.Contains(res.Gate.Stdout, want) {
			t.Errorf("stdout %q lacks %q", res.Gate.Stdout, want)
		}
	}
}

// A login shell's profile may set secrets: no gate reads one.
func TestAGateGetsNothingFromALoginShell(t *testing.T) {
	gate := bareHost(t, "intelligence")
	for _, name := range []string{".profile", ".bash_profile", ".bashrc", ".zshenv", ".zprofile", ".zshrc"} {
		if err := os.WriteFile(filepath.Join(os.Getenv("HOME"), name), []byte("export HERON_KEY=from-the-profile\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// It looks for the made-up variable alone, and answers in fixed words: a test's log is public.
	res, err := gate(`if [ -n "${HERON_KEY+x}" ]; then s=set; else s=unset; fi; echo "{\"wakeAgent\": false, \"summary\": \"$s\"}"`)
	if err != nil || res.Gate == nil || !res.Gate.OK() {
		t.Fatal("the gate failed")
	}
	if res.Gate.Summary != "unset" {
		t.Fatal("the gate has a variable that only a login shell's profile sets")
	}
}

// The shell itself, and the commands of the system, are found though the service's PATH has none of their directories.
func TestAGateRunsThoughTheServicesPathHasNoSystemDirectory(t *testing.T) {
	for _, path := range []string{t.TempDir(), ""} {
		gate := bareHost(t, "intelligence")
		t.Setenv("PATH", path)
		res, err := gate(`echo nest > found; cat found | grep -q nest && intelligence sql && echo '{"wakeAgent": false, "summary": "quiet"}'`)
		if err != nil || res.Gate == nil || !res.Gate.OK() {
			t.Fatalf("gate = %+v (%v)", res.Gate, err)
		}
	}
}

func TestAGateDoesNotRunWithoutIntelligence(t *testing.T) {
	gate := bareHost(t, "pdw")
	was := systemDirs // a computer may have a real one there
	systemDirs = nil
	t.Cleanup(func() { systemDirs = was })
	ran := filepath.Join(t.TempDir(), "ran")
	res, err := gate(`touch ` + ran + `; echo '{"wakeAgent": false, "summary": "nothing new"}'`)
	if err == nil || !strings.Contains(err.Error(), "`intelligence` was not found") {
		t.Fatalf("gate = %+v (%v), want why it did not run", res.Gate, err)
	}
	if strings.Contains(err.Error(), "/usr/bin") {
		t.Errorf("the reason gives the PATH: %v", err)
	}
	if _, err := os.Stat(ran); err == nil {
		t.Error("the gate ran")
	}
}

func TestAQuietGateWhoseShellMissedACommandFailed(t *testing.T) {
	t.Parallel()
	const quiet, wakes = `{"wakeAgent": false, "summary": "nothing new"}`, `{"wakeAgent": true, "summary": "1 new"}`
	for stderr, missed := range map[string]bool{
		"sh: 4: heron: not found":                                           true, // dash
		"/bots/b/gate.sh: 4: heron: not found":                              true,
		"gate.sh: 4: ./heron: not found":                                    true,
		"sh: heron: not found":                                              true, // BusyBox
		"gate.sh: line 4: heron: not found":                                 true,
		"bash: line 1: heron: command not found":                            true,
		"sh: heron: command not found":                                      true, // macOS sh, older
		"./gate: line 3: heron: command not found":                          true,
		"zsh:1: command not found: heron":                                   true,
		"zsh: command not found: heron":                                     true,
		"./gate:12: command not found: heron":                               true,
		"env: heron: No such file or directory":                             true,
		"env: 'heron': No such file or directory":                           true,
		"/usr/bin/env: ‘heron’: No such file or directory":                  true,
		"env: can't execute 'heron': No such file or directory":             true, // BusyBox
		"looking\nsh: 4: heron: not found\nasked twice":                     true,
		"gate: line 4: heron: command not found":                            true, // bash
		"gate:4: command not found: heron":                                  true, // zsh
		"/bin/sh: heron: not found":                                         true,
		"sh: 4: exec: heron: not found":                                     true, // dash
		"gate: 4: exec: heron: not found":                                   true,
		"gate: line 4: exec: heron: not found":                              true, // bash
		"gate: exec: line 4: heron: not found":                              true, // BusyBox
		"":                                                                  false,
		"nest 12 not found":                                                 false,
		"heron: not found":                                                  false, // `type heron`
		"heron not found":                                                   false, // zsh's `which heron`
		"bash: line 1: type: heron: not found":                              false,
		"dash: 1: hash: heron: not found":                                   false,
		"which: no heron in (/usr/bin:/bin)":                                false,
		"gate: line 1: type: heron: not found":                              false,
		"gate: 3: hash: heron: not found":                                   false,
		"gate: hash: line 3: heron: not found":                              false, // BusyBox
		"gate:hash:3: no such command: heron":                               false, // zsh
		"weir: exec: page: not found":                                       false,
		"weir: 404: page: not found":                                        false, // a program's own words, which dash's of a script named weir are too
		"gate: 4: heron: not found":                                         false,
		"/bots/b/gate: 4: heron: not found":                                 false,
		"gate: line 4: heron: not found":                                    false,
		"conf/a.yaml: 4: key: not found":                                    false,
		"conf/a: line 4: key: not found":                                    false,
		"weir: command not found: page":                                     false,
		"weir: page 404: not found":                                         false,
		"weir: page: not found":                                             false,
		"curl: (22) The requested URL returned error: 404":                  false,
		"grep: handled.txt: No such file or directory":                      false,
		"sh: 1: cannot open handled.txt: No such file":                      false,
		"bash: line 1: handled.txt: No such file or directory":              false,
		"[Errno 2] No such file or directory: 'handled.txt'":                false,
		"env: cannot change directory to 'weir': No such file or directory": false,
		"the log says: sh: 4: heron: not found":                             false,
	} {
		g := ParseBotGate(0, quiet, stderr)
		if g.OK() == missed || g.WakeAgent {
			t.Errorf("quiet, with %q on stderr: %+v, want failed %v", stderr, g, missed)
		}
		if missed && (!strings.Contains(g.Error, "did not find a command that it runs") || !strings.Contains(g.Error, "heron")) {
			t.Errorf("with %q it says %q", stderr, g.Error)
		}
		if g := ParseBotGate(0, wakes, stderr); !g.WakeAgent || !g.OK() {
			t.Errorf("a waking verdict with %q on stderr does not wake: %+v", stderr, g)
		}
	}
}

// What this host's own shells say of a missing command, and of a probe for an optional one.
func TestTheHostsShellsMissACommand(t *testing.T) {
	t.Parallel()
	for _, shell := range [][]string{{"sh"}, {"dash"}, {"bash"}, {"zsh", "-f"}, {"busybox", "sh"}} {
		if _, err := exec.LookPath(shell[0]); err != nil {
			continue
		}
		for script, missed := range map[string]bool{
			`no-such-heron; true`:                                            true,
			`(exec no-such-heron); true`:                                     true,
			`env no-such-heron; true`:                                        true,
			`command -v no-such-heron || true`:                               false,
			`type no-such-heron || true`:                                     false,
			`if ! hash no-such-heron; then echo "nest not found" >&2; fi`:    false,
			`no-such-heron 2>/dev/null; cat < no-such-file; ls no-such-file`: false,
		} {
			var stderr strings.Builder
			cmd := exec.Command(shell[0], append(shell[1:len(shell):len(shell)], "-c", script)...)
			cmd.Stderr = &stderr
			_ = cmd.Run()
			if got := missedCommand(stderr.String()); (got != "") != missed {
				t.Errorf("%v: %s: %q of stderr %q, want missed %v", shell, script, got, stderr.String(), missed)
			}
		}
	}
}
