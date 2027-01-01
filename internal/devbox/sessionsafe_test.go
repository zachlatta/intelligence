package devbox_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/devbox"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// told is what the owner was sent about the box's sessions, each as "title | body". Web Push and
// the notification feed must agree.
func (b *uploadBox) told() []string {
	b.t.Helper()
	var pushed []string
	for _, p := range b.push.records() {
		if p.AccountID == b.accountID && strings.Contains(p.Msg.Title, b.host) && strings.Contains(p.Msg.Title, "sessions") {
			pushed = append(pushed, p.Msg.Title+" | "+p.Msg.Body)
		}
	}
	rows, err := b.d.Owner.Query(b.t.Context(), `SELECT title || ' | ' || body FROM notification_events
		WHERE account_id = $1 AND title LIKE '%' || $2 || '%' ORDER BY id`, b.accountID, b.host)
	if err != nil {
		b.t.Fatal(err)
	}
	defer rows.Close()
	var feed []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			b.t.Fatal(err)
		}
		feed = append(feed, s)
	}
	if err := rows.Err(); err != nil {
		b.t.Fatal(err)
	}
	if !slices.Equal(pushed, feed) {
		b.t.Fatalf("pushed %q, but the feed has %q", pushed, feed)
	}
	return pushed
}

func (b *uploadBox) wantTold(when string, want ...string) {
	b.t.Helper()
	if got := b.told(); !slices.Equal(got, want) {
		b.t.Fatalf("%s: the owner was told %q, want %q", when, got, want)
	}
}

// held fails unless the box is kept, its leases with it, after n upload commands.
func (b *uploadBox) held(when, n string) {
	b.t.Helper()
	if s, u := b.state(), b.uploads(); s != "draining" || u != n {
		b.t.Fatalf("%s: state %q after %s upload commands, want draining after %s", when, s, u, n)
	}
}

func (b *uploadBox) wipeStartedAt() time.Time {
	b.t.Helper()
	var at time.Time
	if err := b.d.Owner.QueryRow(b.t.Context(), `SELECT wiping_started_at FROM devbox_instances WHERE id = $1`, b.id).Scan(&at); err != nil {
		b.t.Fatal(err)
	}
	return at.UTC()
}

// restart replaces the reconciler with a new one that knows only the database.
func (b *uploadBox) restart() {
	old := b.rec
	b.rec = &devbox.Reconciler{DB: old.DB, Providers: old.Providers, Runs: old.Runs, Now: old.Now, Push: old.Push,
		SessionUploads: old.SessionUploads, WipeTimeout: old.WipeTimeout}
}

var (
	http500 = hostclient.SessionUploadResult{Outcome: hostclient.SessionsFailed, Detail: "PDW answered HTTP 500"}
	allSent = hostclient.SessionUploadResult{Outcome: hostclient.SessionsSent, Detail: "3 new lines, 1 session file"}
)

const (
	savedNote = "devbox-upload-1: agent sessions saved | A later try worked: the agent sessions on devbox-upload-1 are confirmed in PDW, and the box is being wiped."
	idleEnd   = 61 * time.Minute // when newUploadBox's box, idle from its first minute, is torn down
)

// One bad try is tried again after a minute and costs nobody a notice.
func TestUploadFailedOnceThenSucceeded(t *testing.T) {
	t.Parallel()
	b := newUploadBox(t, devbox.ProvisionOpts{})
	b.tick(t0.Add(time.Minute))
	end := t0.Add(idleEnd)
	b.tick(end)
	b.answer(http500)
	b.tick(end.Add(30 * time.Second))
	b.held("after a failed try", "1")
	b.tick(end.Add(60 * time.Second))
	b.held("inside the pause", "1")
	b.tick(end.Add(90 * time.Second))
	b.held("after the pause", "2")
	b.answer(allSent)
	b.tick(end.Add(120 * time.Second))
	b.gone("saved", "idle", "last session upload: failed (PDW answered HTTP 500) | last session upload: sent (3 new lines, 1 session file)")
	b.wantTold("one bad try")
}

