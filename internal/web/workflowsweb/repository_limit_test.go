package workflowsweb

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// limited is a server with the limit on a repository's open runs on or off, a workflow that lands on
// /w/app, an agent that may launch it, and /w/app full: it takes four and has four open.
type limited struct {
	t        *testing.T
	d        dbtest.DB
	h        http.Handler
	key, wf  string
	token    string
	eng      *workflow.Engine
	clock    *fakeClock
	open     []string
	launches int
}

func newLimited(t *testing.T, on bool) *limited {
	t.Helper()
	d := dbtest.New(t)
	clock := newClock(time.Now().UTC().Truncate(time.Second))
	limits := workflow.DefaultLimits()
	limits.RepositoryLimit = on
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.Now = clock.Now; c.QueueInterval = time.Hour; c.QueueLimits = &limits })
	sendReport(t, h, wfReport())
	l := &limited{t: t, d: d, h: h, key: keyOf(t, h, "host-1"), wf: fixedWorkflow(t, h), clock: clock, eng: workflow.NewEngine(d.Owner, clock.Now)}
	l.eng.Limits = limits
	_, l.token = issueAgentToken(t, h, l.key, `{"scope":"workflow","scopeValue":"`+l.wf+`","actions":["launch"]}`)
	l.landed("/w/app", 1)
	for range 4 {
		l.open = append(l.open, l.begun("/w/app"))
	}
	return l
}

func (l *limited) exec(sql string, args ...any) {
	l.t.Helper()
	ownerExec(l.t, l.d, sql, args...)
}

// begun is a run at work on repo.
func (l *limited) begun(repo string) (id string) {
	l.t.Helper()
	if err := l.d.Owner.QueryRow(l.t.Context(), `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, repo, project_selected, orchestrator_id, workspace_id, created_at, updated_at)
		SELECT account_id, id, version, 'host-1', 'Open work', 'Open work', 'running', $2, true, 'orch-' || gen_random_uuid(), 'w', $3, $3 FROM workflows WHERE id = $1 RETURNING id::text`,
		l.wf, repo, l.clock.Now()).Scan(&id); err != nil {
		l.t.Fatal(err)
	}
	return id
}

// land has run land and end.
func (l *limited) land(run string) {
	l.t.Helper()
	l.exec(`INSERT INTO workflow_run_events (run_id, account_id, at, kind, text) SELECT id, account_id, $2, 'landed', '' FROM workflow_runs WHERE id = $1`, run, l.clock.Now())
	l.exec(`UPDATE workflow_runs SET status = 'succeeded', finished_at = $2 WHERE id = $1`, run, l.clock.Now())
}

func (l *limited) landed(repo string, n int) {
	l.t.Helper()
	for range n {
		l.land(l.begun(repo))
	}
}

