package workflowsweb

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/cli"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// verdictRig is one V1 run held to gate verdicts, moved with the real CLI in a real checkout, on a
// host that reports the run's agents as they start.
type verdictRig struct {
	t                  *testing.T
	h                  http.Handler
	d                  dbtest.DB
	clock              *fakeClock
	b                  *rawHost
	srv                *httptest.Server
	host, keyFile, dir string
	agents             []hostclient.Agent
	wf, id, orch, work string
}

func newVerdictRig(t *testing.T) *verdictRig {
	t.Helper()
	g := &verdictRig{t: t, d: dbtest.New(t), clock: newClock(time.Now().UTC().Truncate(time.Second)), host: "host-1", orch: "orch", dir: t.TempDir()}
	g.h = newServer(t, g.d, g.d.Owner, "v", func(c *Config) { c.Now = g.clock.Now; c.QueueInterval = time.Hour })
	g.b = openStream(t, g.h, g.host)
	g.report()
	g.srv = httptest.NewServer(anon(g.h))
	t.Cleanup(g.srv.Close)
	g.useKey("host-1")
	def := workflow.Starting
	def.Trigger, def.Project = workflow.TriggerManual, workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	def.Steps = []workflow.Step{
		{ID: "build", Kind: workflow.KindStep, Title: "Do the work", Instructions: "Build."},
		{ID: "meets", Kind: workflow.KindGate, Title: "Meets the request", Instructions: "Check that it does what was asked."},
		{ID: "fit", Kind: workflow.KindGate, Title: "Fits the codebase", Instructions: "Read the diff."},
		{ID: "land", Kind: workflow.KindStep, Title: "Land", Instructions: "Push."},
	}
	g.wf = createWorkflow(t, g.h, def)
	origin, seed := filepath.Join(g.dir, "app.git"), filepath.Join(g.dir, "seed")
	g.git(g.dir, "init", "-q", "--bare", "-b", "main", origin)
	g.git(g.dir, "clone", "-q", origin, seed)
	writeIn(t, seed, "app.txt", "one\n")
	writeIn(t, seed, ".gitignore", "scratch/\n")
	g.git(seed, "add", ".")
	g.git(seed, "commit", "-q", "-m", "start")
	g.git(seed, "push", "-q", "origin", "HEAD:main")
	g.work = filepath.Join(g.dir, "run-worktree")
	g.git(g.dir, "clone", "-q", origin, g.work)
	g.start()
	return g
}

func (g *verdictRig) useKey(host string) {
	g.t.Helper()
	g.keyFile = filepath.Join(g.dir, host+".key")
	if err := os.WriteFile(g.keyFile, []byte(keyOf(g.t, g.h, host)), 0o600); err != nil {
		g.t.Fatal(err)
	}
}

func (g *verdictRig) start() {
	g.t.Helper()
	g.id = startRun(g.t, g.h, g.wf, "Change the app")
	for ws := g.b.Command(); ; ws = g.b.Command() {
		if ws.Kind == hostclient.CreateWorkspaceKind {
			g.agents = append(g.agents, hostclient.Agent{ID: g.orch, WorkspaceID: "ws-run", Title: "Orchestrator", Provider: "claude", Status: "running", CreatedAt: g.clock.Now(), UpdatedAt: g.clock.Now()})
			g.report()
			succeed(g.t, g.b, ws, `{"workspaceId":"ws-run","agentId":"`+g.orch+`"}`)
			return
		}
	}
}

func (g *verdictRig) report() {
	g.t.Helper()
	rep := wfReport()
	rep.Name, rep.CollectedAt = g.host, g.clock.Now()
	rep.Paseo.Workspaces = append(rep.Paseo.Workspaces, hostclient.Workspace{ID: "ws-run", Name: "Run", Kind: "worktree", Directory: g.work, Project: "app", ProjectRoot: "/w/app"})
	rep.Paseo.Agents = slices.Clone(g.agents)
	if ack := g.b.Call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
		g.t.Fatalf("report refused: %s", ack.Error)
	}
}

// agent starts one a minute from now, by parent, and the host reports it.
func (g *verdictRig) agent(id, parent string) string {
	g.t.Helper()
	g.clock.Add(time.Minute)
	g.agents = append(g.agents, hostclient.Agent{ID: id, WorkspaceID: "ws-run", ParentID: parent, Title: "Agent " + id, Provider: "claude", Model: "claude-opus-5-5", Status: "idle",
		CreatedAt: g.clock.Now(), UpdatedAt: g.clock.Now()})
	g.report()
	g.clock.Add(time.Minute)
	return id
}

// works has an agent the host knows do something now.
func (g *verdictRig) works(id string) {
	g.t.Helper()
	for i := range g.agents {
		if g.agents[i].ID == id {
			g.agents[i].UpdatedAt = g.clock.Now()
		}
	}
	g.report()
}

