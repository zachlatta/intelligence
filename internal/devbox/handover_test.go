package devbox_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/devbox"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

const savedHead = "1111111111111111111111111111111111111111"

func (f *fixture) str(sql string, args ...any) (v string) {
	f.t.Helper()
	if err := f.d.Owner.QueryRow(context.Background(), `SELECT coalesce((`+sql+`)::text, '')`, args...).Scan(&v); err != nil {
		f.t.Fatalf("%s: %v", sql, err)
	}
	return v
}

// saveCommand is the last devbox_save_branch queued for run, which must have one.
func (f *fixture) saveCommand(run string) string {
	f.t.Helper()
	id := f.str(`SELECT id FROM commands WHERE kind = $1 AND run_id = $2 ORDER BY created_at DESC LIMIT 1`, hostclient.DevboxSaveBranchKind, run)
	if id == "" {
		f.t.Fatal("no devbox_save_branch is queued")
	}
	return id
}

func (f *fixture) saves(run string) string {
	return f.str(`SELECT count(*) FROM commands WHERE kind = $1 AND run_id = $2`, hostclient.DevboxSaveBranchKind, run)
}

// saved has the box answer command with run's work, as a store request leaves it.
func (f *fixture) saved(run, command, savedCommit string, at time.Time) {
	f.t.Helper()
	f.exec(`WITH h AS (INSERT INTO run_handovers (account_id, run_id, command_id, from_host, branch, head, saved_commit, bytes, sha256, started_at, stored_at)
			SELECT account_id, id, $2, host, branch, $3, $4, 6, repeat('0', 64), $5, $5 FROM workflow_runs WHERE id = $1 RETURNING id, account_id)
		INSERT INTO run_handover_chunks (handover_id, seq, account_id, sealed) SELECT id, 0, account_id, 'sealed' FROM h`,
		run, command, savedHead, savedCommit, at)
	f.exec(`UPDATE commands SET status = 'succeeded', finished_at = $2 WHERE id = $1`, command, at)
}

// failed has the box answer run's last save with a failure, its branch at savedHead.
func (f *fixture) failed(run string, at time.Time) {
	f.t.Helper()
	f.exec(`UPDATE commands SET status = 'failed', error = 'the server was away', finished_at = $2, result = $3 WHERE id = $1`,
		f.saveCommand(run), at, `{"handoverHead":"`+savedHead+`"}`)
}

// capRig is a box one wipe budget (2 minutes) before its hard cap, with a run at work on it.
type capRig struct {
	*fixture
	now  time.Time
	eng  *workflow.Engine
	rec  *devbox.Reconciler
	inst devbox.Instance
	run  string
}

func newCapRig(t *testing.T) *capRig {
	t.Helper()
	r := &capRig{fixture: setup(t), now: t0}
	now := func() time.Time { return r.now }
	fp := devbox.NewFakeProvider("hetzner_auction")
	fp.Now = now
	r.eng = workflow.NewEngine(r.d.Owner, now)
	r.rec = &devbox.Reconciler{DB: r.d.Owner, Providers: map[string]devbox.Provider{"hetzner_auction": fp}, Runs: r.eng, Now: now}
	inst, err := r.rec.Provision(t.Context(), r.accountID, "devbox-cap-1", devbox.Spec{Provider: "hetzner_auction", ProductID: "auc-64",
		Location: "fsn1", CPUs: 6, RAMGiB: 64, DiskGB: 1024, HourlyUSD: 0.18, MonthlyUSD: 111}, devbox.ProvisionOpts{})
	if err != nil {
		t.Fatal(err)
	}
	r.inst = inst
	r.exec(`UPDATE workflow_versions SET definition = $2 WHERE workflow_id = $1`, r.workflow, fmt.Sprintf(loginsDef, "seed-host"))
	r.exec(`UPDATE hosts SET projects = '[{"directory":"/w/app","name":"app","kind":"git"}]' WHERE name = 'seed-host'`)
	r.markReady(inst.HostName, r.now)
	r.run = r.insertRun(inst.HostName, "running", r.now)
	r.exec(`UPDATE workflow_runs SET repo = '/w/app', project_selected = true, branch = 'wf-work', workspace_id = 'ws-1', orchestrator_id = 'orch-1' WHERE id = $1`, r.run)
	r.now = t0.Add(8*time.Hour - 2*time.Minute)
	return r
}

// tick is one reconcile, after more time.
func (r *capRig) tick(after time.Duration) {
	r.t.Helper()
	r.now = r.now.Add(after)
	if err := r.rec.Reconcile(r.t.Context()); err != nil {
		r.t.Fatal(err)
	}
}

func (r *capRig) want(run, box string) {
	r.t.Helper()
	if got := r.str(`SELECT status || ' on ' || host FROM workflow_runs WHERE id = $1`, r.run); got != run {
		r.t.Errorf("the run is %s, want %s", got, run)
	}
	if got := r.str(`SELECT state FROM devbox_instances WHERE id = $1`, r.inst.ID); got != box {
		r.t.Errorf("the box is %s, want %s", got, box)
	}
}

