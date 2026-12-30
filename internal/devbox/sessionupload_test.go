package devbox_test

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/devbox"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// uploadBox is a ready box that has run an agent, on a reconciler that gives boxes the upload key,
// with one live broker lease, and a clock the test moves.
type uploadBox struct {
	*fixture
	rec  *devbox.Reconciler
	fp   *devbox.FakeProvider
	push *fakePush
	host string
	id   string
	now  time.Time
	// silent: no box reports its agents before each tick, as each otherwise does.
	silent bool
}

const uploadHost = "devbox-upload-1"

func newUploadBox(t *testing.T, opts devbox.ProvisionOpts) *uploadBox {
	t.Helper()
	b := &uploadBox{fixture: setup(t), now: t0, push: &fakePush{}, host: uploadHost}
	clock := func() time.Time { return b.now }
	b.fp = devbox.NewFakeProvider("hetzner_auction")
	b.fp.Now = clock
	b.rec = &devbox.Reconciler{DB: b.d.Owner, Providers: map[string]devbox.Provider{"hetzner_auction": b.fp},
		Runs: workflow.NewEngine(b.d.Owner, clock), Now: clock, Push: b.push, SessionUploads: true, WipeTimeout: 20 * time.Minute}
	b.provision(opts)
	var login string
	if err := b.d.Owner.QueryRow(t.Context(), `INSERT INTO broker_provider_logins (account_id, provider, login, sealed, access_expires_at, enrolled_at, updated_at)
		VALUES ($1, 'claude', 'person@example.com', '\x00', $2, $3, $3) RETURNING id::text`, b.accountID, b.now.Add(48*time.Hour), b.now).Scan(&login); err != nil {
		t.Fatal(err)
	}
	b.exec(`INSERT INTO devbox_credential_leases (account_id, host, login_id, provider, login, slot, issued_at, expires_at)
		VALUES ($1, $2, $3, 'claude', 'person@example.com', 1, $4, $5)`, b.accountID, uploadHost, login, b.now, b.now.Add(48*time.Hour))
	return b
}

// provision orders b.host, makes it ready and has it report an agent that has finished.
func (b *uploadBox) provision(opts devbox.ProvisionOpts) {
	b.t.Helper()
	spec := devbox.Spec{Provider: "hetzner_auction", ProductID: "auc-64", Location: "fsn1", CPUs: 6, RAMGiB: 64, DiskGB: 1024, HourlyUSD: 0.18, MonthlyUSD: 111}
	inst, err := b.rec.Provision(b.t.Context(), b.accountID, b.host, spec, opts)
	if err != nil {
		b.t.Fatal(err)
	}
	b.id = inst.ID
	b.markReady(b.host, b.now)
	b.exec(`INSERT INTO workspaces (host, id) VALUES ($1, 'ws-agent')`, b.host)
	b.exec(`INSERT INTO agents (host, id, workspace_id, status) VALUES ($1, 'agent-1', 'ws-agent', 'idle')`, b.host)
}

func (b *uploadBox) tick(at time.Time) {
	b.t.Helper()
	b.now = at
	if !b.silent {
		b.exec(`UPDATE hosts SET report_received_at = $1 WHERE name IN (SELECT host_name FROM devbox_instances)`, at)
	}
	if err := b.rec.Reconcile(b.t.Context()); err != nil {
		b.t.Fatal(err)
	}
}

func (b *uploadBox) text(sql string, args ...any) string {
	b.t.Helper()
	var s string
	if err := b.d.Owner.QueryRow(b.t.Context(), `SELECT coalesce((`+sql+`)::text, '')`, args...).Scan(&s); err != nil {
		b.t.Fatalf("%s: %v", sql, err)
	}
	return s
}

func (b *uploadBox) state() string {
	return b.text(`SELECT state FROM devbox_instances WHERE id = $1`, b.id)
}

