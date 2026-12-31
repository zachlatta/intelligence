package v2web

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/workflow"
)

func archivedRunAgent(id, parent string) map[string]any {
	a := runAgent(id, parent)
	a["status"] = "closed"
	a["archivedAt"] = "2026-12-20T12:00:00.000Z"
	return a
}

// V2 step transitions read archived agents across every page of the run's Paseo daemon (without
// opening an update subscription): a builder archived before next and a finisher archived before
// done are both preserved in workflow_run_step_agents with their parent links; archived agents
// cannot review; returning builders, their children, and descendants across an archived
// intermediate parent are all disqualified; and missing, malformed, conflicting, or over-limit
// inventories are rejected (409) without silently truncating.
func TestV2ArchivedWorkersAndAncestryInStepHistory(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	ctx := t.Context()

	d := v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo})
	d.Steps = []workflow.Step{
		{ID: "build", Kind: workflow.KindStep, Title: "Do the work", Instructions: "Do {{input}}."},
		{ID: "meets", Kind: workflow.KindGate, Title: "Meets the request", Instructions: "Review it."},
		{ID: "finish", Kind: workflow.KindStep, Title: "Finish it", Instructions: "Finish it."},
	}
	run := g.start(g.workflow("ArchivedHistory", d), "Add a feature")
	g.pass()
	g.deliver()
	var orch string
	if err := g.d.Owner.QueryRow(ctx, `SELECT orchestrator_id FROM workflow_runs WHERE id = $1`, run).Scan(&orch); err != nil || orch == "" {
		t.Fatalf("orchestrator %q (%v)", orch, err)
	}

	work := filepath.Join(g.state, strings.ReplaceAll(run, "-", "")[:12], "work", "app")
	_ = os.MkdirAll(filepath.Join(work, ".intelligence"), 0o755)
	if err := os.WriteFile(filepath.Join(work, runner.GatesFile), []byte("checks:\n  - {name: ok, run: test -f feature.go}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	g.commit(work, "feature.go", "package app\n")

	// Over-limit inventory (>500 agents) must be rejected without silent truncation.
	over := make([]map[string]any, 0, 502)
	over = append(over, runAgent(orch, ""))
	for i := range 501 {
		over = append(over, runAgent(fmt.Sprintf("extra-%03d", i), orch))
	}
	g.daemon.SetAgents(over...)
	if code, msg := g.sockMove(run, orch, `{"move":"next","summary":"too many"}`); code != http.StatusConflict {
		t.Fatalf("next with 502 agents: %d %s, want 409", code, msg)
	}

	// Paginated inventory (>200 agents across 2 pages) with an archived builder on page 2.
	paged := []map[string]any{runAgent(orch, "")}
	for i := range 210 {
		paged = append(paged, runAgent(fmt.Sprintf("pad-%03d", i), orch))
	}
	paged = append(paged, archivedRunAgent("builder-archived", orch))
	g.daemon.SetAgents(paged...)

	if code, msg := g.sockMove(run, orch, `{"move":"next","summary":"built it"}`); code != http.StatusOK {
		t.Fatalf("next with archived builder across pages: %d %s", code, msg)
	}
	g.deliver()

	// Confirm the archived builder and its parent link are recorded on step 0 as step_kind='step'.
	var parent, stepKind string
	if err := g.d.Owner.QueryRow(ctx, `SELECT parent_id, step_kind FROM workflow_run_step_agents
		WHERE run_id = $1 AND step = 0 AND agent_id = 'builder-archived'`, run).Scan(&parent, &stepKind); err != nil ||
		parent != orch || stepKind != "step" {
		t.Fatalf("builder-archived step 0 record = (%q, %q, %v), want (%q, step)", parent, stepKind, err, orch)
	}

	// Verify runnerReport used includeArchived on every page and opened no subscription.
	inclusivePages, subscribed := 0, 0
	for _, req := range g.daemon.Requests("fetch_agents_request") {
		if f, _ := req["filter"].(map[string]any); f["includeArchived"] == true {
			inclusivePages++
			if _, ok := req["subscribe"]; ok {
				subscribed++
			}
		}
	}
	if inclusivePages < 2 || subscribed != 0 {
		t.Fatalf("inclusivePages=%d subscribed=%d, want >=2 and 0", inclusivePages, subscribed)
	}

	// Gate checks:
	// 1. Archived reviewer is ineligible (403).
	// 2. Returning (unarchived) builder is ineligible (403).
	// 3. Direct child of returning builder is ineligible (403).
	// 4. Descendant of builder across an archived intermediate parent is ineligible (403).
	g.daemon.SetAgents(
		runAgent(orch, ""),
		archivedRunAgent("rev-archived", orch),
		runAgent("builder-archived", orch), // returning builder
		runAgent("builder-child", "builder-archived"),
		archivedRunAgent("mid-archived", "builder-archived"),
		runAgent("leaf-descendant", "mid-archived"),
		runAgent("reviewer-fresh", orch),
	)
	for _, agent := range []string{"rev-archived", "builder-archived", "builder-child", "leaf-descendant"} {
		if code, msg := g.sockMove(run, agent, `{"move":"review","verdict":"pass","summary":"nope"}`); code != http.StatusForbidden {
			t.Fatalf("review by %s: %d %s, want 403", agent, code, msg)
		}
	}

	// Older host compatibility: a host predating AgentsAllHeader sends only legacy AgentsHeader
	// (visible-only); the new server decodes it cleanly and accepts a fresh active reviewer.
	oldHeader := base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(
		`[{"id":%q,"createdAt":"2026-12-20T12:00:00Z"},{"id":"reviewer-old-host","parent":%q,"createdAt":"2026-12-20T12:01:00Z"}]`,
		orch, orch)))
	head := strings.TrimSpace(e2eGit(t, work, "rev-parse", "HEAD"))
	sendRaw := func(agent string, legacyHeaders, allHeaders []string, body string) int {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/workflow-runs/"+run+"/moves", strings.NewReader(body))
		req = req.WithContext(ctx)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+g.key)
		req.Header.Set(workflow.AgentHeader, agent)
		req.Header.Set(runner.HeadHeader, head)
		for _, h := range legacyHeaders {
			req.Header.Add(runner.AgentsHeader, h)
		}
		for _, h := range allHeaders {
			req.Header.Add(runner.AgentsAllHeader, h)
		}
		rec := httptest.NewRecorder()
		anon(g.h).ServeHTTP(rec, req)
		return rec.Code
	}
	// Missing, malformed, conflicting multiple headers, duplicate agent IDs, contradictory
	// legacy vs complete history, wrong version, and oversized history all fail with 409.
	dupJSON, _ := json.Marshal([]runner.RunAgent{{ID: orch}, {ID: "reviewer-fresh", Parent: orch}, {ID: "reviewer-fresh", Parent: "other"}})
	dupHeader := base64.RawURLEncoding.EncodeToString(dupJSON)
	contradictoryAll := runner.EncodeRunAgentsAll([]runner.RunAgent{
		{ID: orch},
		{ID: "reviewer-old-host", Parent: orch, Archived: true}, // archived in All but active in legacy
	})
	badVersionAll := base64.RawURLEncoding.EncodeToString([]byte(`{"v":2,"agents":[{"id":"` + orch + `"}]}`))
	overAgents := make([]runner.RunAgent, 501)
	for i := range overAgents {
		overAgents[i] = runner.RunAgent{ID: fmt.Sprintf("ov-%03d", i)}
	}
	overAllJSON, _ := json.Marshal(runner.RunAgentsInventory{V: runner.RunAgentsInventoryVersion, Agents: overAgents})
	overAll := base64.RawURLEncoding.EncodeToString(overAllJSON)
	for _, tc := range []struct {
		name        string
		legacy, all []string
	}{
		{"missing", nil, nil},
		{"malformed legacy", []string{"not-valid-base64!!!"}, nil},
		{"malformed all", nil, []string{"not-valid-base64!!!"}},
		{"conflicting multiple legacy headers", []string{oldHeader, oldHeader}, nil},
		{"conflicting multiple all headers", nil, []string{contradictoryAll, contradictoryAll}},
		{"duplicate agent id in legacy", []string{dupHeader}, nil},
		{"contradictory legacy vs all", []string{oldHeader}, []string{contradictoryAll}},
		{"wrong version in all", nil, []string{badVersionAll}},
		{"oversized all", nil, []string{overAll}},
	} {
		if code := sendRaw("reviewer-fresh", tc.legacy, tc.all, `{"move":"review","verdict":"pass"}`); code != http.StatusConflict {
			t.Errorf("%s on review: %d, want 409", tc.name, code)
		}
	}
	if code := sendRaw("reviewer-old-host", []string{oldHeader}, nil, `{"move":"review","verdict":"pass","summary":"old host ok"}`); code != http.StatusOK {
		t.Fatalf("older host review without AgentsAllHeader: %d, want 200", code)
	}
	// New runner -> new server: archived checker in AgentsAllHeader is refused (403) even when
	// legacy AgentsHeader is omitted or consistent.
	validAllWithRetired := runner.EncodeRunAgentsAll([]runner.RunAgent{
		{ID: orch},
		{ID: "rev-retired", Parent: orch, Archived: true},
	})
	validVisOnly := runner.EncodeRunAgents([]runner.RunAgent{{ID: orch}})
	if code := sendRaw("rev-retired", []string{validVisOnly}, []string{validAllWithRetired}, `{"move":"review","verdict":"pass"}`); code != http.StatusForbidden {
		t.Fatalf("archived checker in AgentsAllHeader: %d, want 403", code)
	}

	// Legitimate fresh reviewer through the real agent socket succeeds and moves to finish.
	if code, msg := g.sockMove(run, "reviewer-fresh", `{"move":"review","verdict":"pass","summary":"looks good"}`); code != http.StatusOK {
		t.Fatalf("fresh reviewer: %d %s", code, msg)
	}
	if code, msg := g.sockMove(run, orch, `{"move":"next","summary":"gate passed"}`); code != http.StatusOK {
		t.Fatalf("next out of gate: %d %s", code, msg)
	}
	g.deliver()

	// Finish step: a finisher archives before done and is preserved in workflow_run_step_agents.
	g.daemon.SetAgents(
		runAgent(orch, ""),
		archivedRunAgent("builder-archived", orch),
		archivedRunAgent("reviewer-fresh", orch),
		archivedRunAgent("finisher-archived", orch),
	)
	g.keepsItsWork(run)
	if code, msg := g.sockMove(run, orch, `{"move":"done","summary":"finished"}`); code != http.StatusOK {
		t.Fatalf("done with archived finisher: %d %s", code, msg)
	}
	if status, _, _ := g.run(run); status != workflow.Succeeded {
		t.Fatalf("run status = %s, want succeeded", status)
	}
	if err := g.d.Owner.QueryRow(ctx, `SELECT parent_id, step_kind FROM workflow_run_step_agents
		WHERE run_id = $1 AND step = 2 AND agent_id = 'finisher-archived'`, run).Scan(&parent, &stepKind); err != nil ||
		parent != orch || stepKind != "step" {
		t.Fatalf("finisher-archived step 2 record = (%q, %q, %v), want (%q, step)", parent, stepKind, err, orch)
	}
}