// Two bad tries in a row tell the owner once, with the time they have; a try that then works says so.
func TestUploadFailedTwiceThenSucceeded(t *testing.T) {
	t.Parallel()
	b := newUploadBox(t, devbox.ProvisionOpts{})
	b.exec(`INSERT INTO settings (account_id, scope, key, value, updated_at) VALUES ($1, 'owner', 'time_zone', '{"time_zone": "America/New_York"}', $2)`, b.accountID, t0)
	b.tick(t0.Add(time.Minute))
	end := t0.Add(idleEnd)
	b.tick(end)
	b.answer(http500)
	b.tick(end.Add(30 * time.Second))
	b.wantTold("after one bad try")
	b.tick(end.Add(90 * time.Second))
	b.answer(http500)
	b.tick(end.Add(120 * time.Second))
	// the hard end is 20:00 UTC, and the wipe needs its last 20 minutes
	notice := "devbox-upload-1: agent sessions not saved yet | The agent sessions on devbox-upload-1 are not confirmed in PDW: PDW answered HTTP 500. " +
		"Intelligence keeps trying until Sun 29 Nov, 2:40 PM EST. After that the box is wiped, and what is not in PDW is lost."
	b.wantTold("after two bad tries", notice)
	b.tick(end.Add(210 * time.Second))
	b.held("inside the longer pause", "2")
	b.tick(end.Add(240 * time.Second))
	b.held("after the longer pause", "3")
	b.answer(http500)
	b.tick(end.Add(270 * time.Second))
	b.wantTold("after a third bad try", notice)
	b.tick(end.Add(510 * time.Second))
	b.held("after a pause twice as long again", "4")
	b.answer(allSent)
	b.tick(end.Add(540 * time.Second))
	if s := b.result(); strings.Count(s, "failed (PDW answered HTTP 500)") != 3 || !strings.HasSuffix(s, "sent (3 new lines, 1 session file)") {
		t.Fatalf("history %q", s)
	}
	b.gone("saved", "idle", b.result())
	b.wantTold("saved after the notice", notice, savedNote)
}

// At the hard end the last upload starts 15 minutes before the wipe has to, is tried several times
// in them, and the wipe still starts and ends when it always did.
func TestUploadFailingUntilTheHardEnd(t *testing.T) {
	t.Parallel()
	for name, answers := range map[string]bool{"each try fails": true, "each try hangs": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := newUploadBox(t, devbox.ProvisionOpts{HardLifetime: 2 * time.Hour})
			hard := t0.Add(2 * time.Hour)
			b.insertRun(uploadHost, "queued", t0) // work waits for it, so it is never idle
			b.tick(hard.Add(-35*time.Minute - 30*time.Second))
			if s, n := b.state(), b.uploads(); s != "ready" || n != "0" {
				t.Fatalf("before the margin: state %q, %s uploads", s, n)
			}
			if lead := b.text(`SELECT final_upload_lead_min FROM devbox_instances WHERE id = $1`, b.id); lead != "15" {
				t.Fatalf("readers of its teardown time are told of a lead of %q minutes", lead)
			}
			b.tick(hard.Add(-35 * time.Minute))
			b.waiting("35 minutes before the hard end")
			// the last try starts with the two minutes it may take left, and once it has failed there is no time for another
			wipe, tries := hard.Add(-20*time.Minute), "4"
			if answers {
				wipe, tries = hard.Add(-21*time.Minute-30*time.Second), "5"
			}
			for at := hard.Add(-35*time.Minute + 30*time.Second); !at.After(wipe); at = at.Add(30 * time.Second) {
				if s := b.state(); s != "draining" {
					t.Fatalf("%s before the hard end: state %q", hard.Sub(b.now), s)
				}
				if answers {
					b.answer(http500)
				} else {
					b.exec(`UPDATE commands SET status = 'running', sent_at = $1 WHERE kind = 'devbox_upload_sessions' AND status = 'queued'`, b.now)
				}
				b.tick(at)
			}
			b.rec.WaitJobs()
			if last := b.text(`SELECT extract(epoch FROM $2::timestamptz - max(created_at))::int FROM commands WHERE host = $1 AND kind = 'devbox_upload_sessions'`,
				uploadHost, hard.Add(-20*time.Minute)); last != "120" {
				t.Fatalf("the last try began %s s before the wipe had to, want 120: all it may take", last)
			}
			if n := b.uploads(); n != tries {
				t.Fatalf("%s tries, want %s", n, tries)
			}
			if at := b.wipeStartedAt(); !at.Equal(wipe) {
				t.Fatalf("the wipe began at %s, want %s", at, wipe)
			}
			b.gone("at the hard end", "hard_lifetime", b.result())
			if ok := b.text(`SELECT deleted_at < hard_expires_at FROM devbox_instances WHERE id = $1`, b.id); ok != "true" {
				t.Fatal("cancelled after the hard end")
			}
			why := map[bool]string{true: "PDW answered HTTP 500", false: "the box did not finish sending them in time"}[answers]
			b.wantTold("wiped", "devbox-upload-1: agent sessions not saved yet | The agent sessions on devbox-upload-1 are not confirmed in PDW: "+why+
				". Intelligence keeps trying until Sun 29 Nov, 1:40 PM UTC. After that the box is wiped, and what is not in PDW is lost.")
		})
	}
}