func (b *uploadBox) uploads() string {
	return b.text(`SELECT count(*) FROM commands WHERE host = $1 AND kind = $2`, b.host, hostclient.DevboxUploadSessionsKind)
}

func (b *uploadBox) liveLeases() string {
	return b.text(`SELECT count(*) FROM devbox_credential_leases WHERE host = $1 AND revoked_at IS NULL`, b.host)
}

// result is the last upload's line in the box's history.
func (b *uploadBox) result() string {
	return b.text(`SELECT string_agg(detail, ' | ') FROM devbox_instance_events WHERE instance_id = $1 AND detail LIKE 'last session upload:%'`, b.id)
}

func (b *uploadBox) answer(res hostclient.SessionUploadResult) {
	b.t.Helper()
	raw, err := json.Marshal(hostclient.CommandResult{SessionUpload: &res})
	if err != nil {
		b.t.Fatal(err)
	}
	b.exec(`UPDATE commands SET status = 'succeeded', sent_at = $2, result = $3, finished_at = $2 WHERE host = $1 AND kind = 'devbox_upload_sessions' AND status IN ('queued', 'sent', 'running')`, b.host, b.now, raw)
}

// waiting fails unless the box waits for its last upload: asked for once, nothing revoked or wiped.
func (b *uploadBox) waiting(when string) {
	b.t.Helper()
	if s, n, l := b.state(), b.uploads(), b.liveLeases(); s != "draining" || n != "1" || l != "1" {
		b.t.Fatalf("%s: state %q, %s upload commands, %s live leases; want draining, 1, 1", when, s, n, l)
	}
}

func (b *uploadBox) gone(when, reason, result string) {
	b.t.Helper()
	b.rec.WaitJobs()
	if s, l := b.state(), b.liveLeases(); s != "deleted" || l != "0" {
		b.t.Fatalf("%s: state %q with %s live leases, want deleted with none", when, s, l)
	}
	if r := b.text(`SELECT delete_reason FROM devbox_instances WHERE id = $1`, b.id); r != reason {
		b.t.Fatalf("%s: delete_reason %q, want %q", when, r, reason)
	}
	if got := b.result(); got != result {
		b.t.Fatalf("%s: history says %q, want %q", when, got, result)
	}
}

// An idle box is asked for its last sessions before its leases are revoked and its disk wiped.
func TestIdleTeardownUploadsSessionsFirst(t *testing.T) {
	t.Parallel()
	b := newUploadBox(t, devbox.ProvisionOpts{})
	b.tick(t0.Add(time.Minute)) // idle from here
	end := t0.Add(61 * time.Minute)
	b.tick(end)
	b.waiting("at the idle timeout")
	if a := b.text(`SELECT args FROM commands WHERE host = $1 AND kind = $2`, uploadHost, hostclient.DevboxUploadSessionsKind); a != "{}" {
		t.Fatalf("the command carries %s", a)
	}
	// work that turns up now does not take the box back: its uploader is already stopped
	b.insertRun(uploadHost, "queued", b.now)
	b.answer(hostclient.SessionUploadResult{Outcome: hostclient.SessionsSent, Detail: "12 new lines"})
	b.tick(end.Add(30 * time.Second))
	b.gone("uploaded", "idle", "last session upload: sent (12 new lines)")
	order := b.text(`SELECT string_agg(CASE WHEN detail LIKE 'last session upload:%' THEN 'upload' ELSE state END, ' ' ORDER BY id)
		FROM devbox_instance_events WHERE instance_id = $1 AND (state IN ('wiping', 'deleting', 'deleted') OR detail LIKE 'last session upload:%')`, b.id)
	if order != "upload wiping deleting deleted" {
		t.Fatalf("history order %q", order)
	}
}

