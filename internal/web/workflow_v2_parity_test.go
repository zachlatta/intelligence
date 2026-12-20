package web

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// What V2 runs start with, as V1 runs do (README, V2 workflow runs): runs and run proposals that
// wait on other runs, projects chosen by a map, and an orchestrator provider, model and thinking
// chosen for one run (a schedule's, a retry's), each run on the rig's in-process container host.

// startV2 starts a run of wf with the extra request fields and returns its id, or fails the test
// with the answer when it is not 201.
func (g *v2Rig) startV2(wf, input string, extra map[string]any) string {
	g.t.Helper()
	code, id, body := g.tryStartV2(wf, input, extra)
	if code != http.StatusCreated {
		g.t.Fatalf("start run: %d %s", code, body)
	}
	return id
}

func (g *v2Rig) tryStartV2(wf, input string, extra map[string]any) (int, string, string) {
	g.t.Helper()
	req := map[string]any{"workflowId": wf, "input": input}
	for k, v := range extra {
		req[k] = v
	}
	b, _ := json.Marshal(req)
	rec := call(g.t, g.h, http.MethodPost, "/api/workflow-runs", string(b), sameOriginFetch)
	var out struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out.ID, rec.Body.String()
}

// orchestrator is the agent id the run's container's daemon gave its newest orchestrator: the one
// sockMove must name for the socket to accept a move.
func (g *v2Rig) orchestrator(run string) string {
	g.t.Helper()
	var orch string
	if err := g.d.Owner.QueryRow(g.t.Context(), `SELECT orchestrator_id FROM workflow_runs WHERE id = $1`, run).Scan(&orch); err != nil {
		g.t.Fatal(err)
	}
	return orch
}

// launch places run and runs its container and orchestrator on host-a.
func (g *v2Rig) launch(run string) {
	g.t.Helper()
	g.pass()
	g.deliver()
	if status, host, _ := g.run(run); status != workflow.Running || host != "host-a" {
		g.t.Fatalf("launched run %s is %s on %q", run, status, host)
	}
}

// end moves run's orchestrator through its steps to done, or fails it with why.
func (g *v2Rig) end(run, why string) {
	g.t.Helper()
	orch := g.orchestrator(run)
	moves := []string{`{"move":"next","summary":"built"}`, `{"move":"done","summary":"checked"}`}
	if why != "" {
		moves = []string{`{"move":"fail","why":"` + why + `"}`}
	}
	for _, m := range moves {
		if code, msg := g.sockMove(run, orch, m); code != http.StatusOK {
			g.t.Fatalf("%s: %d %s", m, code, msg)
		}
		g.deliver()
	}
}

func (g *v2Rig) reconcileDeps() {
	g.t.Helper()
	if err := g.h.srv.wf.ReconcileDependencies(g.t.Context()); err != nil {
		g.t.Fatal(err)
	}
}

// containerCreates counts the containers ever asked for run, finder generations included: a run
// started twice would have more than its generations.
func (g *v2Rig) containerCreates(run string) int {
	g.t.Helper()
	return countRows(g.t, g.d, `SELECT count(*) FROM commands WHERE kind = 'run_container_create' AND args->>'runId' = $1`, run)
}

// mintAs is host-a minting a run credential for run's container: its status code.
func (g *v2Rig) mintAs(run string) int {
	g.t.Helper()
	body := `{"container_id":"c-early","generation":0,"image_digest":"` + testImageDigest + `"}`
	rec := call(g.t, anon(g.h), http.MethodPost, "/api/v2/runs/"+run+"/credentials", body, map[string]string{"Authorization": "Bearer " + g.key})
	return rec.Code
}