// A box that is offline is kept while it has time, and saved if it comes back.
func TestUploadFromAnOfflineBox(t *testing.T) {
	t.Parallel()
	b := newUploadBox(t, devbox.ProvisionOpts{})
	b.tick(t0.Add(time.Minute))
	end := t0.Add(idleEnd)
	for at := end; !at.After(end.Add(20 * time.Minute)); at = at.Add(30 * time.Second) {
		b.tick(at)
		if s := b.state(); s != "draining" {
			t.Fatalf("%s after its idle end: state %q", at.Sub(end), s)
		}
	}
	notice := "devbox-upload-1: agent sessions not saved yet | The agent sessions on devbox-upload-1 are not confirmed in PDW: the box is offline. " +
		"Intelligence keeps trying until Sun 29 Nov, 7:40 PM UTC. After that the box is wiped, and what is not in PDW is lost."
	b.wantTold("offline for 20 minutes", notice)
	for at := b.now.Add(30 * time.Second); b.text(`SELECT count(*) FROM commands WHERE kind = 'devbox_upload_sessions' AND status = 'queued'`) == "0"; at = at.Add(30 * time.Second) {
		if at.After(end.Add(40 * time.Minute)) {
			t.Fatal("no try for 20 minutes")
		}
		b.tick(at)
	}
	b.answer(allSent)
	b.tick(b.now.Add(30 * time.Second))
	b.gone("back and saved", "idle", b.result())
	b.wantTold("back and saved", notice, savedNote)
}

const wipedOff = "devbox-upload-1: wiped with agent sessions not in PDW | The agent sessions on devbox-upload-1 are not confirmed in PDW: session uploads are turned off on the server. " +
	"They can no longer be saved: the box is being wiped now."

// With uploads off a box that ran agents is wiped as before, but not silently; one that has just said
// it has no session files is nobody's news.
func TestUploadsOff(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		opts devbox.ProvisionOpts
		at   time.Duration
		why  string
	}{
		"idle":     {devbox.ProvisionOpts{}, idleEnd, "idle"},
		"hard end": {devbox.ProvisionOpts{HardLifetime: 80 * time.Minute}, 60 * time.Minute, "hard_lifetime"},
	} {
		for _, agents := range []bool{true, false} {
			t.Run(name+map[bool]string{true: " after agents", false: " after none"}[agents], func(t *testing.T) {
				t.Parallel()
				b := newUploadBox(t, tc.opts)
				b.rec.SessionUploads = false
				if !agents {
					b.exec(`DELETE FROM workspaces WHERE host = $1`, uploadHost)
				}
				b.tick(t0.Add(time.Minute))
				// archived since: what the box ran is remembered
				b.exec(`DELETE FROM workspaces WHERE host = $1`, uploadHost)
				if !agents {
					b.exec(`UPDATE devbox_instances SET session_files = 0, session_files_at = $2 WHERE id = $1`, b.id, t0.Add(tc.at-time.Minute))
				}
				b.tick(t0.Add(tc.at))
				if b.uploads() != "0" {
					t.Fatal("an upload was asked for with uploads off")
				}
				if at := b.wipeStartedAt(); !at.Equal(t0.Add(tc.at)) { // at once
					t.Fatalf("the wipe was held until %s", at)
				}
				if !agents {
					b.gone("no agents", tc.why, "")
					b.wantTold("no agents")
					return
				}
				b.gone("agents", tc.why, "last session upload: skipped (session uploads are turned off on the server)")
				b.wantTold("agents", wipedOff)
			})
		}
	}
}

