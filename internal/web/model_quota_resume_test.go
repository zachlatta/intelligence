package web

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// waitRow is a run's model wait as a resume leaves it.
type waitRow struct {
	Open    bool
	Reason  string
	Command string // the kind of the command that resumed the run, "" without one
}

func waitOf(t *testing.T, d dbtest.DB, id int64) waitRow {
	t.Helper()
	var w waitRow
	if err := d.Owner.QueryRow(t.Context(), `SELECT w.resolved_at IS NULL, w.resolved_reason, coalesce(c.kind, '')
		FROM workflow_model_waits w LEFT JOIN commands c ON c.id = w.command_id WHERE w.id = $1`, id).Scan(&w.Open, &w.Reason, &w.Command); err != nil {
		t.Fatal(err)
	}
	return w
}

func openWait(t *testing.T, d dbtest.DB, run string) (id int64) {
	t.Helper()
	if err := d.Owner.QueryRow(t.Context(), `SELECT id FROM workflow_model_waits WHERE run_id = $1 AND resolved_at IS NULL`, run).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func setRun(t *testing.T, d dbtest.DB, run, set string, args ...any) {
	t.Helper()
	if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET `+set+` WHERE id = $1`, append([]any{run}, args...)...); err != nil {
		t.Fatal(err)
	}
}

// A run that stalled, or paused itself, while its model wait was open goes on by itself when quota
// returns, once. A run that is over, queued or waiting on a person is left alone.
func TestModelQuotaResumesEveryStatusAWaitCanBeIn(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, set string
		resumes   bool
	}{
		{"running", "status='running'", true},
		{"paused", "paused_at=now()", true},
		{"stalled", "status='stalled', error='Stalled: idle'", true},
		{"waiting_gateway", "status='waiting_gateway'", false},
		{"waiting_budget", "status='waiting_budget'", false},
		{"waiting on a person", "status='waiting', note='Which colour should the button be?'", false},
		{"queued", "status='queued'", false},
		{"canceled", "status='canceled', finished_at=now()", false},
		{"failed", "status='failed', finished_at=now()", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			_, d, e, run := quotaWaiter(t)
			wait := openWait(t, d, run)
			setRun(t, d, run, c.set)
			for range 2 {
				if err := e.ReconcileModelWaits(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			messages, events := resumeMessages(t, d, run)
			if !c.resumes {
				if messages != 0 || events != 0 {
					t.Fatalf("sent %d messages and recorded %d resumes", messages, events)
				}
				return
			}
			if messages != 1 || events != 1 {
				t.Fatalf("sent %d messages and recorded %d resumes, want 1 of each", messages, events)
			}
			if w := waitOf(t, d, wait); w != (waitRow{Reason: "resumed", Command: hostclient.SendMessageKind}) {
				t.Fatalf("wait: %+v", w)
			}
			var status, errText, waitingOn string
			var paused bool
			if err := d.Owner.QueryRow(t.Context(), `SELECT status, error, activity_waiting_on, paused_at IS NOT NULL FROM workflow_runs WHERE id = $1`, run).
				Scan(&status, &errText, &waitingOn, &paused); err != nil {
				t.Fatal(err)
			}
			if status != workflow.Running || errText != "" || waitingOn != "" || paused {
				t.Fatalf("resumed run: status %q, error %q, waiting on %q, paused %t", status, errText, waitingOn, paused)
			}
		})
	}
}

// The resume is recorded on the wait it ends, not on whichever of the run's waits is the newest.
func TestModelQuotaResumeClosesTheWaitItResumed(t *testing.T) {
	t.Parallel()
	for _, status := range []string{workflow.Running, workflow.Waiting} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			_, d, e, run := quotaWaiter(t)
			wait := openWait(t, d, run)
			var other int64
			if err := d.Owner.QueryRow(t.Context(), `INSERT INTO workflow_model_waits(account_id,run_id,host,step,group_id,token,since,last_checked_at,resolved_at,resolved_reason,role)
				SELECT account_id,run_id,host,step,group_id,token,since,last_checked_at,now(),'eligible','orchestrator' FROM workflow_model_waits WHERE id=$1 RETURNING id`, wait).Scan(&other); err != nil {
				t.Fatal(err)
			}
			want := waitRow{Reason: "resumed", Command: hostclient.SendMessageKind}
			if status == workflow.Waiting {
				setRun(t, d, run, `status='waiting', note='No eligible model. May I use an explicit model?'`)
				want.Reason = "ask_resolved"
			}
			if err := e.ReconcileModelWaits(t.Context()); err != nil {
				t.Fatal(err)
			}
			if w := waitOf(t, d, wait); w != want {
				t.Errorf("resumed wait: %+v, want %+v", w, want)
			}
			if w := waitOf(t, d, other); w != (waitRow{Reason: "eligible"}) {
				t.Errorf("the run's other wait was changed: %+v", w)
			}
		})
	}
}

// Server instances that find the same returned quota at once resume a run once between them.
func TestModelQuotaResumesOnceAcrossInstances(t *testing.T) {
	t.Parallel()
	_, d, e, run := quotaWaiter(t)
	setRun(t, d, run, "status='stalled'")
	engines := []*workflow.Engine{e}
	for range 3 {
		engines = append(engines, workflow.NewEngine(dbtest.Pool(t, d), e.Now))
	}
	var wg sync.WaitGroup
	errs := make([]error, len(engines))
	for i, e := range engines {
		wg.Go(func() { errs[i] = e.ReconcileModelWaits(t.Context()) })
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Error(err)
		}
	}
	if messages, events := resumeMessages(t, d, run); messages != 1 || events != 1 {
		t.Fatalf("sent %d messages and recorded %d resumes, want 1 of each", messages, events)
	}
}

// A wait that another transaction closes while the resume waits for its row resumes nothing.
func TestModelQuotaResumeLeavesAWaitClosedMeanwhile(t *testing.T) {
	t.Parallel()
	_, d, e, run := quotaWaiter(t)
	wait := openWait(t, d, run)
	tx, err := d.Owner.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.WithoutCancel(t.Context())) //nolint:errcheck
	if _, err := tx.Exec(t.Context(), `UPDATE workflow_model_waits SET resolved_at=now(), resolved_reason='moved' WHERE id=$1`, wait); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- e.ReconcileModelWaits(t.Context()) }()
	waitForLockWaiters(t, d.Owner, 1)
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if messages, events := resumeMessages(t, d, run); messages != 0 || events != 0 {
		t.Fatalf("sent %d messages and recorded %d resumes for a closed wait", messages, events)
	}
	if w := waitOf(t, d, wait); w != (waitRow{Reason: "moved"}) {
		t.Fatalf("wait: %+v", w)
	}
}

// v2QuotaWaiter is a V2 run in its container whose model group had nothing left and now has.
func v2QuotaWaiter(t *testing.T) (*v2Rig, string) {
	t.Helper()
	g := newV2Rig(t)
	token := g.quotaGroup(map[string]int{"one": 100}, "one")
	d := v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo})
	d.Steps[0].Instructions = "Build with {{" + token + "}}. Task: {{input}}"
	run, _ := g.startedRun(g.workflow("Quota", d), "Add a feature")
	if _, err := g.d.Owner.Exec(t.Context(), `UPDATE usage_readings SET used_pct = 10, last_observed = now()`); err != nil {
		t.Fatal(err)
	}
	return g, run
}

// A V2 run the gateway refused (waiting_quota), one that stalled and one parked on a model-only ask
// all go on when quota returns, through the orchestrator in the run's container, once it is ready.
func TestV2ModelQuotaResumesParkedStalledAndRefusedRuns(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, set, reason string }{
		{"refused by the gateway", "status='waiting_quota'", "resumed"},
		{"stalled", "status='stalled', error='Stalled: idle'", "resumed"},
		{"parked ask", "status='waiting', note='No eligible model. May I use an explicit model?', activity_waiting_on='Zach'", "ask_resolved"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			g, run := v2QuotaWaiter(t)
			wait := openWait(t, g.d, run)
			setRun(t, g.d, run, c.set)
			reconcile := func() (inContainer, anywhere int) {
				t.Helper()
				if err := g.h.srv.wf.ReconcileModelWaits(t.Context()); err != nil {
					t.Fatal(err)
				}
				const sent = `SELECT count(*) FROM commands WHERE kind = 'send_message' AND args->>'text' LIKE '%--provider claude/claude-opus-5-5%'`
				return g.count(sent+` AND args->>'runContainer' = $1`, run), g.count(sent)
			}
			if _, err := g.d.Owner.Exec(t.Context(), `UPDATE run_containers SET phase='stopped' WHERE run_id=$1`, run); err != nil {
				t.Fatal(err)
			}
			if _, n := reconcile(); n != 0 {
				t.Fatalf("sent %d messages to a container that is not ready", n)
			}
			if _, err := g.d.Owner.Exec(t.Context(), `UPDATE run_containers SET phase='ready' WHERE run_id=$1`, run); err != nil {
				t.Fatal(err)
			}
			reconcile()
			if in, all := reconcile(); in != 1 || all != 1 {
				t.Fatalf("sent %d messages, %d to the run's container, want 1", all, in)
			}
			if status, _, _ := g.run(run); status != workflow.Running {
				t.Fatalf("the run is %s", status)
			}
			if w := waitOf(t, g.d, wait); w != (waitRow{Reason: c.reason, Command: hostclient.SendMessageKind}) {
				t.Fatalf("wait: %+v", w)
			}
			if kinds := g.deliver(); strings.Join(kinds, ",") != hostclient.SendMessageKind {
				t.Fatalf("host-a ran %v", kinds)
			}
		})
	}
}

// The quota alert says why each member of the group could not be used, from the latest failed
// suggestion, bounded in length, and still reads well when no suggestion was recorded.
func TestModelQuotaNoticeSaysWhyEachMemberIsOut(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		prep func(t *testing.T, d dbtest.DB, run string)
		want []string
		not  []string
	}{
		{name: "the latest failed suggestion", want: []string{"Why, at the last check: claude/claude-opus-5-5 (one): Meter unknown or stale. Runs will"}, not: []string{"Quota reserve"},
			prep: func(t *testing.T, d dbtest.DB, run string) {
				insertSnapshot(t, d, run, "Meter unknown or stale", 1, "{}")
			}},
		{name: "many members", want: []string{"claude/m-1 (one)", "claude/m-6 (one)", "; and 14 more. Runs will", "…"}, not: []string{"claude/m-7 "},
			prep: func(t *testing.T, d dbtest.DB, run string) {
				insertSnapshot(t, d, run, strings.Repeat("long ", 100), 20, "{}")
			}},
		{name: "an excluded member", want: []string{"claude/claude-opus-5-5 (one): Excluded."},
			prep: func(t *testing.T, d dbtest.DB, run string) {
				insertSnapshot(t, d, run, "", 1, "{claude/claude-opus-5-5}")
			}},
		{name: "no suggestion recorded", want: []string{"waiting: ", "). Runs will resume automatically"}, not: []string{"Why"},
			prep: func(t *testing.T, d dbtest.DB, run string) {
				if _, err := d.Owner.Exec(t.Context(), `DELETE FROM workflow_run_events WHERE suggestion_id IS NOT NULL`); err != nil {
					t.Fatal(err)
				}
				if _, err := d.Owner.Exec(t.Context(), `DELETE FROM workflow_model_suggestions WHERE run_id=$1`, run); err != nil {
					t.Fatal(err)
				}
			}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			h, d, clock, e, b, wfID, _ := setupModelQuotaFixture(t)
			notifier := &fakeQuotaNotifier{}
			e.Notify, e.NotifyAccount = notifier, h.acct.Username
			run := startRun(t, h, wfID, "First task")
			succeed(t, b, b.command(), `{"workspaceId":"w-1","agentId":"orch-1"}`)
			c.prep(t, d, run)
			clock.Add(31 * time.Minute)
			if err := e.ReconcileModelWaits(t.Context()); err != nil {
				t.Fatal(err)
			}
			if len(notifier.notices) != 1 {
				t.Fatalf("%d notices", len(notifier.notices))
			}
			body := notifier.notices[0].Body
			for _, s := range c.want {
				if !strings.Contains(body, s) {
					t.Errorf("notice lacks %q: %s", s, body)
				}
			}
			for _, s := range c.not {
				if strings.Contains(body, s) {
					t.Errorf("notice has %q: %s", s, body)
				}
			}
			if n := len([]rune(body)); n > 1000 {
				t.Errorf("notice is %d characters long", n)
			}
		})
	}
}

// insertSnapshot records a newer failed suggestion for run's wait, with n members out for reason.
func insertSnapshot(t *testing.T, d dbtest.DB, run, reason string, n int, exclude string) {
	t.Helper()
	var members []map[string]any
	for i := range n {
		model := "claude-opus-5-5"
		if n > 1 {
			model = fmt.Sprintf("m-%d", i+1)
		}
		members = append(members, map[string]any{"provider": "claude", "model": model, "login": "one", "host": "host-1", "eligible": false, "reason": reason})
	}
	snapshot, _ := json.Marshal(map[string]any{"candidates": members})
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO workflow_model_suggestions(account_id,run_id,step,group_id,token,revision,snapshot,message,exclude,created_at)
		SELECT account_id,run_id,step,group_id,token,1,$2::jsonb,'',$3::text[],now()+interval '1 minute' FROM workflow_model_waits WHERE run_id=$1`, run, string(snapshot), exclude); err != nil {
		t.Fatal(err)
	}
}

