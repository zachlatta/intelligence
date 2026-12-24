package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// overdueRig is a 16 GiB host-1 on which another program holds memory: a run that was there before
// (2 GiB) is going, and a heavier one waits that would fit once that run ends, unless the other
// program holds too much for it.
type overdueRig struct {
	t           *testing.T
	d           dbtest.DB
	h           http.Handler
	b           *rawHost
	clock       *fakeClock
	outside     int64 // what the other program holds
	small       string
	going, head string
	agents      []string // the going runs' orchestrators, 2 GiB each
	away        bool     // host-1's stream is not heard of any more
}

// newOverdueRig has the other program hold outside, and the heavier run need needs.
func newOverdueRig(t *testing.T, outside, needs int64) *overdueRig {
	t.Helper()
	r := &overdueRig{t: t, d: dbtest.New(t), clock: &fakeClock{t: time.Now().UTC().Truncate(time.Minute)}, outside: outside}
	r.h = newServer(t, r.d, r.d.Owner, "v", func(c *Config) { c.Now = r.clock.Now; c.QueueInterval = time.Hour })
	r.b = sendReport(t, r.h, wfReport())
	heavy := namedWorkflow(t, r.h, "Heavy Task", "/w/heavy")
	pastRuns(t, r.d, heavy, needs)
	r.small = namedWorkflow(t, r.h, "Small Task", "/w/small")
	pastRuns(t, r.d, r.small, 2*gib)

	rawMinute(t, r.d, r.clock.Now(), 10, 16*gib, 16*gib-outside)
	r.going = startRun(t, r.h, r.small, "was here before")
	r.started(r.going, "orch-going")
	r.pass(time.Minute)
	r.head = startRun(t, r.h, heavy, "heavy run")
	r.want(r.head, "queued", "memory")
	return r
}

// started has run's workspace and orchestrator made, which uses 2 GiB from now on.
func (r *overdueRig) started(run, agent string) {
	r.t.Helper()
	if got := runField(r.t, r.h, run, "status"); got != "starting" {
		r.t.Fatalf("%s is %v, want it starting: %v", agent, got, runField(r.t, r.h, run, "queue_reason"))
	}
	succeed(r.t, r.b, r.b.command(), `{"workspaceId":"w-`+agent+`","agentId":"`+agent+`"}`)
	r.agents = append(r.agents, agent)
}

// ended ends run, whose orchestrator was agent.
func (r *overdueRig) ended(run, agent string) {
	r.t.Helper()
	if _, err := r.d.Owner.Exec(r.t.Context(), `UPDATE workflow_runs SET status = 'succeeded', finished_at = $2 WHERE id = $1`, run, r.clock.Now()); err != nil {
		r.t.Fatal(err)
	}
	for i, a := range r.agents {
		if a == agent {
			r.agents = append(r.agents[:i], r.agents[i+1:]...)
			break
		}
	}
}

// pass measures host-1 after d and runs a queue pass.
func (r *overdueRig) pass(d time.Duration) {
	r.t.Helper()
	r.clock.Add(d)
	at := r.clock.Now().Truncate(time.Minute)
	for _, a := range r.agents {
		if _, err := r.d.Owner.Exec(r.t.Context(), `INSERT INTO agent_minutes (host, agent_id, minute, mem_max) VALUES ('host-1', $1, $2, $3)`,
			a, at, int64(2*gib)); err != nil {
			r.t.Fatal(err)
		}
	}
	rawMinute(r.t, r.d, at, 10, 16*gib, 16*gib-r.outside-int64(len(r.agents))*2*gib)
	if !r.away {
		ownerExec(r.t, r.d, `UPDATE hosts SET last_seen = $1 WHERE name = 'host-1'`, r.clock.Now())
	}
	if err := workflow.NewEngine(r.d.Owner, r.clock.Now).StartQueued(r.t.Context()); err != nil {
		r.t.Fatal(err)
	}
}

func (r *overdueRig) want(run, status string, reason ...string) {
	r.t.Helper()
	got, why := runField(r.t, r.h, run, "status"), runField(r.t, r.h, run, "queue_reason").(string)
	if got != status {
		r.t.Fatalf("run is %v, want %s: %q", got, status, why)
	}
	for _, words := range reason {
		if !strings.Contains(why, words) {
			r.t.Fatalf("queue reason = %q, want it to say %q", why, words)
		}
	}
}

// overdue is past any bound on how long the queue lets later runs pass a waiting one.
const overdue = 2 * time.Hour

