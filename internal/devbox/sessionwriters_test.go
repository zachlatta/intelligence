package devbox_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/devbox"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// stop is a command that ends an agent of b's, created at at. It ends then too, unless it is unfinished.
func (b *uploadBox) stop(kind, status, result string, at time.Time) {
	b.t.Helper()
	b.exec(`INSERT INTO commands (host, kind, args, status, result, created_at, expires_at, sent_at, finished_at)
		VALUES ($1, $2, '{"agentId":"agent-1"}', $3, nullif($4, '')::jsonb, $5, $5::timestamptz + interval '1 hour', $5,
			CASE WHEN $3 IN ('succeeded', 'failed') THEN $5::timestamptz END)`, b.host, kind, status, result, at)
}

func (b *uploadBox) agentIs(status string) {
	b.t.Helper()
	b.exec(`UPDATE agents SET status = $2 WHERE host = $1`, b.host, status)
}

const unsettled = "last session upload: failed (an agent on the box may have written more since)"

// An upload counts only when it began after everything that writes sessions had stopped: one sent
// before that lacks their last lines. The box is asked again once they have, and wiped then.
func TestAnUploadBeforeTheWritersStoppedIsNotConfirmed(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		during func(b *uploadBox) // between the upload's start and its answer
		after  func(b *uploadBox) // before the next one
	}{
		"a stop still running": {
			during: func(b *uploadBox) { b.stop(hostclient.StopRunAgentsKind, "running", "", b.now) },
			after: func(b *uploadBox) {
				b.exec(`UPDATE commands SET status = 'succeeded', result = '{"stopRun":{"agents":1,"processes":0}}', finished_at = $2 WHERE host = $1 AND kind = 'stop_run_agents'`, b.host, b.now)
			},
		},
		"a stop that ended during it": {
			during: func(b *uploadBox) { b.stop(hostclient.CancelAgentKind, "succeeded", "{}", b.now.Add(10*time.Second)) },
		},
		"a stop that left an agent running": {
			during: func(b *uploadBox) {
				b.stop(hostclient.StopRunAgentsKind, "succeeded", `{"stopRun":{"agents":0,"processes":0,"notStopped":["\"helper\" (aaaaaaaa)"]}}`, b.now.Add(-time.Second))
				b.agentIs("running")
			},
			after: func(b *uploadBox) { b.agentIs("idle") },
		},
		"a cancel that failed": {
			during: func(b *uploadBox) {
				b.stop(hostclient.CancelAgentKind, "failed", "", b.now.Add(-time.Second))
				b.agentIs("running")
			},
			after: func(b *uploadBox) { b.agentIs("idle") },
		},
		"an agent at work": {
			during: func(b *uploadBox) { b.agentIs("running") },
			after:  func(b *uploadBox) { b.agentIs("idle") },
		},
		"an agent that worked during it": {
			during: func(b *uploadBox) {
				b.exec(`UPDATE agents SET updated_at = $2 WHERE host = $1`, b.host, b.now.Add(10*time.Second))
			},
		},
		"a message sent to an agent during it": {
			during: func(b *uploadBox) { b.stop(hostclient.SendMessageKind, "succeeded", "{}", b.now.Add(10*time.Second)) },
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := newUploadBox(t, devbox.ProvisionOpts{})
			b.tick(t0.Add(time.Minute))
			end := t0.Add(idleEnd)
			b.tick(end)
			b.waiting("asked")
			tc.during(b)
			b.answer(allSent)
			b.restart()
			b.tick(end.Add(30 * time.Second))
			b.held("sent too early", "1")
			if got := b.result(); got != unsettled {
				t.Fatalf("history says %q, want %q", got, unsettled)
			}
			b.now = end.Add(60 * time.Second)
			if tc.after != nil {
				tc.after(b)
			}
			b.tick(end.Add(90 * time.Second))
			b.held("asked again", "2")
			b.answer(allSent)
			b.restart()
			b.tick(end.Add(120 * time.Second))
			b.gone("sent after they stopped", "idle", unsettled+" | last session upload: sent (3 new lines, 1 session file)")
			b.wantTold("one early try")
		})
	}
}

