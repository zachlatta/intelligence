package bot

import (
	"testing"

	"github.com/zachlatta/intelligence/internal/audit"
)

func TestNeedsHistoryGoalOwnerAction(t *testing.T) {
	t.Parallel()
	for _, action := range []string{"pause", "cancel"} {
		t.Run(action, func(t *testing.T) {
			f := newEngineFixture(t)
			b := f.onBot("helper", "Helper")
			g := f.askingGoal(b, "Sort seeds", "", "Which tray?")
			post := f.openPost(b)
			ctx := audit.WithActor(f.ctx, audit.Actor{Kind: audit.ActorBrowser, ID: "owner"})
			act := f.s.PauseGoal
			if action == "cancel" {
				act = f.s.CancelGoal
			}
			if _, err := act(ctx, f.ann, owner, b.ID, g.ID, "No longer needed"); err != nil {
				t.Fatal(err)
			}
			f.pass()
			if f.count("SELECT count(*) FROM needs_you_history WHERE id=$1 AND closed_by='owner' AND closed_at IS NOT NULL", post) != 1 {
				t.Error("owner goal action did not close the linked card as owner")
			}
			if f.count("SELECT count(*) FROM needs_you_weekly WHERE closed_without_owner>0") != 0 {
				t.Error("owner action counted against weekly target")
			}
		})
	}
}
