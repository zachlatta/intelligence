package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/signoff"
)

// Inline sign-off in an MCP Apps chat (README, Inline review cards in MCP Apps hosts): the owner
// answers a run waiting on a sign-off step in the MCP App card's framed panel, after confirming the
// account password there (the web layer checks it; the presigned link the chat holds only shows
// the ask). It covers the three kinds of sign-off ask:
//
//   - SignoffOrdinary: a V1 run's sign-off step without requireHumanSignoff, waiting on its ask;
//   - SignoffRequired: a V1 sign-off step with requireHumanSignoff, which only an explicit approval
//     moves past;
//   - SignoffParked: a V2 run parked for its sign-off (parked_signoff), which only an explicit
//     approval moves past too.
//
// An inline decision is bound to the exact ask it was shown: the ask's event id
// (workflow_run_events.id), so a re-ask, even with the same words, is a new ask and a panel showing
// the old one decides nothing. Approving and replying stay two separate actions: Approve sign-off
// records signoff_approved as the run page's Approve sign-off does; Reply sends text only, never
// an approval. A run waiting on secrets is left to its page, where they can be given: an inline
// reply would dismiss them.

// The kinds of sign-off ask (SignoffAsk.Kind).
const (
	SignoffOrdinary = "ordinary"
	SignoffRequired = "required"
	SignoffParked   = "parked"
)

// Inline sign-off actions.
const (
	SignoffInlineApprove = "approve"
	SignoffInlineReply   = "reply"
)

// ErrSignoffAskChanged is an inline decision on an ask that is no longer the one the run waits on:
// it was answered elsewhere, the run moved, or it asked again.
var ErrSignoffAskChanged = errors.New("this sign-off ask changed since it was shown; review it again")

// ErrSignoffNeedsSecrets is an inline decision on a run that waits on secrets: give them (or reply
// without them) on its page in Intelligence.
var ErrSignoffNeedsSecrets = errors.New("this run waits on secrets: answer it on its page in Intelligence")

// ErrNotSignoff is a run that is not on a sign-off step.
var ErrNotSignoff = errors.New("this run is not on a sign-off step")

// SignoffReview is what the V2 sign-off policy found: its decision and reasons, and the files.
type SignoffReview struct {
	Decision string
	Reasons  []string
	Files    []signoff.File
	More     bool // the change was too large to read in full, or has more files than are listed
}

// SignoffAsk is a run on a sign-off step and the ask it waits on, if it waits.
type SignoffAsk struct {
	RunID, Title, Workflow, Host, Repo string
	Status                             string
	Step                               int
	StepTitle, StepInstructions        string
	Kind                               string // SignoffOrdinary, SignoffRequired or SignoffParked
	Runtime                            string
	AskEventID                         int64  // the ask on this visit to the step; 0 when it has not asked
	Note                               string // what it asks
	AskedAt                            time.Time
	Waiting                            bool     // it waits on that ask (waiting or parked_signoff)
	Replaced                           bool     // a bound ask the run no longer waits on: shown as asked, with nothing later
	PendingSecrets                     []string // secrets it waits on: decide on its page
	Review                             *SignoffReview
}

// Version is what an inline decision names: the ask it was shown.
func (s SignoffAsk) Version() string {
	if s.AskEventID == 0 {
		return ""
	}
	return s.RunID + ":" + strconv.FormatInt(s.AskEventID, 10)
}

func signoffKind(r run) string { return signoffKindAt(r, r.Step) }

// currentSignoffAsk is the id, text and time of the ask on r's present visit to its step (0 if none).
func currentSignoffAsk(ctx context.Context, q pgx.Tx, r run) (int64, string, time.Time, error) {
	var id int64
	var text string
	var at time.Time
	err := q.QueryRow(ctx, `SELECT e.id, e.text, e.at FROM workflow_run_events e
		WHERE e.run_id = $1 AND e.kind = 'ask' AND e.step = $2
		  AND e.id > (SELECT coalesce(max(v.id), 0) FROM workflow_run_events v WHERE v.run_id = $1 AND v.to_step = $2)
		ORDER BY e.id DESC LIMIT 1`, r.ID, r.Step).Scan(&id, &text, &at)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, "", time.Time{}, nil
	}
	return id, text, at, err
}