// The state that waits is in the database: a server away between the answer and the wipe looks again
// at who has written since, and one that comes back with no time left tells the owner why.
func TestARestartBetweenTheUploadAndTheWipe(t *testing.T) {
	t.Parallel()
	b := newUploadBox(t, devbox.ProvisionOpts{HardLifetime: 2 * time.Hour})
	b.tick(t0.Add(time.Minute))
	b.tick(t0.Add(idleEnd))
	b.answer(allSent)
	b.agentIs("running")
	b.restart()
	b.tick(t0.Add(idleEnd + 10*time.Minute))
	b.held("written to while the server was away", "1")
	b.restart()
	b.tick(t0.Add(100 * time.Minute)) // one wipe budget before the hard end
	b.gone("no time left", "idle", unsettled)
	b.wantTold("no time left", "devbox-upload-1: wiped with agent sessions not in PDW | The agent sessions on devbox-upload-1 are not confirmed in PDW: "+
		"an agent on the box may have written more since. They can no longer be saved: the box is being wiped now.")
}

// A writer that never stops holds the box no longer than an upload that never works: the wipe starts
// when it always did, and the owner is told once.
func TestAWriterThatNeverStops(t *testing.T) {
	t.Parallel()
	b := newUploadBox(t, devbox.ProvisionOpts{HardLifetime: 2 * time.Hour})
	hard := t0.Add(2 * time.Hour)
	b.insertRun(uploadHost, "queued", t0) // work waits for it, so it is never idle
	b.agentIs("running")
	b.stop(hostclient.StopRunAgentsKind, "running", "", hard.Add(-35*time.Minute))
	for at := hard.Add(-35 * time.Minute); b.state() != "deleted"; at = at.Add(30 * time.Second) {
		if at.After(hard) {
			t.Fatal("kept past its hard end")
		}
		b.tick(at)
		b.answer(allSent)
		b.rec.WaitJobs()
	}
	if at, by := b.wipeStartedAt(), hard.Add(-20*time.Minute); at.After(by) {
		t.Fatalf("the wipe began at %s, want %s at the latest", at, by)
	}
	if ok := b.text(`SELECT deleted_at < hard_expires_at AND sessions_confirmed_at IS NULL FROM devbox_instances WHERE id = $1`, b.id); ok != "true" {
		t.Fatal("cancelled after the hard end, or confirmed")
	}
	if got := b.told(); len(got) != 1 || !strings.Contains(got[0], "may have written more since") {
		t.Fatalf("told %q, want one notice", got)
	}
}

// stuckRuns cannot end a run, and has no host to send it home to: a move that fails otherwise is tried
// again before the sessions are asked for (TestAMoveThatKeepsFailingLeavesTimeForTheUpload).
type stuckRuns struct{}

func (stuckRuns) CancelWithReason(context.Context, int64, string, string) error {
	return errors.New("locked")
}
func (stuckRuns) EvacuateFromDevbox(context.Context, int64, string, string) error {
	return &workflow.Refusal{Msg: "no other host has its project"}
}

