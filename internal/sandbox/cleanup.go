package sandbox

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// LabelSandbox is the label the retired per-session sandboxes put on their containers (its value
// was the session's id).
const LabelSandbox = "intelligence.sandbox"

// RunFunc runs an external command and returns its combined output.
type RunFunc func(ctx context.Context, name string, args ...string) ([]byte, error)

// OSRun is the RunFunc a host uses: the command runs here, its stderr folded into the output.
func OSRun(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).CombinedOutput()
}

// Cleanup removes what the retired per-session Docker sandboxes left on a host: every container
// labelled LabelSandbox, stopped or running, and their state directory under home
// (~/.intelligence/sandboxes). It returns how many containers it removed. A host without Docker
// has none, so a docker that cannot run is no error. It is safe to run again: the host client
// runs it at every start.
func Cleanup(ctx context.Context, run RunFunc, home string) (int, error) {
	var errs []error
	n := 0
	out, err := run(ctx, "docker", "ps", "-aq", "--filter", "label="+LabelSandbox)
	switch {
	case errors.Is(err, os.ErrNotExist) || errors.Is(err, exec.ErrNotFound):
	case err != nil:
		errs = append(errs, fmt.Errorf("docker ps: %s: %w", strings.TrimSpace(string(out)), err))
	default:
		if ids := strings.Fields(string(out)); len(ids) > 0 {
			if out, err := run(ctx, "docker", append([]string{"rm", "-f"}, ids...)...); err != nil {
				errs = append(errs, fmt.Errorf("docker rm: %s: %w", strings.TrimSpace(string(out)), err))
			} else {
				n = len(ids)
			}
		}
	}
	if home != "" {
		if err := os.RemoveAll(filepath.Join(home, ".intelligence", "sandboxes")); err != nil {
			errs = append(errs, err)
		}
	}
	return n, errors.Join(errs...)
}