// waitsUnplaced checks run waits on its dependencies with no host, no container and no credential,
// even when its host asks for one and the pool scheduler passes.
func (g *v2Rig) waitsUnplaced(run, status string) {
	g.t.Helper()
	g.pass()
	if got, host, _ := g.run(run); got != status || host != "" {
		g.t.Fatalf("run %s is %s on %q, want %s with no host", run, got, host, status)
	}
	if code := g.mintAs(run); code == http.StatusCreated {
		g.t.Fatal("a run waiting on its dependencies got a run credential")
	}
	if n := countRows(g.t, g.d, `SELECT count(*) FROM run_credentials WHERE run_id = $1`, run); n != 0 {
		g.t.Fatalf("%d run credentials for a run that has not started", n)
	}
	if n := g.containerCreates(run); n != 0 {
		g.t.Fatalf("%d containers for a run that has not started", n)
	}
}

// A V2 run started with dependsOn waits, holding no host, container or credential, until its
// upstream succeeds; then it waits in its pool with its workflow's host as its affinity, starts
// once, and its orchestrator is told what the upstream did.
func TestV2RunWaitsOnItsDependencies(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	ctx := t.Context()
	wf := g.workflow("Chain", v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo}))
	up := g.start(wf, "Upstream work")
	g.launch(up)

	down := g.startV2(wf, "Downstream work", map[string]any{"dependsOn": []string{up}})
	g.waitsUnplaced(down, workflow.WaitingDependency)
	var depState string
	if err := g.d.Owner.QueryRow(ctx, `SELECT state FROM workflow_run_dependency_status WHERE run_id = $1`, down).Scan(&depState); err != nil || depState != "waiting" {
		t.Fatalf("dependency state %q (%v)", depState, err)
	}
	g.reconcileDeps() // the upstream is still running: nothing moves
	g.waitsUnplaced(down, workflow.WaitingDependency)

	g.end(up, "")
	if status, _, _ := g.run(up); status != workflow.Succeeded {
		t.Fatalf("upstream is %s", status)
	}
	g.reconcileDeps()
	if status, host, _ := g.run(down); status != workflow.Queued || host != "" {
		t.Fatalf("released run is %s on %q, want queued in its pool", status, host)
	}
	var affinity string
	if err := g.d.Owner.QueryRow(ctx, `SELECT affinity FROM run_placements WHERE run_id = $1`, down).Scan(&affinity); err != nil || affinity != "host-a" {
		t.Fatalf("affinity %q (%v)", affinity, err)
	}
	g.reconcileDeps() // a second pass starts nothing twice
	g.launch(down)
	g.reconcileDeps()
	g.pass()
	if n := g.containerCreates(down); n != 1 {
		t.Fatalf("%d containers for the released run", n)
	}
	if n := countRows(t, g.d, `SELECT count(*) FROM workflow_run_events WHERE run_id = $1 AND kind = 'dependencies_satisfied'`, down); n != 1 {
		t.Fatalf("%d dependencies_satisfied events", n)
	}
	if p := g.orchestratorPrompt(down); !strings.Contains(p, up) {
		t.Fatalf("the orchestrator is not told about its upstream run %s:\n%s", up, p)
	}
	if repo, _ := g.v2RunRepo(down); repo != g.repo {
		t.Fatalf("released run's repo %q", repo)
	}
}

