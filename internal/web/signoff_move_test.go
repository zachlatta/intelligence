package web

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// moveNotice is what a run that waits is told of another one; it waits for the next message to it.
const moveNotice = "\n\nAnother run landed:\n\nmain moved under this branch"

func (g *signoffRig) exec(sql string, args ...any) {
	g.t.Helper()
	if _, err := g.d.Owner.Exec(g.t.Context(), sql, args...); err != nil {
		g.t.Fatalf("%s: %v", sql, err)
	}
}

func (g *signoffRig) engine() *workflow.Engine { return g.h.(*testServer).srv.wf }

func (g *signoffRig) reconcileHolds() {
	g.t.Helper()
	if err := g.engine().ReconcileHolds(g.t.Context()); err != nil {
		g.t.Fatal(err)
	}
}

func (r *v1Land) head() string {
	r.g.t.Helper()
	return strings.TrimSpace(e2eGit(r.g.t, r.work, "rev-parse", "HEAD"))
}

func (r *v1Land) approvals() int {
	r.g.t.Helper()
	return countRows(r.g.t, r.g.d, `SELECT count(*) FROM land_approvals WHERE run_id = $1`, r.id)
}

// leaveBox puts the run on a burst devbox as it is, and moves it home from there with its branch
// saved at head (saved: the commit made of uncommitted work, "" none).
func (r *v1Land) leaveBox(head, saved string) {
	r.g.t.Helper()
	r.onBox()
	r.goesHome(head, saved)
}

func (r *v1Land) onBox() {
	r.g.t.Helper()
	r.g.exec(`INSERT INTO hosts (name, last_seen) VALUES ('box-1', now()) ON CONFLICT (name) DO NOTHING`)
	keyOf(r.g.t, r.g.h, "box-1")
	r.g.exec(`UPDATE hosts SET ephemeral = true WHERE name = 'box-1'`)
	rep := wfReport()
	rep.RunHandovers = true // only a host that reports it is sent a run's saved work
	if ack := r.g.b.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
		r.g.t.Fatalf("report refused: %s", ack.Error)
	}
	r.g.exec(`UPDATE workflow_runs SET host = 'box-1' WHERE id = $1`, r.id)
}

func (r *v1Land) goesHome(head, saved string) {
	r.g.t.Helper()
	r.g.exec(`INSERT INTO run_handovers (account_id, run_id, from_host, branch, head, saved_commit, started_at, stored_at)
		SELECT account_id, id, host, branch, $2, $3, now(), now() FROM workflow_runs WHERE id = $1`, r.id, head, saved)
	var account int64
	if err := r.g.d.Owner.QueryRow(r.g.t.Context(), `SELECT account_id FROM workflow_runs WHERE id = $1`, r.id).Scan(&account); err != nil {
		r.g.t.Fatal(err)
	}
	if err := r.g.engine().EvacuateFromDevbox(r.g.t.Context(), account, r.id, "the devbox is at its cap"); err != nil {
		r.g.t.Fatal(err)
	}
}

// onTheWay checks that the moved run has not started yet, with its hold as it was.
func (r *v1Land) onTheWay() {
	r.g.t.Helper()
	r.g.reconcileHolds()
	if status, at := r.step(); (status != workflow.Queued && status != workflow.StartingOrchestrator) || at != "signoff" {
		r.g.t.Fatalf("the run is %s at %s, want it on its way", status, at)
	}
	if r.hold() != "waiting" || r.approvals() != 0 {
		r.g.t.Fatalf("on the way the hold is %s, with %d approvals to land on; want waiting and none", r.hold(), r.approvals())
	}
}