// launch has the agent launch a run, and returns its id.
func (l *limited) launch(input string) string {
	l.t.Helper()
	l.launches++
	l.clock.Add(time.Second) // the queue goes by age
	body, _ := json.Marshal(map[string]string{"input": input})
	rec := call(l.t, anon(l.h), http.MethodPost, "/api/agent-token/workflows/"+l.wf+"/runs", string(body), launchJSON(l.token, fmt.Sprintf("launch-key-%012d", l.launches)))
	var out struct {
		RunID string `json:"runId"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.RunID == "" {
		l.t.Fatalf("launch = %d %s", rec.Code, rec.Body)
	}
	return out.RunID
}

func (l *limited) pass() {
	l.t.Helper()
	if err := l.eng.StartQueued(l.t.Context()); err != nil {
		l.t.Fatal(err)
	}
}

func (l *limited) want(what, run, status string) {
	l.t.Helper()
	if got := runField(l.t, l.h, run, "status"); got != status {
		l.t.Errorf("%s: %v (%v), want %s", what, got, runField(l.t, l.h, run, "queue_reason"), status)
	}
}

// holds is the record of run, read as anyone reads it.
func (l *limited) holds(run string) string {
	l.t.Helper()
	code, r := sqlPost(l.t, l.h, q(`SELECT coalesce(string_agg(concat_ws(' ', repository, open_runs, run_limit, CASE WHEN enforced THEN 'held' ELSE 'recorded' END,
		coalesce(release_reason || ' ' || round(extract(epoch FROM released_at - held_at) / 60), 'still')), '; ' ORDER BY id), '') FROM repository_limit_holds WHERE run_id = '`+run+`'`))
	if code != http.StatusOK || len(r.Rows) != 1 {
		l.t.Fatalf("holds = %d %+v", code, r)
	}
	return r.Rows[0][0].(string)
}

func TestNewAgentWorkWaitsWhileItsRepositoryIsFull(t *testing.T) {
	t.Parallel()
	l := newLimited(t, true)
	first := l.launch("Add a dark theme")
	second := l.launch("Add a search box")
	l.want("the fifth run on /w/app", first, "queued")
	reason, _ := runField(t, l.h, first, "queue_reason").(string)
	for _, words := range []string{"host-1:/w/app already has 4 open runs still to land", "takes 4 at a time", "landed 1 in the last 3 days", "waits until enough of them land or end"} {
		if !strings.Contains(reason, words) {
			t.Errorf("reason lacks %q: %s", words, reason)
		}
	}
	if page := get(t, l.h, "/workflow-runs/"+first, nil).Body.String(); !strings.Contains(page, "4 open runs still to land") {
		t.Error("the run's page does not say what it waits for")
	}
	l.pass()
	l.want("still full", first, "queued")
	l.clock.Add(30 * time.Minute)
	l.land(l.open[0])
	l.pass()
	l.want("one landed: the first goes", first, "starting")
	l.want("and takes its place", second, "queued")
	if got := l.holds(first); got != "host-1:/w/app 4 4 held room 30" {
		t.Errorf("the first's record = %q", got)
	}
	if got := l.holds(second); got != "host-1:/w/app 4 4 held still" {
		t.Errorf("the second's record = %q", got)
	}
	// one that is canceled leaves too
	l.exec(`UPDATE workflow_runs SET status = 'canceled', finished_at = now() WHERE id = $1`, l.open[1])
	l.pass()
	l.want("one ended: the second goes", second, "starting")
}

// The owner's own asks never wait: runs they start, start now or give immediate priority, and
// proposals they approve themselves. An agent's approval of the same proposal is an agent's launch.
func TestTheOwnersOwnAsksNeverWaitForARepository(t *testing.T) {
	t.Parallel()
	l := newLimited(t, true)
	l.want("a run started in the browser", startRun(t, l.h, l.wf, "Add a dark theme"), "starting")

	byHand := l.launch("Add a search box")
	l.want("an agent's run", byHand, "queued")
	if rec := call(t, l.h, http.MethodPost, "/api/workflow-runs/"+byHand+"/start", `{}`, sameOriginFetch); rec.Code/100 != 2 {
		t.Fatalf("start now = %d %s", rec.Code, rec.Body)
	}
	l.want("the same run, started by hand", byHand, "starting")
	l.pass()
	if got := l.holds(byHand); got != "" && !strings.HasSuffix(got, "started 0") {
		t.Errorf("started by hand: record = %q", got)
	}

	immediate := l.launch("Add a menu")
	l.exec(`UPDATE workflow_runs SET priority = 'immediate' WHERE id = $1`, immediate)
	l.pass()
	l.want("a run of immediate priority", immediate, "starting")

	propose := func(agent string) string {
		t.Helper()
		header := hostJSON(l.key)
		if agent != "" {
			header[workflow.AgentHeader] = agent
		}
		rec := call(t, anon(l.h), http.MethodPost, "/api/workflow-proposals",
			`{"operation":"run","workflowId":"`+l.wf+`","input":"Add a footer","summary":"Add a footer","proposedBy":"test agent"}`, header)
		var p struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil || p.ID == "" {
			t.Fatalf("propose = %d %s", rec.Code, rec.Body)
		}
		return p.ID
	}
	startedBy := func(id string) (run string) {
		t.Helper()
		if err := l.d.Owner.QueryRow(t.Context(), `SELECT started_run_id::text FROM workflow_proposals WHERE id = $1`, id).Scan(&run); err != nil {
			t.Fatal(err)
		}
		return run
	}
	own := propose("")
	if rec := call(t, l.h, http.MethodPost, "/api/workflow-proposals/"+own+"/approve", `{}`, sameOriginFetch); rec.Code/100 != 2 {
		t.Fatalf("approve = %d %s", rec.Code, rec.Body)
	}
	l.want("a proposal the owner approved", startedBy(own), "starting")

	_, approver := issueAgentToken(t, l.h, l.key, `{"scope":"workflow","scopeValue":"`+l.wf+`","actions":["proposal-approve","launch"]}`)
	// what an agent files another may approve, once its host reported it
	l.exec(`INSERT INTO agents (host, id, workspace_id, created_at) VALUES ('host-1', 'agent-files', 'w-app', now()), ('host-1', 'agent-approves', 'w-app', now())`)
	l.exec(`UPDATE agent_approval_tokens SET requested_host = 'host-1', requested_agent_id = 'agent-approves'`)
	other := propose("agent-files")
	approves := tokenJSON(approver)
	approves[workflow.AgentHeader] = "agent-approves"
	if rec := call(t, anon(l.h), http.MethodPost, "/api/agent-token/proposals/"+other+"/approve", `{}`, approves); rec.Code/100 != 2 {
		t.Fatalf("agent's approve = %d %s", rec.Code, rec.Body)
	}
	l.want("a proposal an agent approved", startedBy(other), "queued")
}

// The limit delays only the start of new work: not a scheduled run, one that began and is back in the
// queue, was answered or signed, nor one that carries a train, a rollback or a live fix.
func TestOnlyUnstartedOrdinaryWorkWaitsForARepository(t *testing.T) {
	t.Parallel()
	l := newLimited(t, true)
	for _, input := range []string{"Six changes go out together.\nCarries: release train", "Undo the menu.\nCarries: rollback", "Sign-in fails.\nCarries: live fix", "Roll back the new search"} {
		l.want(input, l.launch(input), "starting")
	}
	code, _, schedule := createSchedule(t, l.h, sameOriginFetch, `{"workflowId":"`+l.wf+`","name":"Nightly","input":"Update.","cron":"0 2 * * *","overlap":"allow","queuePriority":"normal"}`)
	if code != http.StatusCreated {
		t.Fatalf("schedule = %d", code)
	}
	l.want("a scheduled run", runScheduleNowAPI(t, l.h, schedule), "starting")

	for what, set := range map[string]string{
		"answered":                  `workspace_id = 'w-1', orchestrator_id = 'o-1', resume_queued_at = now(), resume_prompt = 'Yes'`,
		"signed, back for its land": `workspace_id = 'w-2', orchestrator_id = 'o-2', step = 6, resume_queued_at = now(), resume_prompt = 'Approved'`,
		"home from a burst devbox":  `step = 1`,
	} {
		run := l.launch("Began: " + what)
		l.want("before it began", run, "queued")
		l.exec(`UPDATE workflow_runs SET `+set+` WHERE id = $1`, run)
		l.pass()
		if reason, _ := runField(t, l.h, run, "queue_reason").(string); strings.Contains(reason, "still to land") {
			t.Errorf("%s: waits for its repository: %s", what, reason)
		}
		if got := runField(t, l.h, run, "status"); got == "queued" {
			t.Errorf("%s: still queued (%v)", what, runField(t, l.h, run, "queue_reason"))
		}
	}
}

// Runs that wait for another run do not fill the limit, and the run they wait for is never held: it
// starts even when every open run waits for it.
func TestARunThatOthersWaitForStartsOnAFullRepository(t *testing.T) {
	t.Parallel()
	for name, wait := range map[string]string{
		"they say so": `UPDATE workflow_runs SET activity_waiting_on = $2 WHERE id = $1`,
		"held for it at their sign-off": `INSERT INTO signoff_changes (account_id, run_id, step, created_at, approved_at, hold_kind, hold_run_id, hold_state)
			SELECT account_id, id, 1, now(), now(), 'lands', $2::text::uuid, 'waiting' FROM workflow_runs WHERE id = $1`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			l := newLimited(t, true)
			first, other := l.launch("Split the settings page"), l.launch("Add a search box")
			l.want("the run they need", first, "queued")
			// one waits for it: it goes, though the other three and it fill the repository
			l.exec(wait, l.open[0], first)
			l.pass()
			l.want("one run waits for it", first, "starting")
			l.want("no one waits for this one", other, "queued")
			// all four wait: they take no place, so ordinary work goes on too
			for _, run := range l.open[1:] {
				l.exec(wait, run, first)
			}
			l.pass()
			l.want("only one open run is at work", other, "starting")
		})
	}
}

// A repository is counted alone, and one that has landed nothing has no limit.
func TestARepositoryIsHeldOnlyByItsOwnRuns(t *testing.T) {
	t.Parallel()
	l := newLimited(t, true)
	def := workflow.Starting
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/other"}
	l.wf = createWorkflow(t, l.h, def)
	_, l.token = issueAgentToken(t, l.h, l.key, `{"scope":"workflow","scopeValue":"`+l.wf+`","actions":["launch"]}`)
	for range 5 {
		l.want("no landing history", l.launch("Write the notes"), "starting")
	}
	l.landed("/w/other", 1)
	l.want("now it lands, and has five open", l.launch("Write more notes"), "queued")
}

func TestARunIsHeldOnceItsFinderChoseAFullRepository(t *testing.T) {
	t.Parallel()
	l := newLimited(t, true)
	b := openStream(t, l.h, "host-1")
	l.wf = createWorkflow(t, l.h, workflow.Starting)
	_, l.token = issueAgentToken(t, l.h, l.key, `{"scope":"workflow","scopeValue":"`+l.wf+`","actions":["launch"]}`)
	run := l.launch("Add a dark theme")
	succeed(t, b, b.Command(), `{"agentId":"finder-1"}`)
	if code, msg := move(t, l.h, l.key, run, map[string]string{"move": "project", "directory": "/w/app"}); code != http.StatusOK {
		t.Fatalf("project = %d %s", code, msg)
	}
	l.want("its project is full", run, "queued")
	l.land(l.open[0])
	l.pass()
	l.want("one landed", run, "starting")
}

// A run held for its repository keeps no one behind it waiting, on a host that starts one at a time.
func TestAHeldRunTakesNoTurnInItsHostsQueue(t *testing.T) {
	t.Parallel()
	l := newLimited(t, true)
	held := l.launch("Add a dark theme")
	l.clock.Add(time.Second)
	b := openStream(t, l.h, "host-1")
	hostMinute(t, b, l.clock.Now(), 97, 0.5)
	behind := startRun(t, l.h, l.wf, "Add a search box")
	l.want("the host is busy", behind, "queued")
	l.clock.Add(2 * time.Minute)
	hostMinute(t, b, l.clock.Now(), 10, 0.3)
	l.pass()
	l.want("the one behind", behind, "starting")
	l.want("the held one", held, "queued")
}

// With the switch off, the default, nobody waits: the record says who would have, and until when. A
// run that would have waited is not counted as open meanwhile, for it would not have begun.
func TestTheLimitOnlyRecordsUntilItIsSwitchedOn(t *testing.T) {
	t.Parallel()
	l := newLimited(t, false)
	first, second := l.launch("Add a dark theme"), l.launch("Add a search box")
	own := startRun(t, l.h, l.wf, "Add a menu")
	for what, run := range map[string]string{"first": first, "second": second, "own": own} {
		l.want(what, run, "starting")
	}
	if got := l.holds(first); got != "host-1:/w/app 4 4 recorded still" {
		t.Errorf("the first's record = %q", got)
	}
	if got := l.holds(second); got != "host-1:/w/app 4 4 recorded still" {
		t.Errorf("the second's record = %q, want four open: the first would not have begun", got)
	}
	if got := l.holds(own); got != "" {
		t.Errorf("the owner's own run was recorded: %q", got)
	}
	l.clock.Add(45 * time.Minute)
	l.land(l.open[0])
	l.pass()
	if got := l.holds(first); !strings.HasSuffix(got, "still") {
		t.Errorf("the owner's run took the place that opened, yet the first's record = %q", got)
	}
	l.land(l.open[1])
	l.pass()
	if got := l.holds(first); !strings.HasSuffix(got, "recorded room 45") {
		t.Errorf("a place opened: the first's record = %q", got)
	}
	if got := l.holds(second); !strings.HasSuffix(got, "still") {
		t.Errorf("the first would have taken it: the second's record = %q", got)
	}
	// Turning the switch on ends what was only recorded: those runs began.
	l.eng.Limits.RepositoryLimit = true
	l.pass()
	if got := l.holds(second); !strings.HasSuffix(got, "recorded switched 45") {
		t.Errorf("switched on: the second's record = %q", got)
	}
}

// Start anyway is the owner's: a run whose blocked dependency they overrode is neither held nor recorded.
func TestARunStartedAnywayNeverWaitsForItsRepository(t *testing.T) {
	t.Parallel()
	for name, on := range map[string]bool{"switched on": true, "only recording": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			l := newLimited(t, on)
			upstream := l.begun("/w/elsewhere")
			body, _ := json.Marshal(map[string]any{"input": "Add a dark theme", "dependsOn": []string{upstream}})
			rec := call(t, anon(l.h), http.MethodPost, "/api/agent-token/workflows/"+l.wf+"/runs", string(body), launchJSON(l.token, "launch-after-000000000001"))
			var out struct {
				RunID string `json:"runId"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.RunID == "" {
				t.Fatalf("launch = %d %s", rec.Code, rec.Body)
			}
			l.exec(`UPDATE workflow_runs SET status = 'failed', finished_at = $2 WHERE id = $1`, upstream, l.clock.Now())
			l.pass()
			l.want("what it waits for failed", out.RunID, workflow.DependencyBlocked)
			if rec := call(t, l.h, http.MethodPost, "/api/workflow-runs/"+out.RunID+"/start-anyway", `{}`, sameOriginFetch); rec.Code != http.StatusNoContent {
				t.Fatalf("start anyway = %d %s", rec.Code, rec.Body)
			}
			l.want("started anyway", out.RunID, "starting")
			l.pass()
			if got := l.holds(out.RunID); got != "" {
				t.Errorf("started anyway, yet recorded: %q", got)
			}
		})
	}
}
