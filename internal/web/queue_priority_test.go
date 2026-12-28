package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

func runScheduleNowAPI(t *testing.T, h http.Handler, scheduleID string) string {
	t.Helper()
	rec := call(t, h, http.MethodPost, "/api/workflow-schedules/"+scheduleID+"/run", `{}`, sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("run schedule %s now = %d %s", scheduleID, rec.Code, rec.Body)
	}
	var out struct {
		RunID string `json:"runId"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.RunID == "" {
		t.Fatalf("decode run schedule response: %v %s", err, rec.Body)
	}
	return out.RunID
}

// TestSixTierQueueOrderAndCapacityEnforcement verifies every tier of the host queue order:
// 1. started_by_hand
// 2. immediate
// 3. sign-off approved / landing / watch
// 4. scheduled (unless back-in-line setting is enabled)
// 5. already began and put back in queue (resumed)
// 6. new runs (and schedules opted back into normal age)
// with oldest-first inside each tier, and verifies that tiers 3, 4, 5, and 6 all still obey
// host capacity checks (never skipping capacity checks).
func TestSixTierQueueOrderAndCapacityEnforcement(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	clock := &fakeClock{t: time.Now().UTC().Truncate(time.Minute)} // host_status reads the real clock
	h := newServer(t, d, d.Owner, "v", func(c *Config) {
		c.Now = clock.Now
		c.QueueInterval = time.Hour
	})
	b := sendReport(t, h, wfReport())

	// Workflow with signoff, land, and watch steps.
	def := workflow.Starting
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	def.Steps = []workflow.Step{
		{ID: "build", Kind: workflow.KindStep, Title: "Build", Instructions: "Build."},
		{ID: "signoff", Kind: workflow.KindSignoff, Title: "Sign-off", Instructions: "Ask sign-off."},
		{ID: "land", Kind: workflow.KindStep, Title: "Land", Instructions: "Land."},
		{ID: "watch", Kind: workflow.KindStep, Title: "Watch deploy", Instructions: "Watch."},
	}
	wf := createWorkflow(t, h, def)

	immDef := def
	immDef.Priority = workflow.PriorityImmediate
	immWF := createWorkflow(t, h, immDef)

	// Two schedules: one with default scheduled priority, one opted back into normal age.
	code, _, schedPriorityID := createSchedule(t, h, sameOriginFetch,
		`{"workflowId":"`+wf+`","name":"Scheduled check","input":"Run check.","cron":"0 2 * * *","overlap":"allow"}`)
	if code != http.StatusCreated {
		t.Fatalf("create scheduled priority schedule = %d", code)
	}
	code, _, schedNormalID := createSchedule(t, h, sameOriginFetch,
		`{"workflowId":"`+wf+`","name":"Background audit","input":"Run audit.","cron":"0 3 * * *","overlap":"allow","queuePriority":"normal"}`)
	if code != http.StatusCreated {
		t.Fatalf("create normal-order schedule = %d", code)
	}

	// Host is completely busy (97% CPU): normal, scheduled, resumed, and approved runs must all wait.
	hostMinute(t, b, clock.Now(), 97, 0.5)

	// Create runs in reverse priority order so age alone would put them backwards!
	// 1) Oldest normal new run (t+1s)
	clock.Add(time.Second)
	newOlder := startRun(t, h, wf, "normal older")

	// 2) Normal-age schedule run (t+2s) — opted back into normal age, so tier 6 after newOlder
	clock.Add(time.Second)
	schedBackInLine := runScheduleNowAPI(t, h, schedNormalID)

	// 3) Newer normal new run (t+3s)
	clock.Add(time.Second)
	newNewer := startRun(t, h, wf, "normal newer")

	// 4) Resumed run (already began, put back in queue at t+4s) — tier 5
	clock.Add(time.Second)
	resumedRun := startRun(t, h, wf, "resumed run")
	if _, err := d.Owner.Exec(t.Context(),
		`UPDATE workflow_runs SET workspace_id = 'w-res', orchestrator_id = 'orch-res', resume_queued_at = $2, resume_prompt = 'continue' WHERE id = $1`,
		resumedRun, clock.Now()); err != nil {
		t.Fatal(err)
	}

	// 5) Scheduled-priority run (t+5s) — tier 4
	clock.Add(time.Second)
	schedRun := runScheduleNowAPI(t, h, schedPriorityID)

	// 6) Sign-off approved run (t+6s) — tier 3
	clock.Add(time.Second)
	approvedRun := startRun(t, h, wf, "approved signoff run")
	if _, err := d.Owner.Exec(t.Context(),
		`UPDATE workflow_runs SET step = 1, workspace_id = 'w-app', orchestrator_id = 'orch-app', resume_queued_at = $2, resume_prompt = 'approved' WHERE id = $1`,
		approvedRun, clock.Now()); err != nil {
		t.Fatal(err)
	}
	var approvedEvID int64
	if err := d.Owner.QueryRow(t.Context(),
		`INSERT INTO workflow_run_events (run_id, account_id, at, kind, step, text)
		 SELECT id, account_id, $2, 'signoff_approved', 1, 'Approved' FROM workflow_runs WHERE id = $1 RETURNING id`,
		approvedRun, clock.Now()).Scan(&approvedEvID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(t.Context(),
		`INSERT INTO signoff_changes (account_id, run_id, step, created_at, approved_at, approved_event_id)
		 SELECT account_id, id, 1, $2, $2, $3 FROM workflow_runs WHERE id = $1`,
		approvedRun, clock.Now(), approvedEvID); err != nil {
		t.Fatal(err)
	}

	// 7) Landing run (t+7s) — tier 3 (after approvedRun by age)
	clock.Add(time.Second)
	landingRun := startRun(t, h, wf, "landing run")
	if _, err := d.Owner.Exec(t.Context(),
		`UPDATE workflow_runs SET step = 2, workspace_id = 'w-land', orchestrator_id = 'orch-land', resume_queued_at = $2, resume_prompt = 'land now' WHERE id = $1`,
		landingRun, clock.Now()); err != nil {
		t.Fatal(err)
	}

	// 8) Watch run (t+8s) — tier 3 (after landingRun by age)
	clock.Add(time.Second)
	watchRun := startRun(t, h, wf, "watch run")
	if _, err := d.Owner.Exec(t.Context(),
		`UPDATE workflow_runs SET step = 3, workspace_id = 'w-watch', orchestrator_id = 'orch-watch', resume_queued_at = $2, resume_prompt = 'watch now' WHERE id = $1`,
		watchRun, clock.Now()); err != nil {
		t.Fatal(err)
	}

	// 9) Immediate run (queued artificially while host is constrained or checked in view) — tier 2
	// Put an immediate run in queued state to verify tier 2 ordering in workflow_run_queue too.
	clock.Add(time.Second)
	var immRun string
	if err := d.Owner.QueryRow(t.Context(),
		`INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, priority, created_at, updated_at, repo, project_selected, estimated_memory_bytes)
		 SELECT account_id, $1, 1, 'host-1', 'immediate queued', 'urgent', 'queued', 'immediate', $2, $2, '/w/app', true, 1073741824
		 FROM workflows WHERE id = $1 RETURNING id::text`, immWF, clock.Now()).Scan(&immRun); err != nil {
		t.Fatal(err)
	}

	// 10) Started-by-hand run (t+10s) — tier 1
	clock.Add(time.Second)
	handRun := startRun(t, h, wf, "hand started")
	if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET started_by_hand = true WHERE id = $1`, handRun); err != nil {
		t.Fatal(err)
	}

	// Verify capacity checks: NONE of tiers 3, 4, 5, 6 started while host is at 97% CPU!
	for name, id := range map[string]string{
		"approved":  approvedRun,
		"landing":   landingRun,
		"watch":     watchRun,
		"scheduled": schedRun,
		"resumed":   resumedRun,
		"normalOld": newOlder,
		"schedNorm": schedBackInLine,
		"normalNew": newNewer,
	} {
		if got := runField(t, h, id, "status"); got != "queued" {
			t.Fatalf("%s run status = %v, want queued under 97%% CPU (must obey capacity checks)", name, got)
		}
	}

	// Check workflow_run_queue_priority (and workflow_run_queue) order via read-only SQL API!
	code, qres := sqlPost(t, h, q(`SELECT run_id::text, position, queue_tier, queue_priority_reason FROM workflow_run_queue_priority WHERE host = 'host-1' ORDER BY position`))
	if code != http.StatusOK {
		t.Fatalf("workflow_run_queue_priority query = %d %+v", code, qres)
	}
	wantOrder := []struct {
		id     string
		tier   float64
		reason string
	}{
		{handRun, 1, "started_by_hand"},
		{immRun, 2, "immediate"},
		{approvedRun, 3, "approved_signoff"},
		{landingRun, 3, "landing"},
		{watchRun, 3, "watch"},
		{schedRun, 4, "scheduled"},
		{resumedRun, 5, "resumed"},
		{newOlder, 6, "normal"},
		{schedBackInLine, 6, "normal"},
		{newNewer, 6, "normal"},
	}
	if len(qres.Rows) != len(wantOrder) {
		t.Fatalf("queue len = %d, want %d: %+v", len(qres.Rows), len(wantOrder), qres.Rows)
	}
	for i, w := range wantOrder {
		gotID, gotPos, gotTier, gotReason := qres.Rows[i][0], qres.Rows[i][1], qres.Rows[i][2], qres.Rows[i][3]
		if gotID != w.id || gotPos != float64(i+1) || gotTier != w.tier || gotReason != w.reason {
			t.Fatalf("pos %d: got (%v, pos=%v, tier=%v, reason=%v), want (%s, pos=%d, tier=%.0f, reason=%s)",
				i+1, gotID, gotPos, gotTier, gotReason, w.id, i+1, w.tier, w.reason)
		}
	}

	// Remove handRun and immRun from queue so we verify tiers 3..6 strictly obey capacity on 97% CPU.
	if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET status = 'canceled' WHERE id IN ($1, $2)`, handRun, immRun); err != nil {
		t.Fatal(err)
	}
	eng := workflow.NewEngine(d.Owner, clock.Now)
	if err := eng.StartQueued(t.Context()); err != nil {
		t.Fatal(err)
	}
	for name, id := range map[string]string{
		"approved": approvedRun, "landing": landingRun, "watch": watchRun,
		"scheduled": schedRun, "resumed": resumedRun, "normalOld": newOlder,
	} {
		if got := runField(t, h, id, "status"); got != "queued" {
			t.Fatalf("after StartQueued at 97%% CPU: %s status = %v, want queued", name, got)
		}
	}

	// Now open room for ONE run at a time (70% CPU -> 1 run fits at ~80%, 2nd would be ~90% >= 85%).
	// Verify they dequeue in exact tier order: approved -> landing -> watch -> scheduled -> resumed -> newOlder -> schedBackInLine -> newNewer.
	expectedDequeues := []struct {
		id     string
		reason string
		status string
	}{
		{approvedRun, "approved_signoff", "running"},
		{landingRun, "landing", "running"},
		{watchRun, "watch", "running"},
		{schedRun, "scheduled", "starting"},
		{resumedRun, "resumed", "running"},
		{newOlder, "normal", "starting"},
		{schedBackInLine, "normal", "starting"},
		{newNewer, "normal", "starting"},
	}
	for idx, exp := range expectedDequeues {
		clock.Add(2 * time.Minute)
		hostMinute(t, b, clock.Now(), 70, 0.3)
		if got := runField(t, h, exp.id, "status"); got != exp.status {
			t.Fatalf("step %d (%s): status = %v, want %s (queue_reason=%v)", idx, exp.reason, got, exp.status, runField(t, h, exp.id, "queue_reason"))
		}
		if got := runField(t, h, exp.id, "queue_priority_reason"); got != exp.reason {
			t.Fatalf("step %d (%s): queue_priority_reason = %v, want %s", idx, exp.reason, got, exp.reason)
		}
		// Mark this dequeued run finished so the next minute cleanly opens 1 slot for the next tier.
		if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET status = 'succeeded', finished_at = $2 WHERE id = $1`, exp.id, clock.Now()); err != nil {
			t.Fatal(err)
		}
		// Verify all remaining expected runs are still queued.
		for _, rem := range expectedDequeues[idx+1:] {
			if got := runField(t, h, rem.id, "status"); got != "queued" {
				t.Fatalf("step %d: later run (%s) started early: %v", idx, rem.reason, got)
			}
		}
	}
}