// Nothing is lost with a box that was never ready: no wait, no notice.
func TestNeverReadyIsWipedAtOnce(t *testing.T) {
	t.Parallel()
	for _, on := range []bool{true, false} {
		t.Run(map[bool]string{true: "uploads on", false: "uploads off"}[on], func(t *testing.T) {
			t.Parallel()
			b := newUploadBox(t, devbox.ProvisionOpts{HardLifetime: 40 * time.Minute})
			b.rec.SessionUploads = on
			b.exec(`UPDATE devbox_instances SET state = 'verifying', ready_at = NULL WHERE host_name = $1`, uploadHost)
			b.tick(t0.Add(20 * time.Minute))
			b.gone("never ready", "hard_lifetime", "")
			b.wantTold("never ready")
			if b.uploads() != "0" {
				t.Fatal("an upload was asked for")
			}
		})
	}
}

// unseen forgets every agent the server knew of on b, before it has looked.
func (b *uploadBox) unseen() { b.exec(`DELETE FROM workspaces WHERE host = $1`, b.host) }

// noFiles is a box saying itself that it has no session files.
func (b *uploadBox) noFiles() {
	b.t.Helper()
	b.exec(`UPDATE commands SET status = 'succeeded', sent_at = $2, finished_at = $2,
		result = '{"sessionUpload":{"outcome":"failed","detail":"no session files were found on the box","noSessionFiles":true}}'
		WHERE host = $1 AND kind = 'devbox_upload_sessions' AND status = 'queued'`, b.host, b.now)
}

const emptyBox = "last session upload: skipped (the box has no session files)"

// An agent someone starts by hand over SSH is in no server record. So a box with none is asked, and
// its session files are saved like any other's.
func TestUploadOfSessionsTheServerNeverSaw(t *testing.T) {
	t.Parallel()
	b := newUploadBox(t, devbox.ProvisionOpts{})
	b.unseen()
	b.tick(t0.Add(time.Minute))
	end := t0.Add(idleEnd)
	b.tick(end)
	b.waiting("no agent on record")
	b.answer(http500)
	b.tick(end.Add(30 * time.Second))
	b.held("a failed try", "1")
	b.tick(end.Add(90 * time.Second))
	b.answer(allSent)
	b.tick(end.Add(120 * time.Second))
	b.gone("saved", "idle", "last session upload: failed (PDW answered HTTP 500) | last session upload: sent (3 new lines, 1 session file)")
}

// A box with no agent on record that says it has no session files is wiped then, and is no news; one
// that did run an agent should have some.
func TestABoxThatSaysItHasNoSessionFiles(t *testing.T) {
	t.Parallel()
	for _, agents := range []bool{false, true} {
		t.Run(map[bool]string{false: "no agent on record", true: "after an agent"}[agents], func(t *testing.T) {
			t.Parallel()
			b := newUploadBox(t, devbox.ProvisionOpts{})
			if !agents {
				b.unseen()
			}
			b.tick(t0.Add(time.Minute))
			b.tick(t0.Add(idleEnd))
			b.waiting("asked")
			b.noFiles()
			b.tick(t0.Add(idleEnd + 30*time.Second))
			if agents {
				b.held("its sessions are missing", "1")
				return
			}
			b.gone("empty", "idle", emptyBox)
			b.wantTold("empty")
		})
	}
}

// A box with no agent on record that is offline cannot say that it is empty, so it is kept and its
// owner told, as for any other; if it comes back empty they are told that too.
func TestAnOfflineBoxWithNoAgentOnRecord(t *testing.T) {
	t.Parallel()
	b := newUploadBox(t, devbox.ProvisionOpts{})
	b.unseen()
	b.tick(t0.Add(time.Minute))
	end := t0.Add(idleEnd)
	for _, at := range []time.Duration{0, 2 * time.Minute, 3 * time.Minute, 5 * time.Minute, 7 * time.Minute} {
		b.tick(end.Add(at))
	}
	b.held("offline", "3")
	notice := "devbox-upload-1: agent sessions not saved yet | Any agent sessions on devbox-upload-1 are not confirmed in PDW: the box is offline. " +
		"Intelligence keeps trying until Sun 29 Nov, 7:40 PM UTC. After that the box is wiped, and what is not in PDW is lost."
	b.wantTold("offline", notice)
	b.noFiles()
	b.tick(end.Add(7*time.Minute + 30*time.Second))
	b.gone("back and empty", "idle", b.result())
	b.wantTold("back and empty", notice, "devbox-upload-1: no agent sessions to save | "+
		"devbox-upload-1 answered: it has no session files, so nothing is lost. The box is being wiped.")
}