// A failed upstream blocks an on_success dependent V2 run, which never starts until Zach starts
// it anyway; an on_any_finish one goes on. Conditions mix per edge: a run waits on each edge's own.
func TestV2DependencyFailuresAndMixedConditions(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	wf := g.workflow("Chain", v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo}))
	bad, good := g.start(wf, "Upstream that fails"), g.start(wf, "Upstream that succeeds")
	g.launch(bad)
	g.launch(good)

	onSuccess := g.startV2(wf, "Needs the failing one", map[string]any{"dependsOn": []string{bad}})
	anyFinish := g.startV2(wf, "Needs it to finish", map[string]any{"dependsOn": []string{bad}, "dependencyCondition": "on_any_finish"})
	// Mixed: on_success on the good one, on_any_finish on the failing one; and the other way round.
	mixedOK := g.startV2(wf, "Mixed, satisfied", map[string]any{"dependsOn": []string{good}})
	mixedBlocked := g.startV2(wf, "Mixed, blocked", map[string]any{"dependsOn": []string{bad}})
	for run, dep := range map[string]string{mixedOK: bad, mixedBlocked: good} {
		b, _ := json.Marshal(map[string]any{"dependsOn": []string{dep}, "dependencyCondition": "on_any_finish"})
		if rec := call(t, g.h, http.MethodPost, "/api/workflow-runs/"+run+"/dependencies", string(b), sameOriginFetch); rec.Code != http.StatusNoContent {
			t.Fatalf("add dependency: %d %s", rec.Code, rec.Body)
		}
	}

	g.end(bad, "it broke")
	g.reconcileDeps()
	g.waitsUnplaced(onSuccess, workflow.DependencyBlocked)
	g.waitsUnplaced(mixedBlocked, workflow.DependencyBlocked)
	g.waitsUnplaced(mixedOK, workflow.WaitingDependency)                                                        // still waits on the good one
	if status, _, _ := g.run(anyFinish); status != workflow.Queued && status != workflow.StartingOrchestrator { // the passes above may have placed it
		t.Fatalf("on_any_finish after a failure is %s", status)
	}
	g.launch(anyFinish)

	g.end(good, "")
	g.reconcileDeps()
	if status, _, _ := g.run(mixedOK); status != workflow.Queued {
		t.Fatalf("mixed run with every edge satisfied is %s", status)
	}
	g.waitsUnplaced(mixedBlocked, workflow.DependencyBlocked)

	// Start anyway: Zach overrides the block, and the run starts once.
	if rec := call(t, g.h, http.MethodPost, "/api/workflow-runs/"+onSuccess+"/start-anyway", `{}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("start anyway: %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, g.h, http.MethodPost, "/api/workflow-runs/"+onSuccess+"/start-anyway", `{}`, sameOriginFetch); rec.Code != http.StatusConflict {
		t.Fatalf("a second start anyway: %d %s", rec.Code, rec.Body)
	}
	g.launch(onSuccess)
	// A blocked run Zach cancels ends with nothing to remove: it never had a container.
	if rec := call(t, g.h, http.MethodPost, "/api/workflow-runs/"+mixedBlocked+"/cancel", `{}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("cancel a blocked run: %d %s", rec.Code, rec.Body)
	}
	if status, _, _ := g.run(mixedBlocked); status != workflow.Canceled {
		t.Fatalf("canceled blocked run is %s", status)
	}
	g.reconcileDeps()
	g.pass()
	for _, run := range []string{onSuccess, anyFinish} {
		if n := g.containerCreates(run); n != 1 {
			t.Fatalf("run %s has %d containers", run, n)
		}
	}
}

// A run proposal of a V2 workflow may wait on other runs: approved, it starts a run that waits.
// Neither its queued run nor a waiting one can be moved to a host by hand: a V2 run's host is
// its placement, which is what a host's credential is checked against.
func TestV2DependentRunProposal(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	ctx := t.Context()
	wf := g.workflow("Chain", v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo}))
	up := g.start(wf, "Upstream work")
	b, _ := json.Marshal(map[string]any{"operation": "run", "workflowId": wf, "input": "After it", "summary": "After it", "dependsOn": []string{up}})
	rec := call(t, anon(g.h), http.MethodPost, "/api/workflow-proposals", string(b), map[string]string{"Authorization": "Bearer " + g.key})
	var prop struct{ ID string }
	if _ = json.Unmarshal(rec.Body.Bytes(), &prop); rec.Code != http.StatusCreated || prop.ID == "" {
		t.Fatalf("a dependent V2 run proposal: %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, g.h, http.MethodPost, "/api/workflow-proposals/"+prop.ID+"/approve", `{}`, sameOriginFetch); rec.Code/100 != 2 {
		t.Fatalf("approve: %d %s", rec.Code, rec.Body)
	}
	var run string
	if err := g.d.Owner.QueryRow(ctx, `SELECT started_run_id::text FROM workflow_proposals WHERE id = $1`, prop.ID).Scan(&run); err != nil {
		t.Fatal(err)
	}
	g.waitsUnplaced(run, workflow.WaitingDependency)
	for _, id := range []string{run, up} {
		if rec := call(t, g.h, http.MethodPost, "/api/workflow-runs/"+id+"/host", `{"host":"host-a"}`, sameOriginFetch); rec.Code/100 == 2 {
			t.Fatalf("moving V2 run %s to a host by hand: %d %s", id, rec.Code, rec.Body)
		}
	}
	g.waitsUnplaced(run, workflow.WaitingDependency)
	g.launch(up)
	g.end(up, "")
	g.reconcileDeps()
	g.launch(run)
}