func (r *capRig) lastEvent(kind string) string {
	return r.str(`SELECT text FROM workflow_run_events WHERE run_id = $1 AND kind = $2 ORDER BY id DESC LIMIT 1`, r.run, kind)
}

func (r *capRig) wantIn(what, text string, words ...string) {
	r.t.Helper()
	for _, w := range words {
		if !strings.Contains(text, w) {
			r.t.Errorf("%s = %q, want it to say %q", what, text, w)
		}
	}
}

// A run whose project no permanent host has is canceled as soon as its work is saved, saying why and
// where the work is, and the host it would have gone to may read it.
func TestARunNoHostCanTakeKeepsItsSavedWork(t *testing.T) {
	t.Parallel()
	r := newCapRig(t)
	r.exec(`UPDATE workflow_runs SET repo = '/w/only-here' WHERE id = $1`, r.run)
	r.tick(0)
	r.saved(r.run, r.saveCommand(r.run), "", r.now)
	r.tick(30 * time.Second)
	r.want("canceled on devbox-cap-1", "deleted")
	r.wantIn("the cancel", r.lastEvent("cancel"), "seed-host does not report /w/only-here. Its work is saved in Intelligence", "saved-work --run "+r.run)
	if w, err := r.eng.LoadHandover(t.Context(), r.accountID, r.run, "seed-host", ""); err != nil || w.Head != savedHead {
		t.Errorf("seed-host reads %q, %v, want the saved work", w.Head, err)
	}
	if _, err := r.eng.LoadHandover(t.Context(), r.accountID, r.run, r.inst.HostName, ""); err == nil {
		t.Error("the box may read it")
	}
}

// A save that fails once is asked for again within the budget, and the run goes home.
func TestAFailedSaveIsTriedAgain(t *testing.T) {
	t.Parallel()
	r := newCapRig(t)
	r.tick(0)
	r.failed(r.run, r.now)
	r.tick(5 * time.Second)
	r.want("running on devbox-cap-1", "draining")
	if n := r.saves(r.run); n != "1" {
		t.Errorf("%s saves right after a failure, want a pause first", n)
	}
	r.wantIn("the run's event", r.lastEvent("devbox_save"), "Attempt 1", "the server was away", "Trying again", "nothing is pushed")
	r.tick(25 * time.Second)
	if n := r.saves(r.run); n != "2" {
		t.Fatalf("%s saves, want a second", n)
	}
	r.saved(r.run, r.saveCommand(r.run), "", r.now)
	r.tick(30 * time.Second)
	r.want("queued on seed-host", "deleted")
}

// A box that never answers one attempt is asked again before the budget is over.
func TestAHungSaveLeavesTimeForAnother(t *testing.T) {
	t.Parallel()
	r := newCapRig(t)
	r.tick(0)
	r.exec(`UPDATE commands SET status = 'running' WHERE id = $1`, r.saveCommand(r.run))
	r.tick(30 * time.Second)
	r.tick(31 * time.Second)
	r.tick(20 * time.Second)
	if n := r.saves(r.run); n != "2" {
		t.Errorf("%s saves, want a second after the first hung", n)
	}
}

// When no save works, the run stops saying where its work is, and the wipe starts on time.
func TestARunWhoseWorkIsNeverSavedStopsAndTheWipeIsOnTime(t *testing.T) {
	t.Parallel()
	for name, fails := range map[string]bool{"fails": true, "hangs": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newCapRig(t)
			for i := range 4 { // to the last tick before the cap
				r.tick(time.Duration(min(i, 1)) * 30 * time.Second)
				if unfinished := r.str(`SELECT status FROM commands WHERE id = $1`, r.saveCommand(r.run)); fails && unfinished == "queued" {
					r.failed(r.run, r.now)
				}
				r.want("running on devbox-cap-1", "draining")
			}
			r.tick(30 * time.Second)
			if !r.now.Equal(r.inst.HardExpiresAt) {
				t.Fatalf("the clock is at %s, not at the cap", r.now)
			}
			r.want("canceled on devbox-cap-1", "deleted")
			r.wantIn("the cancel", r.lastEvent("cancel"), "devbox-cap-1", "wf-work", "goes when that devbox is deleted")
			if fails {
				r.wantIn("the cancel", r.lastEvent("cancel"), "the server was away", savedHead[:12])
			}
			if n := r.str(`SELECT count(*) FROM commands WHERE status IN ('queued', 'sent', 'running') AND kind = $1`, hostclient.DevboxSaveBranchKind); n != "0" {
				t.Errorf("%s saves still open after the run stopped", n)
			}
		})
	}
}

// A spend-cap teardown has one wipe budget from when it first held the wipe, asked or not.
func TestASpendCapTeardownIsBoundedForAnOlderClient(t *testing.T) {
	t.Parallel()
	r := newCapRig(t)
	r.exec(`UPDATE hosts SET features = array_remove(features, 'run_handovers') WHERE name = $1`, r.inst.HostName)
	r.now = t0.Add(time.Hour)
	r.exec(`UPDATE devbox_instances SET spend_cap_usd = 0.01 WHERE id = $1`, r.inst.ID)
	r.tick(0)
	r.want("running on devbox-cap-1", "draining")
	r.tick(90 * time.Second)
	r.want("running on devbox-cap-1", "draining")
	r.tick(30 * time.Second)
	r.want("canceled on devbox-cap-1", "deleted")
}