// startHome has the queue start the run at home, and returns the command and what its new
// orchestrator is told.
func (r *v1Land) startHome() (hostclient.Command, string) {
	r.g.t.Helper()
	if err := r.g.engine().StartQueued(r.g.t.Context()); err != nil {
		r.g.t.Fatal(err)
	}
	for c := r.g.b.command(); ; c = r.g.b.command() {
		if c.Kind != hostclient.CreateWorkspaceKind {
			continue
		}
		var args hostclient.CreateWorkspaceArgs
		if err := json.Unmarshal(c.Args, &args); err != nil || args.Agent == nil {
			r.g.t.Fatalf("create_workspace %s: %v", c.Args, err)
		}
		return c, args.Agent.Prompt
	}
}

// arrive has the home host report the run's worktree, at head, with a new orchestrator.
func (r *v1Land) arrive(c hostclient.Command, head string) {
	r.g.t.Helper()
	r.orch += "-home"
	succeed(r.g.t, r.g.b, c, `{"workspaceId":"w-`+r.orch+`","agentId":"`+r.orch+`","handoverHead":"`+head+`"}`)
}

func says(t *testing.T, prompt string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(prompt, want) {
			t.Errorf("the new orchestrator is not told %q", want)
		}
	}
}

// A held run that moves between hosts comes back approved, at the approved commit, and still held:
// its new orchestrator is told so, waits, and asks nobody. Then the hold ends as any other.
func TestAHeldApprovalSurvivesAMove(t *testing.T) {
	t.Parallel()
	g := newSignoffRig(t, "app")
	other := g.start(map[string]string{"other.txt": "other\n"}).tested().approved()
	r := g.start(map[string]string{"app.txt": appLine3}).tested().toSignoff()
	r.approve("land after run " + other.id + " lands")
	g.exec(`UPDATE workflow_runs SET resume_prompt = $2 WHERE id = $1`, r.id, moveNotice)
	head := r.head()

	r.leaveBox(head, "")
	r.onTheWay()
	c, prompt := r.startHome()
	r.onTheWay()
	says(t, prompt, "already approved, at commit "+head[:12], "land after run "+other.id, "do not ask again", "Ship it", "main moved under this branch")

	r.arrive(c, head)
	if status, at := r.step(); status != workflow.Waiting || at != "signoff" || r.hold() != "waiting" {
		t.Fatalf("back home the run is %s at %s, hold %s", status, at, r.hold())
	}
	if who, owner := r.waitingOn(); !strings.Contains(who, "run "+other.id[:8]) || owner || r.needsYou() != 0 {
		t.Errorf("back home it waits on %q (owner %v)", who, owner)
	}
	if n := countRows(t, g.d, `SELECT count(*) FROM commands WHERE kind = 'park_agents' AND host = 'host-1' AND args->>'agentId' = $1`, r.orch); n != 1 {
		t.Errorf("%d commands park the new orchestrator while it waits, want 1", n)
	}
	for _, move := range [][]string{{"next"}, {"ask", "--note", "-"}} {
		if code, out := r.cli(r.orch, move...); code == 0 || !strings.Contains(out, other.id[:8]) {
			t.Errorf("%s while held: %d %s", move[0], code, out)
		}
	}

	other.lands()
	r.at("signoff")
	if sent := r.lastSent(); r.hold() != "released" || !strings.Contains(sent, "Ship it") || !strings.Contains(sent, other.id) {
		t.Errorf("hold %s; the orchestrator was told:\n%s", r.hold(), sent)
	}
	r.must(r.orch, "next", "--summary", "approved")
	r.lands()
	if asks, backs := r.events("ask"), r.events("back"); asks != 1 || backs != 0 {
		t.Errorf("%d asks and %d backs, want one ask and no back", asks, backs)
	}
}