// At a cap: evacuate, then the last upload, then revoke, then wipe. The upload waits for the
// evacuated run's agent to be stopped, so its last lines are in it.
func TestCapTeardownUploadsAfterEvacuation(t *testing.T) {
	t.Parallel()
	for reason, opts := range map[string]devbox.ProvisionOpts{
		"hard_lifetime": {HardLifetime: 2 * time.Hour},
		"spend_cap":     {SpendCapUSD: 0.36},
	} {
		t.Run(reason, func(t *testing.T) {
			t.Parallel()
			b := newUploadBox(t, opts)
			b.exec(`UPDATE hosts SET stream_id = gen_random_uuid(), connected = true, last_seen = $1,
				projects = '[{"directory":"/w/app","name":"app","kind":"git"}]'::jsonb WHERE name = 'seed-host'`, t0)
			run := b.insertRun(uploadHost, "running", t0)
			b.exec(`UPDATE workflow_runs SET repo = '/w/app', project_selected = true, branch = 'wf-branch', workspace_id = 'ws-1', orchestrator_id = 'orch-1' WHERE id = $1`, run)
			end := t0.Add(100 * time.Minute) // one wipe budget before the hard end
			if reason == "spend_cap" {
				b.exec(`UPDATE devbox_instances SET hard_expires_at = $2 WHERE id = $1`, b.id, t0.Add(8*time.Hour))
			}
			b.tick(end)
			if b.uploads() != "0" || b.state() != "draining" {
				t.Fatalf("while the branch is saved: state %q, %s uploads", b.state(), b.uploads())
			}
			b.saved(run, b.saveCommand(run), "", end)
			b.tick(end.Add(30 * time.Second))
			if h := b.text(`SELECT host FROM workflow_runs WHERE id = $1`, run); h != "seed-host" {
				t.Fatalf("the run is on %q, not evacuated", h)
			}
			if b.uploads() != "0" || b.state() != "draining" || b.liveLeases() != "1" {
				t.Fatalf("before the run's agent stopped: state %q, %s uploads, %s leases", b.state(), b.uploads(), b.liveLeases())
			}
			b.exec(`UPDATE commands SET status = 'succeeded', finished_at = $2 WHERE host = $1 AND kind = 'cancel_agent'`, uploadHost, b.now)
			b.tick(end.Add(60 * time.Second))
			b.waiting("once the agent stopped")
			b.answer(hostclient.SessionUploadResult{Outcome: hostclient.SessionsFailed, Detail: "PDW answered HTTP 500"})
			b.tick(end.Add(90 * time.Second))
			b.gone("a failed upload", reason, "last session upload: failed (PDW answered HTTP 500)")
			if ok := b.text(`SELECT wiping_started_at <= hard_expires_at FROM devbox_instances WHERE id = $1`, b.id); ok != "true" {
				t.Fatal("the wipe began after the hard end")
			}
		})
	}
}