// TestLargeEarlierDeveloperRunDoesNotBlockScheduledRun verifies that a large developer run
// queued earlier (tier 6) never blocks a scheduled run (tier 4) — both on direct start and on
// StartQueued — even when the host has room for the scheduled run but not the large developer run.
func TestLargeEarlierDeveloperRunDoesNotBlockScheduledRun(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	clock := &fakeClock{t: time.Now().UTC().Truncate(time.Minute)} // host_status reads the real clock
	h := newServer(t, d, d.Owner, "v", func(c *Config) {
		c.Now = clock.Now
		c.QueueInterval = time.Hour
	})
	b := sendReport(t, h, wfReport())

	bigWF := peakHistory(t, h, d, "/w/big", []int64{10 << 30, 10 << 30, 10 << 30})
	b.command()
	smallWF := peakHistory(t, h, d, "/w/small", []int64{2 << 30, 2 << 30, 2 << 30})
	b.command()

	code, _, schedID := createSchedule(t, h, sameOriginFetch,
		`{"workflowId":"`+smallWF+`","name":"Small scheduled job","input":"Check.","cron":"0 2 * * *","overlap":"allow"}`)
	if code != http.StatusCreated {
		t.Fatalf("create schedule = %d", code)
	}

	// 16 GiB host with 6 GiB free: big developer run (10 GiB) does not fit, small scheduled run (2 GiB) fits!
	memMinute(t, b, clock.Now(), 16*gib, 6*gib)

	// Large developer run queues first at t=0.
	bigDev := startRun(t, h, bigWF, "huge developer run")
	if got := runField(t, h, bigDev, "status"); got != "queued" {
		t.Fatalf("bigDev status = %v, want queued", got)
	}

	// Now a scheduled run arrives at t+1s: it MUST start immediately rather than waiting behind bigDev!
	clock.Add(time.Second)
	schedRun := runScheduleNowAPI(t, h, schedID)
	if got := runField(t, h, schedRun, "status"); got != "starting" {
		t.Fatalf("schedRun status = %v, want starting (queue_reason=%v)", got, runField(t, h, schedRun, "queue_reason"))
	}
	if got := runField(t, h, schedRun, "queue_priority_reason"); got != "scheduled" {
		t.Fatalf("schedRun queue_priority_reason = %v, want scheduled", got)
	}
	if got := runField(t, h, bigDev, "status"); got != "queued" {
		t.Fatalf("bigDev status = %v, want still queued", got)
	}
}