// In a two-gate V2 run, each different gate requires a fresh reviewer (neither a prior failing nor
// a prior passing reviewer, nor its child, may review the next gate), and every reviewer must have
// a continuous parent chain to the run's recorded orchestrator (no parent, missing parent,
// self-parent, and cycle are all refused). Verdict updates on the same gate, legitimate nested
// checkers, rework, and V1 runs remain unaffected.
func TestV2FreshReviewerPerGateAndParentChain(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	ctx := t.Context()

	d := v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo})
	d.Steps = []workflow.Step{
		{ID: "build", Kind: workflow.KindStep, Title: "Build", Instructions: "Build {{input}}."},
		{ID: "gate1", Kind: workflow.KindGate, Title: "Gate One", Instructions: "Check 1."},
		{ID: "gate2", Kind: workflow.KindGate, Title: "Gate Two", Instructions: "Check 2."},
		{ID: "ship", Kind: workflow.KindStep, Title: "Ship", Instructions: "Ship it."},
	}
	run := g.start(g.workflow("TwoGate", d), "Add two-gate feature")
	g.pass()
	g.deliver()
	var orch string
	if err := g.d.Owner.QueryRow(ctx, `SELECT orchestrator_id FROM workflow_runs WHERE id = $1`, run).Scan(&orch); err != nil || orch == "" {
		t.Fatalf("orchestrator %q (%v)", orch, err)
	}
	work := filepath.Join(g.state, strings.ReplaceAll(run, "-", "")[:12], "work", "app")
	_ = os.MkdirAll(filepath.Join(work, ".intelligence"), 0o755)
	if err := os.WriteFile(filepath.Join(work, runner.GatesFile), []byte("checks:\n  - {name: ok, run: test -f app.go}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	g.commit(work, "app.go", "package app\n")

	g.daemon.SetAgents(runAgent(orch, ""), archivedRunAgent("builder-1", orch))
	if code, msg := g.sockMove(run, orch, `{"move":"next","summary":"built"}`); code != http.StatusOK {
		t.Fatalf("next to gate1: %d %s", code, msg)
	}
	g.deliver()

	// Gate 1:
	// - rev-fail records a fail verdict.
	// - rev-pass records a fail verdict and then updates its verdict on the SAME gate to pass.
	// - A legitimate nested checker (nested-checker -> gate-helper -> orch) is also allowed.
	g.daemon.SetAgents(
		runAgent(orch, ""),
		archivedRunAgent("builder-1", orch),
		runAgent("rev-fail", orch),
		runAgent("rev-pass", orch),
		runAgent("gate-helper", orch),
		runAgent("nested-checker", "gate-helper"),
		runAgent("orphan", ""),
		runAgent("missing-parent", "ghost-agent"),
		runAgent("self-parent", "self-parent"),
		runAgent("cyc-a", "cyc-b"),
		runAgent("cyc-b", "cyc-a"),
	)
	// Invalid parent chains are rejected (403).
	for _, bad := range []string{"orphan", "missing-parent", "self-parent", "cyc-a"} {
		if code, msg := g.sockMove(run, bad, `{"move":"review","verdict":"pass"}`); code != http.StatusForbidden {
			t.Fatalf("gate1 review by %s: %d %s, want 403", bad, code, msg)
		}
	}
	// Legitimate nested checker succeeds.
	if code, msg := g.sockMove(run, "nested-checker", `{"move":"review","verdict":"pass","summary":"nested ok"}`); code != http.StatusOK {
		t.Fatalf("nested-checker on gate1: %d %s", code, msg)
	}
	// Prior failing reviewer records fail on gate 1.
	if code, msg := g.sockMove(run, "rev-fail", `{"move":"review","verdict":"fail","summary":"needs tweak"}`); code != http.StatusOK {
		t.Fatalf("rev-fail on gate1: %d %s", code, msg)
	}
	// Verdict update on the SAME gate: rev-pass records fail then updates to pass.
	if code, msg := g.sockMove(run, "rev-pass", `{"move":"review","verdict":"fail","summary":"first pass"}`); code != http.StatusOK {
		t.Fatalf("rev-pass fail on gate1: %d %s", code, msg)
	}
	if code, msg := g.sockMove(run, "rev-pass", `{"move":"review","verdict":"pass","summary":"updated pass"}`); code != http.StatusOK {
		t.Fatalf("rev-pass pass update on gate1: %d %s", code, msg)
	}
	if code, msg := g.sockMove(run, orch, `{"move":"next","summary":"gate1 done"}`); code != http.StatusOK {
		t.Fatalf("next to gate2: %d %s", code, msg)
	}
	g.deliver()

	// Gate 2: prior failing reviewer (rev-fail), prior passing reviewer (rev-pass), and a child
	// of a prior-gate reviewer (child-of-rev-pass) are ALL refused (403), as are invalid parent chains.
	g.daemon.SetAgents(
		runAgent(orch, ""),
		archivedRunAgent("builder-1", orch),
		runAgent("rev-fail", orch),
		runAgent("rev-pass", orch),
		runAgent("child-of-rev-pass", "rev-pass"),
		runAgent("rev-gate2", orch),
	)
	for _, reused := range []string{"rev-fail", "rev-pass", "child-of-rev-pass"} {
		if code, msg := g.sockMove(run, reused, `{"move":"review","verdict":"pass","summary":"reused"}`); code != http.StatusForbidden {
			t.Fatalf("gate2 review by %s: %d %s, want 403", reused, code, msg)
		}
	}
	// Fresh reviewer on Gate 2 succeeds.
	if code, msg := g.sockMove(run, "rev-gate2", `{"move":"review","verdict":"pass","summary":"fresh gate2"}`); code != http.StatusOK {
		t.Fatalf("rev-gate2: %d %s", code, msg)
	}

	// Rework: send back to build, commit a fix by builder-2, return through both gates with fresh reviewers.
	if code, msg := g.sockMove(run, orch, `{"move":"back","step":"build","why":"rework"}`); code != http.StatusOK {
		t.Fatalf("back to build: %d %s", code, msg)
	}
	g.deliver()
	g.commit(work, "app.go", "package app\n// rework\n")
	g.daemon.SetAgents(
		runAgent(orch, ""),
		archivedRunAgent("builder-1", orch),
		archivedRunAgent("rev-fail", orch),
		archivedRunAgent("rev-pass", orch),
		archivedRunAgent("rev-gate2", orch),
		archivedRunAgent("builder-2", orch),
	)
	if code, msg := g.sockMove(run, orch, `{"move":"next","summary":"reworked"}`); code != http.StatusOK {
		t.Fatalf("next after rework: %d %s", code, msg)
	}
	g.deliver()
	// Gate 1 after rework: builder-2 is disqualified; fresh reviewer passes.
	g.daemon.SetAgents(
		runAgent(orch, ""),
		archivedRunAgent("builder-2", orch),
		runAgent("rev-gate1-rework", orch),
	)
	if code, msg := g.sockMove(run, "rev-gate1-rework", `{"move":"review","verdict":"pass","summary":"rework gate1"}`); code != http.StatusOK {
		t.Fatalf("rev-gate1-rework: %d %s", code, msg)
	}
	if code, msg := g.sockMove(run, orch, `{"move":"next","summary":"rework gate1 done"}`); code != http.StatusOK {
		t.Fatalf("next to gate2 after rework: %d %s", code, msg)
	}
	g.deliver()
	// Gate 2 after rework: rev-gate1-rework cannot review gate 2; rev-gate2-rework succeeds.
	g.daemon.SetAgents(
		runAgent(orch, ""),
		runAgent("rev-gate1-rework", orch),
		runAgent("rev-gate2-rework", orch),
	)
	if code, msg := g.sockMove(run, "rev-gate1-rework", `{"move":"review","verdict":"pass"}`); code != http.StatusForbidden {
		t.Fatalf("reusing rev-gate1-rework on gate2: %d %s, want 403", code, msg)
	}
	if code, msg := g.sockMove(run, "rev-gate2-rework", `{"move":"review","verdict":"pass","summary":"rework gate2"}`); code != http.StatusOK {
		t.Fatalf("rev-gate2-rework: %d %s", code, msg)
	}
	if code, msg := g.sockMove(run, orch, `{"move":"next","summary":"rework gate2 done"}`); code != http.StatusOK {
		t.Fatalf("next to ship: %d %s", code, msg)
	}

	// A V1 run gets none of V2's rules: one not held to its own gate verdicts records nothing, and
	// leaves its gate without attestations.
	v1Def := d
	v1Def.Runtime = workflow.RuntimePaseo
	v1Run := g.start(g.workflow("V1TwoGate", v1Def), "V1 task")
	if _, err := g.d.Owner.Exec(ctx, `UPDATE workflow_runs SET host = 'host-a', runtime = 'paseo', status = 'running', step = 1, orchestrator_id = 'v1-orch' WHERE id = $1`, v1Run); err != nil {
		t.Fatal(err)
	}
	v1Post := func(body string) int {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/workflow-runs/"+v1Run+"/moves", strings.NewReader(body))
		req = req.WithContext(ctx)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+g.key)
		rec := httptest.NewRecorder()
		anon(g.h).ServeHTTP(rec, req)
		return rec.Code
	}
	if code := v1Post(`{"move":"review","verdict":"pass"}`); code != http.StatusOK || countRows(t, g.d, `SELECT count(*) FROM gate_attestations WHERE run_id = $1`, v1Run) != 0 {
		t.Fatalf("V1 review status = %d, want 200 with nothing recorded", code)
	}
	if code := v1Post(`{"move":"next","summary":"v1 gate ok"}`); code != http.StatusOK {
		t.Fatalf("V1 next out of gate status = %d, want 200", code)
	}
}