// mapDefinition is a V2 workflow whose project is chosen by a map of routes to repository URLs.
func mapDefinition(routes ...workflow.ProjectRoute) workflow.Definition {
	return v2Definition(workflow.Project{Mode: workflow.ProjectMap, Routes: routes})
}

// A V2 workflow may choose its project by a map, whose routes name repositories by URL. A
// repository has one identity however a route spells it, so keys on two spellings of it are one
// repository; keys on two repositories, an unknown key, an explicit repo and a host directory
// route are refused, as in V1. The chosen repository is what the container clones.
func TestV2MappedProject(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	ctx := t.Context()
	wf := g.workflow("Mapped", mapDefinition(
		workflow.ProjectRoute{Keys: []string{"app"}, Directory: g.repo, Slug: "app"},
		workflow.ProjectRoute{Keys: []string{"web"}, Directory: "https://github.com/Example-Org/Example-Web.git"},
		workflow.ProjectRoute{Keys: []string{"web-alt"}, Directory: "git" + "@github.com:example-org/example-web"},
	))
	run := g.startV2(wf, "---\nkeys: [app]\n---\nFix the app.", nil)
	if repo, _ := g.v2RunRepo(run); repo != g.repo {
		t.Fatalf("mapped run's repo %q", repo)
	}
	g.launch(run)
	if a := g.createArgs(run); a.Repo != g.repo {
		t.Fatalf("its container clones %q", a.Repo)
	}
	var raw json.RawMessage
	if err := g.d.Owner.QueryRow(ctx, `SELECT args FROM commands WHERE kind = 'create_workspace' AND args->>'runContainer' = $1`, run).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var ws hostclient.CreateWorkspaceArgs
	_ = json.Unmarshal(raw, &ws)
	if ws.Cwd != "/work/app" {
		t.Fatalf("the orchestrator works in %q", ws.Cwd)
	}

	web := g.startV2(wf, "---\nkeys: [web, web-alt]\n---\nFix the site.", nil)
	if repo, repoURL := g.v2RunRepo(web); repo != "https://github.com/Example-Org/Example-Web" || repoURL != "github.com/example-org/example-web" {
		t.Fatalf("two spellings of one repository: repo %q repo_url %q", repo, repoURL)
	}
	for _, tc := range []struct {
		input string
		extra map[string]any
		want  string
	}{
		{"---\nkeys: [app, web]\n---\nBoth.", nil, "multiple repositories"},
		{"---\nkeys: [nope]\n---\nUnknown.", nil, "no project route"},
		{"No frontmatter.", nil, "frontmatter"},
		{"---\nkeys: [app]\n---\nWith a repo.", map[string]any{"repo": g.repo}, "explicit repo"},
	} {
		if code, _, body := g.tryStartV2(wf, tc.input, tc.extra); code != http.StatusBadRequest || !strings.Contains(body, tc.want) {
			t.Fatalf("%q: %d %s, want 400 saying %q", tc.input, code, body, tc.want)
		}
	}

	// A mapped run that waits on another resolves its route when made, and starts on it.
	down := g.startV2(wf, "---\nkeys: [app]\n---\nAfter it.", map[string]any{"dependsOn": []string{run}})
	g.waitsUnplaced(down, workflow.WaitingDependency)
	g.end(run, "")
	g.reconcileDeps()
	g.launch(down)
	if a := g.createArgs(down); a.Repo != g.repo {
		t.Fatalf("the dependent mapped run clones %q", a.Repo)
	}

	// Routes that are host directories, or a Git outline on a host, are V1's.
	for _, d := range []workflow.Definition{
		mapDefinition(workflow.ProjectRoute{Keys: []string{"app"}, Directory: "/srv/app"}),
		func() workflow.Definition {
			d := mapDefinition(workflow.ProjectRoute{Keys: []string{"app"}, Directory: g.repo})
			d.Project.TreeSource = &workflow.ProjectTreeSource{Directory: "/srv/outline", Path: "outline.md"}
			return d
		}(),
	} {
		d.Runtime = workflow.RuntimeV2
		if rec := call(t, g.h, http.MethodPost, "/api/workflows", wfBody(t, "Bad map", d), sameOriginFetch); rec.Code != http.StatusBadRequest {
			t.Fatalf("a V2 map of %+v: %d %s", d.Project, rec.Code, rec.Body)
		}
	}
	// Two spellings of one repository under one key are one route, not a conflict.
	same := mapDefinition(
		workflow.ProjectRoute{Keys: []string{"web"}, Directory: "https://github.com/example-org/example-web"},
		workflow.ProjectRoute{Keys: []string{"web"}, Directory: "https://github.com/Example-Org/example-web.git"},
	)
	same.Runtime = workflow.RuntimeV2
	if rec := call(t, g.h, http.MethodPost, "/api/workflows", wfBody(t, "Same repo", same), sameOriginFetch); rec.Code != http.StatusCreated {
		t.Fatalf("one key on two spellings of one repository: %d %s", rec.Code, rec.Body)
	}
}