// The retries, their pauses and the notice are in the database: a new server neither asks again
// early nor tells the owner twice.
func TestRestartInTheMiddleOfTheUploads(t *testing.T) {
	t.Parallel()
	b := newUploadBox(t, devbox.ProvisionOpts{})
	step := func(after time.Duration) {
		t.Helper()
		b.restart()
		b.tick(t0.Add(idleEnd + after))
	}
	b.tick(t0.Add(time.Minute))
	step(0)
	step(30 * time.Second)
	b.held("restarted with a try under way", "1")
	b.answer(http500)
	step(60 * time.Second)
	step(90 * time.Second)
	b.held("restarted inside the pause", "1")
	step(120 * time.Second)
	b.held("restarted after the pause", "2")
	b.answer(http500)
	step(150 * time.Second)
	if n := len(b.told()); n != 1 {
		t.Fatalf("%d notices after two bad tries, want 1", n)
	}
	step(180 * time.Second)
	step(240 * time.Second)
	b.held("restarted after the notice", "2")
	step(270 * time.Second)
	b.held("restarted when the next try is due", "3")
	b.answer(allSent)
	step(300 * time.Second)
	b.gone("saved", "idle", b.result())
	if got := b.told(); len(got) != 2 || got[1] != savedNote {
		t.Fatalf("told %q", got)
	}
}

// A server that comes back without the upload key cannot save them by waiting.
func TestRestartWithUploadsTurnedOff(t *testing.T) {
	t.Parallel()
	b := newUploadBox(t, devbox.ProvisionOpts{})
	b.tick(t0.Add(time.Minute))
	b.tick(t0.Add(idleEnd))
	b.answer(http500)
	b.tick(t0.Add(idleEnd + 30*time.Second))
	b.held("after a bad try", "1")
	b.rec.SessionUploads = false
	b.restart()
	b.tick(t0.Add(idleEnd + 60*time.Second))
	b.gone("uploads off", "idle", b.result())
	b.wantTold("uploads off", wipedOff)
}

// A box whose upload is stuck, or whose step fails in the database, is its own problem.
func TestAStuckBoxDoesNotHoldUpAnother(t *testing.T) {
	t.Parallel()
	for _, broken := range []bool{false, true} {
		t.Run(map[bool]string{false: "hung", true: "cannot be asked"}[broken], func(t *testing.T) {
			t.Parallel()
			hard := t0.Add(2 * time.Hour)
			b := newUploadBox(t, devbox.ProvisionOpts{HardLifetime: 2 * time.Hour})
			other := *b
			other.host = "devbox-upload-2"
			other.provision(devbox.ProvisionOpts{HardLifetime: 2 * time.Hour})
			clock := func() time.Time { return b.now }
			b.rec.Now, b.fp.Now, b.rec.Runs = clock, clock, workflow.NewEngine(b.d.Owner, clock)
			if broken {
				b.exec(`CREATE FUNCTION refuse_upload() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'refused by the test'; END $$`)
				b.exec(`CREATE TRIGGER refuse_upload BEFORE INSERT ON commands FOR EACH ROW
					WHEN (NEW.host = 'devbox-upload-1' AND NEW.kind = 'devbox_upload_sessions') EXECUTE FUNCTION refuse_upload()`)
			}
			b.tick(t0.Add(time.Minute))
			b.tick(t0.Add(idleEnd))
			if other.uploads() != "1" {
				t.Fatalf("the other box was asked %s times", other.uploads())
			}
			other.answer(allSent)
			b.exec(`UPDATE commands SET status = 'running', sent_at = $2 WHERE host = $1 AND kind = 'devbox_upload_sessions'`, uploadHost, b.now)
			b.tick(b.now.Add(30 * time.Second))
			other.gone("beside a stuck box", "idle", "last session upload: sent (3 new lines, 1 session file)")
			other.wantTold("beside a stuck box")
			if s := b.state(); s == "wiping" || s == "deleted" {
				t.Fatalf("the stuck box is %q", s)
			}
			b.tick(hard.Add(-20 * time.Minute))
			b.rec.WaitJobs()
			if s := b.state(); s != "deleted" {
				t.Fatalf("the stuck box is %q at its hard end", s)
			}
			if why := b.text(`SELECT delete_reason FROM devbox_instances WHERE id = $1`, b.id); why == "" {
				t.Fatal("the stuck box's row does not say why it was deleted")
			}
			if got := b.told(); len(got) != 1 {
				t.Fatalf("told %q of the stuck box, want one notice", got)
			}
		})
	}
}

