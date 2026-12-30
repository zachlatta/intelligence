package web

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

func (f burstHost) capRuns(n int) {
	f.t.Helper()
	ownerExec(f.t, f.d, `INSERT INTO host_admission_overrides(host,max_concurrent_runs) VALUES('host-1',$1)
 ON CONFLICT(host) DO UPDATE SET max_concurrent_runs=excluded.max_concurrent_runs`, n)
}

func (f burstHost) pauseRun(id string) {
	f.t.Helper()
	setRun(f.t, f.d, id, "paused_at=$2,activity_waiting_on='more room'", f.clock.Now())
}

func TestIdleQueueDeploy(t *testing.T) {
	t.Parallel()
	f := newBurstHost(t)
	wf := fixedWorkflow(t, f.h)
	f.report(48*gib, 3*gib, nil)
	paused, stalled, deploy := f.going(wf, "paused"), f.going(wf, "stalled"), f.going(wf, "deploy")
	f.capRuns(2)
	ownerExec(t, f.d, `INSERT INTO workflow_run_claims(run_id,account_id,deliverable,claimed_at) VALUES($1,$2,'deploy',$3)`, deploy, f.h.acct.ID, f.clock.Now())
	setRun(t, f.d, deploy, "status='waiting'")
	e := workflow.NewEngine(f.d.Owner, f.clock.Now)
	if err := e.Reply(t.Context(), f.h.acct.ID, deploy, "proceed"); err != nil {
		t.Fatal(err)
	}
	if f.status(deploy) != workflow.Queued || !strings.Contains(f.reason(deploy), "concurrency") {
		t.Fatal("claim skipped the cap")
	}
	f.pauseRun(paused)
	setRun(t, f.d, stalled, "status='stalled'")
	f.showAgents(map[string]string{"paused": "idle", "stalled": "idle"})
	f.capRuns(1)
	if err := e.StartQueued(t.Context()); err != nil {
		t.Fatal(err)
	}
	if f.status(deploy) != workflow.Running {
		t.Fatalf("idle runs held the claim: %s", f.reason(deploy))
	}
	if text := f.message("deploy"); strings.Count(text, "proceed") != 1 {
		t.Fatal(text)
	}
}

func TestIdleQueueDeployHolder(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		claim                    string
		stalled, liveWait, keeps bool
	}{
		{"app deploy", false, false, true},
		{"app-deploy", true, false, true},
		{"app deploy", false, true, false},
		{"app deployment", false, false, false},
		{"https://example.com/app-deploy", false, false, false},
	} {
		t.Run(tc.claim, func(t *testing.T) {
			t.Parallel()
			f := newBurstHost(t)
			wf := fixedWorkflow(t, f.h)
			holder := f.going(wf, "holder")
			f.capRuns(1)
			next := startRun(t, f.h, wf, "next")
			ownerExec(t, f.d, `INSERT INTO workflow_run_claims(run_id,account_id,deliverable,claimed_at) VALUES($1,$2,$3,$4)`, holder, f.h.acct.ID, tc.claim, f.clock.Now())
			f.pauseRun(holder)
			if tc.stalled {
				setRun(t, f.d, holder, "status='stalled'")
			} else if tc.liveWait {
				setRun(t, f.d, holder, "activity_waiting_on=$2", next)
			}
			f.showAgents(map[string]string{"holder": "idle"})
			f.report(48*gib, 3*gib, nil)
			e := workflow.NewEngine(f.d.Owner, f.clock.Now)
			if err := e.StartQueued(t.Context()); err != nil {
				t.Fatal(err)
			}
			if got := f.status(next); (got == workflow.Queued) != tc.keeps {
				t.Fatalf("next run is %s, want holder keeping its place = %t", got, tc.keeps)
			}
			if !tc.keeps {
				return
			}
			if _, err := e.AddInput(t.Context(), f.h.acct.ID, holder, "stop the push"); err != nil {
				t.Fatal(err)
			}
			if f.status(holder) != workflow.Running || !strings.Contains(f.message("holder"), "stop the push") {
				t.Fatal("claim holder did not get its message at once")
			}
			f.clock.Add(time.Second)
			f.pauseRun(holder)
			f.showAgents(map[string]string{"holder": "idle"})
			// Simulate relinquishing the claim while still paused.
			ownerExec(t, f.d, "DELETE FROM workflow_run_claims WHERE run_id=$1", holder)
			if err := e.StartQueued(t.Context()); err != nil {
				t.Fatal(err)
			}
			if f.status(next) == workflow.Queued {
				t.Fatal("idle pause kept a place after the claim was gone")
			}
		})
	}
}

