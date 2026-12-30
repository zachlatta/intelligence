package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
)

// Gate attestations (README, V2 workflow runs; doc 04 §2.3 b). V2 runs only: a V1 run's gates need a
// review too, by its own rules (gate_reviews.go).
//
//   - Checks: entering a gate step, and leaving one at a commit with no checks yet, queues a
//     run_container_gate on the run's host: the runner runs the checks the repository declares in
//     .intelligence/gates.yaml (else the `make test` its AGENTS.md asks for) in the run's container,
//     on a scratch checkout of that commit, and each outcome becomes a gate_attestations row (kind
//     check) for the commit.
//   - Reviews: the gate's reviewer records its verdict with `intelligence workflow review`, a row of
//     kind review for the commit. The reviewer must be an agent of the run's container that did not
//     work on a build step: not the orchestrator, not an agent that existed when the run left a work
//     step (workflow_run_step_agents), and not one such an agent started.
//   - Leaving a gate step (next, skip or done) needs every required check passing at the run's
//     current HEAD and its latest review there passing. The run's HEAD and agents come from the
//     host, which adds them to the move in the run's agent socket (runner.HeadHeader,
//     runner.AgentsHeader); an agent cannot. A new commit has no attestations, so it blocks the move
//     until both are given again.

// RunnerReport is what the host's agent socket says about a V2 run on a move: its checkout's HEAD,
// its agents (HasAgents is false when it could not list them), and how many commits HEAD has that
// origin's base branch lacks and uncommitted changes the checkout has (HasDelivery is false unless
// it read both).
type RunnerReport struct {
	Head        string
	Agents      []runner.RunAgent
	HasAgents   bool
	Review      *runner.ReviewProof // what the host saw of this second review's call; nil for nothing
	Ahead       int
	Uncommitted int
	HasDelivery bool
	Committed   int64  // when HEAD was committed, a Unix time; 0 when the host did not say
	Landed      string // the newest commit made in the checkout that the base branch has as it is
}

type runnerReportKey struct{}

// WithRunnerReport attaches the host's report on a V2 run's move (from the agent socket's headers).
func WithRunnerReport(ctx context.Context, rep RunnerReport) context.Context {
	if !commitRe.MatchString(rep.Head) {
		rep.Head = ""
	}
	if rep.Head == "" || rep.Ahead < 0 || rep.Uncommitted < 0 {
		// The counts are about a HEAD: without one they say nothing.
		rep.Ahead, rep.Uncommitted, rep.HasDelivery = 0, 0, false
	}
	if !commitRe.MatchString(rep.Landed) {
		rep.Landed = ""
	}
	return context.WithValue(ctx, runnerReportKey{}, rep)
}

func runnerReportFrom(ctx context.Context) RunnerReport {
	rep, _ := ctx.Value(runnerReportKey{}).(RunnerReport)
	return rep
}

var commitRe = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

// gateTTL bounds a run_container_gate: every check's timeout together (runner.MaxGateTotal), and
// time to start.
const gateTTL = runner.MaxGateTotal + time.Hour

// maxGateAttempts is how many times a commit's checks may run (the first and two rechecks).
const maxGateAttempts = 3

// gatesApply reports whether r's current step is a gate whose leaving needs attestations: a V2 run
// with a repository (a run with none has no commit to check).
func gatesApply(r run) bool {
	return r.Runtime == RuntimeContainer && r.Repo != "" && r.Step >= 0 && r.Step < len(r.Def.Steps) && r.Def.Steps[r.Step].Kind == KindGate
}

