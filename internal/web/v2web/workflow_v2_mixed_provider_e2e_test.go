package v2web

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// Synthetic session UUIDs for the mixed-provider 7-agent and 8-agent end-to-end tests.
const (
	mixSessLead     = "7a000000-0000-4000-8000-000000000001" // antigravity (Gemini plugin)
	mixSessBuilder  = "7a000000-0000-4000-8000-000000000002" // codex (archived rollout)
	mixSessRev1     = "7a000000-0000-4000-8000-000000000003" // claude
	mixSessRev2     = "7a000000-0000-4000-8000-000000000004" // codex
	mixSessRev3     = "7a000000-0000-4000-8000-000000000005" // antigravity (Gemini plugin)
	mixSessRev4     = "7a000000-0000-4000-8000-000000000006" // claude
	mixSessFinisher = "7a000000-0000-4000-8000-000000000007" // antigravity (Gemini plugin)
	mixSessHelper   = "7a000000-0000-4000-8000-000000000008" // claude (archived gate helper)
	mixSessUnrep    = "7a000000-0000-4000-8000-000000000099" // never reported by any agent
)

func mixedAgent(id, parent, provider, rawSession string, archived bool) map[string]any {
	var a map[string]any
	if archived {
		a = archivedRunAgent(id, parent)
	} else {
		a = runAgent(id, parent)
	}
	a["provider"] = provider
	if rawSession != "" {
		a["persistence"] = map[string]any{
			"sessionId": rawSession,
			"metadata":  map[string]any{"never": "copied"},
		}
	}
	return a
}

func pluginSession(uuid string) string {
	return `plugin:{"version":1,"data":{"sessionId":"` + uuid + `"}}`
}