// A run that could be neither moved nor ended can still be written to (a reply, the stall watchdog,
// Resume, a model that is back), so its box's sessions are not confirmed while it is there. It keeps
// the box no longer than its limit.
func TestARunLeftOnTheBoxIsAWriter(t *testing.T) {
	t.Parallel()
	for _, ends := range []bool{true, false} {
		t.Run(map[bool]string{true: "it ends", false: "it stays"}[ends], func(t *testing.T) {
			t.Parallel()
			b := newUploadBox(t, devbox.ProvisionOpts{HardLifetime: 2 * time.Hour})
			b.rec.Runs = stuckRuns{}
			hard := t0.Add(2 * time.Hour)
			run := b.insertRun(uploadHost, "running", t0)
			start := hard.Add(-35 * time.Minute)
			b.tick(start)
			b.waiting("the run is stuck")
			b.answer(allSent)
			b.tick(start.Add(30 * time.Second))
			b.held("a run is left", "1")
			if ends {
				b.exec(`UPDATE workflow_runs SET status = 'canceled', finished_at = $2 WHERE id = $1`, run, b.now)
			}
			b.tick(start.Add(90 * time.Second))
			b.held("asked again", "2")
			b.answer(allSent)
			b.tick(start.Add(120 * time.Second))
			if ends {
				b.gone("the run ended", "hard_lifetime", b.result())
				b.wantTold("the run ended")
				return
			}
			b.held("still there", "2")
			b.tick(hard.Add(-20 * time.Minute))
			b.rec.WaitJobs()
			if s := b.state(); s != "deleted" {
				t.Fatalf("one wipe budget before the hard end the box is %q", s)
			}
		})
	}
}

// Only a report that came after the box's answer, over a working link to its Paseo daemon, shows that no
// agent works: without the link a report lists none. Until then the box is looked at again each tick.
// After two minutes the try has failed like any other: the box is asked again, its owner is told once,
// and it is wiped when it always had to be.
func TestAnUploadWaitsForTheBoxToSayItsAgentsRest(t *testing.T) {
	t.Parallel()
	for name, unknown := range map[string]string{
		"disconnected, its agents gone": `UPDATE hosts SET connected = false, report_received_at = $2 WHERE name = $1`,
		"a report before the answer":    `UPDATE hosts SET report_received_at = $2::timestamptz - interval '1 second' WHERE name = $1`,
	} {
		for _, back := range []bool{true, false} {
			t.Run(name+map[bool]string{true: ", then it says", false: ", for good"}[back], func(t *testing.T) {
				t.Parallel()
				b := newUploadBox(t, devbox.ProvisionOpts{HardLifetime: 2 * time.Hour})
				b.tick(t0.Add(time.Minute))
				end := t0.Add(idleEnd)
				b.tick(end)
				b.answer(allSent)
				b.silent = true
				b.now = end.Add(20 * time.Second)
				if strings.Contains(name, "gone") {
					b.exec(`DELETE FROM workspaces WHERE host = $1`, b.host)
					b.exec(unknown, b.host, b.now)
				} else {
					b.exec(unknown, b.host, end)
				}
				b.tick(end.Add(30 * time.Second))
				b.held("no word of its agents", "1")
				b.restart()
				b.tick(end.Add(60 * time.Second))
				b.held("still none", "1")
				if back {
					b.exec(`UPDATE hosts SET connected = true, report_received_at = $2 WHERE name = $1`, b.host, b.now.Add(20*time.Second))
					b.tick(end.Add(90 * time.Second))
					b.gone("it said so", "idle", "last session upload: sent (3 new lines, 1 session file)")
					b.wantTold("it said so")
					return
				}
				const unseen = "last session upload: failed (the box has not said since what its agents do)"
				b.tick(end.Add(119 * time.Second))
				if got := b.result(); got != "" {
					t.Fatalf("history says %q before two minutes", got)
				}
				b.tick(end.Add(121 * time.Second))
				b.held("two minutes without a word", "1")
				if got := b.result(); got != unseen {
					t.Fatalf("history says %q, want %q", got, unseen)
				}
				b.wantTold("one failed try")
				b.tick(end.Add(181 * time.Second))
				b.held("asked again", "2")
				b.answer(allSent)
				b.tick(end.Add(302 * time.Second))
				b.held("no word again", "2")
				notYet := func(when string) {
					if got := b.told(); len(got) != 1 || !strings.HasPrefix(got[0], uploadHost+": agent sessions not saved yet") {
						t.Fatalf("%s: told %q, want the one notice", when, got)
					}
				}
				notYet("a second failed try")
				b.tick(t0.Add(100 * time.Minute)) // one wipe budget before the hard end
				b.gone("no time left", "idle", unseen+" | "+unseen)
				notYet("wiped")
				if got := b.text(`SELECT pdw_upload_problem FROM devbox_instances WHERE id = $1`, b.id); got != "the box has not said since what its agents do" {
					t.Fatalf("the box's problem is %q", got)
				}
			})
		}
	}
}