func shortSha(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

// gateRun is the latest run of a commit's checks.
type gateRun struct {
	commandID string
	status    string // the command's: queued, sent, running, succeeded, failed, expired
	created   time.Time
	cmdErr    string
	attempts  int
	checks    []gateRow // its attestations, once recorded
}

type gateRow struct {
	name, result, logTail string
	required              bool
}

func (g *gateRun) finished() bool {
	return g.status == hostclient.CommandSucceeded || g.status == hostclient.CommandFailed || g.status == hostclient.CommandExpired
}

// passed is false until the outcomes are recorded; an optional check's failure does not count.
func (g *gateRun) passed() bool {
	if len(g.checks) == 0 {
		return false
	}
	for _, c := range g.checks {
		if c.required && c.result != runner.GatePass {
			return false
		}
	}
	return true
}

// latestGateRun is the latest run of run's checks at sha (either a standard gate check or a direct
// coding workflow's deterministic check), or nil.
func latestGateRun(ctx context.Context, tx pgx.Tx, runID, sha string) (*gateRun, error) {
	g := &gateRun{}
	err := tx.QueryRow(ctx, `SELECT id::text, status, created_at, error,
		(SELECT count(*) FROM commands c2 WHERE c2.kind IN ($3, $4) AND c2.args->>'runId' = $1 AND c2.args->>'sha' = $2)::int
		FROM commands WHERE kind IN ($3, $4) AND args->>'runId' = $1 AND args->>'sha' = $2
		ORDER BY created_at DESC, id DESC LIMIT 1`, runID, sha, hostclient.RunContainerGateKind, hostclient.RunContainerDirectCheckKind).Scan(&g.commandID, &g.status, &g.created, &g.cmdErr, &g.attempts)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `SELECT check_name, result, required, log_tail FROM gate_attestations WHERE command_id = $1 ORDER BY id`, g.commandID)
	if err != nil {
		return nil, err
	}
	g.checks, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (gateRow, error) {
		var c gateRow
		return c, row.Scan(&c.name, &c.result, &c.required, &c.logTail)
	})
	return g, err
}

// queueGate queues the run's checks at sha on its host, for step, asking which of the run's other
// reviewed and signed-off commits sha is an ordinary rebase of, and naming the checks that passed at sha
// before, which don't run again.
func (e *Engine) queueGate(ctx context.Context, tx pgx.Tx, r run, sha string, step int) error {
	rows, err := tx.Query(ctx, `SELECT sha FROM (
			SELECT sha, max(created_at) AS at FROM gate_attestations WHERE run_id = $1 AND kind = 'review' AND sha <> $2 GROUP BY sha
			UNION ALL
			SELECT sha, max(created_at) FROM signoff_reviews WHERE run_id = $1 AND sha IS NOT NULL AND sha <> $2 GROUP BY sha
		) c GROUP BY sha ORDER BY max(at) DESC LIMIT 50`, r.ID, sha)
	if err != nil {
		return err
	}
	reviewed, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	rows, err = tx.Query(ctx, `SELECT command FROM (
			SELECT DISTINCT ON (command) command, result FROM gate_attestations
			WHERE run_id = $1 AND sha = $2 AND kind = 'check' AND result <> 'skipped' AND command <> ''
			ORDER BY command, created_at DESC, id DESC) c
		WHERE result = 'pass' ORDER BY command`, r.ID, sha)
	if err != nil {
		return err
	}
	passed, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	args, err := json.Marshal(hostclient.RunContainerGateArgs{RunID: r.ID, Sha: sha, Step: step, Reviewed: reviewed, Passed: passed})
	if err != nil {
		return err
	}
	_, err = fleet.EnqueueTx(ctx, tx, r.Host, hostclient.RunContainerGateKind, args, gateTTL, e.Now())
	return err
}

// queueGateNow queues the checks in a transaction of their own, so they start even though the move
// that asked for them is refused. It writes nothing that references the run's row, which the
// move's transaction holds.
func (e *Engine) queueGateNow(ctx context.Context, r run, sha string, step int) error {
	return pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		g, err := latestGateRun(ctx, tx, r.ID, sha)
		if err != nil {
			return err
		}
		if g != nil && !g.finished() {
			return nil // another move queued them meanwhile
		}
		return e.queueGate(ctx, tx, r, sha, step)
	})
}

