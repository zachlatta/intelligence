package web

import (
	"github.com/zachlatta/intelligence/internal/workflow"
)

// What /queue says of a single run that has the branch: who, why and until when, and, when nobody knows
// how its landing ended, the owner's control to give the branch back (workflow, land_settle.go).

type queueHoldView struct {
	workflow.HeldLand
	Tip string // where the branch is now, "" when it was not or cannot be read
}

// Unknown says that its landing may or may not have pushed, and nothing has shown which.
func (h queueHoldView) Unknown() bool { return h.Status == "uncertain" }

func (h queueHoldView) Word() string {
	switch {
	case h.Unknown():
		return "Not known if it landed"
	case h.Worktree:
		return "Reserved"
	}
	return "Landing"
}

func (h queueHoldView) Level() string {
	if h.Unknown() {
		return "orange"
	}
	return "blue"
}

func (h queueHoldView) Says() string {
	switch {
	case h.Unknown():
		return "This landing gave no clear answer: it may or may not have pushed. The server frees the branch by itself when the branch shows which."
	case h.Worktree:
		return "This run reserved the branch for its own push, and has not said yet that it pushed."
	}
	return "This run's change is being checked and pushed."
}

// Others says what waits for it, as the line for the branch has it (workflow, land_line.go).
func (h queueHoldView) Others() string {
	if h.Worktree {
		return "No release and no container run's landing of this repository goes before it ends. Another worktree waits ten minutes for it, then goes on."
	}
	return "The other landings and releases of this repository wait until it ends, then go in the order they asked."
}

// waitsFor says what keeps the owner from clearing it, but for a reading of the branch.
func (h queueHoldView) waitsFor(q queueRepoView) string {
	switch {
	case !h.Unknown():
		return "Only a landing with an unknown result can be cleared."
	case !h.Over:
		return "It cannot be cleared while its host may still run it. Reload this page in a few minutes."
	case h.MayPush:
		return "It cannot be cleared while its permission to push may still be used. That is over in 35 minutes at most. Reload this page then."
	case h.OtherBranch:
		return "It cannot be cleared: its host's answer contradicts itself about the branch, so it is not known which one to look at."
	case !q.Stopped:
		return "Stop the queue first."
	}
	return ""
}

// CannotClear says why the owner cannot clear it as things are, "" when they can. The server looks again
// at the press, whatever this says.
func (h queueHoldView) CannotClear(q queueRepoView) string {
	if why := h.waitsFor(q); why != "" {
		return why
	}
	if h.Tip == "" {
		return "It cannot be cleared while the server cannot read the branch. Reload this page in a few minutes."
	}
	return ""
}