// Regression test for M1: a stale base-check at a gate on a repo-backed V2 run returns 200 and
// sends the run back to step 0. With a new host, stamping base-check (and pre-transition session
// sync) preserves the gate checker's first-step gate record (step_kind = 'gate') and session on
// the gate step even when the checker archives before build moves next again (no verdict, no
// builder role). With an older host that omits the agent inventory on base-check (or a transient
// Paseo daemon hiccup when leaving a gate), the gate move still succeeds, while leaving a work
// step still fails closed (409) when the agent list is unavailable.
func TestV2StaleBaseCheckAtGateSendsRunBack(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	ctx := t.Context()

	d := v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo})
	d.Steps = []workflow.Step{
		{ID: "build", Kind: workflow.KindStep, Title: "Do the work", Instructions: "Do {{input}}."},
		{ID: "meets", Kind: workflow.KindGate, Title: "Meets the request", Instructions: "Review it."},
		{ID: "finish", Kind: workflow.KindStep, Title: "Finish it", Instructions: "Finish it."},
	}
	run := g.start(g.workflow("StaleGate", d), "Add a feature")
	g.pass()
	g.deliver()

	var orch string
	if err := g.d.Owner.QueryRow(ctx, `SELECT orchestrator_id FROM workflow_runs WHERE id = $1`, run).Scan(&orch); err != nil || orch == "" {
		t.Fatalf("orchestrator %q (%v)", orch, err)
	}
	const (
		sessOrch    = "8a000000-0000-4000-8000-000000000001"
		sessBuild   = "8a000000-0000-4000-8000-000000000002"
		sessChecker = "8a000000-0000-4000-8000-000000000003"
	)
	g.daemon.SetAgents(
		mixedAgent(orch, "", "claude", sessOrch, false),
		mixedAgent("builder-1", orch, "claude", sessBuild, false),
	)
	if code, msg := g.sockMove(run, orch, `{"move":"next","summary":"built it"}`); code != http.StatusOK {
		t.Fatalf("next into gate: %d %s", code, msg)
	}
	g.deliver()

	// Gate 1: a visible checker carrying a session reports a stale base-check through the real
	// agent socket -> 200 and sends the run back to step 0, preserving gate history & session.
	g.daemon.SetAgents(
		mixedAgent(orch, "", "claude", sessOrch, false),
		mixedAgent("builder-1", orch, "claude", sessBuild, true),
		mixedAgent("checker-1", orch, "claude", sessChecker, false),
	)
	stale := map[string]any{
		"move": "base-check",
		"base": map[string]any{
			"head":    strings.Repeat("a", 40),
			"base":    strings.Repeat("b", 40),
			"baseRef": "origin/main",
			"behind":  1,
			"renamed": []string{"a.go → b.go"},
			"stale":   true,
			"detail":  "stale: renamed a.go → b.go. Rebase it.",
		},
	}
	b, _ := json.Marshal(stale)
	code, msg := g.sockMove(run, "checker-1", string(b))
	status, _, step := g.run(run)
	if code != http.StatusOK || status != workflow.Running || step != 0 {
		t.Fatalf("stale base-check at gate: %d %s (status=%s step=%d), want 200 running step 0", code, msg, status, step)
	}

	// Archive checker-1 before Build moves next again.
	g.daemon.SetAgents(
		mixedAgent(orch, "", "claude", sessOrch, false),
		mixedAgent("builder-1", orch, "claude", sessBuild, true),
		mixedAgent("checker-1", orch, "claude", sessChecker, true),
	)
	if code, msg := g.sockMove(run, orch, `{"move":"next","summary":"rebased"}`); code != http.StatusOK {
		t.Fatalf("next back into gate: %d %s", code, msg)
	}
	g.deliver()

	// checker-1's first and only step record must be the gate record (step=1, step_kind='gate'),
	// with 0 verdicts, role 'other' (NOT 'builder'), and session recorded on Gate 1 (step=1).
	rows, err := g.d.Owner.Query(ctx, `SELECT step, step_kind FROM workflow_run_step_agents WHERE run_id = $1 AND agent_id = 'checker-1' ORDER BY step`, run)
	if err != nil {
		t.Fatal(err)
	}
	var checkerSteps []string
	for rows.Next() {
		var s int
		var k string
		if err := rows.Scan(&s, &k); err != nil {
			t.Fatal(err)
		}
		checkerSteps = append(checkerSteps, fmt.Sprintf("step=%d kind=%s", s, k))
	}
	rows.Close()
	if strings.Join(checkerSteps, ",") != "step=1 kind=gate" {
		t.Fatalf("checker-1 step records = %v, want [step=1 kind=gate]", checkerSteps)
	}
	var verdicts int
	if err := g.d.Owner.QueryRow(ctx, `SELECT count(*) FROM gate_attestations WHERE run_id = $1 AND agent_id = 'checker-1'`, run).Scan(&verdicts); err != nil || verdicts != 0 {
		t.Fatalf("checker-1 verdicts = %d (%v), want 0", verdicts, err)
	}
	var sessStep int
	if err := g.d.Owner.QueryRow(ctx, `SELECT step FROM run_agent_sessions WHERE run_id = $1 AND agent_id = 'checker-1'`, run).Scan(&sessStep); err != nil || sessStep != 1 {
		t.Fatalf("checker-1 run_agent_sessions.step = %d (%v), want 1", sessStep, err)
	}
	roleCode, roleRes := sqlPost(t, g.h, q(`SELECT role FROM run_agent_roles WHERE run_id = '`+run+`' AND agent_id = 'checker-1'`))
	if roleCode != http.StatusOK || len(roleRes.Rows) != 1 || rowText(roleRes.Rows[0]) != "other" {
		t.Fatalf("checker-1 run_agent_roles = (%d, %v, %s), want role 'other'", roleCode, roleRes.Rows, roleRes.Error)
	}

	// Old-runner compatibility: an unstamped stale base-check (no agent headers) still returns 200
	// and sends the run back to step 0.
	req := httptest.NewRequest(http.MethodPost, "/api/workflow-runs/"+run+"/moves", strings.NewReader(string(b)))
	req = req.WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+g.key)
	req.Header.Set(workflow.AgentHeader, "checker-old-runner")
	rec := httptest.NewRecorder()
	anon(g.h).ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("old-runner unstamped stale base-check: %d %s, want 200", rec.Code, rec.Body.String())
	}
	if _, _, step := g.run(run); step != 0 {
		t.Fatalf("step after old-runner stale base-check = %d, want 0", step)
	}

	// Re-enter the gate, then simulate a transient Paseo daemon failure when leaving via back:
	// leaving a gate skips recording gate-step agents instead of refusing with 409.
	if code, msg := g.sockMove(run, orch, `{"move":"next","summary":"rebased again"}`); code != http.StatusOK {
		t.Fatalf("next back into gate 2: %d %s", code, msg)
	}
	g.deliver()
	g.daemon.FailRequest("fetch_agents_request", "transient daemon error")
	if code, msg := g.sockMove(run, orch, `{"move":"back","step":"build","why":"needs tweak"}`); code != http.StatusOK {
		t.Fatalf("back out of gate while daemon unavailable: %d %s, want 200", code, msg)
	}
	if _, _, step := g.run(run); step != 0 {
		t.Fatalf("step after back from gate = %d, want 0", step)
	}
	// Leaving the work step while the daemon is unavailable still fails closed (409).
	if code, msg := g.sockMove(run, orch, `{"move":"next","summary":"built again"}`); code != http.StatusConflict {
		t.Fatalf("next out of work step while daemon unavailable: %d %s, want 409", code, msg)
	}
}
