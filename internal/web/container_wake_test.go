package web

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/scheduler"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// A V2 run that waits keeps its container and the room booked for it (run_placements), so whatever
// wakes it reaches it at once: it never waits in the V1 queue, which does not start V2 runs. Runs
// that an earlier version put in that queue are started from there, once.

// wakeRig is a V2 run on host-1, with its container up and its place booked, and the host's stream.
type wakeRig struct {
	*livenessRun
	b *rawHost
}

func newWakeRig(t *testing.T) *wakeRig {
	t.Helper()
	f := newStallFixture(t)
	l := newLivenessRun(t, f)
	g := &wakeRig{livenessRun: l, b: stallReport(t, f.h, wfReport())}
	g.exec(t, `INSERT INTO run_placements (run_id, account_id, req_cpus, req_mem, req_disk, host, queued_at, placed_at)
		SELECT id, account_id, 2, 4294967296, 10737418240, 'host-1', $2, $2 FROM workflow_runs WHERE id = $1`, l.id, f.clock.Now())
	return g
}

func (g *wakeRig) exec(t *testing.T, q string, args ...any) {
	t.Helper()
	if _, err := g.f.d.Owner.Exec(t.Context(), q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

// room measures host-1 with free bytes available of 16 GiB.
func (g *wakeRig) room(t *testing.T, free int64) {
	t.Helper()
	g.f.clock.Add(time.Minute)
	memMinute(t, g.b, g.f.clock.Now(), 16*gib, free)
}

// ask has the run wait on a question.
func (g *wakeRig) ask(t *testing.T) {
	t.Helper()
	if code, msg := move(t, g.f.h, g.key, g.id, map[string]string{"move": "ask", "note": "Which colour?"}); code != http.StatusOK {
		t.Fatalf("ask: %d %s", code, msg)
	}
	g.want(t, workflow.Waiting)
}

// stick leaves the run as an earlier version left one answered while its host was full: in the
// queue, with its answer saved, its container still up.
func (g *wakeRig) stick(t *testing.T, answer string) {
	t.Helper()
	g.ask(t)
	g.exec(t, `WITH e AS (INSERT INTO workflow_run_events (run_id, account_id, at, kind, step, text)
			SELECT id, account_id, $2, 'reply', step, $3 FROM workflow_runs WHERE id = $1 RETURNING id)
		UPDATE workflow_runs SET status = 'queued', note = '', queue_reason = 'host-1 is near capacity', queue_priority_reason = 'resumed',
			resume_queued_at = $2, resume_prompt = 'Zach replied to your note:' || E'\n\n' || $3, resume_event_id = (SELECT id FROM e), updated_at = $2
		WHERE id = $1`, g.id, g.f.clock.Now(), answer)
}

func (g *wakeRig) post(t *testing.T, path, body string) (int, string) {
	t.Helper()
	rec := call(t, g.f.h, http.MethodPost, "/api/workflow-runs/"+g.id+path, body, sameOriginFetch)
	return rec.Code, rec.Body.String()
}

// input sends the run what an agent on host-1 sends with `intelligence workflow input`.
func (g *wakeRig) input(t *testing.T, text string) {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"text": text})
	rec := call(t, anon(g.f.h), http.MethodPost, "/api/workflow-runs/"+g.id+"/input", string(body), map[string]string{"Authorization": "Bearer " + g.key})
	if rec.Code != http.StatusOK {
		t.Errorf("input: %d %s", rec.Code, rec.Body)
	}
}

func (g *wakeRig) want(t *testing.T, status string) {
	t.Helper()
	if got := runField(t, g.f.h, g.id, "status"); got != status {
		t.Fatalf("the V2 run is %v (%v), want %s", got, runField(t, g.f.h, g.id, "queue_reason"), status)
	}
}