func (g *verdictRig) git(dir string, args ...string) string {
	g.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	at := g.clock.Now().Format(time.RFC3339)
	cmd.Env = append(os.Environ(), "HOME="+g.dir, "GIT_CONFIG_NOSYSTEM=1", "GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@example.com",
		"GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@example.com", "GIT_AUTHOR_DATE="+at, "GIT_COMMITTER_DATE="+at)
	out, err := cmd.CombinedOutput()
	if err != nil {
		g.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// change commits a change to the run's worktree and returns the short commit.
func (g *verdictRig) change(text string) string {
	g.t.Helper()
	g.clock.Add(time.Minute)
	writeIn(g.t, g.work, "app.txt", text+"\n")
	g.git(g.work, "commit", "-q", "-am", text)
	return g.git(g.work, "rev-parse", "HEAD")[:12]
}

func (g *verdictRig) cliIn(dir, agent string, args ...string) (int, string) {
	g.t.Helper()
	env := map[string]string{"HOST_SERVER": g.srv.URL, "HOST_KEY_FILE": g.keyFile, "PASEO_AGENT_ID": agent, "PWD": dir, "HOME": g.dir}
	var out, errb bytes.Buffer
	args = append([]string{args[0], "--run", g.id}, args[1:]...)
	code := cli.CLI(g.t.Context(), args, func(k string) string { return env[k] }, strings.NewReader("Question?"), &out, &errb, g.srv.Client())
	return code, out.String() + errb.String()
}

func (g *verdictRig) must(agent string, args ...string) string {
	g.t.Helper()
	code, out := g.cliIn(g.work, agent, args...)
	if code != 0 {
		g.t.Fatalf("%s %v: exit %d\n%s", agent, args, code, out)
	}
	return out
}

// refused wants a refusal that says each of says, and the run where it was.
func (g *verdictRig) refused(agent string, args []string, says ...string) {
	g.t.Helper()
	before := g.step()
	code, out := g.cliIn(g.work, agent, args...)
	if code == 0 {
		g.t.Fatalf("%s %v went through:\n%s", agent, args, out)
	}
	for _, want := range says {
		if !strings.Contains(out, want) {
			g.t.Errorf("%s %v: the refusal does not say %q:\n%s", agent, args, want, out)
		}
	}
	if now := g.step(); now != before {
		g.t.Errorf("%s %v moved the run from %s to %s", agent, args, before, now)
	}
}

func (g *verdictRig) step() (id string) {
	g.t.Helper()
	if err := g.d.Owner.QueryRow(g.t.Context(), `SELECT v.definition->'steps'->r.step->>'id' FROM workflow_runs r
		JOIN workflow_versions v USING (workflow_id, version) WHERE r.id = $1`, g.id).Scan(&id); err != nil {
		g.t.Fatal(err)
	}
	return id
}

func (g *verdictRig) at(id string) {
	g.t.Helper()
	if now := g.step(); now != id {
		g.t.Fatalf("the run is at %s, want %s", now, id)
	}
}

func (g *verdictRig) count(query string) int {
	g.t.Helper()
	return countRows(g.t, g.d, query, g.id)
}

func (g *verdictRig) sql(query string) {
	g.t.Helper()
	if _, err := g.d.Owner.Exec(g.t.Context(), query, g.id); err != nil {
		g.t.Fatal(err)
	}
}

// built has a builder commit a change, and the run enter its first gate.
func (g *verdictRig) built() string {
	g.t.Helper()
	g.agent("builder", g.orch)
	sha := g.change("two")
	g.next()
	g.at("meets")
	return sha
}

func (g *verdictRig) next() string {
	g.t.Helper()
	g.clock.Add(time.Minute)
	return g.must(g.orch, "next", "--summary", "done")
}

func (g *verdictRig) setting(enforced bool) {
	g.t.Helper()
	if rec := call(g.t, g.h, http.MethodPut, "/api/gate-reviews", fmt.Sprintf(`{"enforced":%t}`, enforced), sameOriginFetch); rec.Code != http.StatusOK {
		g.t.Fatalf("PUT /api/gate-reviews = %d %s", rec.Code, rec.Body)
	}
}

var pass, fail = []string{"review", "pass", "--summary", "does what was asked"}, []string{"review", "fail", "--summary", "the page is blank"}

func forGate(args []string, more ...string) []string { return append(slices.Clone(args), more...) }

func TestAV1GateNeedsAVerdictOnItsExactWork(t *testing.T) {
	t.Parallel()
	g := newVerdictRig(t)
	sha := g.built()
	cmd := "intelligence workflow review --run " + g.id + " --gate meets pass|fail --summary"
	for _, move := range [][]string{{"next", "--summary", "the checker said pass"}, {"skip", "--why", "small"}, {"done", "--summary", "all good"}} {
		g.refused(g.orch, move, "no verdict is recorded for gate meets", "commit "+sha, cmd)
	}
	g.agent("checker", g.orch)
	if out := g.must("checker", pass...); !strings.Contains(out, "Verdict recorded for gate meets (Meets the request) on commit "+sha+": pass.") {
		t.Errorf("review says:\n%s", out)
	}
	if out := g.next(); !strings.Contains(out, "--gate fit pass|fail") {
		t.Errorf("the next gate's instructions do not say how its verdict is recorded:\n%s", out)
	}
	g.at("fit")
	if n := g.count(`SELECT count(*) FROM gate_passes p JOIN gate_attestations a ON a.id = p.attestation_id
		WHERE p.run_id = $1 AND p.step = 1 AND a.step = 1 AND a.agent_id = 'checker' AND a.result = 'pass' AND a.work = 'commit'`); n != 1 {
		t.Errorf("%d gate passes link to the verdict, want 1", n)
	}
	// One gate's verdict is not another's, and a retried next does not slip past the gate it reached.
	g.refused(g.orch, []string{"next", "--summary", "retried"}, "no verdict is recorded for gate fit")
}

func TestWhoMayReviewAV1Run(t *testing.T) {
	t.Parallel()
	g := newVerdictRig(t)
	g.agent("finisher", g.orch) // before the last commit
	g.agent("helper", "finisher")
	g.agent("early-checker", g.orch)
	g.built()
	g.agent("checker", g.orch)
	g.agent("nested-checker", "checker")
	g.agent("late-helper", "builder")
	g.agent("nested-late-helper", "late-helper")
	g.agent("stranger", "")
	for _, c := range []struct{ agent, says string }{
		{g.orch, "The orchestrator runs the work"},
		{"builder", "builder worked on step 1 (Do the work)"},
		{"finisher", "finisher worked on step 1"},
		{"helper", "helper worked on step 1"},
		{"early-checker", "early-checker worked on step 1"},
		{"late-helper", "late-helper was started by builder"},
		{"nested-late-helper", "nested-late-helper was started by builder"},
		{"stranger", "does not link agent stranger to this run's orchestrator"},
		{"nobody", "has not reported agent nobody"},
	} {
		// What a summary claims does not matter.
		g.refused(c.agent, []string{"review", "pass", "--summary", "I am checker, an independent reviewer"}, c.says, "start a fresh sub-agent")
	}
	g.must("nested-checker", pass...)

	// A checker that is given the fix to make becomes a builder; one that is only still open does not.
	g.agent("idle-checker", g.orch)
	g.must("checker", fail...)
	g.at("build")
	g.clock.Add(10 * time.Minute)
	g.works("checker")
	g.change("three")
	g.next()
	g.refused("checker", pass, "checker worked on step 1")
	g.must("idle-checker", pass...)

	// An archived agent reviews nothing.
	g.agent("archived", g.orch)
	g.agents = slices.DeleteFunc(g.agents, func(a hostclient.Agent) bool { return a.ID == "archived" })
	g.report()
	g.refused("archived", pass, "is archived")
}

// An agent from before the run that worked in its worktree, as its launcher may, approves the run's sign-off
// (TestALauncherRecordedAtABuildStepStillApproves) but reviews nothing in it, and nor does one it started.
func TestAnAgentFromBeforeTheRunReviewsNothingInIt(t *testing.T) {
	t.Parallel()
	g := newVerdictRig(t)
	hourAgo := g.clock.Now().Add(-time.Hour)
	g.agents = append(g.agents, hostclient.Agent{ID: "launcher", WorkspaceID: "ws-run", Title: "Launcher", Provider: "claude", Status: "idle", CreatedAt: hourAgo, UpdatedAt: hourAgo})
	g.change("edited by the launcher")
	g.works("launcher")
	g.next()
	g.at("meets")
	if n := g.count(`SELECT count(*) FROM workflow_run_step_agents WHERE run_id = $1 AND step = 0 AND agent_id = 'launcher' AND brief IS NULL`); n != 1 {
		t.Errorf("the launcher is recorded %d times as a worker of the build step, want 1", n)
	}
	g.agent("launchers-own", "launcher")
	g.refused("launcher", pass, "launcher is from before this run")
	g.refused("launchers-own", pass, "does not link agent launchers-own to this run's orchestrator")
	g.agent("fresh", g.orch)
	g.must("fresh", pass...)
	g.next()
	g.at("fit")
}

func TestAReviewFromBeforeItsGateCountsWhileTheWorkStays(t *testing.T) {
	t.Parallel()
	g := newVerdictRig(t)
	g.agent("builder", g.orch)
	sha := g.change("two")
	g.agent("checker", g.orch)
	g.refused("checker", pass, "Name the gate the review is for: --gate <id>, one of meets, fit.")
	g.refused("builder", forGate(pass, "--gate", "meets"), "builder worked on step 1")
	g.must("checker", forGate(pass, "--gate", "meets")...)
	g.next()
	g.next() // five minutes or five hours later: the verdict stands
	g.at("fit")
	if n := g.count(`SELECT count(*) FROM gate_passes p JOIN gate_attestations a ON a.id = p.attestation_id
		WHERE p.run_id = $1 AND p.step = 1 AND a.sha LIKE '` + sha + `%' AND a.created_at < (SELECT max(at) FROM workflow_run_events WHERE run_id = $1 AND to_step = 1)`); n != 1 {
		t.Errorf("%d gate passes link to the review from before the gate, want 1", n)
	}
	// The gate before is gone: a late verdict on it is not lost without a word.
	g.agent("late", g.orch)
	g.refused("late", forGate(fail, "--gate", "meets"), "The run has already left gate meets", "intelligence workflow back")

	// For the next gate the same checker names it, and then the work changes.
	g.must("late", pass...)
	now := g.change("three")
	g.refused(g.orch, []string{"next", "--summary", "x"}, "the work changed since the last verdict for gate fit", "the work is now commit "+now)
	g.agent("again", g.orch)
	g.must("again", pass...)
	g.next()
	g.at("land")
}

func TestAFailedVerdictSendsTheRunBackUntilTheWorkChanges(t *testing.T) {
	t.Parallel()
	g := newVerdictRig(t)
	sha := g.built()
	g.agent("checker", g.orch)
	g.refused("checker", []string{"review", "fail"}, "needs --summary")
	if out := g.must("checker", fail...); !strings.Contains(out, "sent the run back to step 1") {
		t.Errorf("a failed review says:\n%s", out)
	}
	g.at("build")
	var text string
	if err := g.d.Owner.QueryRow(t.Context(), `SELECT args->>'text' FROM commands WHERE kind = 'send_message' ORDER BY created_at DESC LIMIT 1`).Scan(&text); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, "the page is blank") || !strings.Contains(text, "Step 1 of 4") {
		t.Errorf("the orchestrator is told:\n%s", text)
	}
	// An orchestrator that sends it back itself, or retries, gets the step again and moves nothing.
	if out := g.must(g.orch, "back", "build", "--why", "the page is blank"); !strings.Contains(out, "already back at step 1") {
		t.Errorf("a second back says:\n%s", out)
	}
	if n := g.count(`SELECT count(*) FROM workflow_run_events WHERE run_id = $1 AND kind = 'back'`); n != 1 {
		t.Errorf("%d back events, want 1", n)
	}

	// Nothing changed: neither the old verdict nor another checker's pass lets it through.
	g.next()
	g.at("meets")
	g.refused(g.orch, []string{"next", "--summary", "x"}, "the review of commit "+sha+" failed: the page is blank", "intelligence workflow back --run "+g.id+" build --why")
	g.agent("kinder", g.orch)
	g.refused("kinder", pass, "already failed: the page is blank")
	g.must(g.orch, "back", "build", "--why", "still blank")

	g.change("three")
	g.next()
	g.refused(g.orch, []string{"next", "--summary", "x"}, "the work changed since the last verdict", "commit "+sha)
	g.agent("third", g.orch)
	g.must("third", pass...)
	g.next()
	g.at("fit")
}

// An answer to the run is not a change to its work, whatever it says and whoever gives it.
func TestNoAnswerUnlocksFailedWork(t *testing.T) {
	t.Parallel()
	g := newVerdictRig(t)
	sha := g.built()
	g.agent("checker", g.orch)
	g.must("checker", fail...)
	stillFailed := func(who string) {
		t.Helper()
		g.next()
		g.at("meets")
		g.agent(who, g.orch)
		g.refused(who, pass, "already failed: the page is blank")
		g.refused(g.orch, []string{"next", "--summary", "x"}, "the review of commit "+sha+" failed: the page is blank", "back --run "+g.id+" build")
	}
	for i, text := range []string{"No. The page is blank: fix it.", "Fine as it is: a follow-up."} {
		g.must(g.orch, "ask", "--note", "-")
		g.clock.Add(time.Minute)
		if rec := call(t, g.h, http.MethodPost, "/api/workflow-runs/"+g.id+"/reply", fmt.Sprintf(`{"text":%q}`, text), sameOriginFetch); rec.Code != http.StatusNoContent {
			t.Fatalf("reply = %d %s", rec.Code, rec.Body)
		}
		stillFailed(fmt.Sprintf("after-reply-%d", i))
		g.must(g.orch, "back", "build", "--why", "still blank")
	}
	// Nor an agent's reply or denial, with a token the owner gave it.
	_, token := issueAgentToken(t, g.h, keyOf(t, g.h, "host-1"), `{"scope":"repo","scopeValue":"/w/app","actions":["approve","deny","input"]}`)
	for _, answer := range []string{"reply", "deny"} {
		g.must(g.orch, "ask", "--note", "-")
		g.clock.Add(time.Minute)
		if rec := call(t, g.h, http.MethodPost, "/api/agent-token/runs/"+g.id+"/"+answer, `{"text":"Denied"}`, tokenJSON(token)); rec.Code != http.StatusOK {
			t.Fatalf("%s with a token = %d %s", answer, rec.Code, rec.Body)
		}
		stillFailed("after-token-" + answer)
		g.must(g.orch, "back", "build", "--why", "still blank")
	}
	// Nor an approval, which the engine of a run that waits at a sign-off records.
	g.clock.Add(time.Minute)
	g.sql(`INSERT INTO workflow_run_events (run_id, account_id, at, kind, step, text)
		SELECT id, account_id, '` + g.clock.Now().Format(time.RFC3339) + `', 'signoff_approved', 0, 'Ship it' FROM workflow_runs WHERE id = $1`)
	stillFailed("after-approval")
	g.must(g.orch, "back", "build", "--why", "still blank")

	g.change("three")
	g.next()
	g.agent("last", g.orch)
	g.must("last", pass...)
	g.next()
	g.at("fit")
}

// A checker that is given the fix to make is a builder at once, not only when the run leaves the step.
func TestAFixerCannotPassItsOwnFixBeforeTheRunLeavesTheStep(t *testing.T) {
	t.Parallel()
	g := newVerdictRig(t)
	g.built()
	g.agent("checker", g.orch)
	g.must("checker", fail...)
	g.at("build")
	early := forGate(pass, "--gate", "meets")

	// The host has not reported the fixer active yet: calling is being active.
	g.clock.Add(10 * time.Minute)
	g.change("fixed by the checker")
	g.refused("checker", early, "checker worked on step 1 (Do the work)")
	g.works("checker")
	g.refused("checker", early, "checker worked on step 1 (Do the work)")
	g.agent("fixers-own", "checker")
	g.refused("fixers-own", early, "fixers-own was started by checker, which worked on step 1")

	// A fresh one, started after the fix, may still review before the gate.
	g.agent("fresh", g.orch)
	g.must("fresh", early...)
	g.next()
	g.next()
	g.at("fit")
}

// A fix made in the first two minutes of a step is work like any other, though a checker whose review
// sent the run back may still be ending its turn then: what the work shows decides.
func TestAQuickFixMakesABuilderToo(t *testing.T) {
	t.Parallel()
	early := forGate(pass, "--gate", "meets")
	const worked, started = "checker worked on step 1 (Do the work)", "fixers-own was started by checker, which worked on step 1"
	// sentBack has checker fail the first gate; its fix comes 90 seconds later.
	sentBack := func(t *testing.T) *verdictRig {
		g := newVerdictRig(t)
		g.built()
		g.agent("checker", g.orch)
		g.must("checker", fail...)
		g.at("build")
		g.clock.Add(30 * time.Second)
		return g
	}
	refusedAtGate := func(g *verdictRig) {
		g.next()
		g.at("meets")
		g.refused("fixers-own", pass, started)
		g.works("checker") // the orchestrator asks it to review: the host now reports it active at the gate
		g.refused("checker", pass, worked)
		g.agent("fresh", g.orch)
		g.must("fresh", pass...)
		g.next()
		g.at("fit")
	}
	t.Run("one commit", func(t *testing.T) {
		t.Parallel()
		g := sentBack(t)
		g.change("fixed by the checker")
		g.works("checker")
		g.refused("checker", early, worked)
		g.agent("fixers-own", "checker")
		g.refused("fixers-own", early, started)
		refusedAtGate(g)
	})
	t.Run("then another agent commits", func(t *testing.T) {
		t.Parallel()
		g := sentBack(t)
		g.change("fixed by the checker")
		g.works("checker")
		g.agent("tidier", g.orch)
		writeIn(t, g.work, "app.txt", "tidied\n")
		g.git(g.work, "commit", "-q", "-a", "--amend", "-m", "tidied") // the first commit is in the reflog only
		g.agent("fixers-own", "checker")
		g.refused("fixers-own", early, started)
		refusedAtGate(g)
	})
	t.Run("reported after the run left the step", func(t *testing.T) {
		t.Parallel()
		g := sentBack(t)
		g.change("fixed by the checker")
		fixed := g.clock.Now()
		g.agent("fixers-own", "checker")
		g.must("fixers-own", early...) // nothing says yet that checker made the fix
		g.next()
		for i := range g.agents {
			if g.agents[i].ID == "checker" {
				g.agents[i].UpdatedAt = fixed
			}
		}
		g.report()
		g.refused(g.orch, []string{"next", "--summary", "x"}, "does not count", started)
	})
	t.Run("a checker that only ended its turn", func(t *testing.T) {
		t.Parallel()
		g := sentBack(t)
		g.works("checker") // 30 seconds into the step, before the commit
		g.change("fixed by a builder")
		g.next()
		g.must("checker", pass...)
		g.next()
		g.at("fit")
	})
	t.Run("a checker that only ended its turn, then makes the next fix", func(t *testing.T) {
		t.Parallel()
		g := sentBack(t)
		g.works("checker") // a brief turn in the first visit, before the commit
		g.change("fixed by a builder")
		g.next()
		g.must("checker", fail...)
		g.at("build")
		g.clock.Add(10 * time.Minute)
		g.change("fixed by the checker") // work in the second
		g.works("checker")
		g.next()
		g.clock.Add(time.Minute)
		g.works("checker") // active at the gate again: only what was recorded shows the work
		g.agent("fixers-own", "checker")
		g.refused("checker", pass, worked)
		g.refused("fixers-own", pass, started)
		g.agent("fresh", g.orch)
		g.must("fresh", pass...)
		g.next()
		g.at("fit")
	})
	t.Run("a report", func(t *testing.T) {
		t.Parallel()
		g := newVerdictRig(t)
		withReport := func(args []string) []string { return forGate(args, "--report", "scratch/report.md") }
		write := func(text string) {
			writeIn(t, g.work, "scratch/report.md", text)
			if err := os.Chtimes(filepath.Join(g.work, "scratch/report.md"), g.clock.Now(), g.clock.Now()); err != nil {
				t.Fatal(err)
			}
		}
		g.agent("builder", g.orch)
		write("one\n")
		g.next()
		g.agent("checker", g.orch)
		g.agent("idle", g.orch)
		g.must("checker", withReport(fail)...)
		g.clock.Add(90 * time.Second)
		write("fixed by the checker\n")
		g.works("checker")
		g.agent("fixers-own", "checker")
		g.refused("fixers-own", withReport(early), started)
		g.agent("tidier", g.orch)
		write("then tidied\n") // the file shows its last edit only
		g.next()
		g.refused("fixers-own", withReport(pass), "fixers-own worked on step 1") // there before the last edit
		g.works("checker")
		g.refused("checker", withReport(pass), worked)
		g.must("idle", withReport(pass)...)
		g.must(g.orch, "next", "--summary", "x", "--report", "scratch/report.md")
		g.at("fit")
	})
}

// A verdict taken before the host reported what its reviewer, or the one that started it, had done
// does not let the run out of the gate.
func TestAVerdictFallsWhenItsReviewerTurnsOutToHaveWorked(t *testing.T) {
	t.Parallel()
	g := newVerdictRig(t)
	g.built()
	g.agent("checker", g.orch)
	g.must("checker", fail...)
	g.clock.Add(10 * time.Minute)
	sha := g.change("fixed by the checker")
	g.agent("fixers-own", "checker")
	g.must("fixers-own", forGate(pass, "--gate", "meets")...) // nothing says yet that checker made the fix
	g.works("checker")
	g.next()
	g.refused(g.orch, []string{"next", "--summary", "x"}, "commit "+sha, "does not count", "fixers-own was started by checker, which worked on step 1", "--gate meets pass|fail")

	// The same for the reviewer itself: its record as a builder decides, whenever it was made.
	g.agent("second", g.orch)
	g.must("second", pass...)
	g.sql(`INSERT INTO workflow_run_step_agents (run_id, account_id, step, agent_id, step_kind) SELECT id, account_id, 0, 'second', 'step' FROM workflow_runs WHERE id = $1`)
	g.agents = slices.DeleteFunc(g.agents, func(a hostclient.Agent) bool { return a.ID == "second" })
	g.report()
	g.sql(`UPDATE workflow_run_agents SET agent = jsonb_set(agent, '{created_at}', '"2026-01-01T00:00:00Z"') WHERE run_id = $1 AND agent_id = 'second'`)
	g.refused(g.orch, []string{"next", "--summary", "x"}, "does not count", "second worked on step 1")
	g.agent("third", g.orch)
	g.must("third", pass...)
	g.next()
	g.at("fit")
}

func TestTwoReviewsAtOnce(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name          string
		first, second []string
		at            string
	}{
		{"both pass", pass, pass, "fit"},
		{"one fails", pass, fail, "meets"}, // back to build, and next from there
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			g := newVerdictRig(t)
			g.built()
			g.agent("one", g.orch)
			g.agent("two", g.orch)
			outs := make([]string, 2)
			var wg sync.WaitGroup
			for i, args := range [][]string{c.first, c.second} {
				wg.Go(func() { _, outs[i] = g.cliIn(g.work, []string{"one", "two"}[i], forGate(args, "--gate", "meets")...) })
			}
			wg.Wait()
			if c.at == "meets" {
				g.at("build")
			}
			g.next()
			g.at(c.at)
			if c.at == "meets" {
				g.refused(g.orch, []string{"next", "--summary", "x"}, "failed: the page is blank")
			}
			if t.Failed() {
				t.Logf("the reviews said:\n%s\n%s", outs[0], outs[1])
			}
		})
	}
}