// TestDueRetryKeepsItsPlaceInQueue verifies that a due start retry keeps its original creation
// time (place in line) relative to newer runs in the same tier while remaining behind higher tiers.
func TestDueRetryKeepsItsPlaceInQueue(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	clock := onlineClock()
	h := newServer(t, d, d.Owner, "v", func(c *Config) {
		clock.keepOnline(c)
		c.QueueInterval = time.Hour
	})
	b := sendReport(t, h, wfReport())
	wf := fixedWorkflow(t, h)

	// Host has room initially so run1 starts and fails its launch command.
	hostMinute(t, b, clock.Now(), 20, 0.2)
	run1 := startRun(t, h, wf, "older retry run")
	cmd1 := b.command()
	if ack := b.call(hostclient.Frame{Type: hostclient.CommandUpdateFrame, Update: &hostclient.CommandUpdate{
		ID: cmd1.ID, Status: hostclient.CommandFailed, Error: "temporary daemon hiccup",
	}}); ack.Error != "" {
		t.Fatal(ack.Error)
	}

	// Host becomes busy; run2 (newer normal run) and schedRun (scheduled run) arrive.
	clock.Add(5 * time.Second)
	hostMinute(t, b, clock.Now(), 95, 0.5)
	run2 := startRun(t, h, wf, "newer normal run")

	code, _, schedID := createSchedule(t, h, sameOriginFetch,
		`{"workflowId":"`+wf+`","name":"Scheduled check","input":"Run.","cron":"0 2 * * *","overlap":"allow"}`)
	if code != http.StatusCreated {
		t.Fatalf("create schedule = %d", code)
	}
	clock.Add(5 * time.Second)
	schedRun := runScheduleNowAPI(t, h, schedID)

	// Advance past retry backoff (15s) and reconcile retries so run1 enters the queue as a due retry.
	clock.Add(20 * time.Second)
	eng := workflow.NewEngine(d.Owner, clock.Now)
	if err := eng.RetryStarts(t.Context()); err != nil {
		t.Fatal(err)
	}

	// Expected queue order: schedRun (tier 4), then run1 (tier 6, older created_at — kept its place!), then run2 (tier 6, newer).
	code, qres := sqlPost(t, h, q(`SELECT run_id::text, position FROM workflow_run_queue WHERE host = 'host-1' ORDER BY position`))
	if code != http.StatusOK || len(qres.Rows) != 3 {
		t.Fatalf("queue = %d %+v", code, qres)
	}
	if qres.Rows[0][0] != schedRun || qres.Rows[1][0] != run1 || qres.Rows[2][0] != run2 {
		t.Fatalf("queue order = %v, want [schedRun=%s, run1=%s, run2=%s]", qres.Rows, schedRun, run1, run2)
	}
}

