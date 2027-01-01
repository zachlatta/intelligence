package workflow

// Approved changes and holds (README, Workflows, Approved changes and holds). A sign-off approves a
// change: signoff_changes keeps, for each ask at a sign-off step, the commit, base and patch it
// showed, so the land step can tell a rebase of it from another change (land_rule.go). An approval
// may have a hold: the run then waits on another run, never on a time and never on Zach.
//
// A hold always ends. When the other run lands (or, for a hold on its watch, succeeds) this run goes
// on with its approval. When the other run fails, is canceled or hands its work to another run
// without landing, what the approver was waiting for did not happen: the approval no longer stands
// and the run asks again, saying so, rather than wait forever or land by itself.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/runner"
)

// The holds there are (signoff_changes.hold_kind).
const (
	holdLands = "lands"
	holdWatch = "watch"
)

// SignoffChange is the change a run's checkout holds: HEAD, the base branch's commit it is on, and
// its patch ids (runner.PatchIDs). The CLI reads it for an ask, a skip, and a review at a land step.
type SignoffChange struct {
	Head  string   `json:"head"`
	Base  string   `json:"base"`
	Patch []string `json:"patch"`
}

type signoffHoldKey struct{}

// WithSignoffHold attaches the hold an approver gave with an approval ("land after run <id> lands"
// or "land after run <id>'s watch ends"); "" is none.
func WithSignoffHold(ctx context.Context, hold string) context.Context {
	if hold = strings.TrimSpace(hold); hold == "" {
		return ctx
	}
	return context.WithValue(ctx, signoffHoldKey{}, hold)
}

func signoffHoldFrom(ctx context.Context) string {
	hold, _ := ctx.Value(signoffHoldKey{}).(string)
	return hold
}

const holdForms = `"land after run <id> lands" or "land after run <id>'s watch ends"`

var (
	holdRe = regexp.MustCompile(`(?i)^(?:land\s+)?after\s+run\s+([0-9a-f][0-9a-f-]{7,35})(\s+lands|['’]s\s+watch\s+ends)\.?$`)
	idRe   = regexp.MustCompile(`(?i)\b[0-9a-f]{8}[0-9a-f-]*`)
	// holdTimeRe finds a time of day, a date or a duration, to say why such a hold is refused.
	holdTimeRe = regexp.MustCompile(`(?i)\d{1,2}[:.]\d\d|\d{4}-\d|\d/\d|\d\s*(?:am|pm|a\.m|p\.m|h|hrs?|m|mins?|s|secs?|d|w)\b|\b(?:noon|midnight|midday|now|today|tonight|tomorrow|morning|afternoon|evening|night|weekend|o'?clock|seconds?|minutes?|hours?|days?|weeks?|months?|years?|(?:mon|tues|wednes|thurs|fri|satur|sun)day|jan(?:uary)?|feb(?:ruary)?|mar(?:ch)?|apr(?:il)?|may|june?|july?|aug(?:ust)?|sep(?:t(?:ember)?)?|oct(?:ober)?|nov(?:ember)?|dec(?:ember)?)\b|\bat\s+\d`)
)

// parseHold reads a hold: its kind, and the id (or the start of it) of the run it waits for.
func parseHold(s string) (kind, ref string, err error) {
	m := holdRe.FindStringSubmatch(strings.Join(strings.Fields(s), " "))
	switch {
	case m == nil && holdTimeRe.MatchString(idRe.ReplaceAllString(s, " ")):
		return "", "", bad("a hold cannot be a time, a date or a duration (%q): a run waits only for another run. Use %s.", truncate(s, 200), audit.Words(holdForms))
	case m == nil:
		return "", "", bad("%q is not a hold: use %s.", truncate(s, 200), audit.Words(holdForms))
	case strings.HasSuffix(strings.ToLower(m[2]), "lands"):
		return holdLands, strings.ToLower(m[1]), nil
	}
	return holdWatch, strings.ToLower(m[1]), nil
}