// A box whose client is older than handovers is asked for nothing: the run waits for its update,
// saying so, and moves if it comes in time.
func TestAnOlderClientOnTheBoxIsNeverAskedToPush(t *testing.T) {
	t.Parallel()
	r := newCapRig(t)
	r.exec(`UPDATE hosts SET features = array_remove(features, 'run_handovers') WHERE name = $1`, r.inst.HostName)
	r.tick(0)
	r.tick(30 * time.Second)
	r.want("running on devbox-cap-1", "draining")
	if n := r.str(`SELECT count(*) FROM commands WHERE host = $1`, r.inst.HostName); n != "0" {
		t.Errorf("an older client got %s commands", n)
	}
	r.wantIn("the run's event", r.lastEvent("devbox_save"), "host client to update", "nothing is pushed")
	if n := r.str(`SELECT count(*) FROM workflow_run_events WHERE run_id = $1 AND kind = 'devbox_save'`, r.run); n != "1" {
		t.Errorf("it was said %s times, want once", n)
	}
	r.exec(`UPDATE hosts SET features = array_append(features, 'run_handovers') WHERE name = $1`, r.inst.HostName)
	r.tick(30 * time.Second)
	r.saved(r.run, r.saveCommand(r.run), "", r.now)
	r.tick(10 * time.Second)
	r.want("queued on seed-host", "deleted")

	late := newCapRig(t)
	late.exec(`UPDATE hosts SET features = array_remove(features, 'run_handovers') WHERE name = $1`, late.inst.HostName)
	late.tick(0)
	late.tick(2 * time.Minute)
	late.want("canceled on devbox-cap-1", "deleted")
	late.wantIn("the cancel", late.lastEvent("cancel"), "older than the server", "wf-work", "devbox-cap-1")
}

// leaves are the ways a run goes home from a box that stays up: for a missing login, and to land.
var leaves = map[string]workflow.Move{
	"missing login": {Move: "fail", Why: "No login here.", BlockedBy: "credential"},
	"landing":       {Move: "next", Summary: "Sent."},
}

// leavingRig is a run leaving its box by move, its agent there idle as after its last turn. The box's
// client is older than handovers until updates.
type leavingRig struct {
	*loginsFixture
	rec *devbox.Reconciler
	run string
}

func newLeavingRig(t *testing.T, move workflow.Move) *leavingRig {
	t.Helper()
	f := newLogins(t)
	f.allow("example/app")
	f.landAfter("land")
	r := &leavingRig{loginsFixture: f, run: f.running("/w/app")}
	r.rec = &devbox.Reconciler{DB: f.d.Owner, Providers: map[string]devbox.Provider{"hetzner_auction": devbox.NewFakeProvider("hetzner_auction")},
		Runs: f.eng, Now: func() time.Time { return f.now }}
	f.exec(`UPDATE hosts SET features = array_remove(features, 'run_handovers') WHERE name = $1`, loginsBox)
	f.exec(`INSERT INTO workflow_run_events (run_id, account_id, at, kind, text) VALUES ($1, $2, $3, 'started', '')`, r.run, f.accountID, f.now)
	f.exec(`INSERT INTO workspaces (host, id) VALUES ($1, 'ws-1')`, loginsBox)
	f.exec(`INSERT INTO agents (host, id, workspace_id, provider, status) VALUES ($1, 'orch-1', 'ws-1', 'claude', 'idle')`, loginsBox)
	if _, err := f.eng.MoveRun(t.Context(), loginsBox, r.run, move); err != nil {
		t.Fatal(err)
	}
	return r
}

func (r *leavingRig) updates() {
	r.t.Helper()
	r.exec(`UPDATE hosts SET features = array_append(features, 'run_handovers') WHERE name = $1`, loginsBox)
}

// after is what the server's workers do once more time has passed, with every host reporting.
func (r *leavingRig) after(d time.Duration) {
	r.t.Helper()
	r.now = r.now.Add(d)
	r.exec(`UPDATE hosts SET last_seen = $1, report_received_at = $1 WHERE archived_at IS NULL`, r.now)
	ctx := r.t.Context()
	if err := errors.Join(r.eng.StartQueued(ctx), r.eng.ReconcileStalls(ctx), r.eng.RecoverInterruptions(ctx),
		r.eng.ReconcileModelWaits(ctx), r.rec.Reconcile(ctx)); err != nil {
		r.t.Fatal(err)
	}
}

// waits checks that the run is at work on its box, which is up and has been sent nothing that
// touches the run.
func (r *leavingRig) waits(when string) {
	r.t.Helper()
	if s := r.str(`SELECT status || ' on ' || host FROM workflow_runs WHERE id = $1`, r.run); s != "running on "+loginsBox {
		r.t.Fatalf("%s the run is %s, want waiting on its box", when, s)
	}
	if s := r.str(`SELECT state || coalesce(' idle since ' || idle_since, '') FROM devbox_instances WHERE host_name = $1`, loginsBox); s != "ready" {
		r.t.Errorf("%s the box is %s, want ready and in use", when, s)
	}
	if s := r.str(`SELECT string_agg(kind, ' ') FROM commands WHERE host = $1 AND kind <> $2`, loginsBox, hostclient.DevboxEnsureRepoKind); s != "" {
		r.t.Errorf("%s the box was sent %s", when, s)
	}
}