// With no time for another try, a box that has not said what its agents do is looked at until its wipe
// has to start: its word may still come.
func TestTheLastAnswerWaitsForTheBoxToSay(t *testing.T) {
	t.Parallel()
	b := newUploadBox(t, devbox.ProvisionOpts{HardLifetime: 2 * time.Hour})
	by := t0.Add(100 * time.Minute) // one wipe budget before the hard end
	b.tick(by.Add(-4 * time.Minute))
	b.waiting("asked")
	b.now = by.Add(-150 * time.Second)
	b.answer(allSent)
	b.silent = true
	b.exec(`UPDATE hosts SET connected = false WHERE name = $1`, b.host)
	b.tick(by.Add(-25 * time.Second))
	b.held("no word, and no time to ask again", "1")
	b.silent = false
	b.exec(`UPDATE hosts SET connected = true WHERE name = $1`, b.host)
	b.tick(by.Add(5 * time.Second))
	b.gone("it said so", "hard_lifetime", "last session upload: sent (3 new lines, 1 session file)")
	b.wantTold("it said so")
}

// stopping starts b's teardown at at with a run whose agents take a while to stop.
func (b *uploadBox) stopping(at time.Time) {
	b.t.Helper()
	run := b.insertRun(b.host, "running", t0)
	b.exec(`UPDATE workflow_runs SET orchestrator_id = 'orch-1', repo = '/w/only-here', project_selected = true WHERE id = $1`, run)
	b.tick(at)
	if n := b.text(`SELECT count(*) FROM commands WHERE host = $1 AND kind = 'stop_run_agents' AND status = 'queued'`, b.host); n != "1" {
		b.t.Fatalf("%s stops under way, want 1", n)
	}
}

func (b *uploadBox) stopped(at time.Time) {
	b.t.Helper()
	b.exec(`UPDATE commands SET status = 'succeeded', result = '{"stopRun":{"agents":1,"processes":0}}', sent_at = created_at, finished_at = $2
		WHERE host = $1 AND kind = 'stop_run_agents'`, b.host, at)
}

// A teardown that begins with two minutes for its upload waits for a stop of 31 seconds, whether the tick
// before that comes a moment early or late. The first try is then the one that is confirmed.
func TestALateTickDoesNotAskBeforeTheStopEnds(t *testing.T) {
	t.Parallel()
	for _, off := range []time.Duration{-5 * time.Millisecond, 5 * time.Millisecond, 3 * time.Second} {
		t.Run(off.String(), func(t *testing.T) {
			t.Parallel()
			b := newUploadBox(t, devbox.ProvisionOpts{HardLifetime: 2 * time.Hour})
			start := t0.Add(100 * time.Minute) // one wipe budget before the hard end
			b.stopping(start)
			b.tick(start.Add(30*time.Second + off))
			b.held("the stop is under way", "0")
			b.stopped(start.Add(34 * time.Second))
			b.tick(start.Add(60*time.Second + off))
			b.waiting("the stop has ended")
			b.answer(allSent)
			b.tick(start.Add(90*time.Second + off))
			b.gone("saved", "hard_lifetime", "last session upload: sent (3 new lines, 1 session file)")
			b.wantTold("saved")
		})
	}
}