// holdRun is the run a hold waits for, as it stands.
type holdRun struct {
	id, label, status, steered string
	landed                     bool
}

func (o holdRun) name() string { return "run " + o.id + " (" + oneLine(o.label) + ")" }

// ranLand says run o landed: a V1 run reported its push, or the land service landed a V2 run's commit.
const ranLand = `(EXISTS (SELECT 1 FROM workflow_run_events e WHERE e.run_id = o.id AND e.kind = 'landed')
	OR EXISTS (SELECT 1 FROM repo_land_requests q WHERE q.run_id = o.id AND q.kind = 'land' AND q.status = 'landed'))`

const holdRunCols = `o.id::text, coalesce(nullif(btrim(o.task_summary), ''), o.title), o.status,
	coalesce((SELECT s.steered_to::text FROM workflow_run_answer_resolutions s WHERE s.run_id = o.id AND s.kind = 'steered' LIMIT 1), ''), ` + ranLand

func (o *holdRun) dest() []any { return []any{&o.id, &o.label, &o.status, &o.steered, &o.landed} }

// The states of a hold (signoff_changes.hold_state).
const (
	holdWaiting  = "waiting"
	holdReleased = "released"
	holdBroken   = "broken"
)

// holdStands is where a hold of kind on o stands, and why when it no longer waits.
func holdStands(kind string, o holdRun) (state, why string) {
	switch {
	case o.id == "":
		return holdBroken, "the run it was held for no longer exists"
	case kind == holdLands && o.landed:
		return holdReleased, o.name() + " landed"
	case o.status == Failed || o.status == Canceled:
		return holdBroken, o.name() + " " + map[string]string{Failed: "failed", Canceled: "was canceled"}[o.status]
	case o.status == Succeeded && o.steered != "" && !o.landed:
		return holdBroken, o.name() + " handed its work to run " + o.steered + " without landing"
	case o.status == Succeeded && kind == holdLands:
		return holdReleased, o.name() + " finished, with no land reported"
	case o.status == Succeeded:
		return holdReleased, o.name() + " ended its watch"
	}
	return holdWaiting, ""
}

// recordAskedChange keeps the change that ask askEvent of r's sign-off step shows.
func (e *Engine) recordAskedChange(ctx context.Context, tx pgx.Tx, r run, askEvent int64, c *SignoffChange) error {
	if !onSignoffStep(r) {
		return nil
	}
	if c == nil {
		// A V2 run entered the step at a commit the server read (signoff_reviews).
		c = &SignoffChange{}
		if r.Runtime == RuntimeContainer {
			if err := tx.QueryRow(ctx, `SELECT coalesce((SELECT coalesce(sha, '') FROM signoff_reviews WHERE run_id = $1 AND step = $2 ORDER BY id DESC LIMIT 1), '')`,
				r.ID, r.Step).Scan(&c.Head); err != nil {
				return err
			}
		}
	}
	if c.Patch == nil {
		c.Patch = []string{}
	}
	_, err := tx.Exec(ctx, `INSERT INTO signoff_changes (account_id, run_id, step, ask_event_id, sha, base, patch, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`, r.Account, r.ID, r.Step, askEvent, c.Head, c.Base, c.Patch, e.Now())
	return err
}