// signoffAskTx reads r on its sign-off step and the ask it waits on. With bound set (an ask event
// id, as a signed link names it) it shows that ask only: when the run no longer waits on it (it was
// answered, the run moved or asked again) it says so, with that ask's own words, and shows nothing
// that came after it (the later ask, its secrets or a later review).
func (e *Engine) signoffAskTx(ctx context.Context, tx pgx.Tx, r run, bound int64) (SignoffAsk, error) {
	if !onSignoffStep(r) && bound == 0 {
		return SignoffAsk{}, ErrNotSignoff
	}
	s := SignoffAsk{RunID: r.ID, Title: r.Title, Workflow: r.Name, Host: r.Host, Repo: r.Repo, Status: r.Status, Step: r.Step, Runtime: r.Runtime}
	if strings.TrimSpace(r.TaskSummary) != "" {
		s.Title = r.TaskSummary
	}
	if s.Repo == "" {
		s.Repo = r.RequestedRepo
	}
	current, text, at, err := int64(0), "", time.Time{}, error(nil)
	if onSignoffStep(r) {
		if current, text, at, err = currentSignoffAsk(ctx, tx, r); err != nil {
			return SignoffAsk{}, err
		}
	}
	if bound != 0 && bound != current {
		// The ask the link was signed for, as it was asked: its step, words and time, and no more.
		var step int
		err := tx.QueryRow(ctx, `SELECT step, text, at FROM workflow_run_events WHERE id = $1 AND run_id = $2 AND kind = 'ask'`,
			bound, r.ID).Scan(&step, &s.Note, &s.AskedAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return SignoffAsk{}, ErrNotFound
		}
		if err != nil {
			return SignoffAsk{}, err
		}
		if step < 0 || step >= len(r.Def.Steps) || r.Def.Steps[step].Kind != KindSignoff {
			return SignoffAsk{}, ErrNotFound
		}
		s.Step, s.StepTitle, s.Kind, s.AskEventID = step, r.Def.Steps[step].Title, signoffKindAt(r, step), bound
		s.Status, s.Replaced = "", true
		return s, nil
	}
	st := r.Def.Steps[r.Step]
	s.StepTitle, s.StepInstructions, s.Kind = st.Title, st.Instructions, signoffKind(r)
	s.AskEventID, s.Note, s.AskedAt = current, text, at
	s.Waiting = s.AskEventID != 0 && (r.Status == Waiting || r.Status == ParkedSignoff)
	if s.Waiting && strings.TrimSpace(s.Note) == "" {
		var note string
		if err := tx.QueryRow(ctx, `SELECT note FROM workflow_runs WHERE id = $1`, r.ID).Scan(&note); err != nil {
			return SignoffAsk{}, err
		}
		s.Note = note
	}
	if s.PendingSecrets, err = pendingSecretNames(ctx, tx, r.ID); err != nil {
		return SignoffAsk{}, err
	}
	if r.Runtime == RuntimeContainer {
		var decision string
		var reasons, files []byte
		var truncated bool
		err := tx.QueryRow(ctx, `SELECT decision, reasons, coalesce(files, '[]'::jsonb), truncated FROM signoff_reviews
			WHERE run_id = $1 AND step = $2 ORDER BY id DESC LIMIT 1`, r.ID, r.Step).Scan(&decision, &reasons, &files, &truncated)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
		case err != nil:
			return SignoffAsk{}, err
		default:
			rv := &SignoffReview{Decision: decision, More: truncated}
			_ = json.Unmarshal(reasons, &rv.Reasons)
			_ = json.Unmarshal(files, &rv.Files)
			if len(rv.Files) > 50 {
				rv.Files, rv.More = rv.Files[:50], true
			}
			s.Review = rv
		}
	}
	return s, nil
}

func signoffKindAt(r run, step int) string {
	switch {
	case r.Runtime == RuntimeContainer:
		return SignoffParked
	case r.Def.Steps[step].RequireHumanSignoff:
		return SignoffRequired
	}
	return SignoffOrdinary
}

// SignoffAskOf reads account's run runID on its sign-off step and the ask it waits on (bound 0), or
// the ask bound (an ask event id a signed link names) as signoffAskTx shows it. It reads one
// consistent snapshot (repeatable read) without locking (for showing; a decision reads it again
// under the run's lock). ErrNotSignoff when the run is not on a sign-off step and nothing is bound.
func (e *Engine) SignoffAskOf(ctx context.Context, account int64, runID string, bound int64) (SignoffAsk, error) {
	if !uuidRe.MatchString(runID) || bound < 0 {
		return SignoffAsk{}, ErrNotFound
	}
	var out SignoffAsk
	err := pgx.BeginTxFunc(ctx, e.p, pgx.TxOptions{AccessMode: pgx.ReadOnly, IsoLevel: pgx.RepeatableRead}, func(tx pgx.Tx) error {
		r, err := scanRun(tx.QueryRow(ctx, runSelect+"WHERE r.id = $1 AND r.account_id = $2", runID, account))
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		out, err = e.signoffAskTx(ctx, tx, r, bound)
		return err
	})
	return out, err
}

// ErrInlineLocked is an inline decision while the account's inline panels are locked out by wrong
// passwords (InlinePasswordFailures).
var ErrInlineLocked = errors.New("too many wrong passwords in inline panels; wait, or decide in Intelligence")