// A model picked on an old reading says so to the agent that gets it.
func TestStaleMeterFallbackSuggestionSaysSo(t *testing.T) {
	t.Parallel()
	h, d, _, _, b, wfID, token := setupModelQuotaFixture(t)
	if _, err := d.Owner.Exec(t.Context(), `UPDATE usage_readings SET used_pct=20, first_observed=now()-interval '1 hour', last_observed=now()-interval '1 hour'`); err != nil {
		t.Fatal(err)
	}
	startRun(t, h, wfID, "Fix the widget")
	var ws hostclient.CreateWorkspaceArgs
	if err := json.Unmarshal(b.command().Args, &ws); err != nil {
		t.Fatal(err)
	}
	const says = "(stale meter fallback: no newer reading"
	if !strings.Contains(ws.Agent.Prompt, "--provider claude/claude-opus-5-5") || !strings.Contains(ws.Agent.Prompt, says) {
		t.Fatalf("prompt: %s", ws.Agent.Prompt)
	}
	rec := call(t, h, "POST", "/api/model-suggestions", `{"group":"`+token+`","host":"host-1"}`, sameOriginFetch)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"eligible":true`) || !strings.Contains(rec.Body.String(), says) {
		t.Fatalf("suggestion outside a run: %d %s", rec.Code, rec.Body)
	}
	// With a fresh week and an old short window, the time given is the old one's.
	if _, err := d.Owner.Exec(t.Context(), `UPDATE usage_readings SET last_observed=now()`); err != nil {
		t.Fatal(err)
	}
	var read string
	if err := d.Owner.QueryRow(t.Context(), `INSERT INTO usage_readings(provider,account,window_id,window_seconds,used_pct,resets_at,first_observed,last_observed)
		VALUES('claude','one','5h',18000,10,now()+interval '1 hour',now()-interval '40 minutes',now()-interval '40 minutes') RETURNING to_jsonb(last_observed)#>>'{}'`).Scan(&read); err != nil {
		t.Fatal(err)
	}
	rec = call(t, h, "POST", "/api/model-suggestions", `{"group":"`+token+`","host":"host-1"}`, sameOriginFetch)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "meter read "+read+" "+says) {
		t.Fatalf("suggestion on a short window read at %s: %d %s", read, rec.Code, rec.Body)
	}
}