func TestIdleQueueEvidence(t *testing.T) {
	t.Parallel()
	for _, why := range []string{"worker", "background", "command", "test line", "stale", "missing", "no minute", "no minute stale", "self-start", "reported progress", "login", "login resumed"} {
		t.Run(why, func(t *testing.T) {
			t.Parallel()
			f := newBurstHost(t)
			wf := fixedWorkflow(t, f.h)
			run := f.going(wf, "orch")
			f.pauseRun(run)
			f.capRuns(1)
			f.showAgents(map[string]string{"orch": "idle"})
			var line []string
			switch why {
			case "self-start":
				f.showAgents(map[string]string{"orch": "running"})
			case "background":
				rep := wfReport()
				rep.Paseo.Agents = []hostclient.Agent{{ID: "orch", WorkspaceID: "w-orch", Status: "idle", WaitingOn: 1}}
				if ack := f.b.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
					t.Fatal(ack.Error)
				}
			case "worker":
				rep := wfReport()
				rep.Paseo.Agents = []hostclient.Agent{{ID: "orch", WorkspaceID: "w-orch", Status: "idle"}, {ID: "child", ParentID: "orch", WorkspaceID: "other", Status: "initializing"}}
				if ack := f.b.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
					t.Fatal(ack.Error)
				}
			case "command":
				ownerExec(t, f.d, `INSERT INTO commands(host,kind,args,status,created_at,expires_at) VALUES('host-1','send_message','{"agentId":"orch"}','running',$1,$2)`, f.clock.Now(), f.clock.Now().Add(time.Hour))
			case "login", "login resumed":
				ownerExec(t, f.d, `INSERT INTO agent_interruptions(host,agent_id,seq,at,provider,model,title,reason,message,run_id,detected_at)
 VALUES('host-1','orch',1,$1,'claude','','','login_expired','',$2,$1)`, f.clock.Now(), run)
				if why == "login resumed" {
					f.clock.Add(time.Second)
					if err := workflow.NewEngine(f.d.Owner, f.clock.Now).RecoverInterruptions(t.Context()); err != nil {
						t.Fatal(err)
					}
					f.message("orch")
				}
			case "test line":
				line = []string{"orch"}
			case "stale", "no minute stale":
				f.clock.Add(2 * time.Minute)
			case "missing":
				f.showAgents(nil)
			case "reported progress":
				if code, msg := move(t, f.h, keyOf(t, f.h, "host-1"), run, map[string]string{"move": "status", "now": "working"}); code != http.StatusOK {
					t.Fatal(msg)
				}
			}
			if !strings.HasPrefix(why, "no minute") {
				f.report(48*gib, 3*gib, map[string]int64{"orch": gib}, line...)
			}
			next := startRun(t, f.h, wf, "next")
			if why == "no minute" {
				if f.status(next) == workflow.Queued {
					t.Fatalf("fresh idle report ignored: %s", f.reason(next))
				}
			} else if f.status(next) != workflow.Queued || !strings.Contains(f.reason(next), "concurrency") {
				t.Fatalf("not charged: %s %s", f.status(next), f.reason(next))
			}
		})
	}
}