// While its box's client cannot save its work, a run that leaves waits there, past the time a save
// has and past the box's idle limit: it is not failed, nudged or marked stalled, the box stays up, and
// it says once why it waits. Once the client has updated, the box is asked, has its whole time, and the
// run goes home.
func TestARunLeavingAnOlderBoxWaitsForItsClient(t *testing.T) {
	t.Parallel()
	for name, m := range leaves {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newLeavingRig(t, m)
			for n := range 90 {
				r.after(time.Minute)
				r.waits(fmt.Sprintf("after %d minutes", n+1))
			}
			if n := r.str(`SELECT count(*) FROM workflow_run_events WHERE run_id = $1 AND kind = 'devbox_save'`, r.run); n != "1" {
				t.Errorf("it said %s times why it waits, want once", n)
			}
			said := r.str(`SELECT text FROM workflow_run_events WHERE run_id = $1 AND kind = 'devbox_save' LIMIT 1`, r.run)
			for _, want := range []string{"Waiting for " + loginsBox + "'s host client to update", "It is only on " + loginsBox, "wf-work", "the end of that devbox as its only limit"} {
				if !strings.Contains(said, want) {
					t.Errorf("it said %q, want %q", said, want)
				}
			}
			if strings.Contains(said, "until 20") {
				t.Errorf("it names a deadline: %q", said)
			}

			r.updates()
			r.after(0)
			for range 19 { // to 30 seconds before its time is over
				if r.str(`SELECT status FROM commands WHERE id = $1`, r.saveCommand(r.run)) == "queued" {
					r.failed(r.run, r.now)
				}
				r.after(30 * time.Second)
				r.on(r.run, loginsBox, "while its save fails")
				if s := r.status(r.run); s != workflow.Running {
					t.Fatalf("the run is %s with time left to save its work", s)
				}
			}
			if r.str(`SELECT status FROM commands WHERE id = $1`, r.saveCommand(r.run)) != "queued" {
				r.after(16 * time.Second)
			}
			r.arrives(r.run)
			r.on(r.run, "seed-host", "after its work was saved")
		})
	}
}

// A box whose client can save has its time from when it is first asked after the run set out: neither
// the wait for its client nor a save asked for before counts. Then the run stops, as any does.
func TestASaveHasItsWholeTimeFromTheFirstRequest(t *testing.T) {
	t.Parallel()
	for name, m := range leaves {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newLeavingRig(t, m)
			r.exec(`INSERT INTO commands (host, kind, run_id, args, status, error, created_at, expires_at, finished_at)
				VALUES ($1, $2, $3::text::uuid, jsonb_build_object('runId', $3::text), 'failed', 'an earlier stay', $4, $4, $4)`,
				loginsBox, hostclient.DevboxSaveBranchKind, r.run, r.now.Add(-time.Hour))
			for range 30 {
				r.after(time.Minute)
			}
			r.updates()
			r.after(0)
			asked := r.now
			for r.status(r.run) == workflow.Running && r.now.Before(asked.Add(time.Hour)) {
				if r.str(`SELECT status FROM commands WHERE id = $1`, r.saveCommand(r.run)) == "queued" {
					r.failed(r.run, r.now)
				}
				r.after(30 * time.Second)
			}
			if took := r.now.Sub(asked); r.status(r.run) != workflow.Failed || took != 10*time.Minute {
				t.Errorf("%s after the first request the run is %s, want failed at 10 minutes", took, r.status(r.run))
			}
			msg := r.str(`SELECT error FROM workflow_runs WHERE id = $1`, r.run)
			if !strings.Contains(msg, "the server was away") || !strings.Contains(msg, "It is only on "+loginsBox) {
				t.Errorf("error = %q, want why, and where its work is", msg)
			}
		})
	}
}

// The box's cap ends the wait for its client: the teardown is on time, and the run says where its
// work was.
func TestTheCapEndsTheWaitForAnOlderClient(t *testing.T) {
	t.Parallel()
	for name, m := range leaves {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newLeavingRig(t, m)
			end := r.now.Add(40 * time.Minute)
			r.exec(`UPDATE devbox_instances SET hard_expires_at = $2 WHERE host_name = $1`, loginsBox, end)
			for r.now.Before(end.Add(-30 * time.Second)) {
				r.after(30 * time.Second)
				if s := r.status(r.run); s != workflow.Running {
					t.Fatalf("the run is %s %s before the cap", s, end.Sub(r.now))
				}
			}
			r.after(30 * time.Second)
			if s := r.str(`SELECT r.status || ', box ' || d.state FROM workflow_runs r, devbox_instances d WHERE r.id = $1 AND d.host_name = $2`, r.run, loginsBox); s != "canceled, box deleted" {
				t.Errorf("at the cap the run is %s, want canceled, box deleted", s)
			}
			said := r.str(`SELECT text FROM workflow_run_events WHERE run_id = $1 AND kind = 'cancel'`, r.run)
			for _, want := range []string{"older than the server", "It is only on " + loginsBox, "wf-work"} {
				if !strings.Contains(said, want) {
					t.Errorf("the cancel says %q, want %q", said, want)
				}
			}
		})
	}
}

