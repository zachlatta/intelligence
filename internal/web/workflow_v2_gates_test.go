package web

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/paseo/paseotest"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// sockMove is an agent's `intelligence workflow` call through the run's agent socket in its
// container: the host adds its key, and the run's HEAD and agents on moves that need them.
func (g *v2Rig) sockMove(run, agent, body string) (int, string) {
	g.t.Helper()
	sock := filepath.Join(g.state, strings.ReplaceAll(run, "-", "")[:12], "io", runner.AgentSockName)
	c := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", sock)
	}}}
	req, err := http.NewRequestWithContext(g.t.Context(), http.MethodPost, "http://agent/api/workflow-runs/"+run+"/moves", strings.NewReader(body))
	if err != nil {
		g.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if agent != "" {
		req.Header.Set(workflow.AgentHeader, agent)
	}
	// What an agent might claim: the socket drops them all.
	req.Header.Set(runner.HeadHeader, strings.Repeat("0", 40))
	req.Header.Set(runner.AgentsHeader, runner.EncodeRunAgents([]runner.RunAgent{{ID: agent}}))
	req.Header.Set(runner.AgentsAllHeader, runner.EncodeRunAgentsAll([]runner.RunAgent{{ID: agent}}))
	req.Header.Set(runner.AheadHeader, "0")
	req.Header.Set(runner.UncommittedHeader, "0")
	req.Header.Set(runner.CommittedHeader, "1")
	req.Header.Set(runner.LandedHeader, strings.Repeat("0", 40))
	resp, err := c.Do(req)
	if err != nil {
		g.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	var out struct {
		Message string `json:"message"`
	}
	_ = json.Unmarshal(b, &out)
	return resp.StatusCode, out.Message
}

// runAgent is an agent in the run's container's Paseo daemon, started by parent.
func runAgent(id, parent string) map[string]any {
	a := paseotest.Agent(id, "ws-run", "idle")
	a["labels"] = map[string]any{}
	if parent != "" {
		a["labels"] = map[string]any{"paseo.parent-agent-id": parent}
	}
	return a
}

// A V2 run leaves a gate only with the runner's mechanical checks (.intelligence/gates.yaml, run
// by the host in the run's container on a scratch checkout of the commit) passing at its current
// HEAD and a passing review there by an agent that did not work on the build step: a new commit
// after the attestations blocks the move until both are given again at it, and the orchestrator, a
// builder or an agent a builder started cannot be the reviewer.
func TestV2GateAttestations(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	ctx := t.Context()
	d := v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo})
	d.Steps = []workflow.Step{
		{ID: "build", Kind: workflow.KindStep, Title: "Do the work", Instructions: "Do {{input}}."},
		{ID: "meets", Kind: workflow.KindGate, Title: "Meets the request", Instructions: "Review it."},
		{ID: "ship", Kind: workflow.KindStep, Title: "Ship it", Instructions: "Ship it."},
	}
	run := g.start(g.workflow("Gated", d), "Add a feature")
	g.pass()
	if kinds := g.deliver(); strings.Join(kinds, ",") != "run_container_create,create_workspace" {
		t.Fatalf("host-a ran %v", kinds)
	}
	var orch string
	if err := g.d.Owner.QueryRow(ctx, `SELECT orchestrator_id FROM workflow_runs WHERE id = $1`, run).Scan(&orch); err != nil || orch == "" {
		t.Fatalf("orchestrator %q (%v)", orch, err)
	}

	// The build step: the orchestrator and a builder it started commit the feature and its checks.
	g.daemon.SetAgents(runAgent(orch, ""), runAgent("builder-1", orch))
	work := filepath.Join(g.state, strings.ReplaceAll(run, "-", "")[:12], "work", "app")
	commit := func(msg string, files map[string]string) string {
		t.Helper()
		for name, body := range files {
			_ = os.MkdirAll(filepath.Dir(filepath.Join(work, name)), 0o755)
			if err := os.WriteFile(filepath.Join(work, name), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		e2eGit(t, work, "add", ".")
		e2eGit(t, work, "commit", "-q", "-m", msg)
		return e2eGit(t, work, "rev-parse", "HEAD")
	}
	head1 := strings.TrimSpace(commit("feature", map[string]string{
		"feature.go": "package app\n",
		".intelligence/gates.yaml": "checks:\n" +
			"  - {name: feature, run: test -f feature.go}\n" +
			"  - {name: todos, run: '! grep -q TODO feature.go'}\n",
	}))
	code, msg := g.sockMove(run, orch, `{"move":"next","summary":"built it"}`)
	if code != http.StatusOK || !strings.Contains(msg, "intelligence workflow review") {
		t.Fatalf("next into the gate: %d %s", code, msg)
	}
	if kinds := strings.Join(g.deliver(), ","); !strings.Contains(kinds, "run_container_gate") {
		t.Fatalf("entering the gate, host-a ran %s: no checks", kinds)
	}
	checks := func(sha string) string {
		t.Helper()
		rows, err := g.d.Owner.Query(ctx, `SELECT check_name || ':' || result FROM gate_attestations
			WHERE run_id = $1 AND sha = $2 AND kind = 'check' ORDER BY id`, run, sha)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for rows.Next() {
			var s string
			_ = rows.Scan(&s)
			out = append(out, s)
		}
		rows.Close()
		return strings.Join(out, ",")
	}
	if got := checks(head1); got != "feature:pass,todos:pass" {
		t.Fatalf("attestations at the build's commit: %q", got)
	}
	var observations int
	if err := g.d.Owner.QueryRow(ctx, `SELECT count(*) FROM workflow_test_results
 WHERE run_id=$1 AND step=1 AND source='gate' AND check_result='pass' AND result='missing' AND test_key IS NULL`, run).Scan(&observations); err != nil || observations != 2 {
		t.Fatalf("gate diagnostics %d: %v", observations, err)
	}
	var builders []string
	rows, _ := g.d.Owner.Query(ctx, `SELECT agent_id FROM workflow_run_step_agents WHERE run_id = $1 AND step = 0 ORDER BY agent_id`, run)
	for rows.Next() {
		var a string
		_ = rows.Scan(&a)
		builders = append(builders, a)
	}
	rows.Close()
	if !contains(builders, "builder-1") || !contains(builders, orch) {
		t.Fatalf("the build step's agents: %v", builders)
	}

	// No review yet: the gate holds.
	if code, msg := g.sockMove(run, orch, `{"move":"next","summary":"looks good"}`); code != http.StatusConflict || !strings.Contains(msg, "review") {
		t.Fatalf("next with no review: %d %s", code, msg)
	}
	// Reviewers that worked on the build are refused: the orchestrator, the builder, and an agent
	// the builder started after the build.
	g.daemon.SetAgents(runAgent(orch, ""), runAgent("builder-1", orch), runAgent("helper-1", "builder-1"), runAgent("reviewer-1", orch))
	for _, agent := range []string{orch, "builder-1", "helper-1"} {
		if code, msg := g.sockMove(run, agent, `{"move":"review","verdict":"pass","summary":"fine"}`); code != http.StatusForbidden {
			t.Fatalf("review by %s: %d %s", agent, code, msg)
		}
	}
	// An agent not in the run's container is no reviewer either.
	if code, _ := g.sockMove(run, "stranger", `{"move":"review","verdict":"pass"}`); code != http.StatusForbidden {
		t.Fatalf("review by an agent of no run: %d", code)
	}
	if code, msg := g.sockMove(run, "reviewer-1", `{"move":"review","verdict":"pass","summary":"Meets the request."}`); code != http.StatusOK {
		t.Fatalf("review by a fresh reviewer: %d %s", code, msg)
	}
	var reviewer, reviewSha string
	if err := g.d.Owner.QueryRow(ctx, `SELECT agent_id, sha FROM gate_attestations WHERE run_id = $1 AND kind = 'review'`, run).Scan(&reviewer, &reviewSha); err != nil ||
		reviewer != "reviewer-1" || reviewSha != head1 {
		t.Fatalf("review attestation %q at %q (%v)", reviewer, reviewSha, err)
	}

	// A commit after the attestations: the move is refused, and the checks start at the new HEAD.
	head2 := strings.TrimSpace(commit("todo", map[string]string{"feature.go": "package app\n\n// TODO: finish\n"}))
	code, msg = g.sockMove(run, orch, `{"move":"next","summary":"looks good"}`)
	if code != http.StatusConflict || !strings.Contains(msg, head2[:12]) {
		t.Fatalf("next after a new commit: %d %s", code, msg)
	}
	if _, _, step := g.run(run); step != 1 {
		t.Fatalf("the refused move moved the run to step %d", step)
	}
	if code, msg := g.sockMove(run, orch, `{"move":"next"}`); code != http.StatusConflict || !strings.Contains(msg, "still running") {
		t.Fatalf("next while the checks run: %d %s", code, msg)
	}
	if kinds := strings.Join(g.deliver(), ","); kinds != "run_container_gate,send_message" { // told that a check failed
		t.Fatalf("host-a ran %s", kinds)
	}
	if got := checks(head2); got != "feature:pass,todos:fail" {
		t.Fatalf("attestations at the new commit: %q", got)
	}
	code, msg = g.sockMove(run, orch, `{"move":"next"}`)
	if code != http.StatusConflict || !strings.Contains(msg, "todos") || !strings.Contains(msg, "back") {
		t.Fatalf("next with a failing check: %d %s", code, msg)
	}
	// Run again at that commit, the check that passed there does not.
	if code, msg := g.sockMove(run, orch, `{"move":"next","recheck":true}`); code != http.StatusConflict || !strings.Contains(msg, "run again") {
		t.Fatalf("recheck: %d %s", code, msg)
	}
	var passed string
	if err := g.d.Owner.QueryRow(ctx, `SELECT args->>'passed' FROM commands WHERE kind = 'run_container_gate' AND args->>'sha' = $1 ORDER BY created_at DESC LIMIT 1`, head2).Scan(&passed); err != nil ||
		passed != `["test -f feature.go"]` {
		t.Fatalf("the gate is told that %s passed (%v)", passed, err)
	}
	g.deliver()
	if got := checks(head2); got != "feature:pass,todos:fail,feature:pass,todos:fail" {
		t.Fatalf("attestations after the recheck: %q", got)
	}
	// skip and done do not get past the gate either.
	for _, mv := range []string{`{"move":"skip","why":"no need"}`, `{"move":"done"}`} {
		if code, msg := g.sockMove(run, orch, mv); code != http.StatusConflict {
			t.Fatalf("%s at a failing gate: %d %s", mv, code, msg)
		}
	}

	// The fix: the checks pass at its commit, but the review was of an older one.
	head3 := strings.TrimSpace(commit("fix", map[string]string{"feature.go": "package app\n"}))
	if code, _ := g.sockMove(run, orch, `{"move":"next"}`); code != http.StatusConflict {
		t.Fatalf("next at a commit with no checks: %d", code)
	}
	g.deliver()
	if got := checks(head3); got != "feature:pass,todos:pass" {
		t.Fatalf("attestations at the fix: %q", got)
	}
	if code, msg := g.sockMove(run, orch, `{"move":"next"}`); code != http.StatusConflict || !strings.Contains(msg, "review") {
		t.Fatalf("next with the review at an older commit: %d %s", code, msg)
	}
	if code, msg := g.sockMove(run, "reviewer-1", `{"move":"review","verdict":"fail","summary":"Misses the README."}`); code != http.StatusOK {
		t.Fatalf("a failing review: %d %s", code, msg)
	}
	if code, msg := g.sockMove(run, orch, `{"move":"next"}`); code != http.StatusConflict || !strings.Contains(msg, "Misses the README.") {
		t.Fatalf("next with a failing review: %d %s", code, msg)
	}
	if code, msg := g.sockMove(run, "reviewer-1", `{"move":"review","verdict":"pass","summary":"Meets the request now."}`); code != http.StatusOK {
		t.Fatalf("review: %d %s", code, msg)
	}
	if code, msg := g.sockMove(run, orch, `{"move":"next","summary":"reviewed"}`); code != http.StatusOK {
		t.Fatalf("next with passing checks and review: %d %s", code, msg)
	}
	if _, _, step := g.run(run); step != 2 {
		t.Fatalf("step %d after the gate", step)
	}
	// A review belongs to a gate step.
	if code, _ := g.sockMove(run, "reviewer-1", `{"move":"review","verdict":"pass"}`); code != http.StatusConflict {
		t.Fatalf("a review outside a gate: %d", code)
	}
	var events int
	_ = g.d.Owner.QueryRow(ctx, `SELECT count(*) FROM workflow_run_events WHERE run_id = $1 AND kind = 'gate_checks'`, run).Scan(&events)
	if events != 4 {
		t.Fatalf("%d gate_checks events, want one per time the checks ran", events)
	}
}

// Whoever waits only for a gate's checks ends its turn instead of asking again and again, and hears when
// they finish: once the review is in, or when a check failed. It is not told of checks that passed while
// the reviewer is still at work, whose verdict brings it back anyway, and it does not stall meanwhile.
func TestV2GateTellsWhenItsChecksFinish(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		reviewed bool
		file     string
		told     string // in the message; "" for none
	}{
		"the review is in":            {true, "package app\n", "passed"},
		"the reviewer is at work":     {false, "package app\n", ""},
		"a check fails, no review":    {false, "// TODO\n", "todos fail"},
		"a check fails, reviewed too": {true, "// TODO\n", "todos fail"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newV2Rig(t)
			ctx := t.Context()
			d := v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo})
			d.Steps = []workflow.Step{
				{ID: "build", Kind: workflow.KindStep, Title: "Do the work", Instructions: "Do {{input}}."},
				{ID: "meets", Kind: workflow.KindGate, Title: "Meets the request", Instructions: "Review it."},
				{ID: "ship", Kind: workflow.KindStep, Title: "Ship it", Instructions: "Ship it."},
			}
			run := g.start(g.workflow("Gated", d), "Add a feature")
			g.pass()
			g.deliver()
			var orch string
			if err := g.d.Owner.QueryRow(ctx, `SELECT orchestrator_id FROM workflow_runs WHERE id = $1`, run).Scan(&orch); err != nil || orch == "" {
				t.Fatalf("orchestrator %q (%v)", orch, err)
			}
			g.daemon.SetAgents(runAgent(orch, ""), runAgent("builder-1", orch))
			work := filepath.Join(g.state, strings.ReplaceAll(run, "-", "")[:12], "work", "app")
			for name, body := range map[string]string{"feature.go": c.file, ".intelligence/gates.yaml": "checks:\n  - {name: todos, run: '! grep -q TODO feature.go'}\n"} {
				_ = os.MkdirAll(filepath.Dir(filepath.Join(work, name)), 0o755)
				if err := os.WriteFile(filepath.Join(work, name), []byte(body), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			e2eGit(t, work, "add", ".")
			e2eGit(t, work, "commit", "-q", "-m", "feature")
			if code, msg := g.sockMove(run, orch, `{"move":"next","summary":"built it"}`); code != http.StatusOK {
				t.Fatalf("next into the gate: %d %s", code, msg)
			}
			g.daemon.SetAgents(runAgent(orch, ""), runAgent("builder-1", orch), runAgent("reviewer-1", orch))
			if c.reviewed {
				if code, msg := g.sockMove(run, "reviewer-1", `{"move":"review","verdict":"pass","summary":"Meets the request."}`); code != http.StatusOK {
					t.Fatalf("review: %d %s", code, msg)
				}
			}
			if code, msg := g.sockMove(run, orch, `{"move":"next"}`); code != http.StatusConflict || !strings.Contains(msg, "still running") || !strings.Contains(msg, "end your turn") {
				t.Fatalf("next while the checks run: %d %s", code, msg)
			}
			stalls := func() int {
				t.Helper()
				if _, err := g.d.Owner.Exec(ctx, `UPDATE workflow_runs SET stall_checked_at = NULL WHERE id = $1`, run); err != nil {
					t.Fatal(err)
				}
				if err := g.h.srv.wf.ReconcileContainerStalls(ctx); err != nil {
					t.Fatal(err)
				}
				return g.count(`SELECT count(*) FROM workflow_runs WHERE id = $1 AND stall_checked_at IS NOT NULL`, run)
			}
			if stalls() != 0 {
				t.Error("the watchdog looks at a run whose checks run")
			}
			g.deliver()
			if stalls() != 1 {
				t.Error("the watchdog leaves the run alone although its checks are over")
			}
			var told []string
			rows, err := g.d.Owner.Query(ctx, `SELECT args->>'text' FROM commands WHERE kind = 'send_message' AND args->>'text' LIKE '%checks at%' ORDER BY created_at`)
			if err != nil {
				t.Fatal(err)
			}
			for rows.Next() {
				var s string
				_ = rows.Scan(&s)
				told = append(told, s)
			}
			rows.Close()
			if c.told == "" {
				if len(told) != 0 {
					t.Fatalf("told %q before the review was in", told)
				}
				return
			}
			if len(told) != 1 || !strings.Contains(told[0], c.told) || !strings.Contains(told[0], "intelligence workflow next --run "+run) {
				t.Fatalf("told %q, want one message with %q", told, c.told)
			}
		})
	}
}

