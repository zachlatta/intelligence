package web

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

const movedHead = "1111111111111111111111111111111111111111"

// onBox makes the run's computer a burst devbox, with host-2 its home.
func (f *quotaRun) onBox() {
	f.t.Helper()
	keyOf(f.t, f.h, "host-2")
	f.exec(`INSERT INTO hosts (name, last_seen) VALUES ('host-2', now()) ON CONFLICT (name) DO NOTHING`)
	f.exec(`UPDATE hosts SET projects = '[{"directory":"/w/app","name":"app","kind":"git"}]', features = array_append(features, 'run_handovers') WHERE name = 'host-2'`)
	f.exec(`UPDATE hosts SET ephemeral = true WHERE name = 'host-1'`)
}

// goesHome moves the run home from the box, with its work saved, and returns what waits for the agent
// that starts there: what it starts with, and the inputs it is then sent.
func (f *quotaRun) goesHome() string {
	f.t.Helper()
	f.exec(`INSERT INTO run_handovers (account_id, run_id, from_host, branch, head, started_at, stored_at)
		SELECT account_id, id, host, branch, $2, now(), now() FROM workflow_runs WHERE id = $1`, f.id, movedHead)
	if err := f.e.EvacuateFromDevbox(f.t.Context(), f.h.acct.ID, f.id, "the devbox is at its cap"); err != nil {
		f.t.Fatal(err)
	}
	if got := needsValue[string](f.t, f.h.d, `SELECT status || ' on ' || host FROM workflow_runs WHERE id = $1`, f.id); got != "queued on host-2" {
		f.t.Fatalf("the run is %s, want queued on host-2", got)
	}
	return needsValue[string](f.t, f.h.d, `SELECT resume_prompt || coalesce((SELECT string_agg(e.text, E'\n' ORDER BY e.id) FROM workflow_run_events e
		WHERE e.run_id = r.id AND e.kind = 'input' AND NOT EXISTS (SELECT 1 FROM workflow_run_input_deliveries d WHERE d.event_id = e.id)), '')
		FROM workflow_runs r WHERE r.id = $1`, f.id)
}

// What came during a quota recovery goes home with the run, once, whether its agent on the box was yet to
// be woken for it or the wake-up had not reached it. The wake-up itself is for that agent alone.
func TestARunInQuotaRecoveryTakesItsMessagesHome(t *testing.T) {
	t.Parallel()
	for name, woken := range map[string]bool{"before the wake-up": false, "with the wake-up on its way": true} {
		for what, send := range map[string]func(f *quotaRun) []string{
			"nothing": func(*quotaRun) []string { return nil },
			"a reply": func(f *quotaRun) []string {
				if err := f.e.Reply(t.Context(), f.h.acct.ID, f.id, "Check the stored receipt"); err != nil {
					t.Fatal(err)
				}
				return []string{"Check the stored receipt"}
			},
			"a reply and an input": func(f *quotaRun) []string {
				if err := f.e.Reply(t.Context(), f.h.acct.ID, f.id, "Check the stored receipt"); err != nil {
					t.Fatal(err)
				}
				if _, err := f.e.AddInput(t.Context(), f.h.acct.ID, f.id, "Inspect receipt B"); err != nil {
					t.Fatal(err)
				}
				return []string{"Check the stored receipt", "Inspect receipt B"}
			},
		} {
			t.Run(name+", "+what, func(t *testing.T) {
				f := newQuotaRun(t, true)
				f.pass()
				f.phase("waiting")
				sent := send(f)
				if woken {
					f.meter(10)
					f.pass()
					f.phase("resumed")
				}
				f.onBox()
				told := f.goesHome()
				for _, text := range sent {
					if n := strings.Count(told, text); n != 1 {
						t.Errorf("the agent at home is told %q %d times, want once: %q", text, n, told)
					}
				}
				if strings.Contains(told, "after quota recovery") || len(sent) == 0 && told != "" {
					t.Errorf("the agent at home is told to go on in the session on the box: %q", told)
				}
			})
		}
	}
}

// A run that leaves its box has no use for its agent's quota there. An answer goes to the agent at home, as
// for any run that leaves, and begins no recovery.
func TestNoQuotaRecoveryBeginsForARunLeavingItsBox(t *testing.T) {
	t.Parallel()
	f := newQuotaRun(t, true)
	f.move("first", `{"move":"ask","note":"Open the account.","forStep":"finish","blockedBy":"other","why":"an account"}`, 200)
	f.exec(`UPDATE workflow_run_events SET at = (SELECT created_at FROM workflow_runs) WHERE kind = 'ask'`) // before its quota ran out
	f.onBox()
	f.exec(`UPDATE workflow_runs SET burst_barred = 'returned' WHERE id = $1`, f.id)
	if err := f.e.Reply(t.Context(), f.h.acct.ID, f.id, "The account is open."); err != nil {
		t.Fatal(err)
	}
	f.pass()
	if got := needsValue[string](t, f.h.d, `SELECT status || coalesce(' ' || orchestrator_recovery::text, '') FROM workflow_runs WHERE id = $1`, f.id); got != "running" {
		t.Errorf("the run is %s, want it only leaving", got)
	}
	f.noWake()
	if told := f.goesHome(); strings.Count(told, "The account is open.") != 1 {
		t.Errorf("the agent at home is told %q, want the answer once", told)
	}
}