// approveChange records that approval event approved what r asked for on this visit to its sign-off
// step, with no hold. A V2 run's policy approves the range it read, with no ask.
func (e *Engine) approveChange(ctx context.Context, tx pgx.Tx, r run, event int64, approved SignoffChange) error {
	if err := approvalWaits(ctx, tx, r); err != nil {
		return err
	}
	ask, _, _, err := currentSignoffAsk(ctx, tx, r)
	if err != nil {
		return err
	}
	if ask != 0 {
		if err := e.approveTag(ctx, tx, ask, event); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE signoff_changes SET approved_at = $2, approved_event_id = $3, hold_kind = '', hold_state = '',
			hold_run_id = NULL, hold_prompt = '', hold_ended_at = NULL, hold_ended_why = '' WHERE ask_event_id = $1`, ask, e.Now(), event)
		if err != nil || tag.RowsAffected() > 0 {
			return err
		}
	}
	_, err = tx.Exec(ctx, `INSERT INTO signoff_changes (account_id, run_id, step, sha, created_at, approved_at, approved_event_id, base)
		VALUES ($1, $2, $3, $4, $5, $5, $6, $7)`, r.Account, r.ID, r.Step, approved.Head, e.Now(), event, approved.Base)
	return err
}

// withdrawHold ends the hold r's approval waits on, if any: a later answer replaces it, or the run
// moved on. The approval goes with it.
func (e *Engine) withdrawHold(ctx context.Context, tx pgx.Tx, runID, why string) error {
	_, err := tx.Exec(ctx, `UPDATE signoff_changes SET hold_state = 'withdrawn', hold_ended_at = $2, hold_ended_why = $3
		WHERE run_id = $1 AND hold_state = 'waiting'`, runID, e.Now(), why)
	return err
}

// holdApproval approves r's sign-off with hold, and says whether the run now waits on it. When what
// it waits for has already happened the run goes on at once: note tells its orchestrator so. prompt
// is what the orchestrator is told of the approval once the hold is over.
func (e *Engine) holdApproval(ctx context.Context, tx pgx.Tx, r run, hold, prompt, recorded string) (held bool, note string, err error) {
	kind, ref, err := parseHold(hold)
	if err != nil {
		return false, "", err
	}
	if r.Status != Waiting && r.Status != ParkedSignoff {
		return false, "", conflict("a hold goes with the approval of a run that waits on its sign-off ask; this run is %s: approve it with no hold", audit.Words(r.Status))
	}
	pending, err := pendingSecretNames(ctx, tx, r.ID)
	if err != nil {
		return false, "", err
	}
	if len(pending) > 0 {
		return false, "", conflict("this run also asks for secret(s) %s: give them with the approval, with no hold", quotedNames(pending))
	}
	rows, err := tx.Query(ctx, `SELECT `+holdRunCols+` FROM workflow_runs o WHERE o.account_id = $1 AND o.id::text LIKE $2 || '%' LIMIT 2`, r.Account, ref)
	if err != nil {
		return false, "", err
	}
	found, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (holdRun, error) {
		var o holdRun
		return o, row.Scan(o.dest()...)
	})
	if err != nil {
		return false, "", err
	}
	switch {
	case len(found) == 0:
		return false, "", bad("no run %s to hold this one for", ref)
	case len(found) > 1:
		return false, "", bad("run %s is more than one run: give more of its id", ref)
	case found[0].id == r.ID:
		return false, "", bad("a run cannot be held for itself")
	}
	o := found[0]
	switch state, why := holdStands(kind, o); state {
	case holdBroken:
		return false, "", conflict("this run cannot be held: %s. Approve it with no hold, or with one on another run", why)
	case holdReleased:
		return false, "The approval came with a hold (" + holdText(kind, o) + "), which is already over: " + why + ".", nil
	}
	var circle bool
	if err := tx.QueryRow(ctx, `WITH RECURSIVE w(id) AS (
			SELECT $1::uuid
			UNION SELECT n.id FROM w CROSS JOIN LATERAL (
				SELECT c.hold_run_id AS id FROM signoff_changes c WHERE c.run_id = w.id AND c.hold_state = 'waiting'
				UNION ALL SELECT d.depends_on_run_id FROM workflow_run_dependencies d JOIN workflow_runs x ON x.id = d.run_id
					WHERE d.run_id = w.id AND x.status IN ('waiting_dependency', 'dependency_blocked')
				UNION ALL SELECT x.id FROM workflow_runs y JOIN workflow_runs x ON x.id::text = lower(btrim(y.activity_waiting_on)) WHERE y.id = w.id
			) n WHERE n.id IS NOT NULL)
		SELECT EXISTS (SELECT 1 FROM w WHERE id = $2)`, o.id, r.ID).Scan(&circle); err != nil {
		return false, "", err
	}
	if circle {
		return false, "", conflict("%s itself waits on this run, so neither would land: approve this one with no hold", o.name())
	}
	event, err := e.eventID(ctx, tx, r, "signoff_approved", ptr(r.Step), nil, recorded+"\n\nHold: "+holdText(kind, o)+".")
	if err != nil {
		return false, "", err
	}
	if err := e.withdrawHold(ctx, tx, r.ID, "another approval replaced it"); err != nil {
		return false, "", err
	}
	if err := e.approveChange(ctx, tx, r, event, SignoffChange{}); err != nil {
		return false, "", err
	}
	if _, err := tx.Exec(ctx, `UPDATE signoff_changes SET hold_kind = $2, hold_state = 'waiting', hold_run_id = $3, hold_prompt = $4 WHERE approved_event_id = $1`,
		event, kind, o.id, prompt); err != nil {
		return false, "", err
	}
	if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET ask_blocked_by = '', escalated_to_owner = false, escalated_reason = '', updated_at = $2 WHERE id = $1`,
		r.ID, e.Now()); err != nil {
		return false, "", err
	}
	if err := e.dismissPendingSecrets(ctx, tx, r); err != nil {
		return false, "", err
	}
	return true, "", e.refreshActivity(ctx, tx, r)
}

