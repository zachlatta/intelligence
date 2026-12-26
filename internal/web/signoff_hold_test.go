package web

import (
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/workflow"
)

func (r *v1Land) waitingOn() (who string, needsOwner bool) {
	r.g.t.Helper()
	if err := r.g.d.Owner.QueryRow(r.g.t.Context(), `SELECT waiting_on, needs_owner FROM workflow_run_wait_status WHERE run_id = $1`, r.id).Scan(&who, &needsOwner); err != nil {
		r.g.t.Fatal(err)
	}
	return who, needsOwner
}

func (r *v1Land) needsYou() int {
	return countRows(r.g.t, r.g.d, `SELECT count(*) FROM needs_you WHERE id = $1`, r.id)
}

func (r *v1Land) hold() (state string) {
	r.g.t.Helper()
	if err := r.g.d.Owner.QueryRow(r.g.t.Context(), `SELECT hold_state FROM signoff_changes WHERE run_id = $1 AND hold_kind <> '' ORDER BY id DESC LIMIT 1`, r.id).Scan(&state); err != nil {
		r.g.t.Fatal(err)
	}
	return state
}

// lastSent is the text of the newest message queued for the run's orchestrator.
func (r *v1Land) lastSent() string {
	r.g.t.Helper()
	var text string
	if err := r.g.d.Owner.QueryRow(r.g.t.Context(), `SELECT args->>'text' FROM commands WHERE kind = 'send_message' AND args->>'agentId' = $1
		ORDER BY created_at DESC, id DESC LIMIT 1`, r.orch).Scan(&text); err != nil {
		r.g.t.Fatal(err)
	}
	return text
}

// (g) and (i): an approval held for another run waits on that run, not on the owner, then goes on
// by itself and lands under the same rule.
func TestAHeldApprovalWaitsOnTheOtherRunThenLands(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		hold  func(id string) string
		watch bool
	}{
		{"until it lands", func(id string) string { return "land after run " + id + " lands" }, false},
		{"until its watch ends", func(id string) string { return "land after run " + id[:8] + "'s watch ends" }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := newSignoffRig(t, "app")
			other := g.start(map[string]string{"other.txt": "other\n"}).tested().approved()
			r := g.start(map[string]string{"app.txt": appLine3}).toSignoff()
			if who, owner := r.waitingOn(); who != "Zach" || !owner || r.needsYou() != 1 {
				t.Fatalf("before the approval it waits on %q (owner %v)", who, owner)
			}
			r.approve(tc.hold(other.id))
			who, owner := r.waitingOn()
			if !strings.Contains(who, "run "+other.id[:8]) || strings.Contains(who, "Zach") || owner || r.needsYou() != 0 {
				t.Errorf("held, it waits on %q (owner %v, %d in needs_you)", who, owner, r.needsYou())
			}
			page := call(t, g.h, http.MethodGet, "/workflow-runs/"+r.id, "", nil).Body.String()
			if !strings.Contains(page, `id="signoff-hold"`) || !strings.Contains(page, "/workflow-runs/"+other.id) || strings.Contains(page, "is asking you") {
				t.Error("the run's page does not show the run it is held for")
			}
			if code, out := r.cli(r.orch, "next"); code == 0 || !strings.Contains(out, other.id[:8]) {
				t.Errorf("next while held: %d %s", code, out)
			}

			other.lands()
			if tc.watch {
				if status, _ := r.step(); status != workflow.Waiting || r.hold() != "waiting" {
					t.Fatalf("the land ended a hold on the watch (run %s, hold %s)", status, r.hold())
				}
				other.must(other.orch, "live-check", "--run", other.id, "--done", "the page shows the new line")
				other.must(other.orch, "next", "--summary", "watched")
			}
			r.at("signoff")
			if r.hold() != "released" {
				t.Errorf("hold is %s, want released", r.hold())
			}
			if sent := r.lastSent(); !strings.Contains(sent, "Ship it") || !strings.Contains(sent, other.id) || !strings.Contains(sent, "approved this sign-off") {
				t.Errorf("the orchestrator was told:\n%s", sent)
			}
			r.must(r.orch, "next", "--summary", "approved")
			r.lands()
			if asks, backs := r.events("ask"), r.events("back"); asks != 1 || backs != 0 {
				t.Errorf("%d asks and %d backs, want one ask and no back", asks, backs)
			}
		})
	}
}

// (h) Only two kinds of hold exist: a time, date or duration is refused with why.
func TestAHoldWithATimeIsRefused(t *testing.T) {
	t.Parallel()
	g := newSignoffRig(t, "app")
	other := g.start(map[string]string{"other.txt": "other\n"})
	r := g.start(map[string]string{"app.txt": appLine3}).toSignoff()
	for _, hold := range []string{"land after 5pm", "land at 17:00", "tomorrow morning", "land after 2030-06-15", "in 2 hours", "land after June 15",
		"land after run " + other.id + " lands at 3 PM", "land after run " + other.id + " lands and 30 minutes"} {
		if code, out := r.answer(map[string]any{"approve": true, "hold": hold}); code != http.StatusBadRequest || !strings.Contains(out, "time") || !strings.Contains(out, "land after run <id> lands") {
			t.Errorf("hold %q: %d %s", hold, code, out)
		}
	}
	for _, tc := range []struct {
		name string
		body map[string]any
	}{
		{"another kind", map[string]any{"approve": true, "hold": "land after the review"}},
		{"no such run", map[string]any{"approve": true, "hold": "land after run 00000000-0000-4000-8000-000000000000 lands"}},
		{"itself", map[string]any{"approve": true, "hold": "land after run " + r.id + " lands"}},
		{"with no approval", map[string]any{"text": "wait", "hold": "land after run " + other.id + " lands"}},
	} {
		if code, out := r.answer(tc.body); code/100 != 4 {
			t.Errorf("%s: %d %s", tc.name, code, out)
		}
	}
	if status, at := r.step(); status != workflow.Waiting || at != "signoff" || r.events("signoff_approved") != 0 {
		t.Errorf("a refused hold left the run %s at %s with %d approvals", status, at, r.events("signoff_approved"))
	}
	// Two runs never wait on each other.
	other.toSignoff().approve("land after run " + r.id + " lands")
	if code, out := r.answer(map[string]any{"approve": true, "hold": "land after run " + other.id + "'s watch ends"}); code != http.StatusConflict {
		t.Errorf("a circle of holds: %d %s", code, out)
	}
}