// sent is the text of every message sent to the orchestrator in the run's container, oldest first.
func (g *wakeRig) sent(t *testing.T) []string {
	t.Helper()
	rows, err := g.f.d.Owner.Query(t.Context(), `SELECT args->>'text' FROM commands WHERE kind = 'send_message' AND host = 'host-1'
		AND args->>'runContainer' = $1 AND args->>'agentId' = 'orch-c' ORDER BY created_at, id`, g.id)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// wantOnce checks that the orchestrator is sent each of texts exactly once.
func (g *wakeRig) wantOnce(t *testing.T, texts ...string) {
	t.Helper()
	all := strings.Join(g.sent(t), "\n=====\n")
	for _, text := range texts {
		if n := strings.Count(all, text); n != 1 {
			t.Fatalf("%q was sent %d times, want once:\n%s", text, n, all)
		}
	}
}

func (g *wakeRig) events(t *testing.T, kind string) int {
	t.Helper()
	return countRows(t, g.f.d, `SELECT count(*) FROM workflow_run_events WHERE run_id = $1 AND kind = $2`, g.id, kind)
}

// started checks that the run left the queue once and nothing of the queue is left on it.
func (g *wakeRig) started(t *testing.T) {
	t.Helper()
	g.want(t, workflow.Running)
	if n := g.events(t, "dequeued"); n != 1 {
		t.Fatalf("the stuck run was started %d times, want once", n)
	}
	if n := countRows(t, g.f.d, `SELECT count(*) FROM workflow_runs WHERE id = $1 AND resume_queued_at IS NULL AND resume_prompt = ''
		AND resume_event_id IS NULL AND queue_reason = ''`, g.id); n != 1 {
		t.Fatal("the started run still carries its place in the queue")
	}
}

// server is the engine of a server that has just started: it has only what the database holds.
func (g *wakeRig) server() *workflow.Engine { return workflow.NewEngine(g.f.d.Owner, g.f.clock.Now) }

func (g *wakeRig) startQueued(t *testing.T) {
	t.Helper()
	if err := g.server().StartQueued(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestReplyReachesAContainerRunWhateverItsHostsRoom(t *testing.T) {
	t.Parallel()
	for name, free := range map[string]int64{"full": gib / 2, "room": 12 * gib} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newWakeRig(t)
			g.ask(t)
			g.room(t, free)
			if code, body := g.post(t, "/reply", `{"text":"Paint it teal"}`); code != http.StatusNoContent {
				t.Fatalf("reply: %d %s", code, body)
			}
			g.want(t, workflow.Running)
			g.wantOnce(t, "Paint it teal")
			if n := g.events(t, "queued"); n != 0 {
				t.Fatalf("the answered V2 run went through the queue (%d queued events)", n)
			}
			// The server restarts, and its queue passes: nothing goes again.
			g.startQueued(t)
			g.wantOnce(t, "Paint it teal")
		})
	}
}

// An approval reaches a V2 run on a full machine, parked for its sign-off or waiting there on an ask.
func TestApprovalReachesAContainerRunOnAFullHost(t *testing.T) {
	t.Parallel()
	for _, status := range []string{workflow.ParkedSignoff, workflow.Waiting} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			g := newWakeRig(t)
			step := slices.IndexFunc(workflow.Starting.Steps, func(s workflow.Step) bool { return s.Kind == workflow.KindSignoff })
			g.exec(t, `UPDATE workflow_runs SET step = $2 WHERE id = $1`, g.id, step)
			if code, msg := move(t, g.f.h, g.key, g.id, map[string]string{"move": "ask", "note": "May this land?"}); code != http.StatusOK {
				t.Fatalf("ask: %d %s", code, msg)
			}
			g.exec(t, `UPDATE workflow_runs SET status = $2 WHERE id = $1`, g.id, status)
			g.room(t, gib/2)
			if code, body := g.post(t, "/reply", `{"text":"Yes, land it","approve":true}`); code != http.StatusNoContent {
				t.Fatalf("approve: %d %s", code, body)
			}
			g.want(t, workflow.Running)
			g.wantOnce(t, "Yes, land it")
			if n := g.events(t, "signoff_approved"); n != 1 {
				t.Fatalf("%d approvals recorded, want 1", n)
			}
		})
	}
}

// Of two replies at once, one answers the question and the other is refused.
func TestTwoRepliesAtOnceWakeAContainerRunOnce(t *testing.T) {
	t.Parallel()
	g := newWakeRig(t)
	g.ask(t)
	g.room(t, gib/2)
	codes := make([]int, 2)
	var wg sync.WaitGroup
	for i := range codes {
		wg.Go(func() { codes[i], _ = g.post(t, "/reply", `{"text":"Paint it teal"}`) })
	}
	wg.Wait()
	slices.Sort(codes)
	if !slices.Equal(codes, []int{http.StatusNoContent, http.StatusConflict}) {
		t.Fatalf("two replies at once: %v", codes)
	}
	g.want(t, workflow.Running)
	g.wantOnce(t, "Paint it teal")
}

