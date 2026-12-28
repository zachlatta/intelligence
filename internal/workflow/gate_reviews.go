package workflow

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/runner"
)

// Gate verdicts of V1 runs (docs/workflows.md, Gate verdicts (V1)). A V1 run leaves a gate forward (next, skip
// or done) only on a passing verdict for that run, that gate and the exact work: the V2 review
// record (gate_attestations, kind review), made with the same intelligence workflow review.
//
//   - The work is the commit checked out in the run's worktree, or, for a run with no commits of its
//     own, the text of its report. The CLI reads it (cli/gate_work_cli.go); any change to it ends a verdict.
//   - The reviewer is judged by what the host reports about the run's agents, never by what a
//     summary says: not the orchestrator, not an agent that worked on the run at a step that is no
//     gate (a sign-off step too: a change it asks for is made there), and not one such an agent
//     started (reviewCase). It is judged as it records the verdict and again as the run leaves the
//     gate on it, by when the host may have reported more.
//   - A failed verdict sends the run back to its build step, and stands on that work: the gate needs a
//     new verdict on changed work, whatever anyone answers the run meanwhile.
//   - Runs created before the rule was live, or while the setting was off, are not held to it
//     (workflow_runs.gate_reviews); the setting (gate_review_settings) turns it off at the next move.

// V1GateRule is appended to each gate of a V1 run held to verdicts, so saved workflows get it too.
const V1GateRule = "Gate verdict: leaving this gate forward (next, skip or done, also when the instructions above let you skip it) needs a passing verdict recorded for this gate on the run's exact work. " +
	"The gate's reviewer records its own, from this run's worktree with everything committed: intelligence workflow review --run {{run}} --gate {{gate}} pass|fail --summary '<what it checked and found>'. " +
	"When the run has no commits of its own (a report, an investigation, a plan), the verdict is on the report's text: the reviewer adds --report <file>, and so do you on next. " +
	"The reviewer is a fresh sub-agent that you start: Intelligence refuses you, any agent that worked at a step that is no gate, and any agent one of those started, by what the host reports. " +
	"Any change to the work after the verdict (a commit, a rebase, an edit of the report) needs a new verdict, so make a small fix or a rebase this gate allows first, and have the final work reviewed. " +
	"A fail sends the run back to its build step by itself, with the finding: record one only when work must go back. " +
	"A review may start before the run reaches its gate; it counts if it names that gate and the work has not changed since. " +
	"Pass the reviewer this rule and its exact command; review is the one workflow command it runs. A refused next says what is missing."

// V1ReviewerContract follows "Only the orchestrator moves the run." in such a run's contract.
const V1ReviewerContract = "A gate's reviewer also records its own verdict with intelligence workflow review."

// Why a gate was left with no verdict asked for (gate_passes.unchecked).
const (
	uncheckedOff       = "the setting for gate verdicts was off"
	uncheckedOldClient = "the host's client was too old to say what the work was"
)

// lateReport is how long an agent may take to end an earlier turn once a step has begun: a checker
// whose fail sent the run back is still in its own. One from before that was active later than this
// worked on the step. One active within it did if the work had changed by then (reviewCase.workedAt).
const lateReport = 2 * time.Minute

// GateReviewsEnforced says whether account's V1 gates need verdicts: so until its owner turns it off.
func GateReviewsEnforced(ctx context.Context, q interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}, account int64) (bool, error) {
	on := true
	err := q.QueryRow(ctx, `SELECT coalesce((SELECT enforced FROM gate_review_settings WHERE account_id = $1), true)`, account).Scan(&on)
	return on, err
}