// The wipe at a cap begins only when both have ended: the save of every run's branch and, asked for after
// that, the last session upload. Neither gets more time for the other: both end by the time at which the
// wipe has to start.
func TestTheWipeWaitsForEveryBranchAndTheLastUpload(t *testing.T) {
	t.Parallel()
	for reason, opts := range map[string]devbox.ProvisionOpts{
		"hard_lifetime": {HardLifetime: 2 * time.Hour},
		"spend_cap":     {SpendCapUSD: 0.36},
	} {
		t.Run(reason, func(t *testing.T) {
			t.Parallel()
			b := newUploadBox(t, opts)
			b.exec(`UPDATE hosts SET stream_id = gen_random_uuid(), connected = true, last_seen = $1,
				projects = '[{"directory":"/w/app","name":"app","kind":"git"}]'::jsonb WHERE name = 'seed-host'`, t0)
			var runs []string
			for _, n := range []string{"1", "2"} {
				run := b.insertRun(uploadHost, "running", t0)
				b.exec(`UPDATE workflow_runs SET repo = '/w/app', project_selected = true, branch = 'wf-branch-' || $2, workspace_id = 'ws-' || $2,
					orchestrator_id = 'orch-' || $2 WHERE id = $1`, run, n)
				runs = append(runs, run)
			}
			start := t0.Add(85 * time.Minute) // a wipe budget and the upload's lead before the hard end
			if reason == "spend_cap" {
				b.exec(`UPDATE devbox_instances SET hard_expires_at = $2 WHERE id = $1`, b.id, t0.Add(8*time.Hour))
			}
			b.now = start.Add(-30 * time.Second)
			// keeps ticks for d, each time with a server that knows only the database: nothing is
			// revoked or wiped, and the upload has been asked for uploads times.
			keeps := func(d time.Duration, uploads, when string) {
				t.Helper()
				for end := b.now.Add(d); b.now.Before(end); {
					b.restart()
					b.tick(b.now.Add(30 * time.Second))
					if s, n, l := b.state(), b.uploads(), b.liveLeases(); s != "draining" || n != uploads || l != "1" {
						t.Fatalf("%s after the teardown began, %s: state %q, %s uploads, %s live leases; want draining, %s, 1", b.now.Sub(start), when, s, n, l, uploads)
					}
				}
			}
			stops := func() {
				b.exec(`UPDATE commands SET status = 'succeeded', sent_at = created_at, finished_at = $2 WHERE host = $1 AND kind = 'cancel_agent' AND status = 'queued'`, uploadHost, b.now)
			}

			keeps(2*time.Minute, "0", "both branches are being saved")
			b.saved(runs[0], b.saveCommand(runs[0]), "", b.now)
			keeps(time.Minute, "0", "one branch is saved")
			stops()
			keeps(2*time.Minute, "0", "the other branch is still being saved")
			b.saved(runs[1], b.saveCommand(runs[1]), "", b.now)
			keeps(time.Minute, "0", "the last run's agent is being stopped")
			stops()
			keeps(30*time.Second, "1", "the sessions are asked for")
			b.exec(`UPDATE commands SET status = 'running', sent_at = $2 WHERE host = $1 AND kind = 'devbox_upload_sessions'`, uploadHost, b.now)
			keeps(time.Minute, "1", "the sessions are being uploaded")
			b.answer(allSent)
			b.tick(b.now.Add(30 * time.Second))
			b.gone("both have ended", reason, "last session upload: sent (3 new lines, 1 session file)")

			if n := b.text(`SELECT count(*) FROM workflow_runs WHERE host = 'seed-host' AND status = 'queued'`); n != "2" {
				t.Errorf("%s runs are home, want 2", n)
			}
			if ok := b.text(`SELECT max(c.finished_at) FILTER (WHERE c.kind = 'devbox_save_branch') <= min(c.created_at) FILTER (WHERE c.kind = 'devbox_upload_sessions')
					AND max(c.finished_at) <= d.wiping_started_at
				FROM devbox_instances d JOIN commands c ON c.host = d.host_name AND c.kind IN ('devbox_save_branch', 'devbox_upload_sessions')
				WHERE d.id = $1 GROUP BY d.id`, b.id); ok != "true" {
				t.Error("the order was not: branches saved, sessions uploaded, wipe")
			}
			if by := start.Add(15 * time.Minute); b.wipeStartedAt().After(by) {
				t.Errorf("the wipe began at %s, want %s at the latest", b.wipeStartedAt(), by)
			}
		})
	}
}