// A run stuck in the queue before the change starts by itself, once, however many servers pass over
// it, with its saved answer and what came for it later, on a full host.
func TestStuckContainerRunStartsOnce(t *testing.T) {
	t.Parallel()
	g := newWakeRig(t)
	g.stick(t, "Paint it teal")
	g.room(t, gib/2)
	g.started(t)
	g.wantOnce(t, "Paint it teal")
	for range 2 {
		g.startQueued(t)
	}
	g.started(t)
	if sent := g.sent(t); len(sent) != 1 {
		t.Fatalf("sent %q", sent)
	}
	if n := countRows(t, g.f.d, `SELECT count(*) FROM workflow_run_input_deliveries d JOIN workflow_run_events e ON e.id = d.event_id
		WHERE d.run_id = $1 AND e.kind = 'reply' AND d.via = 'original' AND d.command_id IS NOT NULL`, g.id); n != 1 {
		t.Fatalf("%d deliveries recorded for the answer, want 1", n)
	}
}

// Somebody writes to the stuck run again before the server that starts it is up, or while it does:
// it still starts once, and gets the saved answer and each later message once.
func TestStuckContainerRunAnsweredAgainStartsOnce(t *testing.T) {
	t.Parallel()
	t.Run("before", func(t *testing.T) {
		t.Parallel()
		g := newWakeRig(t)
		g.stick(t, "Paint it teal")
		if code, body := g.post(t, "/reply", `{"text":"Did you see this?"}`); code != http.StatusConflict {
			t.Fatalf("a second reply to a queued run: %d %s", code, body)
		}
		// An email in the run's thread joins the saved answer; a note from the run page waits beside it.
		g.exec(t, `UPDATE workflow_runs SET resume_prompt = resume_prompt || E'\n\nAn email arrived:\n\nTwo coats' WHERE id = $1`, g.id)
		g.input(t, "And the door too")
		g.startQueued(t)
		g.started(t)
		g.wantOnce(t, "Paint it teal", "Two coats", "And the door too")
	})
	t.Run("meanwhile", func(t *testing.T) {
		t.Parallel()
		g := newWakeRig(t)
		g.stick(t, "Paint it teal")
		var wg sync.WaitGroup
		errs := make([]error, 4)
		for i := range errs {
			wg.Go(func() { errs[i] = g.server().StartQueued(t.Context()) })
		}
		wg.Go(func() { g.input(t, "And the door too") })
		wg.Wait()
		if err := errors.Join(errs...); err != nil {
			t.Fatal(err)
		}
		g.startQueued(t) // a pass leaves a run that is being written to for the next one
		g.started(t)
		g.wantOnce(t, "Paint it teal", "And the door too")
	})
}

// A stuck run that is canceled stays canceled, also when the cancel comes as the server starts it.
func TestStuckContainerRunCanceled(t *testing.T) {
	t.Parallel()
	t.Run("before", func(t *testing.T) {
		t.Parallel()
		g := newWakeRig(t)
		g.stick(t, "Paint it teal")
		if code, body := g.post(t, "/cancel", `{}`); code != http.StatusNoContent {
			t.Fatalf("cancel: %d %s", code, body)
		}
		g.startQueued(t)
		g.want(t, workflow.Canceled)
		if sent := g.sent(t); len(sent) != 0 {
			t.Fatalf("a canceled run was sent %q", sent)
		}
	})
	t.Run("meanwhile", func(t *testing.T) {
		t.Parallel()
		g := newWakeRig(t)
		g.stick(t, "Paint it teal")
		var err error
		var wg sync.WaitGroup
		wg.Go(func() { err = g.server().StartQueued(t.Context()) })
		code, body := g.post(t, "/cancel", `{}`)
		wg.Wait()
		if err != nil || code != http.StatusNoContent {
			t.Fatalf("start: %v; cancel: %d %s", err, code, body)
		}
		g.startQueued(t)
		g.want(t, workflow.Canceled)
		if sent := g.sent(t); len(sent) > 1 {
			t.Fatalf("sent %q", sent)
		}
	})
}