// SetGateReviews turns the rule on or off for account, by its owner, and records the change.
func (e *Engine) SetGateReviews(ctx context.Context, account int64, by string, on bool) error {
	return pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO gate_review_settings (account_id, updated_at) VALUES ($1, $2) ON CONFLICT DO NOTHING`, account, e.Now()); err != nil {
			return err
		}
		var was bool
		if err := tx.QueryRow(ctx, `SELECT enforced FROM gate_review_settings WHERE account_id = $1 FOR UPDATE`, account).Scan(&was); err != nil {
			return err
		}
		if was == on {
			return nil
		}
		if _, err := tx.Exec(ctx, `UPDATE gate_review_settings SET enforced = $2, updated_by = $3, updated_at = $4 WHERE account_id = $1`, account, on, by, e.Now()); err != nil {
			return err
		}
		return audit.RecordTx(ctx, tx, audit.Entry{
			CreatedAt: e.Now(), AccountID: audit.AccountID(account), Action: "gate_reviews.update", ObjectType: "gate_reviews", ObjectID: "gate_review_settings",
			Summary: map[string]any{"before": map[string]any{"enforced": was}, "after": map[string]any{"enforced": on}, "changed_fields": []string{"enforced"}},
		})
	})
}

// holdToGateReviews marks r, just created, as one whose gates need verdicts, unless the setting is off.
func holdToGateReviews(ctx context.Context, tx pgx.Tx, r run) error {
	_, err := tx.Exec(ctx, `UPDATE workflow_runs SET gate_reviews = true WHERE id = $1 AND runtime = $2
		AND coalesce((SELECT enforced FROM gate_review_settings WHERE account_id = $3), true)`, r.ID, RuntimePaseo, r.Account)
	return err
}

// gateReviews says whether r was created under the rule (held), and whether it applies now (on).
func gateReviews(ctx context.Context, tx pgx.Tx, r run) (held, on bool, err error) {
	if r.Runtime == RuntimeContainer {
		return false, false, nil
	}
	if err := tx.QueryRow(ctx, `SELECT gate_reviews FROM workflow_runs WHERE id = $1`, r.ID).Scan(&held); err != nil || !held {
		return false, false, err
	}
	on, err = GateReviewsEnforced(ctx, tx, r.Account)
	return held, on, err
}

// hostAgent is one of a run's agents as its host reports it.
type hostAgent struct {
	ID, Title, Parent string
	Created, Active   time.Time // when it was started, and last did something
	Live              bool      // still on the run's host
}

type stepEntry struct {
	Step int
	At   time.Time
}

// reviewCase is what the server knows when an agent records a verdict on a V1 run.
type reviewCase struct {
	Def          Definition
	Orchestrator string
	Started      time.Time              // when the run was created
	Agents       map[string]hostAgent   // its agents, by id
	Worked       map[string]int         // agents recorded as they worked at a step that is no gate, and which
	Brief        map[string][]time.Time // when agents were last active in steps they were there before, within lateReport
	Entries      []stepEntry            // the steps the run entered, in order
	WorkDone     time.Time              // when the work under review was last changed; zero when unknown
	Changes      []time.Time            // each time it is known to have changed, for a commit
}

// worked is the step a worked on, if any; checking at a gate is not working. An agent started after
// the work was last changed did none of it, whichever step the run was on: that is a review begun
// before its gate. Work has whole seconds only, so one started in the same second counts as there before.
func (c reviewCase) worked(a hostAgent) (step int, ok bool) {
	if !c.WorkDone.IsZero() && !a.Created.Before(c.WorkDone.Add(time.Second)) {
		return 0, false
	}
	if step, ok := c.Worked[a.ID]; ok {
		return step, true
	}
	for _, at := range append(slices.Clone(c.Brief[a.ID]), a.Active) {
		if step, ok := c.workedAt(at); ok {
			return step, true
		}
	}
	for _, v := range c.Entries { // the step the run was on as a started; the first, before any
		if v.At.After(a.Created) {
			break
		}
		step = v.Step
	}
	return step, step < len(c.Def.Steps) && c.Def.Steps[step].Kind != KindGate
}

// workedAt is the step an agent from before it worked on, being active at, if any: a step that is no
// gate, once an earlier turn is surely over (lateReport) or the work has changed in the step. A
// report shows its last change only, so one changed since the step began counts as changed by then.
func (c reviewCase) workedAt(at time.Time) (step int, ok bool) {
	var since time.Time
	for _, v := range c.Entries {
		if v.At.After(at) {
			break
		}
		step, since = v.Step, v.At
	}
	if since.IsZero() || step >= len(c.Def.Steps) || c.Def.Steps[step].Kind == KindGate {
		return 0, false // before the run's first move, when an agent was started says it all
	}
	began := since.Truncate(time.Second)
	changed := c.Changes == nil && !c.WorkDone.Before(began)
	for _, t := range c.Changes {
		changed = changed || (!t.Before(began) && !t.After(at))
	}
	return step, changed || at.After(since.Add(lateReport))
}

const startFresh = "Have the orchestrator start a fresh sub-agent to review the work, and have that agent record its own verdict."

// refusal is why reviewer may not review the run's work, "" when it may.
func (c reviewCase) refusal(reviewer string) string {
	a, ok := c.Agents[reviewer]
	switch {
	case reviewer == c.Orchestrator:
		return "The orchestrator runs the work, so it cannot review it. " + startFresh
	case !ok || a.Created.IsZero():
		return fmt.Sprintf("The run's host has not reported agent %s as one of this run's agents. If it was just started, run this again in a minute. Otherwise: %s", reviewer, startFresh)
	case !a.Live:
		return fmt.Sprintf("Agent %s is archived. %s", reviewer, startFresh)
	case a.Created.Before(c.Started):
		return fmt.Sprintf("Agent %s is from before this run, so what it worked on is not known. %s", reviewer, startFresh)
	}
	if how := c.builder(reviewer); how != "" {
		return fmt.Sprintf("%s, so it cannot review that work. %s", how, startFresh)
	}
	seen := map[string]bool{reviewer: true}
	for a.Parent != c.Orchestrator {
		parent, ok := c.Agents[a.Parent]
		if !ok || seen[parent.ID] {
			return fmt.Sprintf("The host's report does not link agent %s to this run's orchestrator, so who started it is not known. %s", reviewer, startFresh)
		}
		seen[parent.ID] = true
		a = parent
	}
	return ""
}

// builder says how reviewer has to do with the run's work, "" when it does not: it worked on a step,
// or an agent that led to it did. An orchestrator, which nothing started, is no such agent: after a
// move to another machine, one from before is recorded as a worker and started the checkers there.
func (c reviewCase) builder(reviewer string) string {
	a, ok := c.Agents[reviewer]
	if !ok {
		return ""
	}
	if step, ok := c.worked(a); ok {
		return fmt.Sprintf("Agent %s worked on step %d (%s)", reviewer, step+1, c.Def.Steps[step].Title)
	}
	for seen := map[string]bool{reviewer: true}; a.Parent != c.Orchestrator; seen[a.ID] = true {
		if a, ok = c.Agents[a.Parent]; !ok || a.Parent == "" || seen[a.ID] {
			return ""
		}
		if step, ok := c.worked(a); ok {
			return fmt.Sprintf("Agent %s was started by %s, which worked on step %d (%s)", reviewer, a.ID, step+1, c.Def.Steps[step].Title)
		}
	}
	return ""
}

func (e *Engine) readReviewCase(ctx context.Context, tx pgx.Tx, r run, w boundWork) (reviewCase, error) {
	c := reviewCase{Def: r.Def, Orchestrator: r.Orchestrator, WorkDone: w.done, Changes: w.changes, Agents: map[string]hostAgent{}, Worked: map[string]int{}, Brief: map[string][]time.Time{}}
	if err := tx.QueryRow(ctx, `SELECT created_at FROM workflow_runs WHERE id = $1`, r.ID).Scan(&c.Started); err != nil {
		return c, err
	}
	// What the host last reported, kept with the run as its reports are.
	if err := fleet.CaptureWorkflowAgents(ctx, tx, r.Host, r.ID, e.Now()); err != nil {
		return c, err
	}
	rows, err := tx.Query(ctx, `SELECT h.agent_id, coalesce(s.title, ''), coalesce(s.parent_id, ''), coalesce(s.created_at, 'epoch'), coalesce(s.updated_at, 'epoch'),
			h.host = $2 AND EXISTS (SELECT 1 FROM agents a WHERE a.host = h.host AND a.id = h.agent_id)
		FROM workflow_run_agents h CROSS JOIN LATERAL jsonb_populate_record(NULL::agents, h.agent) s WHERE h.run_id = $1`, r.ID, r.Host)
	if err != nil {
		return c, err
	}
	agents, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (hostAgent, error) {
		var a hostAgent
		err := row.Scan(&a.ID, &a.Title, &a.Parent, &a.Created, &a.Active, &a.Live)
		if a.Created.Unix() == 0 {
			a.Created = time.Time{}
		}
		return a, err
	})
	if err != nil {
		return c, err
	}
	for _, a := range agents {
		c.Agents[a.ID] = a
	}
	rows, err = tx.Query(ctx, `SELECT agent_id, step, brief FROM workflow_run_step_agents WHERE run_id = $1 AND step_kind = 'step' ORDER BY step DESC`, r.ID)
	if err != nil {
		return c, err
	}
	var id string
	var step int
	var brief []time.Time
	if _, err := pgx.ForEachRow(rows, []any{&id, &step, &brief}, func() error {
		if brief == nil {
			c.Worked[id] = step
		}
		c.Brief[id] = append(c.Brief[id], brief...)
		return nil
	}); err != nil {
		return c, err
	}
	if r.Def.Steps[r.Step].Kind != KindGate { // the step it is on has recorded none yet (recordWorkers)
		rows, err = tx.Query(ctx, `SELECT agent_id FROM (`+visitWorkers+`) w WHERE brief IS NULL`, r.ID, r.Host, r.Orchestrator, lateReport)
		if err != nil {
			return c, err
		}
		if _, err := pgx.ForEachRow(rows, []any{&id}, func() error {
			if _, ok := c.Worked[id]; !ok {
				c.Worked[id] = r.Step
			}
			return nil
		}); err != nil {
			return c, err
		}
	}
	// Not workflow_run_step_visits: it counts a run that starts again on another machine as at step 0.
	rows, err = tx.Query(ctx, `SELECT to_step, at FROM workflow_run_events WHERE run_id = $1 AND kind IN ('next', 'skip', 'back') AND to_step IS NOT NULL ORDER BY id`, r.ID)
	if err != nil {
		return c, err
	}
	c.Entries, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (stepEntry, error) {
		var v stepEntry
		return v, row.Scan(&v.Step, &v.At)
	})
	return c, err
}

// visitWorkers are the agents of run $1 on host $2 that worked during its current visit to its step:
// those started during it, those from before that were active in it, and the orchestrator $3. brief is
// when one from before was last active, if that was within $4 (lateReport) and it has ended its turn:
// whether it worked is for the work to show (reviewCase.workedAt).
const visitWorkers = `SELECT h.agent_id, coalesce(h.agent->>'parent_id', '') AS parent_id,
		CASE WHEN h.agent_id <> $3 AND (h.agent->>'created_at')::timestamptz < visit.since AND h.agent->>'status' <> 'running'
			AND (h.agent->>'updated_at')::timestamptz <= visit.since + $4::interval THEN ARRAY[(h.agent->>'updated_at')::timestamptz] END AS brief
	FROM workflow_run_agents h, (SELECT coalesce(max(at), 'epoch') AS since FROM workflow_run_events
		WHERE run_id = $1 AND kind IN ('next', 'skip', 'back') AND to_step IS NOT NULL) visit
	WHERE h.run_id = $1 AND h.host = $2 AND (h.agent_id = $3 OR (h.agent->>'created_at')::timestamptz >= visit.since
		OR h.agent->>'status' = 'running' OR (h.agent->>'updated_at')::timestamptz >= visit.since)`

// recordWorkers keeps which of a V1 run's agents worked on the step it leaves, unless that is a gate:
// those started during this visit, those from before that were active in it (a checker given a fix to
// make), and the orchestrator. An agent the host reports later is judged by when it was started (reviewCase).
func (e *Engine) recordWorkers(ctx context.Context, tx pgx.Tx, r run) error {
	if r.Step < 0 || r.Step >= len(r.Def.Steps) || r.Def.Steps[r.Step].Kind == KindGate {
		return nil
	}
	if held, _, err := gateReviews(ctx, tx, r); err != nil || !held {
		return err
	}
	if err := fleet.CaptureWorkflowAgents(ctx, tx, r.Host, r.ID, e.Now()); err != nil {
		return err
	}
	// An agent that worked in one visit stays a worker; an array joined to NULL would keep the array.
	_, err := tx.Exec(ctx, `INSERT INTO workflow_run_step_agents AS was (run_id, account_id, step, agent_id, parent_id, step_kind, brief)
		SELECT $1, $5, $6, agent_id, parent_id, 'step', brief FROM (`+visitWorkers+`) w
		ON CONFLICT (run_id, step, agent_id) DO UPDATE
			SET brief = CASE WHEN excluded.brief IS NOT NULL THEN was.brief || excluded.brief END WHERE was.brief IS NOT NULL`,
		r.ID, r.Host, r.Orchestrator, lateReport, r.Account, r.Step)
	return err
}

// verdict is a gate's latest recorded one on some work.
type verdict struct {
	id                     int64
	result, agent, summary string
	work, sha, report      string
}

// on says what the verdict is about, in words.
func (v verdict) on() string {
	if v.work == workReport {
		return fmt.Sprintf("report %s (%s)", v.report, shortSha(v.sha))
	}
	return "commit " + shortSha(v.sha)
}

// latestVerdict is the newest verdict for r's gate step on w, or on any work when w is nil; nil when none.
func latestVerdict(ctx context.Context, tx pgx.Tx, r run, step int, w *boundWork) (*verdict, error) {
	kind, sha := "", ""
	if w != nil {
		kind, sha = w.kind, w.sha
	}
	var v verdict
	err := tx.QueryRow(ctx, `SELECT id, result, agent_id, log_tail, work, sha, report_name FROM gate_attestations
		WHERE run_id = $1 AND step = $2 AND kind = 'review' AND ($3 = '' OR (work = $3 AND sha = $4)) ORDER BY id DESC LIMIT 1`, r.ID, step, kind, sha).
		Scan(&v.id, &v.result, &v.agent, &v.summary, &v.work, &v.sha, &v.report)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &v, err
}

// gateReviewCommand is the exact command a reviewer of r's gate records its verdict with.
func gateReviewCommand(r run, gate Step, report string) string {
	cmd := fmt.Sprintf("intelligence workflow review --run %s --gate %s pass|fail --summary '<what it checked and found>'", r.ID, gate.ID)
	if report != "" {
		cmd += " --report " + reportArg(report)
	}
	return cmd
}

var plainPathRe = regexp.MustCompile(`^[A-Za-z0-9._/~-]+$`)

// reportArg is a report's name as a command takes it.
func reportArg(name string) string {
	if name == "" {
		return "<file>"
	}
	if plainPathRe.MatchString(name) {
		return name
	}
	return shellQuote(name)
}

// backCommand is the exact command that sends r back from gate step to its build step.
func backCommand(r run, gate int) string {
	to := "<step id>"
	if i := buildStepBefore(r.Def, gate); i >= 0 {
		to = r.Def.Steps[i].ID
	}
	return fmt.Sprintf("intelligence workflow back --run %s %s --why '<what must change>'", r.ID, to)
}

// workDirectory is r's worktree on its host, as the host reports it; "" when not known.
func workDirectory(ctx context.Context, tx pgx.Tx, r run) (string, error) {
	var dir string
	err := tx.QueryRow(ctx, `SELECT coalesce((SELECT directory FROM workspaces WHERE host = $1 AND id = $2), '')`, r.Host, r.WorkspaceID).Scan(&dir)
	return dir, err
}

// requireVerdict refuses m, which leaves a V1 run's gate forward, unless a passing verdict on the
// run's exact work is recorded for the gate, and records which verdict it left on.
func (e *Engine) requireVerdict(ctx context.Context, tx pgx.Tx, r run, m Move) error {
	if r.Step < 0 || r.Step >= len(r.Def.Steps) || r.Def.Steps[r.Step].Kind != KindGate {
		return nil
	}
	held, on, err := gateReviews(ctx, tx, r)
	if err != nil || !held {
		return err
	}
	pass := func(attestation *int64, unchecked string) error {
		_, err := tx.Exec(ctx, `INSERT INTO gate_passes (account_id, run_id, step, attestation_id, unchecked, passed_at) VALUES ($1, $2, $3, $4, $5, $6)`,
			r.Account, r.ID, r.Step, attestation, unchecked, e.Now())
		return err
	}
	if !on {
		return pass(nil, uncheckedOff)
	}
	if m.Work == nil {
		return pass(nil, uncheckedOldClient) // hosts update themselves: a run must not wait for that
	}
	gate := r.Def.Steps[r.Step]
	dir, err := workDirectory(ctx, tx, r)
	if err != nil {
		return err
	}
	// The worktree's own name is the run's, so its base name tells it from any other checkout, also
	// where the host reports it through a symlink.
	if r.Repo != "" && dir != "" && filepath.Base(m.Work.Dir) != filepath.Base(dir) {
		return conflict("Not moved: this gate checks the work in the run's own worktree, and this was run somewhere else. Run it again in %s.", dir)
	}
	last, err := latestVerdict(ctx, tx, r, r.Step, nil)
	if err != nil {
		return err
	}
	w, why := m.Work.bind()
	if why != "" {
		if last != nil && last.work == workReport && m.Work.Report == "" {
			why += fmt.Sprintf(" The last verdict is on %s: intelligence workflow %s --run %s --report %s.", last.on(), m.Move, r.ID, reportArg(last.report))
		}
		return conflict("Not moved: %s", why)
	}
	// The commit a release takes as having passed here (recordGateHead) is the one that is checked.
	if m.Change != nil && m.Change.Head != m.Work.Head {
		return conflict("Not moved: this move names two different commits, %q as the work and %q as the change. A commit made while it was read does that: run it again.",
			shortSha(m.Work.Head), shortSha(m.Change.Head))
	}
	v, err := latestVerdict(ctx, tx, r, r.Step, &w)
	if err != nil {
		return err
	}
	fresh := fmt.Sprintf("Have a fresh sub-agent, one that did none of the work, review it and record its verdict from the run's worktree: %s. Then run this again.", gateReviewCommand(r, gate, w.report))
	switch {
	case v == nil && last == nil:
		return conflict("Not moved: no verdict is recorded for gate %s (%s) on the run's work, %s. %s", gate.ID, gate.Title, w.on(), fresh)
	case v == nil:
		return conflict("Not moved: the work changed since the last verdict for gate %s (%s), which is on %s; the work is now %s. %s", gate.ID, gate.Title, last.on(), w.on(), fresh)
	case v.result != runner.GatePass:
		return conflict("Not moved: the review of %s failed: %s\n\nSend the run back and have the work changed: %s. Then the changed work needs a new verdict. "+
			"No answer or approval replaces that. A finding the owner accepts as it is needs a change that records so, for a fresh reviewer to pass.",
			w.on(), v.summary, backCommand(r, r.Step))
	}
	c, err := e.readReviewCase(ctx, tx, r, w)
	if err != nil {
		return err
	}
	if how := c.builder(v.agent); how != "" {
		return conflict("Not moved: the verdict on %s does not count. %s, as the host has reported since. %s", w.on(), how, fresh)
	}
	return pass(&v.id, "")
}

// reviewV1 records a reviewer's verdict (m) for a gate of V1 run r on the work the CLI read.
func (e *Engine) reviewV1(ctx context.Context, tx pgx.Tx, r run, m Move) (string, error) {
	held, on, err := gateReviews(ctx, tx, r)
	if err != nil {
		return "", err
	}
	if !held || !on {
		return "Nothing recorded: this run's gates need no recorded verdict. Report your verdict to the orchestrator, which follows the gate's instructions, then end your turn.", nil
	}
	step := r.Step
	if m.Gate != "" {
		step = r.Def.Index(m.Gate)
	}
	switch {
	case step < 0 || step >= len(r.Def.Steps) || r.Def.Steps[step].Kind != KindGate:
		var ids []string
		for _, i := range gatesBefore(r.Def, len(r.Def.Steps)) {
			ids = append(ids, r.Def.Steps[i].ID)
		}
		if len(ids) == 0 {
			return "", conflict("This run has no gate to review.")
		}
		return "", bad("Name the gate the review is for: --gate <id>, one of %s.", strings.Join(ids, ", "))
	case step < r.Step:
		return "", conflict("The run has already left gate %s (it is on step %d). Report what you found to the orchestrator: if the work must change, it sends the run back with intelligence workflow back.", r.Def.Steps[step].ID, r.Step+1)
	}
	gate := r.Def.Steps[step]
	result, summary := strings.TrimSpace(m.Verdict), strings.TrimSpace(m.Summary)
	switch {
	case result != runner.GatePass && result != runner.GateFail:
		return "", bad("review needs a verdict: pass or fail.")
	case result == runner.GateFail && summary == "":
		return "", bad("a failed review needs --summary: the run goes back with what it found.")
	case m.Work == nil:
		return "", conflict("This host's client is too old to say which work you reviewed. It updates itself: run this again in a few minutes.")
	}
	w, why := m.Work.bind()
	if why != "" {
		return "", conflict("Not recorded: %s", why)
	}
	reviewer := callerAgentIDFrom(ctx)
	if reviewer == "" {
		return "", bad("review needs the reviewing agent's id (PASEO_AGENT_ID): run it as the reviewing agent.")
	}
	c, err := e.readReviewCase(ctx, tx, r, w)
	if err != nil {
		return "", err
	}
	if _, ok := c.Worked[reviewer]; !ok && r.Def.Steps[r.Step].Kind != KindGate {
		c.Worked[reviewer] = r.Step // it is at work now, whatever the host has reported so far
	}
	if why := c.refusal(reviewer); why != "" {
		return "", forbidden("Not recorded: %s", why)
	}
	v, err := latestVerdict(ctx, tx, r, step, &w)
	if err != nil {
		return "", err
	}
	recorded := fmt.Sprintf("Verdict recorded for gate %s (%s) on %s: %s.", gate.ID, gate.Title, w.on(), result)
	if v != nil && v.agent == reviewer && v.result == result { // a retry
		return recorded + " It was recorded already. Report your verdict to the orchestrator, then end your turn.", nil
	}
	if v != nil && v.result != runner.GatePass && result == runner.GatePass {
		return "", conflict("Not recorded: a review of %s for this gate already failed: %s\n\nA pass needs changed work, whatever anyone has answered since: report this to the orchestrator.", w.on(), v.summary)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO gate_attestations (account_id, run_id, step, sha, kind, check_name, result, agent_id, log_tail, work, report_name, created_at)
		VALUES ($1, $2, $3, $4, 'review', 'review', $5, $6, $7, $8, $9, $10)`, r.Account, r.ID, step, w.sha, result, reviewer, summary, w.kind, w.report, e.Now()); err != nil {
		return "", err
	}
	who := reviewer
	if t := strings.TrimSpace(c.Agents[reviewer].Title); t != "" {
		who = fmt.Sprintf("%s (%s)", t, reviewer)
	}
	// The run page shows an event of kind review as the word review and its text.
	text := strings.TrimSpace(fmt.Sprintf("of %s for %s by %s: %s. %s", w.on(), gate.Title, who, result, summary))
	if err := e.event(ctx, tx, r, "review", ptr(step), nil, text); err != nil {
		return "", err
	}
	if result == runner.GatePass {
		return recorded + " It counts for this gate and this work only: any change needs a new verdict. Report your verdict to the orchestrator, then end your turn.", nil
	}
	to := buildStepBefore(r.Def, step)
	if step != r.Step || to < 0 {
		return recorded + " The run cannot pass this gate until the work has changed and has a new verdict. Report what you found to the orchestrator, then end your turn.", nil
	}
	return e.backFromGate(ctx, tx, r, to, summary, recorded)
}