// A message that failed as the run set out is not sent again while the run waits on its box, whatever
// it leaves for: the agent, archived by its host, closed there or stopped with an error, has ended its
// last turn. On any other run the stall watchdog has it go on after two minutes.
func TestAFailedWakeUpIsNotSentAgainToARunLeavingItsBox(t *testing.T) {
	t.Parallel()
	for barred, m := range map[string]workflow.Move{
		"returned": leaves["missing login"], "landing": leaves["landing"], "scheduled_landing": leaves["landing"],
	} {
		for agent, ends := range map[string]string{
			"archived": `DELETE FROM agents WHERE host = $1`,
			"closed":   `UPDATE agents SET status = 'closed' WHERE host = $1`,
			"error":    `UPDATE agents SET status = 'error' WHERE host = $1`,
		} {
			t.Run(barred+", "+agent, func(t *testing.T) {
				t.Parallel()
				r := newLeavingRig(t, m)
				if barred == "scheduled_landing" {
					r.exec(`UPDATE workflow_runs SET burst_barred = 'scheduled_landing' WHERE id = $1 AND burst_barred = 'landing'`, r.run)
				}
				if got := r.str(`SELECT burst_barred FROM workflow_runs WHERE id = $1`, r.run); got != barred {
					t.Fatalf("the run leaves as %q, want %q", got, barred)
				}
				r.exec(`INSERT INTO commands (host, kind, args, status, error, created_at, sent_at, expires_at, finished_at)
					VALUES ($1, $2, '{"agentId":"orch-1","text":"Yes, the blue one."}', 'failed', 'the daemon was away', $3, $3, $3::timestamptz + interval '1 hour', $3)`,
					loginsBox, hostclient.SendMessageKind, r.now)
				r.exec(ends, loginsBox)
				for n := range 30 {
					r.after(time.Minute)
					if sent := r.str(`SELECT count(*) - 1 FROM commands WHERE host = $1 AND kind <> $2`, loginsBox, hostclient.DevboxEnsureRepoKind); sent != "0" {
						t.Fatalf("after %d minutes the box was sent %s", n+1, r.str(`SELECT kind || ': ' || left(args->>'text', 60) FROM commands WHERE host = $1 ORDER BY created_at DESC, id LIMIT 1`, loginsBox))
					}
					if s := r.str(`SELECT status || ' on ' || host FROM workflow_runs WHERE id = $1`, r.run); s != "running on "+loginsBox {
						t.Fatalf("after %d minutes the run is %s, want waiting on its box", n+1, s)
					}
				}
				r.updates()
				r.after(0)
				r.arrives(r.run)
				r.on(r.run, "seed-host", "after its work was saved")
			})
		}
	}
}

// Nothing reaches the agent of a run that is leaving its box, which has ended its last turn: a login
// that works again does not resume it, and what the run is sent waits for the agent at home.
func TestNothingWakesTheAgentOfARunLeavingItsBox(t *testing.T) {
	t.Parallel()
	r := newLeavingRig(t, leaves["landing"])
	r.exec(`INSERT INTO agent_interruptions (host, agent_id, seq, at, provider, reason, run_id, detected_at)
		VALUES ($1, 'orch-1', 7, $2, 'claude', 'login_expired', $3, $2)`, loginsBox, r.now, r.run)
	r.after(time.Minute)
	if s := r.str(`SELECT status FROM agent_interruptions`); s != "superseded" {
		t.Errorf("login recovery left the interruption %q, want superseded", s)
	}
	if _, err := r.eng.AddInput(t.Context(), r.accountID, r.run, "Use the blue button."); err != nil {
		t.Fatal(err)
	}
	if err := pgx.BeginFunc(t.Context(), r.d.Owner, func(tx pgx.Tx) error {
		return r.eng.MessageTx(t.Context(), tx, r.accountID, r.run, "Another run landed", "It changed the menu.")
	}); err != nil {
		t.Fatal(err)
	}
	r.after(time.Minute)
	r.waits("after a message")
	r.updates()
	r.after(0)
	r.arrives(r.run)
	if prompt := r.startsAtHome(r.run); !strings.Contains(prompt, "It changed the menu.") {
		t.Error("the agent at home is not told what came while the run waited")
	}
	if s := r.str(`SELECT args->>'text' FROM commands WHERE host = 'seed-host' AND kind = $1 AND args->>'agentId' = 'agent-home'`, hostclient.SendMessageKind); !strings.Contains(s, "Use the blue button.") {
		t.Errorf("the agent at home is sent %q, want the additional input", s)
	}
}