// An approved ask is answered, whoever alone could answer it: a held run goes home as any other does,
// and does not wait there for its owner.
func TestAHeldApprovalOfAnOwnerOnlyAskSurvivesAMove(t *testing.T) {
	t.Parallel()
	g := newSignoffRig(t, "app")
	other := g.start(map[string]string{"other.txt": "other\n"}).tested().approved()
	r := g.start(map[string]string{"app.txt": appLine3}).tested()
	r.must(r.orch, "next", "--summary", "built")
	r.must(r.orch, "next", "--summary", "passed")
	r.must(r.orch, "ask", "--note", "-", "--blocked-by", "money")
	r.approve("land after run " + other.id + " lands")
	head := r.head()

	r.leaveBox(head, "")
	r.onTheWay()
	c, prompt := r.startHome()
	says(t, prompt, "already approved, at commit "+head[:12], "land after run "+other.id, "do not ask again", "Ship it")
	r.arrive(c, head)
	if status, at := r.step(); status != workflow.Waiting || at != "signoff" || r.hold() != "waiting" || r.needsYou() != 0 {
		t.Fatalf("back home the run is %s at %s, hold %s, needs its owner %d times", status, at, r.hold(), r.needsYou())
	}
	other.lands()
	r.at("signoff")
	r.must(r.orch, "next", "--summary", "approved")
	r.lands()
	if asks := r.events("ask"); asks != 1 {
		t.Errorf("%d asks, want 1", asks)
	}
}

// What the other run does while this one is on its way counts once it is home, and not before.
func TestAHoldThatEndsDuringAMoveIsSettledAtHome(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"landed", "failed", "canceled"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			g := newSignoffRig(t, "app")
			other := g.start(map[string]string{"other.txt": "other\n"}).tested()
			if how == "landed" {
				other.approved()
			}
			r := g.start(map[string]string{"app.txt": appLine3}).tested().toSignoff()
			r.approve("land after run " + other.id + " lands")
			head := r.head()
			r.leaveBox(head, "")
			switch how {
			case "landed":
				other.lands()
			case "failed":
				other.must(other.orch, "fail", "--why", "The API is gone.")
			case "canceled":
				if rec := call(t, g.h, http.MethodPost, "/api/workflow-runs/"+other.id+"/cancel", `{}`, sameOriginFetch); rec.Code/100 != 2 {
					t.Fatalf("cancel: %d %s", rec.Code, rec.Body)
				}
			}
			r.onTheWay()
			c, _ := r.startHome()
			r.onTheWay()
			r.arrive(c, head)
			g.reconcileHolds()
			if how == "landed" {
				r.at("signoff")
				if sent := r.lastSent(); r.hold() != "released" || !strings.Contains(sent, "Ship it") || !strings.Contains(sent, other.id) || r.events("ask") != 1 {
					t.Errorf("hold %s, %d asks; the orchestrator was told:\n%s", r.hold(), r.events("ask"), sent)
				}
				r.must(r.orch, "next", "--summary", "approved")
				r.lands()
				return
			}
			if status, at := r.step(); status != workflow.Waiting || at != "signoff" || r.hold() != "broken" || r.approvals() != 0 {
				t.Fatalf("the run is %s at %s, hold %s, %d approvals", status, at, r.hold(), r.approvals())
			}
			if who, owner := r.waitingOn(); who != "Zach" || !owner || r.events("ask") != 2 {
				t.Errorf("it waits on %q (owner %v) after %d asks, want its owner asked again", who, owner, r.events("ask"))
			}
		})
	}
}

// An approval with no hold comes home too: the run goes on without asking again.
func TestAnApprovalWithNoHoldSurvivesAMove(t *testing.T) {
	t.Parallel()
	g := newSignoffRig(t, "app")
	g.humanSignoff()
	r := g.start(map[string]string{"app.txt": appLine3}).tested().toSignoff()
	r.approve("")
	g.exec(`UPDATE workflow_runs SET resume_prompt = $2 WHERE id = $1`, r.id, moveNotice)
	head := r.head()
	r.leaveBox(head, "")
	c, prompt := r.startHome()
	says(t, prompt, "already approved, at commit "+head[:12], "nothing holds it", "Ship it", "main moved under this branch")
	r.arrive(c, head)
	r.at("signoff")
	r.must(r.orch, "next", "--summary", "approved")
	r.lands()
	if n := r.events("ask"); n != 1 {
		t.Errorf("%d asks, want 1", n)
	}
}