// An answered or stuck run whose container stopped does not stay in the queue: the watchdog stalls
// it, and Resume sends it back to its pool for a new container, which the V1 queue leaves alone.
func TestWokenContainerRunWithoutItsContainerIsRestarted(t *testing.T) {
	t.Parallel()
	for _, stuck := range []bool{false, true} {
		t.Run(map[bool]string{false: "answered", true: "stuck"}[stuck], func(t *testing.T) {
			t.Parallel()
			g := newWakeRig(t)
			if stuck {
				g.stick(t, "Paint it teal")
			} else {
				g.ask(t)
			}
			g.room(t, gib/2)
			g.sample(t, 0, false, http.StatusOK)
			if stuck {
				g.startQueued(t)
			} else if code, body := g.post(t, "/reply", `{"text":"Paint it teal"}`); code != http.StatusNoContent {
				t.Fatalf("reply: %d %s", code, body)
			}
			g.want(t, workflow.Running)
			e := g.server()
			for range 14 {
				if err := e.ReconcileContainerStalls(t.Context()); err != nil {
					t.Fatal(err)
				}
				g.f.clock.Add(time.Minute)
				g.sample(t, 0, false, http.StatusOK)
			}
			g.want(t, workflow.Stalled)
			if code, body := g.resume(t); code != http.StatusNoContent {
				t.Fatalf("resume: %d %s", code, body)
			}
			g.startQueued(t)
			g.want(t, workflow.Queued)
			if n := countRows(t, g.f.d, `SELECT count(*) FROM workflow_runs r JOIN run_placements p ON p.run_id = r.id
				WHERE r.id = $1 AND r.host = '' AND p.host IS NULL AND r.resume_queued_at IS NULL`, g.id); n != 1 {
				t.Fatal("the run is not back in its pool for a new container")
			}
			g.wantOnce(t, "Paint it teal")
		})
	}
}

// A stuck run whose host is lost goes back to its pool, as any run of a lost host does.
func TestStuckContainerRunOnALostHostGoesBackToItsPool(t *testing.T) {
	t.Parallel()
	g := newWakeRig(t)
	g.stick(t, "Paint it teal")
	g.f.clock.Add(time.Hour)
	g.exec(t, `UPDATE hosts SET stream_id = NULL, last_seen = $1 WHERE name = 'host-1'`, g.f.clock.Now().Add(-time.Hour))
	sched := &scheduler.Scheduler{DB: g.f.d.Owner, Now: g.f.clock.Now, Logf: t.Logf}
	g.startQueued(t)
	if err := sched.Pass(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, g.f.d, `SELECT count(*) FROM workflow_runs r JOIN run_placements p ON p.run_id = r.id
		WHERE r.id = $1 AND r.status = 'queued' AND r.host = '' AND p.host IS NULL AND p.lost_host = 'host-1' AND r.resume_queued_at IS NULL`, g.id); n != 1 {
		t.Fatalf("the run is %v on %q, not back in its pool", runField(t, g.f.h, g.id, "status"), runField(t, g.f.h, g.id, "host"))
	}
}

// An answer to a V2 run whose machine is away for a while waits for the machine, not in the queue.
func TestReplyToAContainerRunWaitsForItsAwayHost(t *testing.T) {
	t.Parallel()
	g := newWakeRig(t)
	g.ask(t)
	g.f.clock.Add(10 * time.Minute)
	g.exec(t, `UPDATE hosts SET intermittent = true, stream_id = NULL, last_seen = $1 WHERE name = 'host-1'`, g.f.clock.Now().Add(-9*time.Minute))
	if code, body := g.post(t, "/reply", `{"text":"Paint it teal"}`); code != http.StatusNoContent {
		t.Fatalf("reply: %d %s", code, body)
	}
	g.want(t, workflow.Running)
	g.f.clock.Add(time.Hour)
	g.startQueued(t)
	b := stallReport(t, g.f.h, wfReport()) // the machine is back
	for {
		c := b.command()
		if c.Kind != hostclient.SendMessageKind {
			continue
		}
		if !strings.Contains(string(c.Args), "Paint it teal") {
			t.Fatalf("the machine got %s", c.Args)
		}
		break
	}
	g.wantOnce(t, "Paint it teal")
}

// V1 runs keep their queue: answered ones wait their turn for room, in order, though a V2 run beside
// them goes on.
func TestV1RunStillWaitsItsTurnBesideAWokenContainerRun(t *testing.T) {
	t.Parallel()
	g := newWakeRig(t)
	first := launched(t, g.f, g.b, "first")
	second := launched(t, g.f, g.b, "second")
	g.stick(t, "Paint it teal")
	g.room(t, gib/2)
	for i, run := range []string{first, second} {
		g.exec(t, `UPDATE workflow_runs SET status = 'queued', resume_queued_at = $2, resume_prompt = 'carry on' WHERE id = $1`,
			run, g.f.clock.Now().Add(time.Duration(i)*time.Second))
	}
	g.startQueued(t)
	g.started(t)
	for i, run := range []string{first, second} {
		if got := runField(t, g.f.h, run, "status"); got != workflow.Queued {
			t.Fatalf("V1 run %d is %v on a full host, want queued", i, got)
		}
		if n := countRows(t, g.f.d, `SELECT position FROM workflow_run_queue WHERE run_id = $1`, run); n != i+1 {
			t.Fatalf("V1 run %d is number %d in line", i, n)
		}
	}
}