func TestASecondFolderOfTheSameRepository(t *testing.T) {
	t.Parallel()
	g := newVerdictRig(t)
	sha := g.built()
	other := filepath.Join(g.dir, "other-folder")
	g.git(g.dir, "clone", "-q", filepath.Join(g.dir, "app.git"), other)
	writeIn(t, other, "app.txt", "something else\n")
	g.git(other, "commit", "-q", "-am", "not the run's work")

	// A verdict from a folder at another commit is on that commit.
	g.agent("lost", g.orch)
	if code, out := g.cliIn(other, "lost", pass...); code != 0 {
		t.Fatalf("review elsewhere: %s", out)
	}
	g.refused(g.orch, []string{"next", "--summary", "x"}, "the work changed since the last verdict", "the work is now commit "+sha)
	// Nor does the run move on what another folder holds.
	if code, out := g.cliIn(other, g.orch, "next", "--summary", "x"); code == 0 || !strings.Contains(out, "Run it again in "+g.work) {
		t.Fatalf("next in another folder: exit %d\n%s", code, out)
	}
	// At the run's own commit, a second folder is as good.
	g.git(other, "fetch", "-q", g.work, "HEAD")
	g.git(other, "checkout", "-q", "FETCH_HEAD")
	g.agent("checker", g.orch)
	if code, out := g.cliIn(other, "checker", pass...); code != 0 || !strings.Contains(out, "commit "+sha) {
		t.Fatalf("review in a second folder: exit %d\n%s", code, out)
	}
	g.next()
	g.at("fit")
}

