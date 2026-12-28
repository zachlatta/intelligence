package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/workflow"
)

// maxPreflightOutput bounds what a move carries; a long report keeps its end, where the failures
// and the summary are.
const maxPreflightOutput = 8 << 10

// preflightTimeout bounds a preflight run; the repository's checks take seconds.
const preflightTimeout = 3 * time.Minute

// repoPreflight runs scripts/preflight at the top of the git repository holding dir, or returns
// nil when dir is in none or its repository has no executable scripts/preflight.
func repoPreflight(ctx context.Context, dir string) *workflow.Preflight {
	top := gitTop(ctx, dir)
	if top == "" {
		return nil
	}
	script := filepath.Join(top, "scripts", "preflight")
	if info, err := os.Stat(script); err != nil || info.IsDir() || info.Mode()&0o111 == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, preflightTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, script)
	cmd.Dir = top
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
	return &workflow.Preflight{Passed: err == nil, Output: text}
}