// What else wakes a run cannot leave a V2 run in the queue: the end of a run it waits on is a
// message to it; the model quota watcher's answer to an ask, and an evacuation, are for V1 runs.
func TestOtherWakesDoNotQueueAContainerRun(t *testing.T) {
	t.Parallel()
	t.Run("the run it waits on ends", func(t *testing.T) {
		t.Parallel()
		g := newWakeRig(t)
		other := launched(t, g.f, g.b, "other")
		g.exec(t, `UPDATE workflow_runs SET activity_waiting_on = $2 WHERE id = $1`, g.id, other)
		g.room(t, gib/2)
		if rec := call(t, g.f.h, http.MethodPost, "/api/workflow-runs/"+other+"/cancel", `{}`, sameOriginFetch); rec.Code != http.StatusNoContent {
			t.Fatalf("cancel: %d %s", rec.Code, rec.Body)
		}
		g.want(t, workflow.Running)
		g.wantOnce(t, "which this run was waiting on, ended")
	})
	t.Run("a model is back", func(t *testing.T) {
		t.Parallel()
		h, d, _, e, b, wf, token := setupModelQuotaFixture(t)
		run := startRun(t, h, wf, "Fix the widget")
		succeed(t, b, b.command(), `{"workspaceId":"w-1","agentId":"orch-1"}`)
		for _, q := range []string{
			`UPDATE workflow_runs SET runtime = 'container', status = 'waiting', note = 'No eligible model in ` + token + `: which model?'`,
			`UPDATE usage_readings SET used_pct = 10, last_observed = now()`,
		} {
			if _, err := d.Owner.Exec(t.Context(), q); err != nil {
				t.Fatal(err)
			}
		}
		if err := e.ReconcileModelWaits(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := runField(t, h, run, "status"); got != workflow.Waiting {
			t.Fatalf("the V2 run is %v, want still waiting on its ask", got)
		}
	})
	t.Run("an evacuation", func(t *testing.T) {
		t.Parallel()
		g := newWakeRig(t)
		var account int64
		if err := g.f.d.Owner.QueryRow(t.Context(), `SELECT account_id FROM workflow_runs WHERE id = $1`, g.id).Scan(&account); err != nil {
			t.Fatal(err)
		}
		if err := g.server().EvacuateFromDevbox(t.Context(), account, g.id, "its box expired"); err == nil {
			t.Fatal("a V2 run was evacuated")
		}
		g.want(t, workflow.Running)
	})
}

// End to end: a stuck run whose host is lost gets its saved answer in the new container it is given.
func TestStuckContainerRunsAnswerSurvivesALostHost(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := g.d.Owner.Exec(t.Context(), q, args...); err != nil {
			t.Fatal(err)
		}
	}
	run := g.start(g.workflow("Paint", v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo})), "Paint the shed")
	g.launch(run)
	exec(`INSERT INTO workflow_run_events (run_id, account_id, at, kind, step, text) SELECT id, account_id, now(), 'reply', step, 'Paint it teal' FROM workflow_runs WHERE id = $1`, run)
	exec(`UPDATE workflow_runs SET status = 'queued', queue_reason = 'host-a is near capacity', resume_queued_at = now(), resume_prompt = 'Paint it teal',
		resume_event_id = (SELECT max(id) FROM workflow_run_events WHERE run_id = $1 AND kind = 'reply') WHERE id = $1`, run)
	exec(`UPDATE hosts SET stream_id = NULL, last_seen = now() - interval '1 day' WHERE name = 'host-a'`)
	if err := g.h.srv.wf.StartQueued(t.Context()); err != nil {
		t.Fatal(err)
	}
	g.pass()
	if status, host, _ := g.run(run); status != workflow.Queued || host != "" {
		t.Fatalf("the run of a lost host is %s on %q", status, host)
	}
	exec(`UPDATE hosts SET stream_id = gen_random_uuid(), last_seen = now(), capacity_at = now(), lifecycle = 'ready' WHERE name = 'host-a'`)
	g.pass()
	g.deliver()
	if status, _, _ := g.run(run); status != workflow.Running {
		t.Fatalf("the run is %s after its new container", status)
	}
	if n := countRows(t, g.d, `SELECT count(*) FROM commands WHERE kind = 'create_workspace' AND args->>'runContainer' = $1 AND args::text LIKE '%Paint it teal%'`, run); n != 1 {
		t.Fatalf("%d new orchestrators were told the saved answer, want 1", n)
	}
}