// orchestratorAgent is the orchestrator's create arguments in run's newest create_workspace.
func (g *v2Rig) orchestratorAgent(run string) hostclient.CreateAgentArgs {
	g.t.Helper()
	var raw json.RawMessage
	if err := g.d.Owner.QueryRow(g.t.Context(), `SELECT args FROM commands WHERE kind = 'create_workspace' AND args->>'runContainer' = $1
		ORDER BY created_at DESC LIMIT 1`, run).Scan(&raw); err != nil {
		g.t.Fatal(err)
	}
	var ws hostclient.CreateWorkspaceArgs
	if err := json.Unmarshal(raw, &ws); err != nil || ws.Agent == nil {
		g.t.Fatalf("create_workspace %s: %v", raw, err)
	}
	return *ws.Agent
}

// override is the orchestrator provider, model and thinking kept on run.
func (g *v2Rig) override(run string) string {
	g.t.Helper()
	var p, m, th string
	if err := g.d.Owner.QueryRow(g.t.Context(), `SELECT orchestrator_provider, orchestrator_model, orchestrator_thinking FROM workflow_runs WHERE id = $1`, run).
		Scan(&p, &m, &th); err != nil {
		g.t.Fatal(err)
	}
	return p + "/" + m + "/" + th
}

// A V2 schedule's provider, model and thinking reach its runs' orchestrators, through placement,
// a run queued behind a live one (overlap queue), and a retry of a failed run, which starts once.
func TestV2ScheduledRunsKeepTheirModel(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	wf := g.workflow("Nightly", v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo}))
	const want = "codex/gpt-5.5/high"
	b, _ := json.Marshal(map[string]any{"workflowId": wf, "name": "Nightly check", "input": "Check things.", "every": "24h",
		"provider": "codex", "model": "gpt-5.5", "thinking": "high", "overlap": "queue"})
	rec := call(t, g.h, http.MethodPost, "/api/workflow-schedules", string(b), sameOriginFetch)
	var sc struct{ ID string }
	if _ = json.Unmarshal(rec.Body.Bytes(), &sc); rec.Code != http.StatusCreated || sc.ID == "" {
		t.Fatalf("create schedule: %d %s", rec.Code, rec.Body)
	}
	runNow := func() string {
		t.Helper()
		rec := call(t, g.h, http.MethodPost, "/api/workflow-schedules/"+sc.ID+"/run", `{}`, sameOriginFetch)
		var out struct {
			RunID string `json:"runId"`
		}
		if _ = json.Unmarshal(rec.Body.Bytes(), &out); rec.Code != http.StatusCreated || out.RunID == "" {
			t.Fatalf("run now: %d %s", rec.Code, rec.Body)
		}
		return out.RunID
	}
	checkAgent := func(run string) {
		t.Helper()
		if got := g.override(run); got != want {
			t.Fatalf("run %s keeps %q, want %q", run, got, want)
		}
		if a := g.orchestratorAgent(run); a.Provider != "codex" || a.Model != "gpt-5.5" || a.Thinking != "high" {
			t.Fatalf("run %s's orchestrator started as %s/%s/%s", run, a.Provider, a.Model, a.Thinking)
		}
		if c := g.createArgs(run); !contains(c.Providers, "codex") {
			t.Fatalf("run %s's container may not call codex: %v", run, c.Providers)
		}
	}

	first := runNow()
	if got := g.override(first); got != want {
		t.Fatalf("a scheduled V2 run keeps %q, want %q", got, want)
	}
	g.launch(first)
	checkAgent(first)

	// The next slot comes while the first run is live: it waits for it, keeping its model.
	second := runNow()
	g.waitsUnplaced(second, workflow.WaitingDependency)
	if got := g.override(second); got != want {
		t.Fatalf("a queued scheduled run keeps %q", got)
	}
	g.end(first, "it broke")
	g.reconcileDeps() // overlap queue waits on_any_finish: a failure releases it
	g.launch(second)
	checkAgent(second)

	// Retrying the failed run starts one run with the same model.
	rec = call(t, g.h, http.MethodPost, "/api/workflow-runs/"+first+"/retry", `{}`, sameOriginFetch)
	var retry struct{ ID string }
	if _ = json.Unmarshal(rec.Body.Bytes(), &retry); rec.Code/100 != 2 || retry.ID == "" {
		t.Fatalf("retry: %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, g.h, http.MethodPost, "/api/workflow-runs/"+first+"/retry", `{}`, sameOriginFetch); rec.Code != http.StatusConflict {
		t.Fatalf("a second retry: %d %s", rec.Code, rec.Body)
	}
	g.launch(retry.ID)
	checkAgent(retry.ID)
	if n := countRows(t, g.d, `SELECT count(*) FROM workflow_runs WHERE retried_from_run_id = $1`, first); n != 1 {
		t.Fatalf("%d retries of one failed run", n)
	}
}