// TestMultiScheduleBurstDoesNotStarveDeveloperRun verifies bounded starvation protection:
// when scheduled runs keep arriving in bursts while a developer run is queued, the first
// ScheduledBurstCap (3) scheduled runs go ahead, and then the waiting developer run gets a
// fairness turn so it is never permanently starved.
func TestMultiScheduleBurstDoesNotStarveDeveloperRun(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	clock := &fakeClock{t: time.Now().UTC().Truncate(time.Minute)} // host_status reads the real clock
	h := newServer(t, d, d.Owner, "v", func(c *Config) {
		c.Now = clock.Now
		c.QueueInterval = time.Hour
	})
	b := sendReport(t, h, wfReport())
	wf := fixedWorkflow(t, h)

	code, _, schedID := createSchedule(t, h, sameOriginFetch,
		`{"workflowId":"`+wf+`","name":"Frequent schedule","input":"Run.","every":"5m","overlap":"allow"}`)
	if code != http.StatusCreated {
		t.Fatalf("create schedule = %d", code)
	}

	// Host busy initially.
	hostMinute(t, b, clock.Now(), 95, 0.5)

	// Developer run queues first.
	devRun := startRun(t, h, wf, "waiting developer run")
	// 5 scheduled runs arrive right behind it.
	var schedRuns []string
	for range 5 {
		clock.Add(time.Second)
		schedRuns = append(schedRuns, runScheduleNowAPI(t, h, schedID))
	}

	// Open 1 slot per minute (70% CPU). First 3 scheduled runs go first; on the 4th slot,
	// devRun MUST start (fairness turn), and then the remaining scheduled runs proceed.
	var startedOrder []string
	for range 4 {
		clock.Add(2 * time.Minute)
		hostMinute(t, b, clock.Now(), 70, 0.3)
		var startedID string
		if err := d.Owner.QueryRow(t.Context(),
			`SELECT id::text FROM workflow_runs WHERE host = 'host-1' AND status = 'starting' LIMIT 1`).Scan(&startedID); err != nil {
			t.Fatalf("find started run: %v", err)
		}
		startedOrder = append(startedOrder, startedID)
		if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET status = 'succeeded', finished_at = $2 WHERE id = $1`, startedID, clock.Now()); err != nil {
			t.Fatal(err)
		}
	}

	if startedOrder[0] != schedRuns[0] || startedOrder[1] != schedRuns[1] || startedOrder[2] != schedRuns[2] {
		t.Fatalf("first 3 starts = %v, want first 3 scheduled runs %v", startedOrder[:3], schedRuns[:3])
	}
	if startedOrder[3] != devRun {
		t.Fatalf("4th start = %s, want waiting developer run %s (starvation protection)", startedOrder[3], devRun)
	}
	if got := runField(t, h, devRun, "queue_priority_reason"); got != "fairness" {
		t.Fatalf("devRun queue_priority_reason = %v, want fairness", got)
	}
}

// TestRunPageAndScheduleUIShowQueuePriority verifies that the run page displays why a run went
// first (both queued and started) and the schedule API/UI expose the per-schedule queuePriority
// setting.
func TestRunPageAndScheduleUIShowQueuePriority(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	clock := &fakeClock{t: time.Now().UTC().Truncate(time.Minute)} // host_status reads the real clock
	h := newServer(t, d, d.Owner, "v", func(c *Config) {
		c.Now = clock.Now
		c.QueueInterval = time.Hour
	})
	b := sendReport(t, h, wfReport())
	wf := fixedWorkflow(t, h)

	// Create schedule with default scheduled priority, verify UI + SQL.
	code, _, schedID := createSchedule(t, h, sameOriginFetch,
		`{"workflowId":"`+wf+`","name":"Morning report","input":"Generate report.","cron":"0 7 * * *","overlap":"allow"}`)
	if code != http.StatusCreated {
		t.Fatalf("create schedule = %d", code)
	}
	code, r := sqlPost(t, h, q(fmt.Sprintf(`SELECT queue_priority FROM workflow_schedule_status WHERE id = '%s'`, schedID)))
	if code != http.StatusOK || len(r.Rows) != 1 || r.Rows[0][0] != "scheduled" {
		t.Fatalf("workflow_schedule_status.queue_priority = %d %+v", code, r)
	}

	// Schedule edit page includes the queuePriority control.
	schedPage := get(t, h, "/schedules/"+schedID, nil).Body.String()
	if !strings.Contains(schedPage, `name="queuePriority"`) || !strings.Contains(schedPage, "scheduled priority") {
		t.Fatalf("schedule page missing queuePriority setting")
	}

	// Update schedule to normal queue order via API, check page and SQL.
	if rec := call(t, h, http.MethodPut, "/api/workflow-schedules/"+schedID, `{"queuePriority":"normal"}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("update queuePriority = %d %s", rec.Code, rec.Body)
	}
	code, r = sqlPost(t, h, q(fmt.Sprintf(`SELECT queue_priority FROM workflow_schedule_status WHERE id = '%s'`, schedID)))
	if code != http.StatusOK || len(r.Rows) != 1 || r.Rows[0][0] != "normal" {
		t.Fatalf("updated queue_priority = %d %+v", code, r)
	}
	// Switch back to scheduled so the run we start gets scheduled priority.
	if rec := call(t, h, http.MethodPut, "/api/workflow-schedules/"+schedID, `{"queuePriority":"scheduled"}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("restore queuePriority = %d %s", rec.Code, rec.Body)
	}

	// Queue a scheduled run while host is busy and verify the run page shows why it has priority.
	hostMinute(t, b, clock.Now(), 95, 0.5)
	schedRun := runScheduleNowAPI(t, h, schedID)
	queuedPage := get(t, h, "/workflow-runs/"+schedRun, nil).Body.String()
	for _, want := range []string{"Priority: Scheduled run", "Queue priority:", "Scheduled run"} {
		if !strings.Contains(queuedPage, want) {
			t.Errorf("queued scheduled run page missing %q", want)
		}
	}

	// Free room so it starts, then verify the running run page still shows why it went first.
	clock.Add(2 * time.Minute)
	hostMinute(t, b, clock.Now(), 30, 0.2)
	if got := runField(t, h, schedRun, "status"); got != "starting" {
		t.Fatalf("schedRun status = %v, want starting", got)
	}
	startedPage := get(t, h, "/workflow-runs/"+schedRun, nil).Body.String()
	for _, want := range []string{"Priority: Scheduled run", "Queue priority:", "Scheduled run"} {
		if !strings.Contains(startedPage, want) {
			t.Errorf("started scheduled run page missing %q", want)
		}
	}
}

// A fairness turn is only for a run that fits now. A large developer run promoted after a burst of
// scheduled starts, that would fit only without the runs started since, holds up no scheduled run:
// those waiting and one made later start while there is room for them. It still holds the runs
// behind it in its own order, as a large run does.
func TestAFairnessTurnNeverHoldsScheduledRuns(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	clock := &fakeClock{t: time.Now().UTC().Truncate(time.Minute)}
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.Now = clock.Now; c.QueueInterval = time.Hour })
	b := sendReport(t, h, wfReport())
	bigWF := peakHistory(t, h, d, "/w/big", []int64{14 << 30, 14 << 30, 14 << 30})
	b.command()
	smallWF := peakHistory(t, h, d, "/w/small", []int64{6 << 30, 6 << 30, 6 << 30})
	b.command()
	_, _, sched := createSchedule(t, h, sameOriginFetch, `{"workflowId":"`+smallWF+`","name":"Small job","input":"Check.","cron":"0 2 * * *","overlap":"allow"}`)
	clock.Add(time.Minute)
	memMinute(t, b, clock.Now(), 32*gib, 2*gib) // full
	big := startRun(t, h, bigWF, "large developer run")
	clock.Add(time.Second)
	small := startRun(t, h, smallWF, "small developer run")
	var scheduled []string
	for range 4 {
		clock.Add(time.Second)
		scheduled = append(scheduled, runScheduleNowAPI(t, h, sched))
	}
	queued := func(run string) bool { return runField(t, h, run, "status") == "queued" }

	clock.Add(2 * time.Minute)
	memMinute(t, b, clock.Now(), 32*gib, 21*gib)
	for i, run := range scheduled {
		if queued(run) {
			t.Fatalf("scheduled run %d waits (%v) with room for it, held by a fairness turn", i+1, runField(t, h, run, "queue_reason"))
		}
	}
	late := runScheduleNowAPI(t, h, sched) // decided as it is made (roomDecision), not by the queue
	if queued(late) {
		t.Fatalf("a scheduled run made after the burst waits: %v", runField(t, h, late, "queue_reason"))
	}
	if !queued(big) {
		t.Fatalf("the large run is %v, want queued: it does not fit beside them", runField(t, h, big, "status"))
	}
	if why, _ := runField(t, h, small, "queue_reason").(string); !queued(small) || !strings.Contains(why, `holds for "Large developer run"`) {
		t.Fatalf("the developer run behind the large one = %v %q, want held for it", runField(t, h, small, "status"), why)
	}
}

// An overdue start retry of a run that had begun is judged at its own place in the queue, not as if
// it had just come: a later run of its tier is not ahead of it, so with room it goes. Passed over, it
// would fail, since an agent of its had started.
func TestAnOverdueRetryIsNotPassedByALaterRunOfItsTier(t *testing.T) {
	t.Parallel()
	for name, tier := range map[string]struct {
		n   int
		sql string
	}{
		"already began": {5, `SELECT $1::uuid`},
		"landed, in watch": {3, `INSERT INTO workflow_run_events (run_id, account_id, at, kind, text)
			SELECT id, account_id, now(), 'landed', 'Landed' FROM workflow_runs WHERE id = $1`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h, b, run, behind, cmd, due, e, clock, d := roomWaitRun(t)
			for _, id := range []string{run, behind} {
				ownerExec(t, d, `UPDATE workflow_runs SET project_agent_id = 'finder-' || id WHERE id = $1`, id)
				ownerExec(t, d, tier.sql, id)
			}
			tickFull(t, e, b, clock, due.Add(workflow.RetryWaitLimit-time.Minute), 30*time.Second)
			code, r := sqlPost(t, h, q(`SELECT run_id::text, queue_tier FROM workflow_run_queue_priority ORDER BY position`))
			if code != http.StatusOK || len(r.Rows) != 2 || r.Rows[0][0] != run || r.Rows[0][1] != float64(tier.n) || r.Rows[1][1] != float64(tier.n) {
				t.Fatalf("queue = %d %+v, want the retry first, both in tier %d", code, r, tier.n)
			}
			// Room comes back just as the retry worker, not a pass of the queue, looks at it.
			clock.Add(2 * time.Minute)
			ownerExec(t, d, `UPDATE host_minutes SET cpu_avg_pct = 5`)
			ownerExec(t, d, `UPDATE host_minutes SET minute = $1 WHERE minute = (SELECT max(minute) FROM host_minutes)`, clock.Now().Truncate(time.Minute))
			ownerExec(t, d, `UPDATE hosts SET last_seen = $1`, clock.Now())
			if err := e.RetryStarts(t.Context()); err != nil {
				t.Fatal(err)
			}
			if s, n := runField(t, h, run, "status"), runField(t, h, run, "start_retries"); s != "starting" || n != float64(1) {
				t.Fatalf("overdue retry: %v after %v retries (%v), want it sent", s, n, runField(t, h, run, "error"))
			}
			// With room for both, the later run can start in the same pass, at the same time on this clock. Then
			// the host may get its command first: the order of two commands of one moment says nothing.
			next := b.command()
			if next.ID == runField(t, h, behind, "pending_command") {
				next = b.command()
			}
			if next.ID == cmd.ID || next.ID != runField(t, h, run, "pending_command") {
				t.Fatalf("host-1's next command is %s, want the retry's", next.ID)
			}
		})
	}
}