// A run whose work is saved, but whose move home keeps failing, is tried again until the time for its save
// is over, and then stops. That still leaves the sessions a try before the wipe.
func TestAMoveThatKeepsFailingLeavesTimeForTheUpload(t *testing.T) {
	t.Parallel()
	b := newUploadBox(t, devbox.ProvisionOpts{HardLifetime: 2 * time.Hour})
	b.rec.Runs = &movesFail{workflow.NewEngine(b.d.Owner, func() time.Time { return b.now }), 1000}
	hard := t0.Add(2 * time.Hour)
	b.exec(`UPDATE hosts SET projects = '[{"directory":"/w/app","name":"app","kind":"git"}]'::jsonb WHERE name = 'seed-host'`)
	run := b.insertRun(uploadHost, "running", t0)
	b.exec(`UPDATE workflow_runs SET repo = '/w/app', project_selected = true, branch = 'wf-branch', workspace_id = 'ws-1', orchestrator_id = 'orch-1' WHERE id = $1`, run)
	b.tick(hard.Add(-35 * time.Minute))
	b.saved(run, b.saveCommand(run), "", b.now)
	for b.uploads() == "0" {
		if s := b.state(); s != "draining" {
			t.Fatalf("%s before the hard end the box is %q and was never asked for its sessions", hard.Sub(b.now), s)
		}
		// stopping a run's agents takes at least 30 seconds
		b.exec(`UPDATE commands SET status = 'succeeded', result = '{"stopRun":{"agents":1,"processes":0}}', finished_at = created_at + interval '31 seconds'
			WHERE host = $1 AND kind = 'stop_run_agents' AND status = 'queued' AND created_at < $2::timestamptz - interval '31 seconds'`, uploadHost, b.now.Add(30*time.Second))
		b.tick(b.now.Add(30 * time.Second))
	}
	if left := hard.Sub(b.now); left > 15*time.Minute || left < 13*time.Minute {
		t.Fatalf("asked %s before the hard end", left)
	}
	if s := b.text(`SELECT status || ' on ' || host FROM workflow_runs WHERE id = $1`, run); s != "canceled on "+uploadHost {
		t.Errorf("the run is %s, want canceled where it was", s)
	}
	if n := b.text(`SELECT count(*) FROM run_handovers WHERE run_id = $1 AND dropped_at IS NULL`, run); n != "1" {
		t.Errorf("its saved work is kept %s times, want once", n)
	}
	b.answer(allSent)
	b.tick(b.now.Add(30 * time.Second))
	b.gone("saved", "hard_lifetime", "last session upload: sent (3 new lines, 1 session file)")
}

// A run whose agent never confirms its stop holds the upload while a useful try still fits, not for good: one sent home
// (cancel_agent), and one no other host can take, which is canceled (stop_run_agents).
func TestUploadDoesNotWaitLongForAnAgentToStop(t *testing.T) {
	t.Parallel()
	for kind, project := range map[string]string{"cancel_agent": "", "stop_run_agents": "/w/only-here"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			b := newUploadBox(t, devbox.ProvisionOpts{HardLifetime: 2 * time.Hour})
			run := b.insertRun(uploadHost, "running", t0)
			b.exec(`UPDATE workflow_runs SET orchestrator_id = 'orch-1', repo = $2, project_selected = $2 <> '' WHERE id = $1`, run, project)
			end := t0.Add(100 * time.Minute)
			b.tick(end)
			if n := b.text(`SELECT count(*) FROM commands WHERE host = $1 AND kind = $2`, uploadHost, kind); n != "1" {
				t.Fatalf("%s %s commands, want 1", n, kind)
			}
			if b.uploads() != "0" {
				t.Fatal("uploaded before the agent stopped")
			}
			for _, s := range []time.Duration{30, 60} { // the wipe has to start 120 seconds after end
				b.tick(end.Add(s * time.Second))
				if b.uploads() != "0" {
					t.Fatalf("asked after %d seconds, with time left to wait for the stop", s)
				}
			}
			b.tick(end.Add(90 * time.Second))
			b.waiting("a tick before the wipe")
		})
	}
}