// The run it is held for fails, or is canceled: the approval no longer stands, and the owner is
// asked again with why. The run neither waits forever nor lands by itself.
func TestAHoldOnARunThatEndsWithoutLandingAsksAgain(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"failed", "canceled"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			g := newSignoffRig(t, "app")
			other := g.start(map[string]string{"other.txt": "other\n"})
			r := g.start(map[string]string{"app.txt": appLine3}).tested().toSignoff()
			r.approve("land after run " + other.id + " lands")
			if how == "failed" {
				other.must(other.orch, "fail", "--why", "The API is gone.")
			} else if rec := call(t, g.h, http.MethodPost, "/api/workflow-runs/"+other.id+"/cancel", `{}`, sameOriginFetch); rec.Code/100 != 2 {
				t.Fatalf("cancel: %d %s", rec.Code, rec.Body)
			}
			if status, at := r.step(); status != workflow.Waiting || at != "signoff" || r.hold() != "broken" {
				t.Fatalf("the run is %s at %s, hold %s", status, at, r.hold())
			}
			if who, owner := r.waitingOn(); who != "Zach" || !owner || r.needsYou() != 1 {
				t.Errorf("it waits on %q (owner %v)", who, owner)
			}
			var note string
			if err := g.d.Owner.QueryRow(t.Context(), `SELECT note FROM workflow_runs WHERE id = $1`, r.id).Scan(&note); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(note, how) || !strings.Contains(note, other.id) || !strings.Contains(note, "Please approve.") || r.events("ask") != 2 {
				t.Errorf("it asked %d times, now:\n%s", r.events("ask"), note)
			}
			if code, _ := r.answer(map[string]any{"approve": true, "hold": "land after run " + other.id + " lands"}); code != http.StatusConflict {
				t.Errorf("a hold on a run that is over: %d", code)
			}
			// The new approval is of the same change.
			r.approve("")
			r.must(r.orch, "next", "--summary", "approved")
			r.lands()
		})
	}
}

// The owner may change their mind while a hold waits: a reply takes the approval back, and an
// approval with no hold lets the run go on now. A hold already over does not wait.
func TestAnswersDuringAHoldReplaceIt(t *testing.T) {
	t.Parallel()
	g := newSignoffRig(t, "app")
	other := g.start(map[string]string{"other.txt": "other\n"})
	a := g.start(map[string]string{"app.txt": appLine3}).toSignoff()
	a.approve("land after run " + other.id + " lands")
	if code, out := a.answer(map[string]any{"text": "On second thought, rename it."}); code != http.StatusNoContent {
		t.Fatalf("reply: %d %s", code, out)
	}
	a.at("signoff")
	if a.hold() != "withdrawn" {
		t.Errorf("hold is %s, want withdrawn", a.hold())
	}
	if n := countRows(t, g.d, `SELECT count(*) FROM land_approvals WHERE run_id = $1`, a.id); n != 0 {
		t.Error("the withdrawn approval still stands")
	}

	b := g.start(map[string]string{"b.txt": "b\n"}).toSignoff()
	b.approve("land after run " + other.id + "'s watch ends")
	b.approve("")
	b.at("signoff")
	if n := countRows(t, g.d, `SELECT count(*) FROM land_approvals WHERE run_id = $1`, b.id); n != 1 {
		t.Error("the approval with no hold does not stand")
	}

	other.tested().approved().lands()
	c := g.start(map[string]string{"c.txt": "c\n"}).toSignoff()
	c.approve("land after run " + other.id + " lands")
	c.at("signoff")
}

// Agents approve with a hold too, with the token the owner granted them.
func TestAnAgentTokenApprovesWithAHold(t *testing.T) {
	t.Parallel()
	g := newSignoffRig(t, "app")
	other := g.start(map[string]string{"other.txt": "other\n"})
	r := g.start(map[string]string{"app.txt": appLine3}).toSignoff()
	_, token := issueAgentToken(t, g.h, keyOf(t, g.h, "host-1"), `{"scope":"all","actions":["approve"],"ttl":"1h","reason":"sign-offs"}`)
	post := func(hold string) (int, string) {
		rec := call(t, anon(g.h), http.MethodPost, "/api/agent-token/runs/"+r.id+"/approve", mustJSON(t, map[string]string{"text": "OK", "hold": hold}), tokenJSON(token))
		return rec.Code, rec.Body.String()
	}
	if code, out := post("land after 5pm"); code != http.StatusBadRequest || !strings.Contains(out, "time") {
		t.Errorf("a time: %d %s", code, out)
	}
	if code, out := post("land after run " + other.id + " lands"); code != http.StatusOK || r.hold() != "waiting" {
		t.Errorf("a hold: %d %s", code, out)
	}
}