func holdText(kind string, o holdRun) string {
	if kind == holdWatch {
		return "land after " + o.name() + " ends its watch"
	}
	return "land after " + o.name() + " lands"
}

// waitingHold is what r's approval is held for, "" when it is not.
func waitingHold(ctx context.Context, tx pgx.Tx, runID string) (string, error) {
	var kind string
	var o holdRun
	err := tx.QueryRow(ctx, `SELECT c.hold_kind, `+holdRunCols+` FROM signoff_changes c JOIN workflow_runs o ON o.id = c.hold_run_id
		WHERE c.run_id = $1 AND c.hold_state = 'waiting'`, runID).Scan(append([]any{&kind}, o.dest()...)...)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return holdText(kind, o), err
}

// ReconcileHolds ends the holds that are over: each run goes on with its approval, or asks again
// when the run it was held for will not land. A run on its way to another host keeps its hold as it is
// until it is there (moved_approval.go).
func (e *Engine) ReconcileHolds(ctx context.Context) error {
	rows, err := e.p.Query(ctx, `SELECT c.account_id, c.run_id::text FROM signoff_changes c
		JOIN workflow_runs r ON r.id = c.run_id LEFT JOIN workflow_runs o ON o.id = c.hold_run_id
		WHERE c.hold_state = 'waiting' AND NOT `+holdMoving+` AND (r.status NOT IN ('waiting', 'parked_signoff') OR o.id IS NULL OR o.status IN ('succeeded', 'failed', 'canceled')
			OR (c.hold_kind = 'lands' AND `+ranLand+`))
		ORDER BY c.id LIMIT 200`)
	if err != nil {
		return err
	}
	type heldRun struct {
		account int64
		id      string
	}
	due, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (heldRun, error) {
		var h heldRun
		return h, row.Scan(&h.account, &h.id)
	})
	if err != nil {
		return err
	}
	ctx = withServiceMove(ctx)
	var errs []error
	for _, h := range due {
		pctx, flush := e.CollectPushes(ctx)
		if err := pgx.BeginFunc(pctx, e.p, func(tx pgx.Tx) error { return e.settleHold(pctx, tx, h.account, h.id) }); err != nil {
			errs = append(errs, fmt.Errorf("hold of run %s: %w", h.id, err))
			continue
		}
		flush()
	}
	return errors.Join(errs...)
}

func (e *Engine) reconcileHoldsBestEffort(ctx context.Context) {
	if err := e.ReconcileHolds(ctx); err != nil && ctx.Err() == nil {
		log.Printf("workflow sign-off holds: %v", err)
	}
}