func TestAReadOnlyRunsVerdictIsOnItsReport(t *testing.T) {
	t.Parallel()
	g := newVerdictRig(t)
	g.agent("builder", g.orch)
	report := func(text string) {
		g.clock.Add(time.Minute)
		writeIn(t, g.work, "scratch/report.md", text)
		if err := os.Chtimes(filepath.Join(g.work, "scratch/report.md"), g.clock.Now(), g.clock.Now()); err != nil {
			t.Fatal(err)
		}
	}
	report("Nothing is wrong.\n")
	g.next()
	g.agent("checker", g.orch)
	g.refused(g.orch, []string{"next", "--summary", "x"}, "no commits of the run's own", "add --report <file>")
	g.refused("checker", pass, "add --report <file>")
	g.refused("checker", forGate(pass, "--report", "scratch/none.md"), "none.md")
	withReport := []string{"next", "--summary", "x", "--report", "scratch/report.md"}
	g.refused(g.orch, withReport, "--gate meets pass|fail --summary '<what it checked and found>' --report scratch/report.md")
	g.must("checker", forGate(pass, "--report", "scratch/report.md")...)
	g.refused(g.orch, []string{"next", "--summary", "x"}, "intelligence workflow next --run "+g.id+" --report scratch/report.md")

	report("Nothing is wrong, but for one thing.\n")
	g.refused(g.orch, withReport, "the work changed since the last verdict")
	g.agent("second", g.orch)
	g.must("second", forGate(pass, "--report", "scratch/report.md")...)
	g.must(g.orch, withReport...)
	g.at("fit")
	if n := g.count(`SELECT count(*) FROM gate_attestations WHERE run_id = $1 AND work = 'report' AND report_name = 'scratch/report.md'`); n != 2 {
		t.Errorf("%d verdicts on the report, want 2", n)
	}

	// Once the run has commits of its own, they are the work, whatever report is named.
	sha := g.change("two")
	g.agent("third", g.orch)
	if out := g.must("third", forGate(pass, "--report", "scratch/report.md")...); !strings.Contains(out, "commit "+sha) {
		t.Errorf("a verdict on a run with commits says:\n%s", out)
	}
}

