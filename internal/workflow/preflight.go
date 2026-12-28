package workflow

import (
	"strings"
)

// Preflight is the result of the worktree's scripts/preflight, which `intelligence workflow next`
// and `skip` run where the orchestrator works. A run does not enter its first gate while it
// fails: the mechanical checks (private strings, a missing What's New entry, migration order,
// bundle drift) come back in seconds, before any model review starts.
type Preflight struct {
	Passed bool   `json:"passed"`
	Output string `json:"output"`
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