func writeMixedTranscript(t *testing.T, home, provider, session string, archivedCodex bool) {
	t.Helper()
	w := func(rel, body string) {
		p := filepath.Join(home, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	switch provider {
	case "claude":
		w(".claude/projects/-work-app/"+session+".jsonl", `{"type":"user","session":"`+session+`"}`+"\n")
	case "codex":
		if archivedCodex {
			w(".codex/archived_sessions/rollout-2026-12-20T10-00-00-"+session+".jsonl", `{"type":"session_meta","id":"`+session+`"}`+"\n")
		} else {
			w(".codex/sessions/2026/12/20/rollout-2026-12-20T10-15-00-"+session+".jsonl", `{"type":"session_meta","id":"`+session+`"}`+"\n")
		}
	case "antigravity":
		w(".gemini/antigravity-cli/brain/"+session+"/.system_generated/logs/transcript_full.jsonl", `{"type":"user","session":"`+session+`"}`+"\n")
	default:
		t.Fatalf("unexpected provider %q", provider)
	}
}

// End-to-end mixed-provider 4-gate Factory Task run with 7 agents across Claude, Codex, and
// Gemini (Antigravity plugin): an archived builder, 4 short-lived reviewers (one per gate), an
// archived finisher, and a lead orchestrator. Verifies:
//   - Pre-transition session sync makes each of the 4 review reports visible in run_agent_sessions
//     on the exact gate step BEFORE its verdict is recorded.
//   - Submitted sessions and final delivered transcripts match all 7 expected agents (including
//     decoded native Gemini plugin sessions and archived Codex rollout transcripts).
//   - Missing, late, and conflicting gateway claims stay visible in gateway_request_agents and
//     reconcile totals in gateway_attribution_totals.
func TestV2MixedProviderSevenAgentEndToEnd(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	ctx := t.Context()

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

	d := v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo})
	d.Steps = append([]workflow.Step(nil), workflow.Starting.Steps...)
	stepOf := func(id string) int { return d.Index(id) }

	run := g.start(g.workflow("MixedFactory", d), "Add a contributor guide")
	g.pass()
	g.deliver()

	var orch string
	var acct int64
	if err := g.d.Owner.QueryRow(ctx, `SELECT orchestrator_id, account_id FROM workflow_runs WHERE id = $1`, run).Scan(&orch, &acct); err != nil || orch == "" {
		t.Fatalf("orchestrator %q (%v)", orch, err)
	}
	work := filepath.Join(g.state, strings.ReplaceAll(run, "-", "")[:12], "work", "app")
	home := filepath.Join(g.state, strings.ReplaceAll(run, "-", "")[:12], "work", "home")
	e2eGit(t, work, "pull", "-q", "--rebase", "origin", "main")

	moveOK := func(agent, body string) {
		t.Helper()
		code, msg := g.sockMove(run, agent, body)
		if code != http.StatusOK {
			t.Fatalf("%s %s: %d %s", agent, body, code, msg)
		}
	}

	// Step 0 (Build): Gemini lead + Codex builder that archives before next.
	writeMixedTranscript(t, home, "antigravity", mixSessLead, false)
	writeMixedTranscript(t, home, "codex", mixSessBuilder, true)
	roster := []map[string]any{
		mixedAgent(orch, "", "antigravity", pluginSession(mixSessLead), false),
		mixedAgent("builder-codex", orch, "codex", mixSessBuilder, true),
	}
	g.daemon.SetAgents(roster...)
	g.commit(work, "docs/guide.md", "# Guide\n\nMixed provider E2E.\n")
	moveOK(orch, `{"move":"next","summary":"built guide"}`)
	g.deliver()

	// Helper to assert that a reviewer's session row already existed on the gate's exact step
	// BEFORE the verdict row was created (first_seen_at <= gate_attestations.created_at and step == gateStep).
	assertReviewSessionBeforeVerdict := func(gateID, reviewer, wantProv, wantSess string) {
		t.Helper()
		wantStep := stepOf(gateID)
		var prov, sess string
		var step int
		var beforeVerdict bool
		err := g.d.Owner.QueryRow(ctx, `SELECT s.provider, s.session_id, s.step,
			(s.first_seen_at <= (SELECT min(a.created_at) FROM gate_attestations a
				WHERE a.run_id = s.run_id AND a.step = $3 AND a.kind = 'review' AND a.agent_id = s.agent_id))
			FROM run_agent_sessions s
			WHERE s.run_id = $1 AND s.agent_id = $2`, run, reviewer, wantStep).Scan(&prov, &sess, &step, &beforeVerdict)
		if err != nil {
			t.Fatalf("%s (%s): run_agent_sessions lookup: %v", gateID, reviewer, err)
		}
		if prov != wantProv || sess != wantSess || step != wantStep || !beforeVerdict {
			t.Fatalf("%s (%s): got (%s %s step=%d beforeVerdict=%v), want (%s %s step=%d true)",
				gateID, reviewer, prov, sess, step, beforeVerdict, wantProv, wantSess, wantStep)
		}
	}

	type gateSpec struct {
		id, reviewer, provider, uuid, raw string
	}
	gates := []gateSpec{
		{"meets", "reviewer-meets", "claude", mixSessRev1, mixSessRev1},
		{"fit", "reviewer-fit", "codex", mixSessRev2, mixSessRev2},
		{"main", "reviewer-main", "antigravity", mixSessRev3, pluginSession(mixSessRev3)},
		{"public", "reviewer-public", "claude", mixSessRev4, mixSessRev4},
	}

	for _, gs := range gates {
		writeMixedTranscript(t, home, gs.provider, gs.uuid, false)
		roster = append(roster, mixedAgent(gs.reviewer, orch, gs.provider, gs.raw, false))
		g.daemon.SetAgents(roster...)
		moveOK(gs.reviewer, `{"move":"review","verdict":"pass","summary":"Checked `+gs.id+`."}`)
		assertReviewSessionBeforeVerdict(gs.id, gs.reviewer, gs.provider, gs.uuid)
		// Short-lived reviewer archives immediately after recording its verdict.
		roster[len(roster)-1] = mixedAgent(gs.reviewer, orch, gs.provider, gs.raw, true)
		g.daemon.SetAgents(roster...)
		moveOK(orch, `{"move":"next","summary":"`+gs.id+` passed"}`)
		g.deliver()
	}

	// Land step: archived Gemini finisher runs and archives before finishing the run.
	writeMixedTranscript(t, home, "antigravity", mixSessFinisher, false)
	roster = append(roster, mixedAgent("finisher-agy", orch, "antigravity", pluginSession(mixSessFinisher), true))
	g.daemon.SetAgents(roster...)

	moveOK(orch, `{"move":"land"}`)
	g.deliverUntil("mixed run landed", func() bool { return g.landStatuses()["landed"] == 1 })
	g.seenLive(run)
	moveOK(orch, `{"move":"next","summary":"landed"}`)
	if status, _, _ := g.run(run); status != workflow.Succeeded {
		t.Fatalf("run status = %s, want succeeded", status)
	}
	g.deliver() // final removal + transcript copy

	// 1. Compare submitted sessions (run_agent_sessions) to all 7 expected agents and their first-seen steps.
	rows, err := g.d.Owner.Query(ctx, `SELECT agent_id, provider, session_id, step
		FROM run_agent_sessions WHERE run_id = $1 ORDER BY session_id`, run)
	if err != nil {
		t.Fatal(err)
	}
	var gotSessions []string
	for rows.Next() {
		var id, prov, sess string
		var step int
		if err := rows.Scan(&id, &prov, &sess, &step); err != nil {
			t.Fatal(err)
		}
		gotSessions = append(gotSessions, fmt.Sprintf("%s %s %s step=%d", id, prov, sess, step))
	}
	rows.Close()
	wantSessions := []string{
		fmt.Sprintf("%s antigravity %s step=%d", orch, mixSessLead, stepOf("build")),
		fmt.Sprintf("builder-codex codex %s step=%d", mixSessBuilder, stepOf("build")),
		fmt.Sprintf("reviewer-meets claude %s step=%d", mixSessRev1, stepOf("meets")),
		fmt.Sprintf("reviewer-fit codex %s step=%d", mixSessRev2, stepOf("fit")),
		fmt.Sprintf("reviewer-main antigravity %s step=%d", mixSessRev3, stepOf("main")),
		fmt.Sprintf("reviewer-public claude %s step=%d", mixSessRev4, stepOf("public")),
		fmt.Sprintf("finisher-agy antigravity %s step=%d", mixSessFinisher, stepOf(workflow.LandStepID)),
	}
	if strings.Join(gotSessions, "\n") != strings.Join(wantSessions, "\n") {
		t.Fatalf("submitted sessions mismatch\n got:\n%s\nwant:\n%s", strings.Join(gotSessions, "\n"), strings.Join(wantSessions, "\n"))
	}

	// 2. Compare final delivered transcripts (run_agent_transcripts) to all 7 expected sessions.
	trows, err := g.d.Owner.Query(ctx, `SELECT provider, client_session
		FROM run_agent_transcripts WHERE run_id = $1 ORDER BY client_session`, run)
	if err != nil {
		t.Fatal(err)
	}
	var gotLogs []string
	for trows.Next() {
		var prov, sess string
		if err := trows.Scan(&prov, &sess); err != nil {
			t.Fatal(err)
		}
		gotLogs = append(gotLogs, prov+" "+sess)
	}
	trows.Close()
	wantLogs := []string{
		"antigravity " + mixSessLead,
		"codex " + mixSessBuilder,
		"claude " + mixSessRev1,
		"codex " + mixSessRev2,
		"antigravity " + mixSessRev3,
		"claude " + mixSessRev4,
		"antigravity " + mixSessFinisher,
	}
	if strings.Join(gotLogs, "\n") != strings.Join(wantLogs, "\n") {
		t.Fatalf("delivered transcripts mismatch\n got:\n%s\nwant:\n%s", strings.Join(gotLogs, "\n"), strings.Join(wantLogs, "\n"))
	}

	// 3. Missing, late/unreported, and conflicting claims stay visible in gateway_request_agents.
	type gwClaim struct {
		provider, session, state string
	}
	claims := []gwClaim{
		{"claude", mixSessRev1, "uuid"},      // known reviewer
		{"codex", mixSessBuilder, "uuid"},    // known archived builder
		{"claude", "", "absent"},             // missing session
		{"claude", mixSessUnrep, "uuid"},     // late/unreported session
		{"claude", "", "conflicting"},        // conflicting session headers
		{"antigravity", mixSessLead, "uuid"}, // decoded Gemini plugin session
	}
	for i, c := range claims {
		if _, err := g.d.Owner.Exec(ctx, `INSERT INTO gateway_requests (account_id, run_id, host, provider, status, input_tokens, output_tokens,
			started_at, client_session, client_session_state)
			VALUES ($1, $2, 'host-a', $3, 200, 100, 10, now() + make_interval(secs => $4), $5, $6)`,
			acct, run, c.provider, i, c.session, c.state); err != nil {
			t.Fatal(err)
		}
	}
	code, res := sqlPost(t, g.h, q(`SELECT provider, client_session_state, agent_evidence, coalesce(agent_id, '-'), unknown_reason, session_in_transcripts
		FROM gateway_request_agents WHERE run_id = '`+run+`' ORDER BY request_id`))
	if code != http.StatusOK {
		t.Fatalf("gateway_request_agents: %d %s", code, res.Error)
	}
	var gotClaims []string
	for _, r := range res.Rows {
		gotClaims = append(gotClaims, rowText(r))
	}
	wantClaims := []string{
		"claude uuid guest_reported reviewer-meets  true",
		"codex uuid guest_reported builder-codex  true",
		"claude absent unknown - no_session false",
		"claude uuid unknown - session_not_reported false",
		"claude conflicting unknown - conflicting_sessions false",
		"antigravity uuid guest_reported " + orch + "  true",
	}
	if strings.Join(gotClaims, "\n") != strings.Join(wantClaims, "\n") {
		t.Fatalf("gateway_request_agents\n got:\n%s\nwant:\n%s", strings.Join(gotClaims, "\n"), strings.Join(wantClaims, "\n"))
	}
}