// DecideSignoffInline answers account's run runID from the inline panel, as the account (whose
// password the caller has checked): action approve (Approve sign-off, with an optional note) or
// reply (text only, never an approval). version is the SignoffAsk.Version the panel showed: the run
// must still wait on that very ask, on a sign-off step, with no secrets asked for, and the account's
// inline panels must not be locked out since lockedSince. The decision and its audit row
// (signoff_inline_attempts, approved or replied) commit together, or neither does.
func (e *Engine) DecideSignoffInline(ctx context.Context, account int64, runID, version, action, text string, lockedSince time.Time) error {
	if action != SignoffInlineApprove && action != SignoffInlineReply {
		return bad("unknown sign-off action %q: want approve or reply", action)
	}
	if !uuidRe.MatchString(runID) {
		return ErrNotFound
	}
	text = strings.TrimSpace(text)
	if action == SignoffInlineReply && text == "" {
		return bad("write a reply, or approve the sign-off")
	}
	if apiActorFrom(ctx).KeyID != "" || agentTokenActorFrom(ctx).TokenID != "" {
		return forbidden("inline sign-off is the owner's alone")
	}
	return pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		r, err := e.lockQueueAndRun(ctx, tx, account, runID)
		if err != nil {
			return err
		}
		failures, err := inlinePasswordFailuresTx(ctx, tx, account, lockedSince)
		if err != nil {
			return err
		}
		if failures >= MaxInlinePasswordFailures {
			return ErrInlineLocked
		}
		s, err := e.signoffAskTx(ctx, tx, r, 0)
		if errors.Is(err, ErrNotSignoff) {
			return ErrSignoffAskChanged
		}
		if err != nil {
			return err
		}
		if !s.Waiting || strings.TrimSpace(version) == "" || version != s.Version() {
			return ErrSignoffAskChanged
		}
		if len(s.PendingSecrets) > 0 {
			return ErrSignoffNeedsSecrets
		}
		if err := e.replyTx(ctx, tx, account, runID, text, true, action == SignoffInlineApprove); err != nil {
			return err
		}
		outcome := map[string]string{SignoffInlineApprove: "approved", SignoffInlineReply: "replied"}[action]
		return recordSignoffInlineAttemptTx(ctx, tx, account, runID, s.AskEventID, action, outcome, "", e.Now())
	})
}

// RecordSignoffInlineAttempt records one decision tried and refused in the inline sign-off panel
// (bad_password, locked or refused, with why), for ask askEventID (0 when unknown). A decision
// made is recorded by DecideSignoffInline, in its own transaction.
func (e *Engine) RecordSignoffInlineAttempt(ctx context.Context, account int64, runID string, askEventID int64, action, outcome, detail string) error {
	return pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		return recordSignoffInlineAttemptTx(ctx, tx, account, runID, askEventID, action, outcome, detail, e.Now())
	})
}

func recordSignoffInlineAttemptTx(ctx context.Context, tx pgx.Tx, account int64, runID string, askEventID int64, action, outcome, detail string, at time.Time) error {
	if len(detail) > 500 {
		detail = detail[:500]
	}
	_, err := tx.Exec(ctx, `INSERT INTO signoff_inline_attempts (run_id, account_id, ask_event_id, action, outcome, detail, at)
		SELECT id, account_id, nullif($3, 0), $4, $5, $6, $7 FROM workflow_runs WHERE id = $1 AND account_id = $2`,
		runID, account, askEventID, action, outcome, detail, at)
	return err
}

// Wrong passwords the account's sign-off panels (InlinePasswordFailures) take in
// InlinePasswordFailureWindow before they refuse every sign-off decision (the signed-in pages
// still work). The agent token panel asks for no password and never locks.
const (
	MaxInlinePasswordFailures   = 5
	InlinePasswordFailureWindow = 15 * time.Minute
)

// InlinePasswordFailures is how many wrong passwords the account's inline panels took since since
// (the sign-off panel's, and any the agent token panel recorded before it stopped asking for one):
// past MaxInlinePasswordFailures the account's sign-off panels refuse decisions for a while.
func (e *Engine) InlinePasswordFailures(ctx context.Context, account int64, since time.Time) (int, error) {
	var n int
	err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		var err error
		n, err = inlinePasswordFailuresTx(ctx, tx, account, since)
		return err
	})
	return n, err
}

func inlinePasswordFailuresTx(ctx context.Context, tx pgx.Tx, account int64, since time.Time) (int, error) {
	var n int
	err := tx.QueryRow(ctx, `SELECT (SELECT count(*) FROM agent_token_inline_attempts
			WHERE account_id = $1 AND outcome = 'bad_password' AND at > $2)
		+ (SELECT count(*) FROM signoff_inline_attempts
			WHERE account_id = $1 AND outcome = 'bad_password' AND at > $2)`, account, since).Scan(&n)
	return n, err
}