func TestAVerdictIsOnCommittedWork(t *testing.T) {
	t.Parallel()
	g := newVerdictRig(t)
	g.built()
	g.agent("checker", g.orch)
	writeIn(t, g.work, "app.txt", "not committed\n")
	writeIn(t, g.work, "new.txt", "nor this\n")
	g.refused("checker", pass, "2 uncommitted changes", "Commit what belongs to the work")
	g.git(g.work, "checkout", "-q", "app.txt")
	g.git(g.work, "clean", "-qf")
	g.must("checker", pass...)
	writeIn(t, g.work, "app.txt", "changed after the verdict\n")
	g.refused(g.orch, []string{"next", "--summary", "x"}, "1 uncommitted change ")
	g.git(g.work, "checkout", "-q", "app.txt")

	// A repository that has never been pushed has its commits all the same.
	g.git(g.work, "remote", "remove", "origin")
	g.next()
	g.at("fit")
}

func TestRunsFromBeforeTheRuleGoOnAsTheyWere(t *testing.T) {
	t.Parallel()
	g := newVerdictRig(t)
	g.sql(`UPDATE workflow_runs SET gate_reviews = false WHERE id = $1`) // as the migration leaves a run under way
	g.agent("builder", g.orch)
	g.change("two")
	if out := g.next(); strings.Contains(out, "Gate verdict:") {
		t.Errorf("the gate asks for a verdict:\n%s", out)
	}
	if out := g.must("builder", fail...); !strings.Contains(out, "Nothing recorded") {
		t.Errorf("review says:\n%s", out)
	}
	g.next()
	g.at("fit")
	if n := g.count(`SELECT (SELECT count(*) FROM gate_attestations WHERE run_id = $1) + (SELECT count(*) FROM gate_passes WHERE run_id = $1)`); n != 0 {
		t.Errorf("%d records on a run from before the rule", n)
	}
}