// backFromGate sends r from its gate back to its build step to, because a review found what.
func (e *Engine) backFromGate(ctx context.Context, tx pgx.Tx, r run, to int, what, recorded string) (string, error) {
	msg, err := e.move(withServiceMove(ctx), tx, r, Move{Move: "back", Step: r.Def.Steps[to].ID, Why: "The review at " + r.Def.Steps[r.Step].Title + " failed: " + what})
	if err != nil {
		return "", err
	}
	back := r
	back.Step = to
	if err := e.sendInput(ctx, tx, back, "message", "Sent back by a failed review", "Intelligence sent this run back: its gate's review failed. You need not run back yourself.\n\n"+msg, nil); err != nil {
		return "", err
	}
	return recorded + fmt.Sprintf(" Intelligence sent the run back to step %d and told its orchestrator. Report what you found, then end your turn.", to+1), nil
}

// alreadyBack answers a back of a V1 run held to verdicts to the step it was just sent back to: an
// orchestrator following a failed review, or retrying a move whose answer it lost.
func (e *Engine) alreadyBack(ctx context.Context, tx pgx.Tx, r run, to int) (string, bool, error) {
	if to != r.Step {
		return "", false, nil
	}
	if held, _, err := gateReviews(ctx, tx, r); err != nil || !held {
		return "", false, err
	}
	var kind, why string
	err := tx.QueryRow(ctx, `SELECT kind, text FROM workflow_run_events WHERE run_id = $1 AND to_step IS NOT NULL AND kind IN ('next', 'skip', 'back')
		ORDER BY id DESC LIMIT 1`, r.ID).Scan(&kind, &why)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && kind != "back") {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	v, err := e.runVars(ctx, tx, r)
	if err != nil {
		return "", false, err
	}
	d, err := e.fillModels(ctx, tx, r, to)
	if err != nil {
		return "", false, err
	}
	step, err := StepMessage(d, to, v)
	if err != nil {
		return "", false, bad("%s", err)
	}
	return fmt.Sprintf("The run is already back at step %d. What is missing: %s\n\n%s", to+1, why, step+sameTurnReminder), true, nil
}