// enteringGate queues the checks at the run's HEAD as it enters gate step to, so they run while the
// gate's review does. It returns what the orchestrator should know about the gate.
func (e *Engine) enteringGate(ctx context.Context, tx pgx.Tx, r run, to int) (string, error) {
	if r.Runtime != RuntimeContainer || r.Repo == "" || r.Def.Steps[to].Kind != KindGate {
		return "", nil
	}
	// What leaving the gate needs is in the step's message (V2GateRule).
	head := runnerReportFrom(ctx).Head
	if head == "" {
		return "", nil // they start when the gate is left
	}
	g, err := latestGateRun(ctx, tx, r.ID, head)
	if err != nil {
		return "", err
	}
	if g == nil {
		if err := e.queueGate(ctx, tx, r, head, to); err != nil {
			return "", err
		}
		if err := e.event(ctx, tx, r, "gate_started", ptr(to), nil, "Mechanical checks started at "+shortSha(head)+"."); err != nil {
			return "", err
		}
	}
	return "\n\nThe mechanical checks have started at " + shortSha(head) + ".", nil
}

// waitForChecks is what an orchestrator does while a gate's checks run. Asking again every few minutes
// makes it read its whole conversation again each time.
const waitForChecks = "Do not run this move again meanwhile, set a timer or poll. Once this gate's review is in and only the checks are left, " +
	"end your turn: Intelligence sends you a message when they finish, or as soon as they failed."

// checksRunning is true of a run r whose gate's checks are queued or run on its host: it waits for tellChecksDone.
const checksRunning = `EXISTS (SELECT 1 FROM commands g WHERE g.kind='run_container_gate' AND g.args->>'runId'=r.id::text AND g.status IN ('queued','sent','running'))`

// tellChecksDone tells r's orchestrator that the checks of its gate step finished at sha, when that is what it waits
// for: they failed, or the gate's review passed there. Otherwise the reviewer is still at work, whose verdict brings
// the orchestrator back anyway. The land step is told too: when its review ran again, the checks do as well.
func (e *Engine) tellChecksDone(ctx context.Context, tx pgx.Tx, r run, step int, sha, verdict, results string) error {
	if !serviceCanTell(r) || r.Step != step || step >= len(r.Def.Steps) {
		return nil
	}
	landing := r.Def.Steps[step].ID == LandStepID
	if !landing && r.Def.Steps[step].Kind != KindGate {
		return nil
	}
	next, move := "This gate's review passed there too: run intelligence workflow next --run "+r.ID+" now.", "next"
	if landing {
		next, move = "The repeated review passed there too: run intelligence workflow land --run "+r.ID+" now.", "land"
	}
	if verdict == "passed" {
		var review string
		err := tx.QueryRow(ctx, `SELECT coalesce((SELECT result FROM gate_attestations WHERE run_id = $1 AND step = $2 AND sha = $3 AND kind = 'review'
			ORDER BY id DESC LIMIT 1), '')`, r.ID, step, sha).Scan(&review)
		if err != nil || review != runner.GatePass {
			return err
		}
	} else {
		next = "Run intelligence workflow " + move + " --run " + r.ID + " to read what failed and what to do about it."
	}
	if err := e.wakeForService(ctx, tx, &r, "Resumed: the gate's checks finished."); err != nil {
		return err
	}
	return e.sendInput(ctx, tx, r, "message", "The checks "+verdict, fmt.Sprintf("The mechanical checks at %s %s: %s. %s", shortSha(sha), verdict, results, next), nil)
}