// settleHold ends run runID's hold if it is over.
func (e *Engine) settleHold(ctx context.Context, tx pgx.Tx, account int64, runID string) error {
	r, err := e.lockQueueAndRun(ctx, tx, account, runID)
	if err != nil {
		return err
	}
	var id int64
	var step int
	var kind, prompt string
	var moving bool
	var o holdRun
	err = tx.QueryRow(ctx, `SELECT c.id, c.step, c.hold_kind, c.hold_prompt, `+holdMoving+`
		FROM signoff_changes c JOIN workflow_runs r ON r.id = c.run_id WHERE c.run_id = $1 AND c.hold_state = 'waiting'`,
		r.ID).Scan(&id, &step, &kind, &prompt, &moving)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // settled meanwhile
	}
	if err != nil {
		return err
	}
	if moving {
		return nil // settled once the run is there
	}
	if (r.Status != Waiting && r.Status != ParkedSignoff) || r.Step != step {
		return e.withdrawHold(ctx, tx, r.ID, "the run moved on or ended")
	}
	err = tx.QueryRow(ctx, `SELECT `+holdRunCols+` FROM signoff_changes c JOIN workflow_runs o ON o.id = c.hold_run_id WHERE c.id = $1`, id).Scan(o.dest()...)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	state, why := holdStands(kind, o)
	if state == holdWaiting {
		return nil
	}
	if _, err := tx.Exec(ctx, `UPDATE signoff_changes SET hold_state = $2, hold_ended_at = $3, hold_ended_why = $4 WHERE id = $1`, id, state, e.Now(), why); err != nil {
		return err
	}
	if state == holdBroken {
		return e.askAgain(ctx, tx, r, id, why)
	}
	what := "The hold is over: " + why + "."
	prompt = fmt.Sprintf("%s\n\nThe approval had a hold. %s The approval stands: move on with intelligence workflow next --run %s. "+
		"Do not go back only because main moved: the land step rebases, and says whether anything else is needed.", prompt, what, r.ID)
	if r.Status == Waiting {
		return e.resumeWaiting(ctx, tx, r, prompt, "message", what, false)
	}
	return e.sendAnswer(ctx, tx, r, prompt, "message", what, false, Running)
}

// brokenHold starts the note of a run that asks again; brokenHoldEnd ends that part of it.
const (
	brokenHold    = "**Your approval had a hold that cannot end, so it no longer stands: "
	brokenHoldEnd = "\n\n---\n\n"
)

// askAgain has r, whose approval of change was held for a run that will not land, ask its sign-off
// again, with why above the note it asked with. It stays parked, and its owner is told as of any ask.
func (e *Engine) askAgain(ctx context.Context, tx pgx.Tx, r run, change int64, why string) error {
	var note string
	if err := tx.QueryRow(ctx, `SELECT note FROM workflow_runs WHERE id = $1`, r.ID).Scan(&note); err != nil {
		return err
	}
	if strings.HasPrefix(note, brokenHold) {
		_, note, _ = strings.Cut(note, brokenHoldEnd)
	}
	note = brokenHold + why + ".** Approve again (with a hold on another run, if it should still wait for one), or reply with what should change." + brokenHoldEnd + note
	ask, err := e.eventID(ctx, tx, r, "ask", ptr(r.Step), nil, note)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO signoff_changes (account_id, run_id, step, ask_event_id, sha, base, patch, created_at)
		SELECT account_id, run_id, step, $2, sha, base, patch, $3 FROM signoff_changes WHERE id = $1`, change, ask, e.Now()); err != nil {
		return err
	}
	// holdApproval cleared the reason with the ask it answered; what was Zach's alone is so again.
	if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET note = $2, ask_blocked_by = $4, updated_at = $3 WHERE id = $1`, r.ID, note, e.Now(), ownerOnlyReasonIn(note)); err != nil {
		return err
	}
	if err := e.refreshActivity(ctx, tx, r); err != nil {
		return err
	}
	target, err := EvaluateRunWaitTarget(ctx, tx, r.ID, e.Now())
	if err != nil || !target.NeedsOwner {
		return err
	}
	return e.alertAskTx(ctx, tx, r, note, false)
}