// A box that does not answer, or is not there, has had its try at the upload's limit; the answer that
// never came is marked expired so nothing runs it later, and the box is kept for the next try.
func TestHungOrOfflineUploadEndsItsTry(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, status, want string }{
		{"hung", "running", "last session upload: timed out"},
		{"offline", "queued", "last session upload: skipped (the box was offline)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			b := newUploadBox(t, devbox.ProvisionOpts{})
			b.tick(t0.Add(time.Minute))
			end := t0.Add(61 * time.Minute)
			b.tick(end)
			b.exec(`UPDATE commands SET status = $2, sent_at = CASE WHEN $2 = 'queued' THEN NULL ELSE $3::timestamptz END WHERE host = $1 AND kind = 'devbox_upload_sessions'`, uploadHost, tc.status, end)
			b.tick(end.Add(devbox.FinalUploadLimit - 30*time.Second))
			b.waiting("inside the limit")
			b.tick(end.Add(devbox.FinalUploadLimit))
			b.waiting("at the limit")
			if got := b.result(); got != tc.want {
				t.Fatalf("history says %q, want %q", got, tc.want)
			}
			if s := b.text(`SELECT status FROM commands WHERE host = $1 AND kind = 'devbox_upload_sessions'`, uploadHost); s != hostclient.CommandExpired {
				t.Fatalf("the unanswered command is %q", s)
			}
		})
	}
}

// The upload never moves the wipe past hard_expires_at: a teardown that began late gets one try out of
// what is left before it, and nothing when an evacuation used that up.
func TestLastUploadKeepsTheHardEnd(t *testing.T) {
	t.Parallel()
	hard := t0.Add(2 * time.Hour)
	t.Run("little left", func(t *testing.T) {
		t.Parallel()
		b := newUploadBox(t, devbox.ProvisionOpts{HardLifetime: 2 * time.Hour})
		b.tick(hard.Add(-70 * time.Second))
		b.waiting("70 s before the hard end")
		if ttl := b.text(`SELECT expires_at < $2 FROM commands WHERE host = $1 AND kind = 'devbox_upload_sessions'`, uploadHost, hard); ttl != "true" {
			t.Fatal("the command outlives the hard end")
		}
		b.tick(hard.Add(-30 * time.Second))
		b.gone("a tick before the hard end", "hard_lifetime", "last session upload: skipped (the box was offline)")
		if ok := b.text(`SELECT wiping_started_at < hard_expires_at AND deleted_at <= hard_expires_at FROM devbox_instances WHERE id = $1`, b.id); ok != "true" {
			t.Fatal("wiped after the hard end")
		}
	})
	t.Run("nothing left", func(t *testing.T) {
		t.Parallel()
		b := newUploadBox(t, devbox.ProvisionOpts{HardLifetime: 2 * time.Hour})
		b.tick(hard)
		b.gone("at the hard end", "hard_lifetime", "last session upload: skipped (no time left before the box's end)")
		if b.uploads() != "0" {
			t.Fatal("an upload was asked for with no time for it")
		}
	})
	t.Run("a short wipe budget", func(t *testing.T) {
		t.Parallel()
		b := newUploadBox(t, devbox.ProvisionOpts{HardLifetime: 2 * time.Hour})
		b.rec.WipeTimeout = 2 * time.Minute
		b.tick(hard.Add(-2 * time.Minute))
		b.waiting("one budget before the hard end")
		b.tick(hard.Add(-time.Minute))
		b.gone("half the budget later", "hard_lifetime", "last session upload: skipped (the box was offline)")
	})
}