func TestIdleQueueConcurrentInputs(t *testing.T) {
	t.Parallel()
	f := newBurstHost(t)
	wf := fixedWorkflow(t, f.h)
	agents := map[string]string{}
	var ids []string
	for i := range 6 {
		agent := fmt.Sprintf("worker-%d", i)
		id := f.going(wf, agent)
		ids = append(ids, id)
		agents[agent] = "idle"
		f.pauseRun(id)
	}
	f.report(64*gib, 8*gib, nil)
	f.showAgents(agents)
	f.capRuns(2)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	// Hold the real queue lock until competing servers have arrived. They
	// must not hold a run row while waiting behind it.
	blocker, err := f.d.Owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck
	if _, err = blocker.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended('workflow-queue/host-1',0))"); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	results := make(chan error, len(ids))
	for _, id := range ids {
		go func() {
			<-start
			_, err := workflow.NewEngine(f.d.Owner, f.clock.Now).AddInput(ctx, f.h.acct.ID, id, "first-"+id)
			results <- err
		}()
	}
	close(start)
	for {
		var waiting int
		if err = blocker.QueryRow(ctx, `SELECT count(*) FROM pg_locks w JOIN pg_locks b
 ON (w.locktype,w.database,w.classid,w.objid,w.objsubid)=(b.locktype,b.database,b.classid,b.objid,b.objsubid)
 WHERE b.pid=pg_backend_pid() AND b.locktype='advisory' AND NOT w.granted`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting >= 2 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, err = blocker.Exec(ctx, "SELECT id FROM workflow_runs FOR UPDATE NOWAIT"); err != nil {
		t.Fatal(err)
	}
	if err = blocker.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	for range ids {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	if n := countRows(t, f.d, "SELECT count(*) FROM workflow_runs WHERE status='running' AND dequeued_at IS NOT NULL"); n != 2 {
		t.Fatalf("started %d, want 2", n)
	}
	rows, err := f.d.Owner.Query(ctx, `SELECT id::text FROM workflow_runs WHERE status='queued' ORDER BY resume_queued_at,id`)
	if err != nil {
		t.Fatal(err)
	}
	order, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil || len(order) != 4 {
		t.Fatalf("queue %v, %v", order, err)
	}
	restarted := workflow.NewEngine(f.d.Owner, f.clock.Now)
	if _, err := restarted.AddInput(ctx, f.h.acct.ID, order[0], "second-note"); err != nil {
		t.Fatal(err)
	}
	for _, next := range order {
		if n := countRows(t, f.d, "SELECT count(*) FROM workflow_runs WHERE status='running'"); n != 2 {
			t.Fatalf("%d active", n)
		}
		ownerExec(t, f.d, `UPDATE workflow_runs SET status='succeeded',finished_at=$1 WHERE id=(SELECT id FROM workflow_runs WHERE status='running' ORDER BY id LIMIT 1)`, f.clock.Now())
		if err := restarted.StartQueued(ctx); err != nil {
			t.Fatal(err)
		}
		if f.status(next) != workflow.Running {
			t.Fatalf("out of order: %s", f.reason(next))
		}
	}
	var texts string
	if err := f.d.Owner.QueryRow(ctx, `SELECT string_agg(args->>'text',' ') FROM commands WHERE kind='send_message'`).Scan(&texts); err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		if strings.Count(texts, "first-"+id) != 1 {
			t.Errorf("missing or repeated input %s", id)
		}
	}
	if strings.Count(texts, "second-note") != 1 || countRows(t, f.d, "SELECT count(*) FROM workflow_run_input_deliveries WHERE via='original'") != len(ids)+1 {
		t.Fatal("wrong deliveries after restart")
	}
}

func TestIdleQueueSelfStart(t *testing.T) {
	t.Parallel()
	f := newBurstHost(t)
	wf := fixedWorkflow(t, f.h)
	id := f.going(wf, "orch")
	f.pauseRun(id)
	f.showAgents(map[string]string{"orch": "idle"})
	f.report(32*gib, 31*gib, nil)
	e := workflow.NewEngine(f.d.Owner, f.clock.Now)
	if _, err := e.AddInput(t.Context(), f.h.acct.ID, id, "new request"); err != nil {
		t.Fatal(err)
	}
	if f.status(id) != workflow.Queued {
		t.Fatal("wake did not queue")
	}
	f.showAgents(map[string]string{"orch": "running"})
	f.capRuns(1)
	// Start now skips the ordinary queue but still has to obey this cap.
	other := startRun(t, f.h, wf, "next")
	ownerExec(t, f.d, "UPDATE host_minutes SET mem_available_min=mem_total")
	if err := e.StartNow(t.Context(), f.h.acct.ID, other); err == nil || !strings.Contains(err.Error(), "concurrency") {
		t.Fatalf("self-start went uncounted: %v", err)
	}
}

func TestIdleQueueWakeBeforeNextReport(t *testing.T) {
	t.Parallel()
	f := newBurstHost(t)
	wf := fixedWorkflow(t, f.h)
	run, other := f.going(wf, "idle"), f.going(wf, "other")
	f.pauseRun(run)
	setRun(t, f.d, run, "activity_waiting_on=$2", other)
	f.showAgents(map[string]string{"idle": "idle", "other": "running"})
	f.capRuns(2)
	f.clock.Add(time.Second)
	if code, msg := moveAny(t, f.h, keyOf(t, f.h, "host-1"), other, map[string]any{"move": "landed", "landed": map[string]any{"base": landBase, "landed": landLanded, "files": 1}}); code != http.StatusOK {
		t.Fatal(msg)
	}
	f.message("idle")
	f.pauseRun(run) // The new turn has yielded again but the report still predates it.
	next := startRun(t, f.h, wf, "another run")
	if f.status(next) != workflow.Queued {
		t.Fatal("old report gave a just-woken run's place away")
	}
	f.clock.Add(time.Second)
	f.showAgents(map[string]string{"idle": "idle", "other": "running"})
	if err := workflow.NewEngine(f.d.Owner, f.clock.Now).StartQueued(t.Context()); err != nil {
		t.Fatal(err)
	}
	if f.status(next) != workflow.StartingOrchestrator {
		t.Fatal(f.reason(next))
	}
}

func TestIdleQueueTranscriptChat(t *testing.T) {
	t.Parallel()
	f := newBurstHost(t)
	wf := fixedWorkflow(t, f.h)
	run := f.going(wf, "orch")
	f.going(wf, "other")
	f.showAgents(map[string]string{"orch": "idle", "other": "running"})
	f.pauseRun(run)
	f.capRuns(1)
	for _, word := range []string{"first", "second"} {
		f.clock.Add(time.Second)
		code, _, msg := enqueue(t, f.h, "host-1", "op", `{"kind":"send_message","args":{"agentId":"orch","text":"`+word+`","behavior":"queue"}}`)
		if code != http.StatusAccepted {
			t.Fatalf("chat: %d %s", code, msg)
		}
	}
	if f.status(run) != workflow.Queued {
		t.Fatal("chat bypassed admission")
	}
	if n := countRows(t, f.d, "SELECT count(*) FROM commands WHERE kind='send_message' AND status='queued'"); n != 2 {
		t.Fatalf("%d held messages", n)
	}
	f.capRuns(2)
	if err := workflow.NewEngine(f.d.Owner, f.clock.Now).StartQueued(t.Context()); err != nil {
		t.Fatal(err)
	}
	if f.status(run) != workflow.Running {
		t.Fatal(f.reason(run))
	}
	for _, word := range []string{"first", "second"} {
		if text := f.message("orch"); text != word {
			t.Fatalf("got %q, want %q", text, word)
		}
	}
	if n := countRows(t, f.d, "SELECT count(*) FROM commands WHERE kind='send_message'"); n != 2 {
		t.Fatalf("%d messages", n)
	}
}

func TestIdleQueueModelQuota(t *testing.T) {
	t.Parallel()
	h, d, clock, e, b, wf, _ := setupModelQuotaFixture(t)
	run := startRun(t, h, wf, "a task")
	succeed(t, b, b.command(), `{"workspaceId":"w-orch","agentId":"orch"}`)
	f := burstHost{t: t, h: h, d: d, clock: clock, b: b}
	f.pauseRun(run)
	ownerExec(t, d, "INSERT INTO workspaces(host,id) VALUES('host-1','w-orch') ON CONFLICT DO NOTHING")
	ownerExec(t, d, "INSERT INTO agents(host,id,workspace_id,status) VALUES('host-1','orch','w-orch','idle')")
	f.report(32*gib, 31*gib, nil)
	ownerExec(t, d, "UPDATE usage_readings SET used_pct=0,last_observed=now()")
	for range 2 {
		if err := e.ReconcileModelWaits(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if f.status(run) != workflow.Queued || countRows(t, d, "SELECT count(*) FROM commands WHERE kind='send_message'") != 0 {
		t.Fatalf("model wake bypassed memory check: %s", f.status(run))
	}
	f.minute(32*gib, 4*gib, nil)
	if err := e.StartQueued(t.Context()); err != nil {
		t.Fatal(err)
	}
	if f.status(run) != workflow.Running || countRows(t, d, "SELECT count(*) FROM commands WHERE kind='send_message' AND args->>'text' LIKE '%eligible model%'") != 1 {
		t.Fatalf("model message after queue: %s %s", f.status(run), f.reason(run))
	}
	if countRows(t, d, "SELECT count(*) FROM commands WHERE kind='send_message' AND args->>'behavior'='queue'") != 1 {
		t.Fatal("queued model wake lost its queue behavior")
	}
}

func TestIdleQueueWake(t *testing.T) {
	t.Parallel()
	for _, path := range []string{"memory", "CPU", "disk", "pressure", "stalled input", "reply", "Resume", "land", "decision", "email", "ended", "ended while queued", "redelivery", "missed end"} {
		t.Run(path, func(t *testing.T) {
			t.Parallel()
			f := newBurstHost(t)
			wf := fixedWorkflow(t, f.h)
			run, other := f.going(wf, "idle"), f.going(wf, "other")
			e := workflow.NewEngine(f.d.Owner, f.clock.Now)
			e.Limits.HeavyStartChecks = true
			ctx, acct := t.Context(), f.h.acct.ID
			f.pauseRun(run)
			f.showAgents(map[string]string{"idle": "idle", "other": "running"})
			f.report(32*gib, 4*gib, nil)
			expected := "concurrency"
			switch path {
			case "memory":
				ownerExec(t, f.d, "UPDATE host_minutes SET mem_available_min=1")
				expected = "memory"
			case "CPU":
				ownerExec(t, f.d, "UPDATE host_minutes SET cpu_avg_pct=99")
				expected = "CPU"
			case "disk":
				ownerExec(t, f.d, "UPDATE hosts SET disk_total=100,disk_free=1,capacity_at=now()")
				expected = "disk"
			case "pressure":
				f.report(256*gib, 200*gib, nil)
				f.clock.Add(30 * time.Second)
				f.report(256*gib, 200*gib, nil)
				ownerExec(t, f.d, "UPDATE host_minutes SET psi_mem_some=50")
				expected = "short of memory"
			default:
				f.capRuns(1)
			}
			var err error
			want := "wake-note"
			switch path {
			case "stalled input", "reply", "Resume":
				setRun(t, f.d, run, "status='stalled',error='idle'")
				switch path {
				case "stalled input":
					_, err = e.AddInput(ctx, acct, run, want)
				case "reply":
					err = e.Reply(ctx, acct, run, want)
				case "Resume":
					err = e.Resume(ctx, acct, run)
					want = "Continue this workflow"
				}
			case "land":
				setRun(t, f.d, run, "activity_waiting_on=$2", other)
				if code, msg := moveAny(t, f.h, keyOf(t, f.h, "host-1"), other, map[string]any{"move": "landed", "landed": map[string]any{"base": landBase, "landed": landLanded, "files": 1}}); code != http.StatusOK {
					t.Fatal(msg)
				}
				want = "Another run landed"
			case "decision":
				prop := needsProposal(t, f.h, keyOf(t, f.h, "host-1"), wf, "Add a shelf", nil, map[string]string{workflow.AgentHeader: "idle"})
				if rec := call(t, f.h, http.MethodPost, "/api/workflow-proposals/"+prop+"/reject", `{"reason":"wake-note"}`, sameOriginFetch); rec.Code != http.StatusOK {
					t.Fatal(rec.Body.String())
				}
				err = e.TellAskers(ctx)
			case "email":
				err = pgx.BeginFunc(ctx, f.d.Owner, func(tx pgx.Tx) error { return e.MessageTx(ctx, tx, acct, run, "thread", want) })
			case "ended while queued":
				ownerExec(t, f.d, "UPDATE host_minutes SET cpu_avg_pct=99")
				expected = "CPU"
				setRun(t, f.d, run, "activity_waiting_on=$2", other)
				if _, err = e.AddInput(ctx, acct, run, "early-note"); err != nil {
					t.Fatal(err)
				}
				f.done(other)
				want = "ended with status"
			case "ended", "missed end":
				setRun(t, f.d, run, "activity_waiting_on=$2", other)
				ownerExec(t, f.d, "UPDATE host_minutes SET cpu_avg_pct=99")
				expected = "CPU"
				if path == "ended" {
					f.done(other)
					want = "ended with status"
				} else {
					setRun(t, f.d, other, "status='succeeded',finished_at=now()")
					for range 2 {
						f.showAgents(map[string]string{"idle": "idle"})
						f.report(32*gib, 31*gib, nil)
						if err = e.ReconcileStalls(ctx); err != nil {
							t.Fatal(err)
						}
						f.clock.Add(3 * time.Minute)
					}
					expected = "memory"
					want = "Continue this workflow"
				}
			case "redelivery":
				setRun(t, f.d, run, "paused_at=NULL")
				if _, err = e.AddInput(ctx, acct, run, "old-note"); err != nil {
					t.Fatal(err)
				}
				ownerExec(t, f.d, "UPDATE commands SET status='failed',finished_at=now() WHERE kind='send_message'")
				f.pauseRun(run)
				_, err = e.AddInput(ctx, acct, run, want)
			default:
				_, err = e.AddInput(ctx, acct, run, want)
			}
			if err != nil {
				t.Fatal(err)
			}
			if f.status(run) != workflow.Queued || !strings.Contains(f.reason(run), expected) {
				t.Fatalf("wake: %s %q, want queue for %s", f.status(run), f.reason(run), expected)
			}
			if countRows(t, f.d, "SELECT count(*) FROM commands WHERE kind='send_message' AND status<>'failed'") != 0 {
				t.Fatal("sent before admission")
			}
			f.clock.Add(time.Minute)
			ownerExec(t, f.d, "UPDATE hosts SET disk_free=disk_total,disk_total=0,capacity_at=NULL")
			ownerExec(t, f.d, "UPDATE host_minutes SET psi_mem_some=0")
			f.capRuns(3)
			f.report(32*gib, 4*gib, nil)
			if err = workflow.NewEngine(f.d.Owner, f.clock.Now).StartQueued(ctx); err != nil {
				t.Fatal(err)
			}
			if f.status(run) != workflow.Running {
				t.Fatalf("not resumed: %s", f.reason(run))
			}
			var text string
			if err = f.d.Owner.QueryRow(ctx, `SELECT args->>'text' FROM commands WHERE kind='send_message' AND status<>'failed' AND args->>'agentId'='idle'`).Scan(&text); err != nil || strings.Count(text, want) != 1 || path == "redelivery" && strings.Count(text, "old-note") != 1 || path == "ended while queued" && strings.Count(text, "early-note") != 1 {
				t.Fatalf("prompt %q %v", text, err)
			}
		})
	}
}
