package runner

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// No host client is needed to expire an orphan. Only a valid binding
// changes the status to ready for the new turn.
func (c *Config) awaitStandby(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, standbyLife+time.Minute)
	defer cancel()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-tick.C:
			data, err := os.ReadFile(filepath.Join(c.IO, standbyBinding))
			if os.IsNotExist(err) {
				continue
			}
			fields := strings.Fields(string(data))
			if err != nil || len(fields) != 3 || !runIDRE.MatchString(fields[0]) || !runIDRE.MatchString(fields[1]) || !ValidBranch(fields[2]) {
				return false
			}
			c.RunID, c.Branch = fields[1], fields[2]
			return true
		}
	}
}

// Imported agents inherit the daemon's environment. Resolve the turn at
// provider exec time instead. Treat the binding as data, never shell code.
// Version probes may run before the claim.
func standbyProviders(dir, path string) (string, error) {
	bin, err := os.MkdirTemp(dir, "providers-")
	if err != nil {
		return "", err
	}
	const script = `#!/bin/sh
binding="$INTELLIGENCE_RUNNER_IO/turn"
if [ -f "$binding" ]; then
  read -r INTELLIGENCE_BOT_ID INTELLIGENCE_BOT_TURN_ID INTELLIGENCE_RUNNER_BRANCH < "$binding" || exit 1
  export INTELLIGENCE_BOT_ID INTELLIGENCE_BOT_TURN_ID INTELLIGENCE_RUNNER_BRANCH
  export INTELLIGENCE_BOT_DIR=/work/bot INTELLIGENCE_RUN_ID="$INTELLIGENCE_BOT_TURN_ID"
fi
bin=${0%/*}
export PATH="${PATH#*"$bin":}"
exec "${0##*/}" "$@"
`
	for _, name := range []string{"claude", "agy", "codex"} {
		for _, base := range filepath.SplitList(path) {
			if st, err := os.Stat(filepath.Join(base, name)); err != nil || !st.Mode().IsRegular() || st.Mode()&0111 == 0 {
				continue
			}
			if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0700); err != nil {
				return "", err
			}
			// A noexec mount would silently bypass the wrapper on PATH.
			if _, err := exec.LookPath(filepath.Join(bin, name)); err != nil {
				return "", err
			}
			break
		}
	}
	return bin + ":" + path, nil
}
