package v2web

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// pushInstructions are V1's landing words: a V2 run's container cannot push, and the server refuses
// a V2 run's `landed`, so a V2 orchestrator told any of them could only fail or ask Zach.
var pushInstructions = []string{"git push origin HEAD:main", "push the rebased commits straight to main", "intelligence workflow landed"}

// A Factory Task run as a V2 workflow (the starting workflow's steps, as saved Factory Task copies
// them) does real repository work end to end on a throwaway repository, with nobody asked: its
// orchestrator starts in the run's container; a builder it started commits on the run's branch;
// each gate leaves only with the runner's checks passing at the commit and a review recorded by a
// fresh reviewer, never a builder; the sign-off policy reads the change and approves it; and the
// land service rebases, checks again and pushes it to main. Nothing the orchestrator is told along
// the way says to push or report a push itself.
func TestV2FactoryTaskEndToEnd(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	ctx := t.Context()

	// The repository's main declares a required check and a public check.
	seed := filepath.Join(t.TempDir(), "seed")
	e2eGit(t, filepath.Dir(seed), "clone", "-q", g.repo, seed)
	if err := os.MkdirAll(filepath.Join(seed, ".intelligence"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seed, runner.GatesFile), []byte("checks:\n"+
		"  - {name: readme, run: test -f README.md}\n"+
		"  - {name: guide, run: 'test ! -e docs/guide.md || grep -q Guide docs/guide.md'}\n"+
		"  - {name: public, run: '! git log --format=%B \"$INTELLIGENCE_LAND_RANGE\" | grep -q PRIVATE', public: true}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	e2eGit(t, seed, "add", ".")
	e2eGit(t, seed, "commit", "-q", "-m", "gates")
	e2eGit(t, seed, "push", "-q", "origin", "HEAD:main")
	before := g.remoteGit("rev-parse", "main")

	d := v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo})
	d.Steps = append([]workflow.Step(nil), workflow.Starting.Steps...)
	stepOf := func(id string) int { return d.Index(id) }
	run := g.start(g.workflow("Factory Task", d), "Add a contributor guide")
	g.pass()
	if kinds := g.deliver(); strings.Join(kinds, ",") != "run_container_create,create_workspace" {
		t.Fatalf("starting, host-a ran %v", kinds)
	}
	var orch string
	if err := g.d.Owner.QueryRow(ctx, `SELECT orchestrator_id FROM workflow_runs WHERE id = $1`, run).Scan(&orch); err != nil || orch == "" {
		t.Fatalf("orchestrator %q (%v)", orch, err)
	}
	// Everything the orchestrator is told: its first prompt, every move's answer and every message.
	var told []string
	var prompt string
	if err := g.d.Owner.QueryRow(ctx, `SELECT args->'agent'->>'prompt' FROM commands WHERE kind = 'create_workspace' AND args->>'runContainer' = $1`,
		run).Scan(&prompt); err != nil {
		t.Fatal(err)
	}
	told = append(told, prompt)
	for _, want := range []string{"Landing in this V2 run", "never git push", workflow.V2ReviewerContract} {
		if !strings.Contains(prompt, want) {
			t.Errorf("the orchestrator's prompt lacks %q", want)
		}
	}
	move := func(agent, body string) string {
		t.Helper()
		code, msg := g.sockMove(run, agent, body)
		if code != http.StatusOK {
			t.Fatalf("%s %s: %d %s", agent, body, code, msg)
		}
		told = append(told, msg)
		return msg
	}
	at := func(want int) {
		t.Helper()
		if status, _, step := g.run(run); status != workflow.Running || step != want {
			t.Fatalf("run is %s at step %d, want running at step %d (%s)", status, step, want, d.Steps[want].ID)
		}
	}

	// Do the work: a builder the orchestrator started in the container commits on the run's branch.
	work := filepath.Join(g.state, strings.ReplaceAll(run, "-", "")[:12], "work", "app")
	e2eGit(t, work, "pull", "-q", "--rebase", "origin", "main") // main gained its checks after the run started
	g.daemon.SetAgents(runAgent(orch, ""), runAgent("builder-1", orch))
	g.commit(work, "docs/guide.md", "# Guide\n\nRun the tests before you land.\n")
	head := strings.TrimSpace(e2eGit(t, work, "rev-parse", "HEAD"))
	// Ending the run here, with the commit undelivered, is refused: it says to go on and land.
	if code, msg := g.sockMove(run, orch, `{"move":"done","summary":"wrote the guide"}`); code != http.StatusConflict ||
		!strings.Contains(msg, "not delivered") || !strings.Contains(msg, "intelligence workflow land --run "+run) {
		t.Fatalf("done at the build step with an undelivered commit: %d %s", code, msg)
	}
	at(stepOf("build"))
	if msg := move(orch, `{"move":"next","summary":"wrote the guide"}`); !strings.Contains(msg, "intelligence workflow review --run "+run+" pass|fail") {
		t.Fatalf("entering the first gate, the orchestrator was not told how its reviewer records the review:\n%s", msg)
	}
	g.deliver() // the build's checkpoint and the gate's checks

	// The three gates before the sign-off: each needs its own review by a fresh reviewer.
	for _, gate := range []string{"meets", "fit", "main"} {
		at(stepOf(gate))
		if code, msg := g.sockMove(run, orch, `{"move":"next","summary":"reviewed"}`); code != http.StatusConflict || !strings.Contains(msg, "review") {
			t.Fatalf("%s: next with no review: %d %s", gate, code, msg)
		}
		reviewer := "reviewer-" + gate
		g.daemon.SetAgents(runAgent(orch, ""), runAgent("builder-1", orch), runAgent(reviewer, orch))
		if code, msg := g.sockMove(run, "builder-1", `{"move":"review","verdict":"pass","summary":"mine is fine"}`); code != http.StatusForbidden {
			t.Fatalf("%s: the builder reviewed its own work: %d %s", gate, code, msg)
		}
		move(reviewer, `{"move":"review","verdict":"pass","summary":"Checked `+gate+`."}`)
		move(orch, `{"move":"next","summary":"`+gate+` passed"}`)
		g.deliver()
	}

	// The sign-off: the risk policy reads the change (one docs file) and approves it by itself,
	// moving the run on to the public repository check.
	var decision string
	if err := g.d.Owner.QueryRow(ctx, `SELECT decision FROM signoff_reviews WHERE run_id = $1 ORDER BY id DESC LIMIT 1`, run).Scan(&decision); err != nil || decision != "auto" {
		t.Fatalf("the sign-off review is %q (%v), want approved automatically", decision, err)
	}
	at(stepOf("public"))
	g.daemon.SetAgents(runAgent(orch, ""), runAgent("builder-1", orch), runAgent("reviewer-public", orch))
	move("reviewer-public", `{"move":"review","verdict":"pass","summary":"No outgoing commit adds anything private."}`)
	msg := move(orch, `{"move":"next","summary":"public check passed"}`)
	at(stepOf(workflow.LandStepID))
	for _, want := range []string{"V2 land", "intelligence workflow land --run " + run} {
		if !strings.Contains(msg, want) {
			t.Fatalf("entering the land step, the orchestrator was not told %q:\n%s", want, msg)
		}
	}
	g.deliver()
	// Leaving the land step before the land service landed it is refused, whichever way.
	for _, body := range []string{`{"move":"next","summary":"landed"}`, `{"move":"done","summary":"landed"}`, `{"move":"skip","why":"landed"}`} {
		if code, msg := g.sockMove(run, orch, body); code != http.StatusConflict || !strings.Contains(msg, "intelligence workflow land --run "+run) {
			t.Fatalf("%s before the land: %d %s", body, code, msg)
		}
		at(stepOf(workflow.LandStepID))
	}

	// Land: the land service lands it on main, and the run finishes.
	move(orch, `{"move":"land"}`)
	g.deliverUntil("the run landed", func() bool { return g.landStatuses()["landed"] == 1 })
	if got := g.remoteGit("show", "main:docs/guide.md"); !strings.Contains(got, "# Guide") {
		t.Fatalf("main lacks the guide: %q", got)
	}
	if n := g.remoteGit("rev-list", "--count", before+"..main"); n != "1" {
		t.Fatalf("main gained %s commits, want 1", n)
	}
	if subject := g.remoteGit("log", "-1", "--format=%s", "main"); subject != "change docs/guide.md" {
		t.Fatalf("main's newest commit is %q", subject)
	}
	var attested string
	if err := g.d.Owner.QueryRow(ctx, `SELECT attested FROM repo_land_requests WHERE run_id = $1`, run).Scan(&attested); err != nil || attested != head {
		t.Fatalf("the land's attested commit is %q (%v), want the reviewed %s", attested, err, head)
	}
	g.seenLive(run)
	move(orch, `{"move":"next","summary":"landed"}`)
	if status, _, _ := g.run(run); status != workflow.Succeeded {
		t.Fatalf("after its land step the run is %s", status)
	}
	if kinds := strings.Join(g.deliver(), ","); !strings.Contains(kinds, hostclient.RunContainerRemoveKind) {
		t.Fatalf("the finished run's container was not removed: host-a ran %s", kinds)
	}

	// Nobody was asked, and nothing told the orchestrator to push.
	var asks int
	_ = g.d.Owner.QueryRow(ctx, `SELECT count(*) FROM workflow_run_events WHERE run_id = $1 AND kind IN ('ask', 'signoff_required')`, run).Scan(&asks)
	if asks != 0 {
		t.Fatalf("%d asks", asks)
	}
	rows, err := g.d.Owner.Query(ctx, `SELECT args->>'text' FROM commands WHERE kind = 'send_message' AND args->>'runContainer' = $1`, run)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var text string
		_ = rows.Scan(&text)
		told = append(told, text)
	}
	rows.Close()
	for i, text := range told {
		for _, bad := range pushInstructions {
			if strings.Contains(text, bad) {
				t.Errorf("message %d told the V2 orchestrator %q", i, bad)
			}
		}
	}
}
