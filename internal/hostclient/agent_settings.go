package hostclient

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// WakeupRule is why workflow worktrees deny Claude Code's wake-up tools (installAgentSettings).
// Generated workflow instructions reuse it, so every agent is told how to wait instead.
const WakeupRule = "Monitor, ScheduleWakeup and CronCreate are disabled for agents in a workflow: they never wake an idle Paseo agent, " +
	"so a turn that ends waiting on one ends the work. Instead, wait in the foreground with one bounded loop on the cheapest status check " +
	"(for example paseo wait <id> --timeout 600, repeated), and do not end your turn while work you started is still running."

// wakeupTools are the Claude Code tools whose wake-up never reaches an idle Paseo agent.
var wakeupTools = []string{"Monitor", "ScheduleWakeup", "CronCreate"}

// agentSettingsFile is the worktree's Claude Code local settings, which every Claude agent Paseo
// starts there loads (Paseo passes setting sources user, project and local).
const agentSettingsFile = ".claude/settings.local.json"

// installAgentSettings makes the Claude Code local settings of the workflow worktree at dir deny
// wakeupTools, so neither the orchestrator nor any sub-agent it starts there (paseo run uses the
// caller's workspace) can end its turn on a wake-up that never comes. A deny rule binds in
// bypassPermissions too. Agents the host itself starts for a run also get the tools disallowed at
// launch (createAgent); this file covers the sub-agents paseo run starts, which take no tool
// option. Settings already there are kept. Git ignores the file through the repository's
// info/exclude, so no commit carries it.
func installAgentSettings(dir string) error {
	if err := excludeFromGit(dir, "/"+agentSettingsFile); err != nil {
		return fmt.Errorf("ignoring %s: %w", agentSettingsFile, err)
	}
	return editJSONFile(filepath.Join(dir, agentSettingsFile), denyWakeups)
}

func denyWakeups(settings map[string]any) error {
	perms, ok := settings["permissions"].(map[string]any)
	if !ok {
		if settings["permissions"] != nil {
			return fmt.Errorf("%s: permissions is not an object; left as it is", agentSettingsFile)
		}
		perms = map[string]any{}
	}
	deny, ok := perms["deny"].([]any)
	if !ok && perms["deny"] != nil {
		return fmt.Errorf("%s: permissions.deny is not a list; left as it is", agentSettingsFile)
	}
	for _, tool := range wakeupTools {
		if !slices.Contains(deny, any(tool)) {
			deny = append(deny, tool)
		}
	}
	perms["deny"] = deny
	settings["permissions"] = perms
	return nil
}

// editJSONFile has edit change the JSON object in file, which it makes when there is none, and replaces the file at once if that
// changed it. One that holds something else stays as it is.
func editJSONFile(file string, edit func(map[string]any) error) error {
	object := map[string]any{}
	raw, err := os.ReadFile(file)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return err
	default:
		if err := json.Unmarshal(raw, &object); err != nil || object == nil {
			return fmt.Errorf("%s is not a JSON object; left as it is: %v", filepath.Base(file), err)
		}
	}
	if err := edit(object); err != nil {
		return err
	}
	body, err := json.MarshalIndent(object, "", "  ")
	if err != nil {
		return err
	}
	body = append(body, '\n')
	if bytes.Equal(raw, body) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(file), ".settings-*")
	if err != nil {
		return err
	}
	_, werr := tmp.Write(body)
	if err := firstErr(werr, tmp.Close()); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	if err := os.Rename(tmp.Name(), file); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return nil
}

// excludeFromGit adds pattern to the info/exclude of the repository checked out at dir (its
// common directory, shared by its worktrees), once.
func excludeFromGit(dir, pattern string) error {
	out, err := exec.Command("git", "-C", dir, "rev-parse", "--path-format=absolute", "--git-common-dir").Output()
	if err != nil {
		return fmt.Errorf("git rev-parse: %w", err)
	}
	exclude := filepath.Join(strings.TrimSpace(string(out)), "info", "exclude")
	old, err := os.ReadFile(exclude)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if slices.Contains(strings.Split(string(old), "\n"), pattern) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(exclude), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(exclude, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	prefix := ""
	if len(old) > 0 && !bytes.HasSuffix(old, []byte("\n")) {
		prefix = "\n"
	}
	_, werr := f.WriteString(prefix + pattern + "\n")
	return firstErr(werr, f.Close())
}