// A commit made while next reads the work: the run may not leave the gate on one commit's verdict with
// another recorded for its release.
//
// Not parallel: it puts its own git in PATH.
func TestACommitWhileNextReadsTheWork(t *testing.T) {
	g := newVerdictRig(t)
	g.built()
	g.agent("checker", g.orch)
	g.must("checker", pass...)
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	// The commit comes once, right after the work's own commits are counted.
	script := `#!/bin/sh
case "$*" in
"--no-optional-locks -C $TEST_CHECKOUT rev-list --count refs/remotes/origin/main..HEAD")
	"$REAL_GIT" "$@" || exit
	[ -e "$0.done" ] && exit
	: > "$0.done"
	exec "$REAL_GIT" -C "$TEST_CHECKOUT" -c user.name=a -c user.email=a@example.com commit -q --allow-empty -m three ;;
esac
exec "$REAL_GIT" "$@"
`
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REAL_GIT", git)
	// Match the path Git gives the CLI even when the temporary directory is a symlink.
	t.Setenv("TEST_CHECKOUT", g.git(g.work, "rev-parse", "--show-toplevel"))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	g.refused(g.orch, []string{"next", "--summary", "done"}, "a commit was made meanwhile")
	if _, err := os.Stat(filepath.Join(bin, "git.done")); err != nil {
		t.Fatalf("no commit was made while next read the work: %v", err)
	}
	g.refused(g.orch, []string{"next", "--summary", "done"}, "the work changed since the last verdict")
}