// No upload is asked for from a box that was never ready or is no longer a host, or when boxes are
// given no key; a box that was ready once and is being checked again still sends its last sessions.
func TestWhichBoxesUploadLast(t *testing.T) {
	t.Parallel()
	hard := t0.Add(2 * time.Hour)
	t.Run("only a container transcript", func(t *testing.T) {
		t.Parallel()
		b := newUploadBox(t, devbox.ProvisionOpts{HardLifetime: 2 * time.Hour})
		b.exec(`DELETE FROM agents WHERE host = $1`, uploadHost)
		b.exec(`INSERT INTO bot_turn_agents (host, agent_id, workspace_id, agent, workspace, captured_at, archived)
			VALUES ($1, 'guest', 'box', '{"container_turn":"turn"}', '{}', $2, true)`, uploadHost, t0)
		const id = "aaaaaaaa-0000-4000-8000-000000000001"
		b.exec(`INSERT INTO workflows (id, account_id, name, version, created_at, updated_at) SELECT $2::uuid, account_id, 'inside', 1, $3, $3 FROM devbox_instances WHERE id = $1`, b.id, id, t0)
		b.exec(`INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at) SELECT id, 1, account_id, '{}', created_at FROM workflows WHERE id = $1`, id)
		b.exec(`INSERT INTO workflow_runs (id, account_id, workflow_id, version, host, title, input, status, runtime, created_at, updated_at, finished_at)
			SELECT id, account_id, id, 1, $2, 'inside', '', 'succeeded', 'container', $3, $3, $3 FROM workflows WHERE id = $1`, id, uploadHost, t0)
		b.exec(`INSERT INTO workflow_run_agents (run_id, host, agent_id, agent, workspace, captured_at, archived, container_id)
			VALUES ($1, $2, 'guest-2', '{}', '{}', $3, true, 'ir-x-g0')`, id, uploadHost, t0)
		b.tick(t0.Add(time.Minute))
		if b.text(`SELECT ran_agent_at FROM devbox_instances WHERE id = $1`, b.id) != "" {
			t.Fatal("a container counted as a host agent")
		}
		b.tick(hard.Add(-20 * time.Minute))
		// Every ready box is asked for a final upload, even if it may be empty.
		if b.uploads() != "1" || b.text(`SELECT ran_agent_at FROM devbox_instances WHERE id = $1`, b.id) != "" {
			t.Fatal("teardown should still accept an empty host session directory")
		}
	})
	t.Run("no key", func(t *testing.T) {
		t.Parallel()
		b := newUploadBox(t, devbox.ProvisionOpts{HardLifetime: 2 * time.Hour})
		b.rec.SessionUploads = false
		b.tick(hard.Add(-20 * time.Minute))
		b.gone("with the setting off", "hard_lifetime", "last session upload: skipped (session uploads are turned off on the server)")
	})
	t.Run("never ready", func(t *testing.T) {
		t.Parallel()
		b := newUploadBox(t, devbox.ProvisionOpts{HardLifetime: 2 * time.Hour})
		b.exec(`UPDATE devbox_instances SET state = 'verifying', ready_at = NULL WHERE id = $1`, b.id)
		b.tick(hard.Add(-20 * time.Minute))
		b.gone("never ready", "hard_lifetime", "")
	})
	t.Run("host row gone", func(t *testing.T) {
		t.Parallel()
		b := newUploadBox(t, devbox.ProvisionOpts{HardLifetime: 2 * time.Hour})
		b.tick(t0.Add(time.Minute)) // which sees that it ran an agent
		b.exec(`DELETE FROM host_keys WHERE host = $1`, uploadHost)
		b.exec(`DELETE FROM devbox_credential_leases WHERE host = $1`, uploadHost)
		b.exec(`DELETE FROM hosts WHERE name = $1`, uploadHost)
		b.tick(hard.Add(-20 * time.Minute))
		b.gone("no host", "hard_lifetime", "last session upload: skipped (the box is no longer a host)")
	})
	t.Run("being checked again", func(t *testing.T) {
		t.Parallel()
		b := newUploadBox(t, devbox.ProvisionOpts{HardLifetime: 2 * time.Hour})
		b.exec(`UPDATE devbox_instances SET state = 'verifying' WHERE id = $1`, b.id)
		b.tick(hard.Add(-20 * time.Minute))
		b.waiting("ready once")
		// a server restarted meanwhile without the setting still finishes what it began
		b.rec.SessionUploads = false
		b.exec(`UPDATE commands SET status = 'failed', error = 'unknown command kind', finished_at = $2 WHERE host = $1 AND kind = 'devbox_upload_sessions'`, uploadHost, b.now)
		b.tick(hard.Add(-19 * time.Minute))
		b.gone("refused", "hard_lifetime", "last session upload: failed (the box could not run it)")
	})
}