// Edge case (approved input b7579ff1): a first helper appears on a gate and archives without
// issuing a verdict, then a different valid checker gives the verdict. All 8 logs and sessions
// arrive; the archived gate helper gets reliable first-step evidence on the gate step
// (workflow_run_step_agents.step_kind = 'gate' and run_agent_sessions.step = gateStep), is NOT
// recorded only at the later land step, creates NO verdict in gate_attestations, and is NOT
// conflated with a builder in run_agent_roles. Session reports remain guest claims and never grant
// review eligibility or override the trusted host snapshot.
func TestV2ArchivedGateHelperEdgeCase(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	ctx := t.Context()

	seed := filepath.Join(t.TempDir(), "seed")
	e2eGit(t, filepath.Dir(seed), "clone", "-q", g.repo, seed)
	if err := os.MkdirAll(filepath.Join(seed, ".intelligence"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seed, runner.GatesFile), []byte("checks:\n"+
		"  - {name: readme, run: test -f README.md}\n"+
		"  - {name: public, run: '! git log --format=%B \"$INTELLIGENCE_LAND_RANGE\" | grep -q PRIVATE', public: true}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	e2eGit(t, seed, "add", ".")
	e2eGit(t, seed, "commit", "-q", "-m", "gates")
	e2eGit(t, seed, "push", "-q", "origin", "HEAD:main")

	d := v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo})
	d.Steps = append([]workflow.Step(nil), workflow.Starting.Steps...)
	stepOf := func(id string) int { return d.Index(id) }

	run := g.start(g.workflow("EightAgentHelper", d), "Add a helper-checked guide")
	g.pass()
	g.deliver()

	var orch string
	if err := g.d.Owner.QueryRow(ctx, `SELECT orchestrator_id FROM workflow_runs WHERE id = $1`, run).Scan(&orch); err != nil || orch == "" {
		t.Fatalf("orchestrator %q (%v)", orch, err)
	}
	work := filepath.Join(g.state, strings.ReplaceAll(run, "-", "")[:12], "work", "app")
	home := filepath.Join(g.state, strings.ReplaceAll(run, "-", "")[:12], "work", "home")
	e2eGit(t, work, "pull", "-q", "--rebase", "origin", "main")

	moveOK := func(agent, body string) {
		t.Helper()
		code, msg := g.sockMove(run, agent, body)
		if code != http.StatusOK {
			t.Fatalf("%s %s: %d %s", agent, body, code, msg)
		}
	}

	// Build step (step 0): lead + archived builder.
	writeMixedTranscript(t, home, "antigravity", mixSessLead, false)
	writeMixedTranscript(t, home, "codex", mixSessBuilder, true)
	roster := []map[string]any{
		mixedAgent(orch, "", "antigravity", pluginSession(mixSessLead), false),
		mixedAgent("builder-codex", orch, "codex", mixSessBuilder, true),
	}
	g.daemon.SetAgents(roster...)
	g.commit(work, "docs/guide.md", "# Guide\n\nHelper edge case.\n")
	moveOK(orch, `{"move":"next","summary":"built guide"}`)
	g.deliver()

	// Gate 1 (meets): first helper appears and archives WITHOUT a verdict; then a different valid
	// checker (reviewer-meets) gives the passing verdict.
	writeMixedTranscript(t, home, "claude", mixSessHelper, false)
	writeMixedTranscript(t, home, "claude", mixSessRev1, false)
	roster = append(roster,
		mixedAgent("gate-helper-1", orch, "claude", mixSessHelper, true),
		mixedAgent("reviewer-meets", orch, "claude", mixSessRev1, false),
	)
	g.daemon.SetAgents(roster...)
	// Archived gate helper itself cannot issue a review (403).
	if code, msg := g.sockMove(run, "gate-helper-1", `{"move":"review","verdict":"pass"}`); code != http.StatusForbidden {
		t.Fatalf("archived gate-helper-1 review: %d %s, want 403", code, msg)
	}
	moveOK("reviewer-meets", `{"move":"review","verdict":"pass","summary":"Checked meets."}`)
	roster[len(roster)-1] = mixedAgent("reviewer-meets", orch, "claude", mixSessRev1, true)
	g.daemon.SetAgents(roster...)
	moveOK(orch, `{"move":"next","summary":"meets passed"}`)
	g.deliver()

	// Remaining 3 gates (fit, main, public) with fresh short-lived reviewers.
	for _, gs := range []struct{ id, rev, prov, uuid, raw string }{
		{"fit", "reviewer-fit", "codex", mixSessRev2, mixSessRev2},
		{"main", "reviewer-main", "antigravity", mixSessRev3, pluginSession(mixSessRev3)},
		{"public", "reviewer-public", "claude", mixSessRev4, mixSessRev4},
	} {
		writeMixedTranscript(t, home, gs.prov, gs.uuid, false)
		roster = append(roster, mixedAgent(gs.rev, orch, gs.prov, gs.raw, false))
		g.daemon.SetAgents(roster...)
		moveOK(gs.rev, `{"move":"review","verdict":"pass","summary":"Checked `+gs.id+`."}`)
		roster[len(roster)-1] = mixedAgent(gs.rev, orch, gs.prov, gs.raw, true)
		g.daemon.SetAgents(roster...)
		moveOK(orch, `{"move":"next","summary":"`+gs.id+` passed"}`)
		g.deliver()
	}

	// Land step: archived finisher + land + finish.
	writeMixedTranscript(t, home, "antigravity", mixSessFinisher, false)
	roster = append(roster, mixedAgent("finisher-agy", orch, "antigravity", pluginSession(mixSessFinisher), true))
	g.daemon.SetAgents(roster...)
	moveOK(orch, `{"move":"land"}`)
	g.deliverUntil("8-agent run landed", func() bool { return g.landStatuses()["landed"] == 1 })
	g.seenLive(run)
	moveOK(orch, `{"move":"next","summary":"landed"}`)
	g.deliver()

	// All 8 sessions and all 8 transcripts arrived.
	var sessCount, logCount int
	if err := g.d.Owner.QueryRow(ctx, `SELECT count(*) FROM run_agent_sessions WHERE run_id = $1`, run).Scan(&sessCount); err != nil || sessCount != 8 {
		t.Fatalf("run_agent_sessions count = %d (%v), want 8", sessCount, err)
	}
	if err := g.d.Owner.QueryRow(ctx, `SELECT count(*) FROM run_agent_transcripts WHERE run_id = $1`, run).Scan(&logCount); err != nil || logCount != 8 {
		t.Fatalf("run_agent_transcripts count = %d (%v), want 8", logCount, err)
	}

	// Reliable first-step evidence for gate-helper-1:
	// 1. workflow_run_step_agents records it ONLY at Gate 1 (meets) with step_kind='gate', NOT at Land.
	rows, err := g.d.Owner.Query(ctx, `SELECT step, step_kind, parent_id FROM workflow_run_step_agents
		WHERE run_id = $1 AND agent_id = 'gate-helper-1' ORDER BY step`, run)
	if err != nil {
		t.Fatal(err)
	}
	var helperSteps []string
	for rows.Next() {
		var step int
		var kind, parent string
		if err := rows.Scan(&step, &kind, &parent); err != nil {
			t.Fatal(err)
		}
		helperSteps = append(helperSteps, fmt.Sprintf("step=%d kind=%s parent=%s", step, kind, parent))
	}
	rows.Close()
	wantHelper := []string{fmt.Sprintf("step=%d kind=gate parent=%s", stepOf("meets"), orch)}
	if !slices.Equal(helperSteps, wantHelper) {
		t.Fatalf("gate-helper-1 step records = %v, want %v", helperSteps, wantHelper)
	}

	// 2. run_agent_sessions first-seen step is Gate 1 (meets).
	var sessStep int
	if err := g.d.Owner.QueryRow(ctx, `SELECT step FROM run_agent_sessions WHERE run_id = $1 AND agent_id = 'gate-helper-1'`, run).Scan(&sessStep); err != nil || sessStep != stepOf("meets") {
		t.Fatalf("gate-helper-1 run_agent_sessions.step = %d (%v), want %d", sessStep, err, stepOf("meets"))
	}

	// 3. No verdict created for gate-helper-1 in gate_attestations.
	var helperVerdicts int
	if err := g.d.Owner.QueryRow(ctx, `SELECT count(*) FROM gate_attestations WHERE run_id = $1 AND agent_id = 'gate-helper-1'`, run).Scan(&helperVerdicts); err != nil || helperVerdicts != 0 {
		t.Fatalf("gate-helper-1 verdicts = %d (%v), want 0", helperVerdicts, err)
	}

	// 4. Final run_agent_roles view AFTER land and run completion for all 8 agents:
	// gate-helper-1 must stay 'other' (NOT silently relabeled as 'builder' after land).
	if status, _, _ := g.run(run); status != workflow.Succeeded {
		t.Fatalf("run status after land = %s, want succeeded", status)
	}
	code, res := sqlPost(t, g.h, q(`SELECT agent_id, role FROM run_agent_roles WHERE run_id = '`+run+`' ORDER BY agent_id`))
	if code != http.StatusOK {
		t.Fatalf("run_agent_roles: %d %s", code, res.Error)
	}
	var roles []string
	for _, r := range res.Rows {
		roles = append(roles, rowText(r))
	}
	wantRoles := []string{
		"builder-codex builder",
		"finisher-agy builder",
		"gate-helper-1 other",
		orch + " orchestrator",
		"reviewer-fit reviewer",
		"reviewer-main reviewer",
		"reviewer-meets reviewer",
		"reviewer-public reviewer",
	}
	slices.Sort(wantRoles)
	if !slices.Equal(roles, wantRoles) {
		t.Fatalf("final run_agent_roles after land\n got: %v\nwant: %v", roles, wantRoles)
	}
}
