package hostclient

import (
	"errors"
	"path/filepath"

	"github.com/zachlatta/intelligence/internal/botguard"
)

// installBotGuard has the agent programs that start in the bot's folder dir ask exe, the intelligence binary, before each shell
// command (internal/botguard). Claude Code and Antigravity read it from a file here; Codex gets it from the provider wrapper
// (sandbox). It is only for the agent of a turn: any other that starts here has no turn in its environment, and is never refused.
// Nothing in the environment changes, so no warm chat ends for it: Claude Code takes the file up as it is written, Antigravity
// and Codex when their agent is next started.
func installBotGuard(dir, exe string) error {
	shape := errors.New("its hooks are of another shape; left as they are")
	return errors.Join(
		editJSONFile(filepath.Join(dir, filepath.FromSlash(botguard.ClaudeFile)), func(o map[string]any) error {
			if !botguard.ClaudeSettings(o, exe) {
				return shape
			}
			return nil
		}),
		editJSONFile(filepath.Join(dir, filepath.FromSlash(botguard.AntigravityFile)), func(o map[string]any) error {
			botguard.AntigravityHooks(o, exe)
			return nil
		}))
}