// A run that another program on the host keeps waiting was passed by every smaller run that came
// later, without end: the queue held only for one that runs started after it kept waiting. Now it is
// passed for a while, then the queue holds for it, and it starts as soon as the runs going leave room.
func TestTheQueueHoldsForARunThatHasWaitedLong(t *testing.T) {
	t.Parallel()
	r := newOverdueRig(t, 9*gib, 4500<<20) // 5 GiB free beside the going run, 7 without; 5% is kept
	for i := range 3 {                     // passed at first, as ever: smaller runs use the room meanwhile
		small, agent := startRun(t, r.h, r.small, fmt.Sprintf("passes %d", i)), fmt.Sprintf("orch-%d", i)
		r.started(small, agent)
		r.pass(time.Minute)
		r.want(r.head, "queued")
		r.ended(small, agent)
		r.pass(time.Minute)
	}

	r.pass(overdue)
	held := startRun(t, r.h, r.small, "comes after the bound")
	r.want(held, "queued", "the queue holds for", "Heavy run")
	r.pass(time.Minute)
	r.want(held, "queued", "the queue holds for", "Heavy run")
	r.want(r.head, "queued", "memory")

	r.ended(r.going, "orch-going")
	r.pass(time.Minute)
	r.want(r.head, "starting")
}

// The runs that had begun go ahead of new ones, but not for ever: one that comes back to the queue
// after a new run has waited its time there waits behind it, whether the new run fits yet or not.
func TestAnOverdueNewRunIsNotPassedByRunsThatHadBegun(t *testing.T) {
	t.Parallel()
	r := newOverdueRig(t, 9*gib, 4500<<20)
	begun := func(title string) string { // answered just now, and back in the queue
		t.Helper()
		id := startRun(t, r.h, r.small, title)
		r.want(id, "queued")
		if _, err := r.d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET workspace_id = 'w-' || id, orchestrator_id = 'o-' || id, resume_queued_at = $2, resume_prompt = 'go on' WHERE id = $1`,
			id, r.clock.Now()); err != nil {
			t.Fatal(err)
		}
		return id
	}
	r.pass(overdue)
	first := begun("had begun")
	r.pass(time.Minute)
	r.want(first, "queued", "the queue holds for", "Heavy run")
	light := startRun(t, r.h, createWorkflow(t, r.h, workflow.Starting), "a finder needs 1 GiB")
	r.want(light, "finding_project") // not held by a run that is itself held
	r.ended(light, "")

	// The new run fits now, and so does the one that had begun, but not both: the new run goes.
	r.ended(r.going, "orch-going")
	r.pass(time.Minute)
	r.want(r.head, "starting")
	r.want(first, "queued", "memory")
}

// The hold never freezes a host: with another program holding so much that the run would not fit
// even with every run gone, the smaller runs go on and the run's reason says so.
func TestTheQueueDoesNotHoldForARunThatCannotFit(t *testing.T) {
	t.Parallel()
	r := newOverdueRig(t, 9*gib, 6500<<20) // 7 GiB free with no run at all, less the 5% kept
	r.pass(overdue)
	r.want(r.head, "queued", "would not fit even with every run on host-1 gone")
	small := startRun(t, r.h, r.small, "goes on")
	r.want(small, "starting")
	r.ended(small, "")
	if _, err := r.d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET status = 'queued', finished_at = NULL WHERE id = $1`, small); err != nil {
		t.Fatal(err)
	}
	r.pass(time.Minute)
	r.want(small, "starting")

	// The other program lets go of some: now holding helps, and the next small run waits.
	r.ended(small, "")
	r.outside = 8 * gib
	r.pass(time.Minute)
	r.want(startRun(t, r.h, r.small, "waits its turn"), "queued", "the queue holds for", "Heavy run")
}