// What a run was approved for once it was home stands when another agent has to take over there: the
// commit it came home at says nothing of it.
func TestAnApprovalAtHomeOutlivesALostAgent(t *testing.T) {
	t.Parallel()
	g := newSignoffRig(t, "app")
	other := g.start(map[string]string{"other.txt": "other\n"})
	r := g.start(map[string]string{"app.txt": appLine3}).tested().toSignoff()
	r.approve("")
	head := r.head()
	r.leaveBox(head, "")
	c, _ := r.startHome()
	r.arrive(c, head)
	g.exec(`UPDATE signoff_changes SET sha = repeat('2', 40) WHERE run_id = $1`, r.id) // approved again there, at a later commit
	g.exec(`UPDATE workflow_runs SET continued_run_id = $2 WHERE id = $1`, r.id, other.id)

	if _, err := g.engine().AddInput(t.Context(), g.h.(*testServer).acct.ID, r.id, "Use the blue button."); err != nil {
		t.Fatal(err)
	}
	for sent := g.b.command(); ; sent = g.b.command() {
		if strings.Contains(string(sent.Args), "Use the blue button.") {
			failCommand(t, g.b, sent, "Agent not found: "+r.orch)
			break
		}
	}
	c, _ = r.startHome()
	r.arrive(c, "")
	if n := r.approvals(); n != 1 {
		t.Errorf("%d approvals to land on, want the one it has", n)
	}
	if n := countRows(t, g.d, `SELECT count(*) FROM workflow_run_events WHERE run_id = $1 AND kind = 'approval_ended'`, r.id); n != 0 {
		t.Error("its approval was ended")
	}
}

// humanSignoff has the sign-off step require an explicit approval before the run moves on.
func (g *signoffRig) humanSignoff() { g.t.Helper(); g.requireHuman(true) }

func (g *signoffRig) requireHuman(on bool) {
	g.t.Helper()
	g.exec(`UPDATE workflow_versions SET definition = jsonb_set(definition, '{steps,2,requireHumanSignoff}', to_jsonb($2::boolean)) WHERE workflow_id = $1`, g.wf, on)
}

// An approval is of one commit: at another one, or when it recorded none, it ends with the move, and
// the run needs a new one before it goes on.
func TestAnApprovalOfAnotherCommitEndsWithAMove(t *testing.T) {
	t.Parallel()
	another := strings.Repeat("1", 40)
	for _, tc := range []struct {
		name        string
		head, saved string // "" head: the approved commit
		unrecorded  bool
	}{
		{"another commit", another, "", false},
		{"uncommitted work saved", another, another, false},
		{"no commit recorded", "", "", true},
	} {
		for _, held := range []bool{true, false} {
			name := tc.name + ", no hold"
			if held {
				name = tc.name + ", held"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				g := newSignoffRig(t, "app")
				g.humanSignoff()
				other := g.start(map[string]string{"other.txt": "other\n"})
				r := g.start(map[string]string{"app.txt": appLine3}).toSignoff()
				hold := ""
				if held {
					hold = "land after run " + other.id + " lands"
				}
				r.approve(hold)
				if tc.unrecorded {
					g.exec(`UPDATE signoff_changes SET sha = '' WHERE run_id = $1`, r.id)
				}
				head := tc.head
				if head == "" {
					head = r.head()
				}
				r.leaveBox(head, tc.saved)
				c, prompt := r.startHome()
				says(t, prompt, "no longer stands", "ask for the sign-off again")
				if strings.Contains(prompt, "already approved") {
					t.Error("the new orchestrator is told the sign-off is approved")
				}
				if held {
					says(t, prompt, "land after run "+other.id)
				}
				r.arrive(c, head)
				g.reconcileHolds()
				r.at("signoff")
				if r.approvals() != 0 || r.events("approval_ended") != 1 {
					t.Errorf("%d approvals and %d approval_ended events, want none and one", r.approvals(), r.events("approval_ended"))
				}
				if held && r.hold() != "withdrawn" {
					t.Errorf("hold is %s, want withdrawn", r.hold())
				}
				if code, out := r.cli(r.orch, "next", "--summary", "approved"); code == 0 {
					t.Fatalf("the run went on with the old approval: %s", out)
				}
				g.requireHuman(false) // which refuses every skip
				if code, out := r.cli(r.orch, "skip", "--why", "it was approved"); code == 0 || !strings.Contains(out, "cannot skip this sign-off step") {
					t.Fatalf("skip on the old approval: %d %s", code, out)
				}
				g.humanSignoff()
				r.must(r.orch, "ask", "--note", "-")
				r.approve("")
				r.must(r.orch, "next", "--summary", "approved")
				r.at("land")
				if r.approvals() != 1 {
					t.Error("the new approval does not stand")
				}
			})
		}
	}
}