// The agent that takes over at home once the quota is used up there is not the one that started from the
// saved work: it does not undo what was committed since.
func TestAQuotaHandoffAtHomeKeepsWhatWasCommittedThere(t *testing.T) {
	t.Parallel()
	f := newQuotaRun(t, false)
	f.exec(`INSERT INTO run_handovers (account_id, run_id, from_host, branch, head, saved_commit, started_at, stored_at, collected_at)
		SELECT account_id, id, 'box-1', branch, $2, $2, now(), now(), now() FROM workflow_runs WHERE id = $1`, f.id, movedHead)
	f.exec(`INSERT INTO workflow_run_host_moves (run_id, account_id, at, from_host, to_host, kind, reason)
		SELECT id, account_id, now(), 'box-1', host, 'reschedule', 'the devbox is at its cap' FROM workflow_runs WHERE id = $1`, f.id)
	f.boundaryCall("")
	f.pass()
	f.clock.Add(2 * time.Minute)
	f.pass()
	succeed(t, f.b, f.b.command(), "{}") // archived
	f.rep.Paseo.Agents = f.rep.Paseo.Agents[1:]
	f.clock.Add(time.Second)
	f.pass()
	create := f.b.command()
	var a hostclient.CreateAgentArgs
	if create.Kind != hostclient.CreateAgentKind || json.Unmarshal(create.Args, &a) != nil {
		t.Fatalf("got %s %s, want another agent", create.Kind, create.Args)
	}
	succeed(t, f.b, create, `{"agentId":"second","workspaceId":"work"}`)
	f.clock.Add(time.Second)
	f.rep.Paseo.Agents = append(f.rep.Paseo.Agents, hostclient.Agent{ID: "second", WorkspaceID: "work", Status: "idle", Provider: a.Provider, Model: a.Model})
	f.pass()
	f.phase("replaced")
	var turn hostclient.AgentArgs
	if msg := f.b.command(); msg.Kind != hostclient.SendMessageKind || json.Unmarshal(msg.Args, &turn) != nil {
		t.Fatalf("got %s, want the first message to the new agent", msg.Kind)
	}
	if strings.Contains(turn.Text, "git reset --soft") {
		t.Error("the new agent is told to undo the commits since the move")
	}
	if !strings.Contains(turn.Text, movedHead[:12]) || !strings.Contains(turn.Text, "commit hooks") {
		t.Error("the new agent is not told of the commit that the hooks have not checked")
	}
}

// waitsForClient has run come home with saved work that host-1's client cannot start it from yet.
func waitsForClient(t *testing.T, exec func(sql string, args ...any), run string) {
	t.Helper()
	exec(`UPDATE hosts SET features = array_remove(features, 'run_handovers') WHERE name = 'host-1'`)
	exec(`INSERT INTO run_handovers (account_id, run_id, from_host, branch, head, bytes, started_at, stored_at)
		SELECT account_id, id, 'box-1', 'wf-work', $2, 1, now(), now() FROM workflow_runs WHERE id = $1`, run, movedHead)
}

// A run that waits for its host's client to update would not start with room, so the queue holds for it no
// more than for any other that waits for something else.
func TestTheQueueDoesNotHoldForARunThatWaitsForItsHostsClient(t *testing.T) {
	t.Parallel()
	r := newOverdueRig(t, 9*gib, 4500<<20)
	r.pass(overdue)
	small := startRun(t, r.h, r.small, "waits for the overdue run")
	r.want(small, "queued", "the queue holds for")
	waitsForClient(t, func(sql string, args ...any) { ownerExec(t, r.d, sql, args...) }, r.head)
	r.pass(2 * time.Minute)
	r.want(r.head, "queued", "host client to update")
	r.want(small, "starting")
}

// The bot of a run that waits long at home is told where the work from the devbox is: not on that computer.
func TestABotIsToldWhereTheWorkOfAMovedRunIs(t *testing.T) {
	t.Parallel()
	r := newLongWaitRig(t)
	run := launchBotRun(t, r.h, keyOf(t, r.h, "host-1"), r.turn, r.wf, "Pick a title", "idem-1")
	r.asks(run, "orch-1")
	r.answered(run)
	waitsForClient(t, func(sql string, args ...any) { ownerExec(t, r.d, sql, args...) }, run)
	r.clock.Add(31 * time.Minute)
	text := r.wantTold(run, 1, "after 31 minutes")[0]
	if !strings.Contains(text, "intelligence workflow saved-work --run "+run) {
		t.Errorf("the message does not say where the saved work is: %s", text)
	}
	if strings.Contains(text, "not pushed stay on") {
		t.Errorf("the message says that the work is on host-1: %s", text)
	}
}

// The page that sends an agent a message is what puts the owner on record as its sender, and the run that
// takes it home keeps that record.
func TestAMessageFromTheTranscriptPageGoesHomeAsTheOwners(t *testing.T) {
	t.Parallel()
	f := newQuotaRun(t, true)
	agent := needsValue[string](t, f.h.d, `SELECT orchestrator_id FROM workflow_runs WHERE id = $1`, f.id)
	if rec := call(t, f.h, http.MethodPost, "/api/hosts/host-1/commands", `{"kind":"send_message","args":{"agentId":"`+agent+`","text":"`+preApprovalInput+`"}}`, sameOriginFetch); rec.Code != http.StatusAccepted {
		t.Fatalf("message = %d %s", rec.Code, rec.Body)
	}
	f.onBox()
	f.goesHome()
	if got := needsValue[string](t, f.h.d, `SELECT string_agg(concat_ws(' ', caller->>'kind', caller->>'id', (caller->>'session_id' <> '')::text, text), ', ')
		FROM workflow_run_events WHERE run_id = $1 AND kind = 'input'`, f.id); got != "browser "+f.h.acct.Username+" true "+preApprovalInput {
		t.Errorf("the input that went home is %q, want the owner's from the browser", got)
	}
}