// Close to the hard end the first try still waits one tick for a stop, if the one after that fits a try.
// Without room for one it is asked for at once: most lines are better than none.
func TestAStopCloseToTheHardEnd(t *testing.T) {
	t.Parallel()
	hard := t0.Add(2 * time.Hour)
	t.Run("a try fits", func(t *testing.T) {
		t.Parallel()
		b := newUploadBox(t, devbox.ProvisionOpts{HardLifetime: 2 * time.Hour})
		start := hard.Add(-100 * time.Second)
		b.stopping(start)
		b.held("the stop is under way", "0")
		b.stopped(start.Add(20 * time.Second))
		b.tick(start.Add(30 * time.Second))
		b.waiting("the stop has ended")
		b.answer(allSent)
		b.tick(start.Add(60 * time.Second))
		b.gone("saved", "hard_lifetime", "last session upload: sent (3 new lines, 1 session file)")
		b.wantTold("saved")
	})
	t.Run("none fits", func(t *testing.T) {
		t.Parallel()
		b := newUploadBox(t, devbox.ProvisionOpts{HardLifetime: 2 * time.Hour})
		b.stopping(hard.Add(-70 * time.Second))
		b.waiting("no time to wait")
	})
}

// With uploads turned off nothing is waited for: neither a stop nor a box's word.
func TestUploadsTurnedOffWhileTheBoxWaits(t *testing.T) {
	t.Parallel()
	t.Run("for a stop", func(t *testing.T) {
		t.Parallel()
		b := newUploadBox(t, devbox.ProvisionOpts{HardLifetime: 2 * time.Hour})
		start := t0.Add(100 * time.Minute)
		b.stopping(start)
		b.rec.SessionUploads = false
		b.restart()
		b.tick(start.Add(20 * time.Second))
		b.gone("uploads off", "hard_lifetime", "last session upload: skipped (session uploads are turned off on the server)")
		b.wantTold("uploads off", wipedOff)
	})
	t.Run("for its word", func(t *testing.T) {
		t.Parallel()
		b := newUploadBox(t, devbox.ProvisionOpts{})
		b.tick(t0.Add(time.Minute))
		end := t0.Add(idleEnd)
		b.tick(end)
		b.answer(allSent)
		b.silent = true
		b.exec(`UPDATE hosts SET connected = false WHERE name = $1`, b.host)
		b.rec.SessionUploads = false
		b.restart()
		b.tick(end.Add(30 * time.Second))
		b.gone("uploads off", "idle", "last session upload: failed (the box has not said since what its agents do)")
		if got := b.told(); len(got) != 1 {
			t.Fatalf("told %q, want one notice", got)
		}
	})
}

// A box that says it has no session files while an agent is being started on it may have some by now.
func TestABoxIsNotEmptyWhileAnAgentStartsOnIt(t *testing.T) {
	t.Parallel()
	b := newUploadBox(t, devbox.ProvisionOpts{})
	b.unseen()
	b.tick(t0.Add(time.Minute))
	end := t0.Add(idleEnd)
	b.tick(end)
	b.stop(hostclient.CreateWorkspaceKind, "running", "", end)
	b.noFiles()
	b.tick(end.Add(30 * time.Second))
	b.held("an agent is being started", "1")
	b.exec(`UPDATE commands SET status = 'failed', finished_at = $2 WHERE host = $1 AND kind = 'create_workspace'`, b.host, b.now)
	b.tick(end.Add(90 * time.Second))
	b.held("asked again", "2")
	b.noFiles()
	b.tick(end.Add(120 * time.Second))
	b.gone("empty after all", "idle", unsettled+" | "+emptyBox)
	b.wantTold("empty after all")
}