// A V2 run started with a disabled orchestrator provider (a schedule's override) is refused at
// once, as V1 refuses to start it, rather than placed with no provider its container may call.
func TestV2RunRefusesADisabledProvider(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	wf := g.workflow("Off provider", v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo}))
	if _, err := g.d.Owner.Exec(t.Context(), `INSERT INTO provider_plan_settings (provider, enabled) VALUES ('codex', false)
		ON CONFLICT (provider) DO UPDATE SET enabled = false`); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(map[string]any{"workflowId": wf, "name": "Off", "input": "Check things.", "every": "24h", "provider": "codex", "model": "gpt-5.5"})
	rec := call(t, g.h, http.MethodPost, "/api/workflow-schedules", string(b), sameOriginFetch)
	var sc struct{ ID string }
	if _ = json.Unmarshal(rec.Body.Bytes(), &sc); rec.Code != http.StatusCreated {
		t.Fatalf("create schedule: %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, g.h, http.MethodPost, "/api/workflow-schedules/"+sc.ID+"/run", `{}`, sameOriginFetch); rec.Code != http.StatusBadRequest ||
		!strings.Contains(rec.Body.String(), "codex") {
		t.Fatalf("a scheduled V2 run on a disabled provider: %d %s", rec.Code, rec.Body)
	}
	if n := countRows(t, g.d, `SELECT count(*) FROM workflow_runs WHERE workflow_id = $1`, wf); n != 0 {
		t.Fatalf("%d runs started", n)
	}
}