// A run that waited on another one as it set out for home is not put in its full box's queue when that
// one ends: it goes on waiting to leave, and the agent at home is told.
func TestARunLeavingItsBoxIsNotQueuedThereWhenItsWaitEnds(t *testing.T) {
	t.Parallel()
	r := newLeavingRig(t, leaves["landing"])
	r.after(time.Minute)
	other := r.queued("seed-host", "/w/app")
	r.exec(`UPDATE workflow_runs SET activity_waiting_on = $2 WHERE id = $1`, r.run, other)
	r.load(loginsBox, 95)
	if err := r.eng.Cancel(t.Context(), r.accountID, other); err != nil {
		t.Fatal(err)
	}
	if on := r.str(`SELECT activity_waiting_on FROM workflow_runs WHERE id = $1`, r.run); on != "" {
		t.Fatalf("it still waits on %q", on)
	}
	r.waits("once the other run ended")
	r.after(time.Minute)
	r.waits("a minute later")
	r.updates()
	r.after(0)
	r.arrives(r.run)
	if prompt := r.startsAtHome(r.run); !strings.Contains(prompt, "Run "+other) {
		t.Error("the agent at home is not told that the other run ended")
	}
}

// An answer to an ask made ahead, given while the run leaves its box for a missing login, goes to the
// agent at home.
func TestAnAnswerWhileARunLeavesItsBoxWaitsForHome(t *testing.T) {
	t.Parallel()
	f := newLogins(t)
	f.allow("example/app")
	f.landAfter("land")
	run := f.running("/w/app")
	for _, m := range []workflow.Move{{Move: "ask", Note: "Open the account.", ForStep: "land", BlockedBy: "other", Why: "an account"}, leaves["missing login"]} {
		if _, err := f.eng.MoveRun(t.Context(), loginsBox, run, m); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.eng.Reply(t.Context(), f.accountID, run, "The account is open."); err != nil {
		t.Fatal(err)
	}
	if n := f.str(`SELECT count(*) FROM commands WHERE host = $1 AND kind = $2`, loginsBox, hostclient.SendMessageKind); n != "0" {
		t.Error("the answer went to the agent on the box")
	}
	f.arrives(run)
	f.on(run, "seed-host", "after its work was saved")
	f.now = f.now.Add(time.Minute)
	f.load("seed-host", 5)
	f.pass()
	if prompt := f.str(`SELECT c.args->'agent'->>'prompt' FROM commands c JOIN workflow_runs r ON r.launch_command = c.id WHERE r.id = $1`, run); !strings.Contains(prompt, "The account is open.") {
		t.Error("the agent at home did not get the answer")
	}
}

// movesFail is an engine whose first moves fail.
type movesFail struct {
	*workflow.Engine
	left int
}

func (m *movesFail) EvacuateFromDevbox(ctx context.Context, account int64, run, reason string) error {
	if m.left--; m.left >= 0 {
		return errors.New("the database was away")
	}
	return m.Engine.EvacuateFromDevbox(ctx, account, run, reason)
}

// A move that fails after the save is tried again, and at the cap the run says its work is saved.
func TestAFailedMoveIsTriedAgainUntilTheCap(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		fails int
		run   string
	}{"once": {1, "queued on seed-host"}, "always": {99, "canceled on devbox-cap-1"}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newCapRig(t)
			r.rec.Runs = &movesFail{r.eng, c.fails}
			r.tick(0)
			r.saved(r.run, r.saveCommand(r.run), "", r.now)
			r.tick(30 * time.Second)
			r.want("running on devbox-cap-1", "draining")
			if c.fails == 1 {
				r.tick(30 * time.Second)
			} else {
				r.tick(90 * time.Second)
				r.wantIn("the cancel", r.lastEvent("cancel"), "saved in Intelligence", "wf-work", "saved-work --run "+r.run)
			}
			r.want(c.run, "deleted")
		})
	}
}

// A run that had started nothing on the box goes home with nothing to save, and starts there from
// the default branch.
func TestARunThatStartedNothingOnTheBoxStartsAfreshAtHome(t *testing.T) {
	t.Parallel()
	r := newCapRig(t)
	r.exec(`UPDATE hosts SET stream_id = gen_random_uuid(), connected = true, last_seen = $1, providers = $2::jsonb WHERE name = 'seed-host'`, r.now, finderProviders)
	r.exec(`UPDATE workflow_runs SET status = 'starting', workspace_id = '', orchestrator_id = '' WHERE id = $1`, r.run)
	r.tick(0)
	r.want("queued on seed-host", "deleted")
	if n := r.str(`SELECT count(*) FROM run_handovers WHERE collected_at IS NULL AND dropped_at IS NULL`); n != "0" {
		t.Errorf("%s handovers wait to be collected, with nothing to carry", n)
	}
	if err := r.eng.StartQueued(t.Context()); err != nil {
		t.Fatal(err)
	}
	if ws := r.startArgs(); ws.Handover != nil || ws.Base != "" || ws.Branch != "wf-work" {
		t.Errorf("it starts from %q, %+v on %q, want the default branch", ws.Base, ws.Handover, ws.Branch)
	}
}

func (f *fixture) lastStart() (id string, ws hostclient.CreateWorkspaceArgs) {
	f.t.Helper()
	id = f.str(`SELECT id FROM commands WHERE kind = $1 ORDER BY created_at DESC, attempts LIMIT 1`, hostclient.CreateWorkspaceKind)
	if id == "" {
		f.t.Fatal("no create_workspace is queued")
	}
	if err := json.Unmarshal([]byte(f.str(`SELECT args FROM commands WHERE id = $1`, id)), &ws); err != nil {
		f.t.Fatal(err)
	}
	return id, ws
}