// validChange checks what the CLI read of a checkout.
func validChange(c *SignoffChange) error {
	if c == nil {
		return nil
	}
	if !commitRe.MatchString(c.Head) || (c.Base != "" && !commitRe.MatchString(c.Base)) || len(c.Patch) > runner.MaxPatchFiles {
		return bad("the change is not one the CLI reads: run intelligence workflow in the run's worktree.")
	}
	return nil
}

// checkSignoffSkip refuses skipping a sign-off step after a prior signoff_changes row exists for
// the run unless worktree HEAD is present and matches a currently standing approval on this step.
func checkSignoffSkip(ctx context.Context, tx pgx.Tx, r run, c *SignoffChange) error {
	var step int
	var sha, holdState string
	var approved bool
	var approvedEventID int64
	err := tx.QueryRow(ctx, `SELECT step, sha, approved_at IS NOT NULL, coalesce(approved_event_id, 0), hold_state
		FROM signoff_changes WHERE run_id = $1 ORDER BY id DESC LIMIT 1`, r.ID).Scan(&step, &sha, &approved, &approvedEventID, &holdState)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if c == nil {
		return conflict("cannot skip this sign-off step: worktree HEAD is missing after a prior sign-off. Run intelligence workflow ask --run %s from the run's worktree to ask for sign-off on the current commit instead of skipping.", r.ID)
	}
	if !approved || approvedEventID <= 0 {
		return conflict("cannot skip this sign-off step: the latest sign-off is not approved. Ask for sign-off on the current commit (%s) with intelligence workflow ask --run %s instead of skipping.", shortSha(c.Head), r.ID)
	}
	if holdState != "" && holdState != holdReleased {
		return conflict("cannot skip this sign-off step: the latest sign-off approval does not stand (hold is %s). Ask for sign-off on the current commit (%s) with intelligence workflow ask --run %s instead of skipping.", holdState, shortSha(c.Head), r.ID)
	}
	if step != r.Step {
		return conflict("cannot skip this sign-off step: the latest sign-off approval is for another step. Ask for sign-off on the current commit (%s) with intelligence workflow ask --run %s instead of skipping.", shortSha(c.Head), r.ID)
	}
	var enteredID int64
	if err := tx.QueryRow(ctx, `SELECT coalesce(max(id), 0) FROM workflow_run_events
		WHERE run_id = $1 AND to_step = $2 AND kind IN ('next', 'skip', 'back')`, r.ID, step).Scan(&enteredID); err != nil {
		return err
	}
	if approvedEventID <= enteredID {
		return conflict("cannot skip this sign-off step: the run re-entered this step after the latest sign-off approval. Ask for sign-off on the current commit (%s) with intelligence workflow ask --run %s instead of skipping.", shortSha(c.Head), r.ID)
	}
	var denied bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM workflow_run_events
		WHERE run_id = $1 AND kind = 'denied' AND step = $2 AND id > $3)`, r.ID, step, approvedEventID).Scan(&denied); err != nil {
		return err
	}
	if denied {
		return conflict("cannot skip this sign-off step: the latest sign-off approval was denied. Ask for sign-off on the current commit (%s) with intelligence workflow ask --run %s instead of skipping.", shortSha(c.Head), r.ID)
	}
	if sha == "" {
		return conflict("cannot skip this sign-off step: the latest sign-off approval recorded no commit. Ask for sign-off on the current commit (%s) with intelligence workflow ask --run %s instead of skipping.", shortSha(c.Head), r.ID)
	}
	if sha != c.Head {
		return conflict("cannot skip this sign-off step: worktree HEAD %s differs from the approved commit %s. Ask for sign-off on the current commit with intelligence workflow ask --run %s instead of skipping.", shortSha(c.Head), shortSha(sha), r.ID)
	}
	return nil
}