// Scheduled runs, approved, landing and watching ones, immediate ones, those started by hand and
// light runs go on past the hold, both as they come and from the queue.
func TestAHeldQueueStillStartsTheRunsThatNeverWaitForIt(t *testing.T) {
	t.Parallel()
	r := newOverdueRig(t, 9*gib, 4500<<20)
	r.pass(overdue)
	r.want(startRun(t, r.h, r.small, "an ordinary run"), "queued", "the queue holds for")

	code, _, schedule := createSchedule(t, r.h, sameOriginFetch,
		`{"workflowId":"`+r.small+`","name":"Check","input":"Check.","cron":"0 2 * * *","overlap":"allow"}`)
	if code != http.StatusCreated {
		t.Fatalf("create schedule = %d", code)
	}
	queued := func(title, set string) string { // a run waiting in the queue, set apart by set
		t.Helper()
		id := startRun(t, r.h, r.small, title)
		r.want(id, "queued")
		if _, err := r.d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET `+set+` WHERE id = $1`, id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	for name, make := range map[string]func() string{
		"scheduled, as it comes": func() string { return runScheduleNowAPI(t, r.h, schedule) },
		"scheduled, from the queue": func() string {
			return queued("scheduled", `schedule_id = '`+schedule+`'`)
		},
		"landing": func() string {
			id := queued("landing", `title = title`)
			if _, err := r.d.Owner.Exec(t.Context(), `INSERT INTO workflow_run_events (run_id, account_id, at, kind, text)
				SELECT id, account_id, now(), 'landed', '' FROM workflow_runs WHERE id = $1`, id); err != nil {
				t.Fatal(err)
			}
			return id
		},
		"immediate": func() string { return queued("immediate", `priority = 'immediate'`) },
		"by hand":   func() string { return queued("by hand", `started_by_hand = true`) },
		"light, as it comes": func() string {
			return startRun(t, r.h, createWorkflow(t, r.h, workflow.Starting), "a finder needs 1 GiB")
		},
	} {
		id := make()
		if runField(t, r.h, id, "status") == "queued" {
			r.pass(time.Minute)
		}
		if got := runField(t, r.h, id, "status"); got == "queued" {
			t.Errorf("%s waits behind the hold: %v", name, runField(t, r.h, id, "queue_reason"))
		}
		r.ended(id, "")
		r.pass(time.Minute)
		r.want(r.head, "queued")
	}
}

// A run that waits for something else than room, such as for its host to come back before it is woken or
// for a model, would not start with room either. The queue does not hold for it, however long it waits.
func TestTheQueueDoesNotHoldForARunThatWaitsForSomethingElse(t *testing.T) {
	t.Parallel()
	for why, waits := range map[string]func(r *overdueRig){
		"to reconnect before sending the wake": func(r *overdueRig) {
			r.away = true // a wake needs its stream; its measurements still come
			ownerExec(r.t, r.d, `UPDATE workflow_runs SET workspace_id = 'w-head', orchestrator_id = 'orch-head', resume_queued_at = $2, resume_prompt = 'go on' WHERE id = $1`,
				r.head, r.clock.Now())
		},
		"no longer exists": func(r *overdueRig) {
			ownerExec(r.t, r.d, `UPDATE workflow_versions SET definition = jsonb_set(definition, '{orchestrator}', '{"modelGroup":"gone_group"}')
				WHERE workflow_id = (SELECT workflow_id FROM workflow_runs WHERE id = $1)`, r.head)
		},
	} {
		t.Run(why, func(t *testing.T) {
			t.Parallel()
			r := newOverdueRig(t, 9*gib, 4500<<20)
			r.pass(overdue)
			small := startRun(t, r.h, r.small, "waits for the overdue run")
			r.want(small, "queued", "the queue holds for")
			waits(r)
			r.pass(2 * time.Minute)
			r.want(r.head, "queued", why)
			r.want(small, "starting")
		})
	}
}

// A run whose project finder ran, and whose orchestrator then failed to start, keeps its room for the
// retry and fails if that is not sent in time. So the retry goes out past the hold, whether the queue
// sends it when it is due or it is sent once it has waited its limit.
func TestAStartRetryOfARunThatHadBegunPassesTheHold(t *testing.T) {
	t.Parallel()
	for name, pass := range map[string]func(e *workflow.Engine, ctx context.Context) error{
		"from the queue": func(e *workflow.Engine, ctx context.Context) error {
			return errors.Join(e.RetryStarts(ctx), e.StartQueued(ctx))
		},
		"at its limit": (*workflow.Engine).RetryStarts,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newOverdueRig(t, 9*gib, 4500<<20)
			run := startRun(t, r.h, r.small, "its start fails")
			r.want(run, "starting")
			start := r.b.command()
			ownerExec(t, r.d, `UPDATE workflow_runs SET project_agent_id = 'finder-1' WHERE id = $1`, run)
			r.clock.Add(50 * time.Minute) // the heavier run is overdue
			if ack := r.b.call(hostclient.Frame{Type: hostclient.CommandUpdateFrame, Update: &hostclient.CommandUpdate{
				ID: start.ID, Status: hostclient.CommandFailed, Error: "workspace.create.request: paseo connection closed"}}); ack.Error != "" {
				t.Fatal(ack.Error)
			}
			e := workflow.NewEngine(r.d.Owner, r.clock.Now)
			for range 8 { // past the retry's limit
				r.clock.Add(time.Minute)
				rep := wfReport()
				if ack := r.b.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
					t.Fatal(ack.Error)
				}
				ownerExec(t, r.d, `INSERT INTO agent_minutes (host, agent_id, minute, mem_max) VALUES ('host-1', 'orch-going', $1, $2)`, r.clock.Now(), int64(2*gib))
				rawMinute(t, r.d, r.clock.Now(), 10, 16*gib, 5*gib)
				ownerExec(t, r.d, `UPDATE hosts SET last_seen = $1 WHERE name = 'host-1'`, r.clock.Now())
				if err := pass(e, t.Context()); err != nil {
					t.Fatal(err)
				}
				if runField(t, r.h, run, "start_retries") == float64(1) {
					r.want(run, "starting")
					r.want(r.head, "queued")
					r.want(startRun(t, r.h, r.small, "comes later"), "queued", "the queue holds for")
					return
				}
			}
			t.Fatalf("the retry was not sent: the run is %v, %v, %v", runField(t, r.h, run, "status"), runField(t, r.h, run, "queue_reason"), runField(t, r.h, run, "error"))
		})
	}
}