// A ready box whose uploader stopped, or has finished no pass for 15 minutes, says so in its row
// and history, once, and stays ready; so does its recovery.
func TestReadyBoxShowsItsUploaderHealth(t *testing.T) {
	t.Parallel()
	b := newUploadBox(t, devbox.ProvisionOpts{})
	b.insertRun(uploadHost, "running", t0) // busy, so never idle
	problem := func() string {
		b.t.Helper()
		if s := b.state(); s != "ready" {
			t.Fatalf("the uploader's health made the box %q", s)
		}
		return b.text(`SELECT pdw_upload_problem FROM devbox_instances WHERE id = $1`, b.id)
	}
	report := func(running bool, last any) {
		b.exec(`UPDATE devbox_instances SET pdw_upload_running = $2, pdw_upload_last_pass_at = $3 WHERE id = $1`, b.id, running, last)
	}
	b.tick(t0.Add(14 * time.Minute))
	if p := problem(); p != "" {
		t.Fatalf("a new box: %q", p)
	}
	b.tick(t0.Add(15 * time.Minute)) // it never reported a pass
	silent := "no successful session upload to PDW for 15 minutes"
	if p := problem(); p != silent {
		t.Fatalf("silent from the start: %q", p)
	}
	report(true, t0.Add(16*time.Minute))
	b.tick(t0.Add(17 * time.Minute))
	if p := problem(); p != "" {
		t.Fatalf("recovered: %q", p)
	}
	report(false, t0.Add(16*time.Minute))
	b.tick(t0.Add(18 * time.Minute))
	b.tick(t0.Add(19 * time.Minute))
	stopped := "the PDW session uploader is not running"
	if p := problem(); p != stopped {
		t.Fatalf("stopped: %q", p)
	}
	report(true, t0.Add(20*time.Minute))
	b.tick(t0.Add(34 * time.Minute))
	b.tick(t0.Add(35 * time.Minute))
	if p := problem(); p != silent {
		t.Fatalf("silent for 15 minutes: %q", p)
	}
	rows, err := b.d.Owner.Query(t.Context(), `SELECT error || detail FROM devbox_instance_events WHERE instance_id = $1 AND state = 'ready' AND (error || detail) LIKE '%session upload%' ORDER BY id`, b.id)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		got = append(got, s)
	}
	ok := "session uploads to PDW are working again"
	if want := []string{silent, ok, stopped, ok, silent}; !slices.Equal(got, want) {
		t.Fatalf("history %q, want %q", got, want)
	}
	if e := b.text(`SELECT last_error FROM devbox_instances WHERE id = $1`, b.id); e != "" {
		t.Fatalf("last_error %q", e)
	}
	b.rec.SessionUploads = false
	b.exec(`UPDATE devbox_instances SET pdw_upload_problem = '' WHERE id = $1`, b.id)
	b.tick(t0.Add(36 * time.Minute))
	if p := problem(); p != "" {
		t.Fatalf("with the setting off: %q", p)
	}
}

// Nobody but teardown stops a box's uploader.
func TestUploadCommandIsNotForTheCommandsAPI(t *testing.T) {
	t.Parallel()
	b := newUploadBox(t, devbox.ProvisionOpts{})
	if _, err := fleet.New(b.d.Owner).Enqueue(t.Context(), uploadHost, hostclient.DevboxUploadSessionsKind, nil, time.Minute, t0); err == nil || !strings.Contains(err.Error(), "queued only by devbox management") {
		t.Fatalf("err = %v", err)
	}
}