func first(id string, _ hostclient.CreateWorkspaceArgs) string { return id }

func (r *capRig) startArgs() hostclient.CreateWorkspaceArgs { _, ws := r.lastStart(); return ws }

// atHome has the run queued on seed-host with its work saved, and seed-host up.
func (r *capRig) atHome(savedCommit string) {
	r.t.Helper()
	r.tick(0)
	r.saved(r.run, r.saveCommand(r.run), savedCommit, r.now)
	r.tick(10 * time.Second)
	r.want("queued on seed-host", "deleted")
	r.exec(`UPDATE hosts SET stream_id = gen_random_uuid(), connected = true, last_seen = now() + interval '1 hour', features = array_append(features, 'start_retry_keys'), providers = $1::jsonb WHERE name = 'seed-host'`,
		finderProviders) // host_status compares last_seen with the database's clock
}

func (r *capRig) start() {
	r.t.Helper()
	if err := r.eng.StartQueued(r.t.Context()); err != nil {
		r.t.Fatal(err)
	}
}

// answer has seed-host finish the start.
func (r *capRig) answer(status, errText string, res hostclient.CommandResult) {
	r.t.Helper()
	id, _ := r.lastStart()
	b, _ := json.Marshal(res)
	r.exec(`UPDATE commands SET status = $2, error = $3, result = $4, finished_at = $5 WHERE id = $1`, id, status, errText, b, r.now)
	if err := r.eng.CommandUpdated(r.t.Context(), id); err != nil {
		r.t.Fatal(err)
	}
}

func (r *capRig) chunks() string {
	return r.str(`SELECT count(*) FROM run_handover_chunks c JOIN run_handovers h ON h.id = c.handover_id WHERE h.run_id = $1`, r.run)
}

// The home host's start waits for its client to know handovers; the bundle goes once the host
// confirms the head, and the agent hears of the commit its hooks have not checked.
func TestTheHomeHostStartsFromTheSavedWorkOnceItCan(t *testing.T) {
	t.Parallel()
	r := newCapRig(t)
	r.atHome("2222222222222222222222222222222222222222")
	r.exec(`UPDATE hosts SET features = array_remove(features, 'run_handovers') WHERE name = 'seed-host'`)
	r.start()
	r.want("queued on seed-host", "deleted")
	r.wantIn("the queue's reason", r.str(`SELECT queue_reason FROM workflow_runs WHERE id = $1`, r.run), "seed-host's host client to update", "saved work")
	if err := r.eng.StartNow(t.Context(), r.accountID, r.run); err == nil || !strings.Contains(err.Error(), "to update") {
		t.Errorf("Start now = %v, want the same wait", err)
	}
	r.exec(`UPDATE hosts SET features = array_append(features, 'run_handovers') WHERE name = 'seed-host'`)
	r.start()
	ws := r.startArgs()
	if ws.Handover == nil || ws.Handover.Head != savedHead || ws.Base != "" {
		t.Fatalf("it starts from %q, %+v, want its saved work", ws.Base, ws.Handover)
	}
	r.wantIn("the prompt", ws.Agent.Prompt, "git reset --soft 222222222222^", "commit hooks", "Push nothing before")
	if r.chunks() != "1" {
		t.Error("the bundle was deleted before the home host had it")
	}
	r.answer("succeeded", "", hostclient.CommandResult{WorkspaceID: "ws-2", AgentID: "orch-2", HandoverHead: savedHead})
	r.want("running on seed-host", "deleted")
	if n := r.chunks(); n != "0" {
		t.Errorf("%s pieces of the bundle left after it was collected", n)
	}
	if by := r.str(`SELECT collected_by FROM run_handovers WHERE run_id = $1`, r.run); by != "seed-host" {
		t.Errorf("collected by %q", by)
	}
}

