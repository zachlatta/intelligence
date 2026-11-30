package workflow

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Preflight is the result of the worktree's scripts/preflight, which `intelligence workflow next`
// and `skip` run where the orchestrator works. A run does not enter its first gate while it
// fails: the mechanical checks (private strings, a missing What's New entry, migration order,
// bundle drift) come back in seconds, before any model review starts.
type Preflight struct {
	Passed bool   `json:"passed"`
	Output string `json:"output"`
}

// maxPreflightOutput bounds what a move carries; a long report keeps its end, where the failures
// and the summary are.
const maxPreflightOutput = 8 << 10

// preflightTimeout bounds a preflight run; the repository's checks take seconds.
const preflightTimeout = 3 * time.Minute

// repoPreflight runs scripts/preflight at the top of the git repository holding dir, or returns
// nil when dir is in none or its repository has no executable scripts/preflight.
func repoPreflight(ctx context.Context, dir string) *Preflight {
	if dir == "" {
		return nil
	}
	top, err := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return nil
	}
	script := filepath.Join(strings.TrimSpace(string(top)), "scripts", "preflight")
	if info, err := os.Stat(script); err != nil || info.IsDir() || info.Mode()&0o111 == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, preflightTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, script)
	cmd.Dir = strings.TrimSpace(string(top))
	cmd.WaitDelay = time.Second
	out, err := cmd.CombinedOutput()
	text := strings.ToValidUTF8(string(out), "?")
	if len(text) > maxPreflightOutput {
		text = "…" + text[len(text)-maxPreflightOutput:]
		text = strings.ToValidUTF8(text, "")
	}
	if err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			text += fmt.Sprintf("\nscripts/preflight could not run: %v", err)
		} else if ctx.Err() != nil {
			text += fmt.Sprintf("\nscripts/preflight did not finish within %s", preflightTimeout)
		}
	}
	return &Preflight{Passed: err == nil, Output: text}
}

// firstGate is the index of d's first gate step, or -1.
func firstGate(d Definition) int {
	for i, s := range d.Steps {
		if s.Kind == KindGate {
			return i
		}
	}
	return -1
}

// preflightRefusal is what a move into the first gate gets back when its preflight failed.
func preflightRefusal(d Definition, to int, p *Preflight) error {
	return conflict("Preflight failed, so step %d (%s) has not started: no model review runs until these are fixed. "+
		"Each problem says where it is and how to fix it. Have them fixed in the step that made the change, "+
		"then run this move again:\n\n%s", to+1, d.Steps[to].Title, strings.TrimSpace(p.Output))
}

func preflightOutput(p *Preflight) string {
	if p == nil {
		return ""
	}
	return p.Output
}