// Each sign of a writer by itself, just before and just after the upload was asked for.
func TestWhoMayStillBeWriting(t *testing.T) {
	t.Parallel()
	f := setup(t)
	const box = "devbox-writers-1"
	asked := t0
	before, after := asked.Add(-time.Second), asked.Add(time.Second)
	command := func(kind, status string, sent, finished, expires any) func() {
		return func() {
			f.exec(`INSERT INTO commands (host, kind, status, created_at, sent_at, finished_at, expires_at) VALUES ($1, $2, $3, $4, $5, $6, $7)`,
				box, kind, status, before, sent, finished, expires)
		}
	}
	agent := func(status string, updated, written any) func() {
		return func() {
			f.exec(`INSERT INTO agents (host, id, workspace_id, status, updated_at, last_user_message_at) VALUES ($1, 'agent-1', 'ws-1', $2, $3, $4)`, box, status, updated, written)
		}
	}
	run := func(status string) func() { return func() { f.insertRun(box, status, before) } }
	late := asked.Add(time.Hour)
	for name, tc := range map[string]struct {
		set  func()
		want bool
	}{
		"nothing":                         {func() {}, false},
		"a run at work":                   {run("running"), true},
		"a run that waits":                {run("waiting"), true},
		"a stalled run":                   {run("stalled"), true},
		"a run that never started":        {run("queued"), false},
		"a run that ended":                {run("canceled"), false},
		"an agent at work":                {agent("running", nil, nil), true},
		"an agent starting":               {agent("initializing", nil, nil), true},
		"an agent at rest":                {agent("idle", before, before), false},
		"an agent that worked since":      {agent("idle", after, before), true},
		"an agent written to since":       {agent("idle", nil, after), true},
		"a stop not sent":                 {command("stop_run_agents", "queued", nil, nil, late), true},
		"a stop under way":                {command("stop_run_agents", "running", before, nil, late), true},
		"a stop that ended before":        {command("stop_run_agents", "succeeded", before, before, late), false},
		"a stop that ended since":         {command("stop_run_agents", "succeeded", before, after, late), true},
		"a stop that failed before":       {command("cancel_agent", "failed", before, before, late), false},
		"a stop that failed since":        {command("cancel_agent", "failed", before, after, late), true},
		"a stop that ran out before":      {command("cancel_agent", "queued", nil, nil, before), false},
		"a stop that ran out since":       {command("cancel_agent", "sent", before, nil, after), true},
		"a message not sent":              {command("send_message", "queued", nil, nil, late), false},
		"a message that failed unsent":    {command("send_message", "failed", nil, after, late), false},
		"a message on the box":            {command("send_message", "sent", before, nil, late), true},
		"a message being given":           {command("send_message", "running", before, nil, late), true},
		"a message given before":          {command("send_message", "succeeded", before, before, late), false},
		"a message given since":           {command("send_message", "succeeded", before, after, late), true},
		"a message that ran out before":   {command("send_message", "sent", before, nil, before), false},
		"an email given since":            {command("continue_email", "succeeded", before, after, late), true},
		"an agent created since":          {command("create_agent", "succeeded", before, after, late), true},
		"a workspace created since":       {command("create_workspace", "succeeded", before, after, late), true},
		"a command that starts no writer": {command("worktree_diff", "succeeded", before, after, late), false},
	} {
		f.exec(`DELETE FROM workflow_runs WHERE host = $1`, box)
		f.exec(`DELETE FROM hosts WHERE name = $1`, box)
		f.exec(`INSERT INTO hosts (name, last_seen, connected) VALUES ($1, $2, true)`, box, asked)
		f.exec(`INSERT INTO workspaces (host, id) VALUES ($1, 'ws-1')`, box)
		tc.set()
		for when, says := range map[string]struct {
			connected bool
			at        any
			seen      bool
		}{
			"never reported":          {true, nil, false},
			"reported as it answered": {true, asked.Add(2 * time.Second), false},
			"reported since":          {true, asked.Add(3 * time.Second), true},
			"reported without a link": {false, asked.Add(3 * time.Second), false},
		} {
			f.exec(`UPDATE hosts SET connected = $2, report_received_at = $3 WHERE name = $1`, box, says.connected, says.at)
			answered := asked.Add(2 * time.Second)
			err := pgx.BeginFunc(t.Context(), f.d.Owner, func(tx pgx.Tx) error {
				writing, seen, err := devbox.StillWritingTx(t.Context(), tx, box, asked, &answered)
				if writing != tc.want || seen != says.seen {
					t.Errorf("%s, %s: writing %v, seen %v; want %v, %v", name, when, writing, seen, tc.want, says.seen)
				}
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
		}
	}
}