// A run that really moves on, goes back or ends still loses its hold, on its way home too.
func TestARunThatMovesOnGoesBackOrEndsLosesItsHold(t *testing.T) {
	t.Parallel()
	set := func(sql string) func(*v1Land) {
		return func(r *v1Land) { r.g.exec(`UPDATE workflow_runs SET `+sql+` WHERE id = $1`, r.id) }
	}
	for name, change := range map[string]func(*v1Land){
		"moved on":            set(`status = 'running', step = 3`),
		"went back":           set(`status = 'running', step = 0`),
		"runs at the step":    set(`status = 'running'`),
		"queued with no move": set(`status = 'queued'`),
		"queued, moved before the approval": func(r *v1Land) {
			r.g.exec(`INSERT INTO workflow_run_host_moves (run_id, account_id, at, from_host, to_host, kind, reason)
				SELECT id, account_id, now() - interval '1 hour', 'box-1', host, 'reschedule', 'earlier' FROM workflow_runs WHERE id = $1`, r.id)
			set(`status = 'queued'`)(r)
		},
		"sent back on its way": func(r *v1Land) {
			r.leaveBox(r.head(), "")
			set(`step = 0`)(r)
		},
		"failed on its way": func(r *v1Land) {
			r.leaveBox(r.head(), "")
			set(`status = 'failed', finished_at = now()`)(r)
		},
		"canceled on its way": func(r *v1Land) {
			r.leaveBox(r.head(), "")
			if rec := call(r.g.t, r.g.h, http.MethodPost, "/api/workflow-runs/"+r.id+"/cancel", `{}`, sameOriginFetch); rec.Code/100 != 2 {
				r.g.t.Fatalf("cancel: %d %s", rec.Code, rec.Body)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newSignoffRig(t, "app")
			other := g.start(map[string]string{"other.txt": "other\n"})
			r := g.start(map[string]string{"app.txt": appLine3}).toSignoff()
			r.approve("land after run " + other.id + " lands")
			change(r)
			g.reconcileHolds()
			if r.hold() != "withdrawn" || r.approvals() != 0 {
				t.Errorf("hold is %s with %d approvals, want withdrawn and none", r.hold(), r.approvals())
			}
		})
	}
}

// A notice that waited for the old orchestrator does not hide a person's answer from the new one.
func TestAMovedRunIsToldTheLatestReplyBesideANotice(t *testing.T) {
	t.Parallel()
	g := newSignoffRig(t, "app")
	r := g.start(map[string]string{"app.txt": appLine3})
	r.must(r.orch, "ask", "--note", "-")
	if code, out := r.answer(map[string]any{"text": "Use the blue one"}); code != http.StatusNoContent {
		t.Fatalf("reply: %d %s", code, out)
	}
	g.exec(`UPDATE workflow_runs SET resume_prompt = $2 WHERE id = $1`, r.id, moveNotice)
	r.leaveBox(r.head(), "")
	_, prompt := r.startHome()
	says(t, prompt, "Use the blue one", "main moved under this branch")
	if strings.Contains(prompt, "already approved") {
		t.Error("the new orchestrator is told of an approval there never was")
	}
}