// A V2 run leaves a work step only when the host can say which agents worked on it: with the run's
// Paseo daemon not answering, next, skip, done and back are refused (409) rather than recording no
// builders, so a builder cannot slip past to review its own work once the daemon answers again.
func TestV2WorkStepNeedsTheRunsAgents(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	ctx := t.Context()
	d := v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo})
	d.Steps = []workflow.Step{
		{ID: "plan", Kind: workflow.KindStep, Title: "Plan it", Instructions: "Plan."},
		{ID: "build", Kind: workflow.KindStep, Title: "Do the work", Instructions: "Do {{input}}."},
		{ID: "meets", Kind: workflow.KindGate, Title: "Meets the request", Instructions: "Review it."},
	}
	run := g.start(g.workflow("Gated", d), "Add a feature")
	g.pass()
	g.deliver()
	var orch string
	if err := g.d.Owner.QueryRow(ctx, `SELECT orchestrator_id FROM workflow_runs WHERE id = $1`, run).Scan(&orch); err != nil || orch == "" {
		t.Fatalf("orchestrator %q (%v)", orch, err)
	}
	g.daemon.SetAgents(runAgent(orch, ""))
	if code, msg := g.sockMove(run, orch, `{"move":"next","summary":"planned"}`); code != http.StatusOK {
		t.Fatalf("next out of the plan: %d %s", code, msg)
	}
	g.deliver()
	work := filepath.Join(g.state, strings.ReplaceAll(run, "-", "")[:12], "work", "app")
	_ = os.WriteFile(filepath.Join(work, "feature.go"), []byte("package app\n"), 0o644)
	e2eGit(t, work, "add", ".")
	e2eGit(t, work, "commit", "-q", "-m", "feature")

	g.daemon.SetAgents(runAgent(orch, ""), runAgent("builder-1", orch))
	g.daemon.FailRequest("fetch_agents_request", "the daemon is restarting")
	for _, mv := range []string{`{"move":"next","summary":"built it"}`, `{"move":"skip","why":"no need"}`, `{"move":"done"}`, `{"move":"back","step":"plan","why":"replan"}`} {
		code, msg := g.sockMove(run, orch, mv)
		if code != http.StatusConflict || !strings.Contains(msg, "agents") {
			t.Fatalf("%s with no agent list: %d %s", mv, code, msg)
		}
	}
	if status, _, step := g.run(run); status != workflow.Running || step != 1 {
		t.Fatalf("refused moves left the run %s at step %d", status, step)
	}

	// The daemon answers again: the move records the builder, which cannot review its work.
	g.daemon.FailRequest("fetch_agents_request", "")
	if code, msg := g.sockMove(run, orch, `{"move":"next","summary":"built it"}`); code != http.StatusOK {
		t.Fatalf("next with the agent list: %d %s", code, msg)
	}
	g.deliver()
	g.daemon.SetAgents(runAgent(orch, ""), runAgent("builder-1", orch), runAgent("reviewer-1", orch))
	if code, msg := g.sockMove(run, "builder-1", `{"move":"review","verdict":"pass"}`); code != http.StatusForbidden {
		t.Fatalf("review by the builder: %d %s", code, msg)
	}
	if code, msg := g.sockMove(run, "reviewer-1", `{"move":"review","verdict":"pass"}`); code != http.StatusOK {
		t.Fatalf("review by a fresh reviewer: %d %s", code, msg)
	}
}