// requireAttestations refuses leaving r's gate step (by m) unless its checks and review pass at its
// current HEAD.
func (e *Engine) requireAttestations(ctx context.Context, tx pgx.Tx, r run, m Move) error {
	head := runnerReportFrom(ctx).Head
	if head == "" {
		return conflict("Not moved: Intelligence could not read this V2 run's HEAD from its container, so its gate cannot be checked. " +
			"Make this move with `intelligence workflow` inside the run's container (through its agent socket), and try again.")
	}
	at := shortSha(head)
	g, err := latestGateRun(ctx, tx, r.ID, head)
	if err != nil {
		return err
	}
	recheck := g != nil && g.finished() && len(g.checks) > 0 && !g.passed() && m.Recheck
	switch {
	case g == nil, recheck, g.finished() && len(g.checks) == 0 && g.status != hostclient.CommandSucceeded:
		if g != nil && g.attempts >= maxGateAttempts {
			return conflict("Not moved: the mechanical checks at %s have run %d times and not passed. Fix them in a build step "+
				"(intelligence workflow back --run %s <step id> --why <what failed>), commit, and come back.", at, g.attempts, r.ID)
		}
		if err := e.queueGateNow(ctx, r, head, r.Step); err != nil {
			return err
		}
		what := "have started"
		if g != nil {
			what = "run again"
		}
		return conflict("Not moved: leaving this gate needs the mechanical checks (.intelligence/gates.yaml) passing at the run's current commit, %s, "+
			"and they %s there now. Carry on with the review. "+waitForChecks, at, what)
	case !g.finished() || len(g.checks) == 0:
		return conflict("Not moved: the mechanical checks at %s are still running (since %s). "+waitForChecks,
			at, g.created.UTC().Format(time.RFC3339))
	case !g.passed():
		var b strings.Builder
		fmt.Fprintf(&b, "Not moved: the mechanical checks at %s failed:\n", at)
		for _, c := range g.checks {
			if !c.required || c.result == runner.GatePass {
				continue
			}
			fmt.Fprintf(&b, "\n- %s: %s", c.name, c.result)
			if tail := lastLines(strings.TrimSpace(c.logTail), 15); tail != "" {
				fmt.Fprintf(&b, "\n\n```\n%s\n```\n", tail)
			}
		}
		fmt.Fprintf(&b, "\nSend the run back to its build step to fix them (intelligence workflow back --run %s <step id> --why <what failed>), "+
			"commit, and come back: they run again at the new commit.", r.ID)
		if g.attempts < maxGateAttempts {
			fmt.Fprintf(&b, " If a check failed for a reason outside the change (a flaky test), run next --recheck to run them again at this commit "+
				"(%d of %d runs used).", g.attempts, maxGateAttempts)
		}
		return conflict("%s", b.String())
	}
	var result, summary string
	err = tx.QueryRow(ctx, `SELECT result, log_tail FROM gate_attestations WHERE run_id = $1 AND step = $2 AND sha = $3 AND kind = 'review'
		ORDER BY id DESC LIMIT 1`, r.ID, r.Step, head).Scan(&result, &summary)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return conflict("Not moved: the mechanical checks pass at %s, but no review is recorded there for this gate. Have its reviewer, "+
			"a fresh sub-agent that did not work on a build step, record its verdict: intelligence workflow review --run %s pass|fail --summary <text>.", at, r.ID)
	case err != nil:
		return err
	case result != runner.GatePass:
		return conflict("Not moved: the review at %s failed: %s\n\nFix what it found in a build step "+
			"(intelligence workflow back --run %s <step id> --why <what it found>), commit, and come back.", at, strings.TrimSpace(summary), r.ID)
	}
	return nil
}

func lastLines(s string, n int) string {
	lines := strings.Split(s, "\n")
	if len(lines) > n {
		lines = append([]string{"…"}, lines[len(lines)-n:]...)
	}
	return strings.Join(lines, "\n")
}