// A run that moves keeps all three at once: the messages for its agents, its approval and its hold. A
// message its box has not taken goes along while the approval is held, and so does one held for a run
// whose hold is over and that waits for room to go on.
func TestAMovedRunKeepsItsMessagesItsApprovalAndItsHold(t *testing.T) {
	t.Parallel()
	for _, over := range []bool{false, true} {
		name := "still held"
		if over {
			name = "hold over, waiting for room"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newSignoffRig(t, "app")
			g.humanSignoff()
			other := g.start(map[string]string{"other.txt": "other\n"}).tested().approved()
			r := g.start(map[string]string{"app.txt": appLine3}).tested().toSignoff()
			r.approve("land after run " + other.id + " lands")
			head := r.head()
			r.onBox()
			g.exec(`INSERT INTO workspaces (host, id) VALUES ('box-1', 'ws-box')`)
			g.exec(`INSERT INTO agents (host, id, workspace_id, provider, status) VALUES ('box-1', $1, 'ws-box', 'claude', 'idle')`, r.orch)
			if over {
				g.exec(`UPDATE hosts SET lifecycle = 'draining' WHERE name = 'box-1'`) // being torn down, it has room for nothing
				other.lands()
				g.reconcileHolds()
				if n := countRows(t, g.d, `SELECT count(*) FROM workflow_runs WHERE id = $1 AND status = 'queued' AND resume_queued_at IS NOT NULL`, r.id); n != 1 || r.hold() != "released" {
					t.Fatalf("hold %s, %d runs wait for room; want it over and the run waiting", r.hold(), n)
				}
			}
			code, sent, msg := enqueue(t, g.h, "box-1", "op", `{"kind":"send_message","args":{"agentId":"`+r.orch+`","text":"Name the build after the river."}}`)
			if code != http.StatusAccepted {
				t.Fatal(msg)
			}
			held := countRows(t, g.d, `SELECT count(*) FROM workflow_run_held_commands WHERE command_id = $1 AND run_id = $2`, sent.ID, r.id)
			if (held == 1) != over {
				t.Fatalf("%d messages held for room", held)
			}

			r.goesHome(head, "")
			if s := countRows(t, g.d, `SELECT count(*) FROM commands WHERE id = $1 AND status = 'succeeded' AND result->>'runId' = $2`, sent.ID, r.id); s != 1 {
				t.Error("the sender is not told that the run has the message")
			}
			if !over {
				r.onTheWay()
			}
			c, prompt := r.startHome()
			says(t, prompt, "already approved, at commit "+head[:12], "Ship it")
			r.arrive(c, head)
			if n := countRows(t, g.d, `SELECT count(*) FROM commands WHERE host = 'host-1' AND kind = 'send_message' AND args->>'agentId' = $1
				AND args->>'text' LIKE '%Name the build after the river.%'`, r.orch); n != 1 {
				t.Errorf("the new orchestrator is sent the message %d times, want once", n)
			}
			if !over {
				if status, at := r.step(); status != workflow.Waiting || at != "signoff" || r.hold() != "waiting" || r.needsYou() != 0 {
					t.Fatalf("back home the run is %s at %s, hold %s, needs its owner %d times", status, at, r.hold(), r.needsYou())
				}
				other.lands()
			}
			r.at("signoff")
			r.must(r.orch, "next", "--summary", "approved")
			r.lands()
			if asks := r.events("ask"); asks != 1 || r.events("approval_ended") != 0 {
				t.Errorf("%d asks and %d ended approvals, want one ask and none", asks, r.events("approval_ended"))
			}
		})
	}
}