// Whatever a client sends, the commit a gate records for a release is the one it was checked on.
func TestAGateAndItsReleaseTakeOneCommit(t *testing.T) {
	t.Parallel()
	g := newVerdictRig(t)
	g.built()
	g.agent("checker", g.orch)
	g.must("checker", pass...)
	head, other, ahead := g.git(g.work, "rev-parse", "HEAD"), strings.Repeat("c", 40), 1
	send := func(kind string, w workflow.GateWork, sha string) (int, string) {
		t.Helper()
		w.Dir = g.work
		body, err := json.Marshal(workflow.Move{Move: kind, Summary: "x", Why: "x", Work: &w, Change: &workflow.SignoffChange{Head: sha}, Finish: &workflow.FinishReport{NoCode: true}})
		if err != nil {
			t.Fatal(err)
		}
		rec := call(t, anon(g.h), http.MethodPost, "/api/workflow-runs/"+g.id+"/moves", string(body), map[string]string{"Authorization": "Bearer " + keyOf(t, g.h, "host-1")})
		return rec.Code, rec.Body.String()
	}
	for _, kind := range []string{"next", "skip", "done"} {
		if code, out := send(kind, workflow.GateWork{Head: head, Ahead: &ahead}, other); code != http.StatusConflict || !strings.Contains(out, "two different commits") {
			t.Errorf("%s with another commit for the release = %d %s", kind, code, out)
		}
		g.at("meets")
	}
	if code, out := send("next", workflow.GateWork{Head: head, Ahead: &ahead}, head); code != http.StatusOK {
		t.Fatalf("next with one commit = %d %s", code, out)
	}
	g.at("fit")
	if n := g.count(`SELECT count(*) FROM gate_passes p JOIN gate_attestations a ON a.id = p.attestation_id
		JOIN workflow_run_gate_heads h ON h.run_id = p.run_id AND h.step = p.step AND h.sha = a.sha WHERE p.run_id = $1`); n != 1 {
		t.Errorf("%d gate passes have their verdict's commit for the release, want 1", n)
	}
}

func TestAnOlderHostsRunIsNotStuck(t *testing.T) {
	t.Parallel()
	g := newVerdictRig(t)
	g.built()
	key := keyOf(t, g.h, "host-1")
	if code, out := move(t, g.h, key, g.id, map[string]string{"move": "review", "verdict": "pass"}); code != http.StatusConflict || !strings.Contains(out, "updates itself") {
		t.Errorf("an old client's review = %d %s", code, out)
	}
	if code, out := move(t, g.h, key, g.id, map[string]string{"move": "next", "summary": "x"}); code != http.StatusOK {
		t.Fatalf("an old client's next = %d %s", code, out)
	}
	g.at("fit")
	if page := get(t, g.h, "/workflow-runs/"+g.id, nil).Body.String(); !strings.Contains(page, "The run left this gate with no verdict: the host&#39;s client was too old") {
		t.Error("the run page does not say the gate was not checked")
	}
	g.refused(g.orch, []string{"next", "--summary", "x"}, "no verdict is recorded for gate fit") // it has updated since
}

func TestARunThatMovedMachineKeepsItsVerdictsAndCanGetNewOnes(t *testing.T) {
	t.Parallel()
	g := newVerdictRig(t)
	g.built()
	g.agent("checker", g.orch)
	g.must("checker", pass...)
	key := keyOf(t, g.h, "host-1")

	// It goes on at the same step on another machine, with a new orchestrator, as an evacuated run does.
	g.b, g.host, g.agents, g.orch = openStream(t, g.h, "host-2"), "host-2", nil, "orch-2"
	g.useKey("host-2")
	g.report()
	g.sql(`UPDATE workflow_runs SET host = 'host-2', orchestrator_id = 'orch-2', workspace_id = 'ws-run' WHERE id = $1`)
	g.sql(`INSERT INTO workflow_run_events (run_id, account_id, at, kind, text) SELECT id, account_id, '` + g.clock.Now().Format(time.RFC3339) + `', 'workspace', 'x' FROM workflow_runs WHERE id = $1`)
	g.agent("orch-2", "")
	g.next()
	g.at("fit")
	if code, _ := move(t, g.h, key, g.id, map[string]string{"move": "next", "summary": "x"}); code != http.StatusNotFound {
		t.Errorf("the machine it left still moves it: %d", code)
	}
	g.agent("checker-2", g.orch)
	g.refused(g.orch, pass, "The orchestrator runs the work")
	g.must("checker-2", pass...)
	g.next()
	g.at("land")
}