// recordStepAgents keeps which of r's agents existed as it leaves a work or gate step (and when a
// review is recorded): work-step agents (step_kind = 'step') may not review the work, while
// gate-step agents (step_kind = 'gate') preserve first-step evidence and parent links without
// creating a verdict or conflating them with builders. Already-recorded archived agents are not
// re-recorded on later steps. A V2 run with a repository fails closed when leaving a work step
// without a validated agent list; on a gate step, a missing agent list skips recording instead of
// blocking the move (e.g. stale base-check sending the run back).
func recordStepAgents(ctx context.Context, tx pgx.Tx, r run) error {
	if r.Runtime != RuntimeContainer || r.Step < 0 || r.Step >= len(r.Def.Steps) {
		return nil
	}
	kind := r.Def.Steps[r.Step].Kind
	if kind != KindStep && kind != KindGate {
		return nil
	}
	rep := runnerReportFrom(ctx)
	if kind == KindStep && r.Repo != "" && !rep.HasAgents && !serviceMoveFrom(ctx) {
		// Without the complete validated list no builder would be recorded, and a
		// builder could then review its own work.
		return conflict("Not moved: Intelligence could not read this V2 run's agents from its container (its Paseo daemon did not answer or its agent inventory was invalid), " +
			"so it cannot record who worked on this step. Make this move with `intelligence workflow` inside the run's container " +
			"(through its agent socket), and try again in a minute.")
	}
	if !rep.HasAgents && kind == KindGate {
		return nil
	}
	stepKind := "step"
	if kind == KindGate {
		stepKind = "gate"
	}
	recorded := map[string]bool{}
	rows, err := tx.Query(ctx, `SELECT DISTINCT agent_id FROM workflow_run_step_agents WHERE run_id = $1`, r.ID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		recorded[id] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, a := range rep.Agents {
		// An agent already archived and recorded on an earlier step did not work on this later step.
		if a.Archived && recorded[a.ID] {
			continue
		}
		if _, err := tx.Exec(ctx, `INSERT INTO workflow_run_step_agents (run_id, account_id, step, agent_id, parent_id, step_kind)
			VALUES ($1, $2, $3, $4, $5, $6) ON CONFLICT DO NOTHING`, r.ID, r.Account, r.Step, a.ID, a.Parent, stepKind); err != nil {
			return err
		}
		recorded[a.ID] = true
	}
	if kind == KindStep && r.Orchestrator != "" {
		if _, err := tx.Exec(ctx, `INSERT INTO workflow_run_step_agents (run_id, account_id, step, agent_id, parent_id, step_kind)
			VALUES ($1, $2, $3, $4, '', 'step') ON CONFLICT DO NOTHING`, r.ID, r.Account, r.Step, r.Orchestrator); err != nil {
			return err
		}
	}
	return nil
}

// review records a gate's reviewer's verdict at the run's HEAD, refusing archived agents, agents
// without a continuous parent chain to the run's recorded orchestrator, agents with builder
// ancestry (even across an archived intermediate parent), and reviewers (or their descendants)
// that already supplied a verdict on a different gate in the same run. Verdict updates on the same
// gate and legitimate nested checkers are preserved.
func (e *Engine) review(ctx context.Context, tx pgx.Tx, r run, m Move) (string, error) {
	if r.Runtime != RuntimeContainer && onLandStep(r) {
		return e.landReview(ctx, tx, r, m) // land_rule.go
	}
	if r.Runtime != RuntimeContainer {
		return e.reviewV1(ctx, tx, r, m) // gate_reviews.go
	}
	if m.Gate != "" && (r.Step < 0 || r.Step >= len(r.Def.Steps) || r.Def.Steps[r.Step].ID != m.Gate) {
		return "", conflict("A V2 run's review is for the gate the run is at, and that is not %q: leave --gate out.", m.Gate)
	}
	var again *landApproval // the approval whose review a land asked for again (land_rule.go)
	if landApplies(r) {
		a, err := approvalToLand(ctx, tx, r.ID)
		if err != nil {
			return "", err
		}
		if a != nil && a.pending != 0 {
			again = a
		}
	}
	if again == nil && (r.Step < 0 || r.Step >= len(r.Def.Steps) || r.Def.Steps[r.Step].Kind != KindGate) {
		return "", conflict("A review is recorded during a gate step; this run is not at one.")
	}
	if r.Repo == "" {
		return "", conflict("This run has no repository: its gates need no review attestation.")
	}
	verdict := strings.TrimSpace(m.Verdict)
	if verdict != runner.GatePass && verdict != runner.GateFail {
		return "", bad("review needs a verdict: pass or fail.")
	}
	rep := runnerReportFrom(ctx)
	if rep.Head == "" || !rep.HasAgents {
		return "", conflict("Intelligence could not read this run's HEAD and agents from its container. Record the review with " +
			"`intelligence workflow review` inside the run's container (through its agent socket), and try again.")
	}
	reviewer := callerAgentIDFrom(ctx)
	if reviewer == "" {
		return "", bad("review needs the reviewing agent's id (PASEO_AGENT_ID): run it as the reviewing agent.")
	}
	if r.Orchestrator == "" {
		return "", forbidden("This run has no recorded orchestrator, so a review's ancestry cannot be verified.")
	}
	parents := map[string]string{}
	archived := map[string]bool{}
	for _, a := range rep.Agents {
		parents[a.ID] = a.Parent
		if a.Archived {
			archived[a.ID] = true
		}
	}
	if _, ok := parents[reviewer]; !ok {
		return "", forbidden("%s is not an agent of this run's container, so it cannot review the run.", reviewer)
	}
	if archived[reviewer] {
		return "", forbidden("%s is archived, so it cannot review the run: start a fresh sub-agent to review the work, and have it record its verdict.", reviewer)
	}
	if reviewer == r.Orchestrator {
		return "", forbidden("The orchestrator ran the build, so it cannot review it: start a fresh sub-agent to review the work, and have it record its verdict.")
	}
	worked := map[string]int{}
	rows, err := tx.Query(ctx, `SELECT agent_id, parent_id, step_kind, min(step) FROM workflow_run_step_agents WHERE run_id = $1 GROUP BY agent_id, parent_id, step_kind`, r.ID)
	if err != nil {
		return "", err
	}
	for rows.Next() {
		var id, parent, stepKind string
		var step int
		if err := rows.Scan(&id, &parent, &stepKind, &step); err != nil {
			rows.Close()
			return "", err
		}
		if stepKind == "step" {
			if prev, exists := worked[id]; !exists || step < prev {
				worked[id] = step
			}
		}
		if _, ok := parents[id]; !ok {
			parents[id] = parent
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return "", err
	}
	reviewedOtherGate := map[string]int{}
	rrows, err := tx.Query(ctx, `SELECT agent_id, min(step) FROM gate_attestations WHERE run_id = $1 AND kind = 'review' AND step <> $2 GROUP BY agent_id`, r.ID, r.Step)
	if err != nil {
		return "", err
	}
	for rrows.Next() {
		var id string
		var step int
		if err := rrows.Scan(&id, &step); err != nil {
			rrows.Close()
			return "", err
		}
		reviewedOtherGate[id] = step
	}
	rrows.Close()
	if err := rrows.Err(); err != nil {
		return "", err
	}
	stepTitle := func(i int) string {
		if i >= 0 && i < len(r.Def.Steps) {
			return fmt.Sprintf("step %d (%s)", i+1, r.Def.Steps[i].Title)
		}
		return fmt.Sprintf("step %d", i+1)
	}
	if step, ok := worked[reviewer]; ok {
		return "", forbidden("%s worked on %s, so it cannot review that work: start a fresh sub-agent to review it, and have it record its verdict.", reviewer, stepTitle(step))
	}
	if step, ok := reviewedOtherGate[reviewer]; ok {
		return "", forbidden("%s already reviewed %s, so it cannot review %s: start a fresh sub-agent for this gate, and have it record its verdict.", reviewer, stepTitle(step), stepTitle(r.Step))
	}
	// Require a continuous parent chain from reviewer to the run's recorded orchestrator: reject
	// missing parents, no parent, self-parents, cycles, builder ancestry (even across an archived
	// intermediate parent), and prior-gate reviewer ancestry.
	seen := map[string]bool{reviewer: true}
	for cur := reviewer; ; {
		parent := parents[cur]
		if parent == "" {
			return "", forbidden("%s has no parent linking it to the run's orchestrator, so it cannot review the run: "+
				"have the orchestrator start a fresh sub-agent for this gate.", reviewer)
		}
		if parent == cur {
			return "", forbidden("%s has an invalid self-parent chain, so it cannot review the run: "+
				"have the orchestrator start a fresh sub-agent for this gate.", reviewer)
		}
		if seen[parent] {
			return "", forbidden("%s has a cyclic parent chain, so it cannot review the run: "+
				"have the orchestrator start a fresh sub-agent for this gate.", reviewer)
		}
		if parent == r.Orchestrator {
			break
		}
		if _, known := parents[parent]; !known {
			return "", forbidden("%s's parent %s is not recorded in this run, so its ancestry cannot be verified: "+
				"have the orchestrator start a fresh sub-agent for this gate.", reviewer, parent)
		}
		if step, ok := worked[parent]; ok {
			return "", forbidden("%s was started by %s, which worked on %s, so it cannot review that work: "+
				"have the orchestrator start a fresh sub-agent to review it.", reviewer, parent, stepTitle(step))
		}
		if step, ok := reviewedOtherGate[parent]; ok {
			return "", forbidden("%s was started by %s, which already reviewed %s, so it cannot review %s: "+
				"have the orchestrator start a fresh sub-agent for this gate.", reviewer, parent, stepTitle(step), stepTitle(r.Step))
		}
		seen[parent] = true
		cur = parent
	}
	summary := strings.TrimSpace(m.Summary)
	if _, err := tx.Exec(ctx, `INSERT INTO gate_attestations (account_id, run_id, step, sha, kind, check_name, result, agent_id, log_tail)
		VALUES ($1, $2, $3, $4, 'review', 'review', $5, $6, $7)`, r.Account, r.ID, r.Step, rep.Head, verdict, reviewer, summary); err != nil {
		return "", err
	}
	if err := recordStepAgents(ctx, tx, r); err != nil {
		return "", err
	}
	text := fmt.Sprintf("Review at %s by %s: %s.", shortSha(rep.Head), reviewer, verdict)
	if summary != "" {
		text += " " + summary
	}
	if err := e.event(ctx, tx, r, "review", ptr(r.Step), nil, text); err != nil {
		return "", err
	}
	if again != nil {
		if verdict == runner.GatePass {
			// Its checks run at the reviewed commit, as they do for a gate.
			g, err := latestGateRun(ctx, tx, r.ID, rep.Head)
			if err != nil {
				return "", err
			}
			if g == nil {
				if err := e.queueGate(ctx, tx, r, rep.Head, r.Step); err != nil {
					return "", err
				}
			}
		}
		return e.finishLandReview(ctx, tx, r, *again, reviewer, rep.Head, m)
	}
	return fmt.Sprintf("Review recorded at %s: %s. It counts for this gate at this commit only; a new commit needs a new review. "+
		"Report your verdict to the orchestrator, then end your turn.", shortSha(rep.Head), verdict), nil
}

// gateCommandUpdated records a finished run_container_gate's outcomes as the commit's attestations.
func (e *Engine) gateCommandUpdated(ctx context.Context, c fleet.Command, res hostclient.CommandResult) error {
	if !c.Finished() {
		return nil
	}
	var a hostclient.RunContainerGateArgs
	if err := json.Unmarshal(c.Args, &a); err != nil || !uuidRe.MatchString(a.RunID) || !commitRe.MatchString(a.Sha) {
		return nil
	}
	return pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		r, err := scanRun(tx.QueryRow(ctx, runSelect+"WHERE r.id = $1 FOR UPDATE OF r", a.RunID))
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		type row struct {
			name, result, command, source, log string
			required                           bool
			exit                               *int
			ms                                 *int64
		}
		var out []row
		var g *runner.GateResult
		if res.RunContainer != nil {
			g = res.RunContainer.Gate
		}
		switch {
		case c.Status == hostclient.CommandSucceeded && g != nil && g.Head == a.Sha && len(g.Checks) == 0:
			out = append(out, row{name: "none", result: runner.GatePass, source: g.Source, required: true,
				log: "The repository declares no checks (" + runner.GatesFile + ") and its AGENTS.md runs no make test."})
		case c.Status == hostclient.CommandSucceeded && g != nil && g.Head == a.Sha:
			for _, o := range g.Checks {
				exit, ms := o.ExitCode, o.DurationMS
				out = append(out, row{name: o.Name, result: o.Result, command: o.Run, source: g.Source, log: o.Output, required: o.Required, exit: &exit, ms: &ms})
			}
		default:
			why := c.Error
			if why == "" {
				why = "the host reported no result"
			}
			if c.Status == hostclient.CommandExpired {
				why = "the host did not run the checks in time: " + why
			}
			out = append(out, row{name: "runner", result: runner.GateError, required: true, log: why})
		}
		// The reviewed commits git proved this one an ordinary rebase of, of those the gate was
		// asked about: what a land compares (landAttested).
		var rebaseOf []string
		if g != nil && g.Head == a.Sha {
			for _, sha := range g.RebaseOf {
				if commitRe.MatchString(sha) && sha != a.Sha && slices.Contains(a.Reviewed, sha) {
					rebaseOf = append(rebaseOf, sha)
				}
			}
		}
		var added int64
		var summary []string
		for _, o := range out {
			tag, err := tx.Exec(ctx, `INSERT INTO gate_attestations (account_id, run_id, step, sha, kind, check_name, result, required, command,
				source, exit_code, duration_ms, log_tail, command_id, rebase_of)
				VALUES ($1, $2, $3, $4, 'check', $5, $6, $7, $8, $9, $10, $11, $12, $13, $14) ON CONFLICT DO NOTHING`,
				r.Account, r.ID, a.Step, a.Sha, o.name, o.result, o.required, o.command, o.source, o.exit, o.ms, o.log, c.ID, rebaseOf)
			if err != nil {
				return err
			}
			added += tag.RowsAffected()
			summary = append(summary, o.name+" "+o.result)
		}
		if added == 0 {
			return nil // recorded already
		}
		observation := testAttempt{account: r.Account, run: r.ID, step: a.Step, id: c.ID, source: "gate"}
		if c.Status == hostclient.CommandSucceeded && g != nil && g.Head == a.Sha {
			observation.add(1, g.Checks)
			if len(g.Checks) == 0 {
				observation.checks = []runner.CheckEvidence{{Try: 1, Check: "none", Verdict: runner.GatePass, TestReport: runner.TestReport{State: "no_tests"}}}
			}
		} else {
			observation.add(1, []runner.GateOutcome{{Name: "runner", Result: runner.GateError}})
		}
		observation.save(ctx, tx)
		verdict := "passed"
		for _, o := range out {
			if o.required && o.result != runner.GatePass {
				verdict = "failed"
			}
		}
		if err := e.event(ctx, tx, r, "gate_checks", ptr(a.Step), nil,
			fmt.Sprintf("Mechanical checks at %s %s: %s.", shortSha(a.Sha), verdict, strings.Join(summary, ", "))); err != nil {
			return err
		}
		if err := e.tellChecksDone(ctx, tx, r, a.Step, a.Sha, verdict, strings.Join(summary, ", ")); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, fleet.NotifySQL, fleet.WorkflowRunTopic(r.ID))
		return err
	})
}