// Reaching the spend cap, a box is retried only inside the hour that is already billed.
func TestUploadFailingAtTheSpendCap(t *testing.T) {
	t.Parallel()
	b := newUploadBox(t, devbox.ProvisionOpts{SpendCapUSD: 0.36}) // two hours' worth
	b.exec(`UPDATE devbox_instances SET hard_expires_at = $2 WHERE id = $1`, b.id, t0.Add(8*time.Hour))
	b.insertRun(uploadHost, "queued", t0)
	paid := t0.Add(2 * time.Hour)
	b.tick(t0.Add(time.Hour))
	if s := b.state(); s != "ready" {
		t.Fatalf("under its cap: %q", s)
	}
	for at := t0.Add(time.Hour + 30*time.Second); at.Before(paid.Add(-22 * time.Minute)); at = at.Add(30 * time.Second) {
		b.tick(at)
		b.answer(http500)
		if s := b.state(); s != "draining" {
			t.Fatalf("at %s: state %q", at.Sub(t0), s)
		}
	}
	b.tick(paid.Add(-20 * time.Minute))
	b.gone("one wipe budget before the next hour is billed", "spend_cap", b.result())
	if ok := b.text(`SELECT accrued_usd <= spend_cap_usd AND deleted_at < $2 FROM devbox_instances WHERE id = $1`, b.id, paid); ok != "true" {
		t.Fatal("the box cost more than its cap")
	}
	if got := b.told(); len(got) != 1 || !strings.Contains(got[0], "until Sun 29 Nov, 1:40 PM UTC") {
		t.Fatalf("told %q", got)
	}
}

// A branch push that never ends has its wipe budget, as before, and still leaves the sessions a try.
func TestAHungBranchPushLeavesTimeForTheUpload(t *testing.T) {
	t.Parallel()
	b := newUploadBox(t, devbox.ProvisionOpts{HardLifetime: 2 * time.Hour})
	hard := t0.Add(2 * time.Hour)
	run := b.insertRun(uploadHost, "running", t0)
	b.exec(`UPDATE workflow_runs SET repo = '/w/app', project_selected = true, branch = 'wf-branch', workspace_id = 'ws-1', orchestrator_id = 'orch-1' WHERE id = $1`, run)
	for at := hard.Add(-35 * time.Minute); b.uploads() == "0"; at = at.Add(30 * time.Second) {
		if s := b.state(); s != "ready" && s != "draining" {
			t.Fatalf("%s before the hard end the box is %q and was never asked for its sessions", hard.Sub(at), s)
		}
		// stopping a run's agents takes at least 30 seconds
		b.exec(`UPDATE commands SET status = 'succeeded', result = '{"stopRun":{"agents":1,"processes":0}}', finished_at = created_at + interval '31 seconds'
			WHERE host = $1 AND kind = 'stop_run_agents' AND status = 'queued' AND created_at < $2::timestamptz - interval '31 seconds'`, uploadHost, at)
		b.tick(at)
	}
	if left := hard.Sub(b.now); left > 15*time.Minute || left < 14*time.Minute {
		t.Fatalf("asked %s before the hard end", left)
	}
	b.answer(allSent)
	b.tick(b.now.Add(30 * time.Second))
	b.gone("saved", "hard_lifetime", "last session upload: sent (3 new lines, 1 session file)")
	b.wantTold("saved")
}