// A run that cannot start at home keeps its saved work and says where it is; a new version of its
// workflow does not run it again from the default branch.
func TestARunThatCannotStartAtHomeSaysWhereItsWorkIs(t *testing.T) {
	t.Parallel()
	for name, answer := range map[string]struct {
		status, err string
		res         hostclient.CommandResult
	}{
		"refused":     {"failed", "could not bring the run's saved work here: it arrived damaged", hostclient.CommandResult{}},
		"unconfirmed": {"succeeded", "", hostclient.CommandResult{WorkspaceID: "ws-2", AgentID: "orch-2"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newCapRig(t)
			r.atHome("")
			for range 4 * (1 + workflow.StartRetryLimit) {
				r.start()
				if s := r.str(`SELECT status FROM workflow_runs WHERE id = $1`, r.run); s == workflow.Failed {
					break
				}
				if ws := r.startArgs(); ws.Handover == nil {
					t.Fatalf("a start without the saved work: %+v", ws)
				}
				if r.str(`SELECT status FROM commands WHERE id = $1`, first(r.lastStart())) == "queued" {
					r.answer(answer.status, answer.err, answer.res)
				}
				r.now = r.now.Add(3 * time.Minute)
				if err := r.eng.RetryStarts(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			r.want("failed on seed-host", "deleted")
			r.wantIn("the run's error", r.str(`SELECT error FROM workflow_runs WHERE id = $1`, r.run), "saved work", "wf-work", savedHead[:12], "saved-work --run "+r.run)
			if r.chunks() != "1" {
				t.Error("the saved work is gone")
			}
			if err := r.eng.SweepHandovers(t.Context()); err != nil {
				t.Fatal(err)
			}
			if r.chunks() != "1" {
				t.Error("the sweep deleted the work of a run that just stopped")
			}
			retry, err := r.eng.RetryRun(t.Context(), r.accountID, r.run)
			if err != nil {
				t.Fatal(err)
			}
			r.wantIn("the retry's event", r.str(`SELECT text FROM workflow_run_events WHERE run_id = $1 AND kind = 'retry_of'`, retry), "without the failed run's saved work", r.run)
			r.now = r.now.Add(8 * 24 * time.Hour)
			if err := r.eng.SweepHandovers(t.Context()); err != nil {
				t.Fatal(err)
			}
			if n, why := r.chunks(), r.str(`SELECT dropped_why FROM run_handovers WHERE run_id = $1`, r.run); n != "0" || why != "expired" {
				t.Errorf("a week after the run ended: %s pieces, dropped %q", n, why)
			}
		})
	}
}

// Work that is no longer kept stops the run: it does not start from the default branch instead.
func TestARunWhoseSavedWorkIsGoneDoesNotStart(t *testing.T) {
	t.Parallel()
	r := newCapRig(t)
	r.atHome("")
	r.exec(`UPDATE run_handovers SET dropped_at = $2, dropped_why = 'expired' WHERE run_id = $1`, r.run, r.now)
	r.start()
	r.want("failed on seed-host", "deleted")
	r.wantIn("the run's error", r.str(`SELECT error FROM workflow_runs WHERE id = $1`, r.run), "no longer kept (expired)", "wf-work")
}

// The work of a run still waiting for its home host is kept however long that takes; an upload that
// never finished is not.
func TestSavedWorkIsKeptWhileTheRunIsNotHome(t *testing.T) {
	t.Parallel()
	r := newCapRig(t)
	r.atHome("")
	r.exec(`INSERT INTO run_handovers (account_id, run_id, from_host, started_at) SELECT account_id, id, 'devbox-cap-1', $2 FROM workflow_runs WHERE id = $1`, r.run, r.now)
	r.now = r.now.Add(30 * 24 * time.Hour)
	if err := r.eng.SweepHandovers(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := r.str(`SELECT count(*) FROM run_handovers WHERE run_id = $1`, r.run); n != "1" || r.chunks() != "1" {
		t.Errorf("%s handovers with %s pieces, want just the stored one, whole", n, r.chunks())
	}
}

// A run that misses a login, and whose work cannot be saved in the time it has, stops: its worktree
// stays, and it says where that is.
func TestAReturnWhoseWorkIsNeverSavedStops(t *testing.T) {
	t.Parallel()
	f := newLogins(t)
	f.allow("example/app")
	run := f.running("/w/app")
	asker := f.insertRun("seed-host", workflow.Succeeded, f.now) // steered into run, which owes it an answer
	f.exec(`UPDATE workflow_runs SET answer_expected = true WHERE id = $1`, asker)
	f.exec(`INSERT INTO workflow_run_answer_resolutions (run_id, account_id, kind, steered_to, reason, at) VALUES ($1, $2, 'steered', $3, '', $4)`,
		asker, f.accountID, run, f.now)
	if _, err := f.eng.MoveRun(t.Context(), loginsBox, run, workflow.Move{Move: "fail", Why: "No login here.", BlockedBy: "credential"}); err != nil {
		t.Fatal(err)
	}
	for range 19 {
		if f.str(`SELECT status FROM commands WHERE id = $1`, f.saveCommand(run)) == "queued" {
			f.failed(run, f.now)
		}
		f.now = f.now.Add(30 * time.Second)
		f.pass()
		f.on(run, loginsBox, "while its save fails")
		if s := f.status(run); s != workflow.Running {
			t.Fatalf("the run is %s before its time is up", s)
		}
	}
	f.now = f.now.Add(30 * time.Second)
	f.pass()
	if s := f.status(run); s != workflow.Failed {
		t.Fatalf("the run is %s, want failed", s)
	}
	msg := f.str(`SELECT error FROM workflow_runs WHERE id = $1`, run)
	for _, want := range []string{"login", loginsBox, "wf-work", savedHead[:12], "the server was away"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error = %q, want it to say %q", msg, want)
		}
	}
	if n := f.str(`SELECT count(*) FROM commands WHERE kind = 'archive_workspace'`); n != "0" {
		t.Error("the only copy of its work was archived")
	}
	if n := f.str(`SELECT count(*) FROM commands WHERE kind = 'stop_run_agents'`); n != "1" {
		t.Errorf("%s stops of its agents, want 1", n)
	}
	if n := f.str(`SELECT count(*) FROM workflow_run_events WHERE run_id = $1 AND kind = 'steer_unanswered'`, asker); n != "1" {
		t.Errorf("the run steered into it was told %s times that it is unanswered again, want once", n)
	}
}