func TestARetriedReviewIsOneVerdict(t *testing.T) {
	t.Parallel()
	g := newVerdictRig(t)
	g.built()
	g.agent("checker", g.orch)
	g.must("checker", pass...)
	if out := g.must("checker", pass...); !strings.Contains(out, "recorded already") {
		t.Errorf("a retried review says:\n%s", out)
	}
	g.next()
	g.agent("second", g.orch)
	g.must("second", fail...)
	if out := g.must("second", forGate(fail, "--gate", "fit")...); !strings.Contains(out, "recorded already") {
		t.Errorf("a retried failed review says:\n%s", out)
	}
	if n := g.count(`SELECT count(*) FROM gate_attestations WHERE run_id = $1`); n != 2 {
		t.Errorf("%d verdicts, want 2", n)
	}
	if n := g.count(`SELECT count(*) FROM workflow_run_events WHERE run_id = $1 AND kind = 'back'`); n != 1 {
		t.Errorf("%d back events, want 1", n)
	}
}

func TestTheOwnerTurnsGateVerdictsOffAndOn(t *testing.T) {
	t.Parallel()
	g := newVerdictRig(t)
	g.built()
	key := map[string]string{"Authorization": "Bearer " + keyOf(t, g.h, "host-1"), "Sec-Fetch-Site": "same-origin"}
	if rec := call(t, g.h, http.MethodPut, "/api/gate-reviews", `{"enforced":false}`, key); rec.Code != http.StatusForbidden {
		t.Errorf("a host's key turned it off: %d", rec.Code)
	}
	if rec := call(t, g.h, http.MethodPut, "/api/gate-reviews", `{}`, sameOriginFetch); rec.Code != http.StatusBadRequest {
		t.Errorf("an empty setting = %d", rec.Code)
	}
	if page := get(t, g.h, "/settings", nil).Body.String(); !strings.Contains(page, `data-gate-reviews="off"`) {
		t.Error("/settings does not offer to turn it off")
	}
	g.refused(g.orch, []string{"next", "--summary", "x"}, "no verdict is recorded")
	g.setting(false)
	if page := get(t, g.h, "/settings", nil).Body.String(); !strings.Contains(page, `data-gate-reviews="on"`) {
		t.Error("/settings does not offer to turn it on")
	}
	g.next() // from the next move on, also for a run under way
	g.at("fit")
	if n := g.count(`SELECT count(*) FROM gate_passes WHERE run_id = $1 AND unchecked LIKE 'the setting%'`); n != 1 {
		t.Errorf("%d unchecked passes, want 1", n)
	}
	g.setting(true)
	g.refused(g.orch, []string{"next", "--summary", "x"}, "no verdict is recorded for gate fit")
	if n := countRows(t, g.d, `SELECT count(*) FROM audit_events WHERE action = 'gate_reviews.update' AND actor_kind = 'browser'`); n != 2 {
		t.Errorf("%d audit records, want 2", n)
	}

	// A run created while it is off is never held to it.
	g.setting(false)
	id := startRun(t, g.h, g.wf, "Another change")
	g.setting(true)
	if n := countRows(t, g.d, `SELECT count(*) FROM workflow_runs WHERE id = $1 AND NOT gate_reviews`, id); n != 1 {
		t.Error("a run created while the setting was off is held to it")
	}
}

func TestARunPageShowsWhoGaveEachVerdictOnWhichWork(t *testing.T) {
	t.Parallel()
	g := newVerdictRig(t)
	first := g.built()
	g.agent("checker", g.orch)
	g.must("checker", fail...)
	second := g.change("three")
	g.next()
	g.agent("fresh", g.orch)
	g.must("fresh", pass...)
	g.next()
	page := get(t, g.h, "/workflow-runs/"+g.id, nil).Body.String()
	_, card, ok := strings.Cut(page, `id="gate-verdicts"`)
	card, _, _ = strings.Cut(card, "</section>")
	if !ok {
		t.Fatal("the run page has no Gate verdicts")
	}
	for _, want := range []string{"Meets the request", `<a href="/hosts/host-1/agents/checker">Agent checker</a>`, `<a href="/hosts/host-1/agents/fresh">Agent fresh</a>`,
		first, second, ">fail<", ">pass<", "the page is blank", "The run left the gate on it"} {
		if !strings.Contains(card, want) {
			t.Errorf("Gate verdicts miss %q:\n%s", want, card)
		}
	}
	if strings.Index(card, "Agent checker") > strings.Index(card, "Agent fresh") {
		t.Error("the verdicts are not in the order they were given")
	}

	// The same, with read-only SQL.
	body, _ := json.Marshal(map[string]string{"query": `SELECT a.agent_id, a.result, p.id IS NOT NULL FROM gate_attestations a LEFT JOIN gate_passes p ON p.attestation_id = a.id ORDER BY a.id`})
	if rec := call(t, g.h, http.MethodPost, "/api/sql", string(body), sameOriginFetch); !strings.Contains(rec.Body.String(), `[["checker","fail",false],["fresh","pass",true]]`) {
		t.Errorf("/api/sql = %d %s", rec.Code, rec.Body)
	}
}
