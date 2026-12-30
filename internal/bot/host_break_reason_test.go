package bot

import (
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

// Why a turn on a host's own Paseo starts a new session is said as ever, whatever a turn in a container says (container_sessions.go):
// these are the words it had before containers kept sessions.
func TestAHostTurnsBreakReasonsAreAsBefore(t *testing.T) {
	t.Parallel()
	last := func(set string) func(*engineFixture, Bot) {
		return func(f *engineFixture, _ Bot) { f.exec(`UPDATE bot_turns SET ` + set) }
	}
	for name, tc := range map[string]struct {
		routine bool
		before  func(f *engineFixture, b Bot) // nil: there is no turn before
		why     string                        // "": it goes on
	}{
		"no turn before":                    {why: "no_prior_session"},
		"one that succeeded":                {before: last(`status = 'succeeded'`)},
		"one that failed":                   {before: last(`status = 'failed'`), why: "prev_turn_failed"},
		"one that was canceled":             {before: last(`status = 'canceled'`), why: "prev_turn_failed"},
		"one in a container":                {before: last(`runtime = 'container'`), why: "prev_turn_failed"},
		"one in a container that failed":    {before: last(`runtime = 'container', status = 'failed'`), why: "prev_turn_failed"},
		"one that had no agent":             {before: last(`runtime = 'container', status = 'canceled', agent_id = ''`), why: "no_prior_session"},
		"from before the main chat was so":  {before: func(f *engineFixture, _ Bot) { f.exec(`UPDATE bot_turns SET main_seen_id = NULL`) }, why: "prev_turn_failed"},
		"a routine's first":                 {routine: true, why: "no_prior_session"},
		"a routine's after one that failed": {routine: true, before: last(`status = 'failed'`), why: "no_prior_session"},
		"a routine's after a container":     {routine: true, before: last(`runtime = 'container'`), why: "no_prior_session"},
		"other rules":                       {before: last(`prompt_rules_hash = 'old'`), why: "rules_changed"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newEngineFixture(t)
			b := f.bot(f.ann, "example-bot")
			name, inst, every, isolated := "Check", "Check things", "3h", false
			r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, b.ID, RoutineSpec{Name: &name, Instructions: &inst, Every: &every, IsolatedSession: &isolated})
			if err != nil {
				t.Fatal(err)
			}
			ask := func() string {
				if tc.routine {
					id, err := f.s.RunRoutine(f.ctx, f.ann, owner, b.ID, r.ID)
					if err != nil {
						t.Fatal(err)
					}
					f.pass()
					return id
				}
				m, err := f.s.PostMessage(f.ctx, f.ann, owner, b.ID, "", "Tidy the shed.")
				if err != nil {
					t.Fatal(err)
				}
				f.pass()
				return m.TurnID
			}
			if tc.before != nil {
				one := ask()
				id, _ := f.turnStartArgs(t, one)
				f.finish(id, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks", AgentID: "agent-1"}, "")
				f.agent("agent-1", "idle", 1, "The shed is tidy.")
				for range 3 {
					f.clock.Add(2 * time.Second)
					f.pass()
				}
				f.collectAll(t)
				if got, _ := f.turn(one); got.Status != TurnSucceeded {
					t.Fatalf("the first turn is %s", got.Status)
				}
				tc.before(f, b)
			}
			two := ask()
			_, a := f.turnStartArgs(t, two)
			_, row := f.turn(two)
			if row["session_break_reason"] != tc.why || (a.ReuseAgentID != "") != (tc.why == "") {
				t.Errorf("reason = %q on agent %q, want %q", row["session_break_reason"], a.ReuseAgentID, tc.why)
			}
		})
	}
}
