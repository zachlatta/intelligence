package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/audit"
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
// The same panel shows a run's question (SignoffQuestion): an ask at any other step, or one made
// ahead. A question is answered, never approved, and only from the owner's live browser session in
// Bots. Which of the two an ask is depends on the ask alone (isSignoffAsk), not on where the run is.
//
// An inline decision is bound to the exact ask it was shown: the ask's event id
// (workflow_run_events.id), so a re-ask, even with the same words, is a new ask and a panel showing
// the old one decides nothing. Approving and replying stay two separate actions: Approve sign-off
// records signoff_approved as the run page's Approve sign-off does; Reply sends text only, never
// an approval. When the ask also asks for secrets, either decision stores the values given with it
// as the run's page does (submitSecretsTx), or dismisses them when the owner says to answer without
// them; it never drops them unsaid.

// The kinds of sign-off ask (SignoffAsk.Kind).
const (
	SignoffOrdinary = "ordinary"
	SignoffRequired = "required"
	SignoffParked   = "parked"
	SignoffQuestion = "question"
)

// Inline sign-off actions.
const (
	SignoffInlineApprove = "approve"
	SignoffInlineReply   = "reply"
)

// ErrSignoffAskChanged is an inline decision on an ask that is no longer the one the run waits on:
// it was answered elsewhere, the run moved, or it asked again.
var ErrSignoffAskChanged error = audit.Words("this sign-off ask changed since it was shown; review it again")

// ErrSignoffNeedsSecrets is an inline decision on an ask for secrets that neither gives every one
// nor says to answer without them.
var ErrSignoffNeedsSecrets error = audit.Words("this ask waits on secrets: give all of them, or answer without them")

// ErrSignoffSecretsElsewhere is an inline decision on a run with secrets pending from another ask,
// which the panel does not show: answer it on its page in Intelligence.
var ErrSignoffSecretsElsewhere error = audit.Words("this run waits on secrets of another ask: answer it on its page in Intelligence")

// ErrSecretInText is a secret's value repeated in the text sent with it.
var ErrSecretInText error = audit.Words("a secret value is also in the note")

// ErrNotSignoff is a run that is not on a sign-off step and waits on no question.
var ErrNotSignoff error = audit.Words("this run is not on a sign-off step and waits on no question")

// SignoffReview is what the V2 sign-off policy found: its decision and reasons, and the files.
type SignoffReview struct {
	Decision string
	Reasons  []string
	Files    []signoff.File
	More     bool // the change was too large to read in full, or has more files than are listed
	// Environment is what it does to the repository's environment file.
	Environment signoff.EnvironmentChange
}

// SignoffSecret is a secret slot on the ask: what the agent said of it (or an optional inferred
// Credential slot added when the ask text mentions a password), never a value.
type SignoffSecret struct {
	ID, Name, Purpose, Username string
	Multiline                   bool
	Inferred                    bool
}

// SignoffAsk is a run on a sign-off step, or with a question, and the ask it waits on, if it waits.
type SignoffAsk struct {
	RunID, Title, Workflow, Host, Repo string
	Status                             string
	Step                               int
	StepTitle, StepInstructions        string
	Kind                               string // SignoffOrdinary, SignoffRequired, SignoffParked or SignoffQuestion
	Runtime                            string
	AskEventID                         int64  // the ask on this visit to the step; 0 when it has not asked
	Note                               string // what it asks
	AskedAt                            time.Time
	Waiting                            bool     // it waits on that ask (waiting or parked_signoff)
	Replaced                           bool     // a bound ask the run no longer waits on: shown as asked, with nothing later
	PendingSecrets                     []string // names of the secrets the run waits on
	Secrets                            []SignoffSecret
	SecretsElsewhere                   bool // it also waits on secrets of another ask: decide on its page
	Review                             *SignoffReview
	Choices                            []Choice // the answers a question offers as buttons
	BlockedBy, BlockedMeaning          string   // why a question is the owner's alone to answer, "" when it is not
	OnItsPage                          bool     // a question that asks for a login or secret, also only in its words, on a burst devbox: answered on the run's page only
}

// Version is what an inline decision names: the ask it was shown.
func (s SignoffAsk) Version() string {
	if s.AskEventID == 0 {
		return ""
	}
	return s.RunID + ":" + strconv.FormatInt(s.AskEventID, 10)
}

// Decidable says whether the inline panel may decide the ask.
func (s SignoffAsk) Decidable() bool { return s.Waiting && !s.SecretsElsewhere && !s.OnItsPage }

// HasExplicitSecrets reports whether s has any explicitly requested secret slot (as opposed to
// only a heuristically inferred optional Credential slot).
func (s SignoffAsk) HasExplicitSecrets() bool {
	for _, sec := range s.Secrets {
		if !sec.Inferred {
			return true
		}
	}
	return false
}

// signoffSecretsTx is the pending secret slots on askEventID of run runID, in order, and whether
// the run waits on explicit secrets of another ask. An inferred optional Credential slot on this
// ask is included (Inferred=true) so the inline panel still offers a masked password field for
// short passwords while keeping blank approval one tap; inferred slots on other asks do not set
// elsewhere.
func signoffSecretsTx(ctx context.Context, tx pgx.Tx, runID string, askEventID int64) (own []SignoffSecret, elsewhere bool, err error) {
	rows, err := tx.Query(ctx, `SELECT id::text, name, purpose, username, multiline, inferred, coalesce(ask_event_id, 0) = $2
		FROM workflow_run_secrets WHERE run_id = $1 AND status = 'pending' ORDER BY position, id`, runID, askEventID)
	if err != nil {
		return nil, false, err
	}
	var s SignoffSecret
	var mine bool
	_, err = pgx.ForEachRow(rows, []any{&s.ID, &s.Name, &s.Purpose, &s.Username, &s.Multiline, &s.Inferred, &mine}, func() error {
		if mine {
			own = append(own, s)
		} else if !s.Inferred {
			elsewhere = true
		}
		return nil
	})
	return own, elsewhere, err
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

// isSignoffAsk says whether an ask made at step, for later step toStep if not nil, asks for d's
// sign-off. Any other ask is a question.
func isSignoffAsk(d Definition, step int, toStep *int) bool {
	return toStep == nil && step >= 0 && step < len(d.Steps) && d.Steps[step].Kind == KindSignoff
}

// question is an ask that is not a sign-off's.
type question struct {
	ID      int64
	Text    string
	At      time.Time
	Choices []Choice
}

// openQuestion is the question r waits on, or the one it asked ahead that is still open; the zero
// question when there is none. It is always the run's latest ask, which is the one a reply answers.
func openQuestion(ctx context.Context, q pgx.Tx, r run) (question, error) {
	if r.Status != Waiting {
		if !AheadAnswerable(r.Status) {
			return question{}, nil
		}
		if ahead, err := openAheadAsk(ctx, q, r.ID); err != nil || !ahead.Open {
			return question{}, err
		}
	}
	var out question
	var step int
	var toStep *int
	var choices []byte
	err := q.QueryRow(ctx, `SELECT id, step, to_step, text, at, choices FROM workflow_run_events
		WHERE run_id = $1 AND kind = 'ask' ORDER BY id DESC LIMIT 1`, r.ID).Scan(&out.ID, &step, &toStep, &out.Text, &out.At, &choices)
	if errors.Is(err, pgx.ErrNoRows) {
		return question{}, nil
	}
	if err != nil {
		return question{}, err
	}
	if isSignoffAsk(r.Def, step, toStep) {
		return question{}, nil
	}
	out.Choices, err = readChoices(choices)
	return out, err
}

// signoffAskTx reads r on its sign-off step and the ask it waits on, or else its question. With
// bound set (an ask event id, as a signed link names it) it shows that ask only: when the run no longer waits on it (it was
// answered, the run moved or asked again) it says so, with that ask's own words, and shows nothing
// that came after it (the later ask, its secrets or a later review).
func (e *Engine) signoffAskTx(ctx context.Context, tx pgx.Tx, r run, bound int64) (SignoffAsk, error) {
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
	var asks question
	if current == 0 {
		if asks, err = openQuestion(ctx, tx, r); err != nil {
			return SignoffAsk{}, err
		}
		if asks.ID != 0 {
			current, text, at = asks.ID, asks.Text, asks.At
		} else if !onSignoffStep(r) && bound == 0 {
			return SignoffAsk{}, ErrNotSignoff
		}
	}
	if bound != 0 && bound != current {
		// The ask the link was signed for, as it was asked: its step, words and time, and no more.
		var step int
		var toStep *int
		err := tx.QueryRow(ctx, `SELECT step, to_step, text, at FROM workflow_run_events WHERE id = $1 AND run_id = $2 AND kind = 'ask'`,
			bound, r.ID).Scan(&step, &toStep, &s.Note, &s.AskedAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return SignoffAsk{}, ErrNotFound
		}
		if err != nil {
			return SignoffAsk{}, err
		}
		if step < 0 || step >= len(r.Def.Steps) {
			return SignoffAsk{}, ErrNotFound
		}
		s.Step, s.StepTitle, s.Kind, s.AskEventID = step, r.Def.Steps[step].Title, SignoffQuestion, bound
		if isSignoffAsk(r.Def, step, toStep) {
			s.Kind = signoffKindAt(r, step)
		}
		s.Status, s.Replaced = "", true
		return s, nil
	}
	if r.Step < 0 || r.Step >= len(r.Def.Steps) {
		return SignoffAsk{}, ErrNotSignoff
	}
	st := r.Def.Steps[r.Step]
	s.StepTitle, s.StepInstructions = st.Title, st.Instructions
	s.AskEventID, s.Note, s.AskedAt = current, text, at
	if asks.ID != 0 {
		s.Kind, s.Waiting, s.Choices = SignoffQuestion, true, asks.Choices
		if s.BlockedBy, err = ownerOnlyAsk(ctx, tx, r); err != nil {
			return SignoffAsk{}, err
		}
		s.BlockedMeaning = blockedByMeaning[s.BlockedBy]
	} else {
		s.Kind = signoffKind(r)
		s.Waiting = s.AskEventID != 0 && (r.Status == Waiting || r.Status == ParkedSignoff)
	}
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
	if s.Secrets, s.SecretsElsewhere, err = signoffSecretsTx(ctx, tx, r.ID, s.AskEventID); err != nil {
		return SignoffAsk{}, err
	}
	if s.Kind == SignoffQuestion && (s.BlockedBy == "credential" || len(s.Secrets) > 0 || len(s.PendingSecrets) > 0) {
		if s.OnItsPage, err = IsDevbox(ctx, tx, r.Host); err != nil {
			return SignoffAsk{}, err
		}
	}
	if r.Runtime == RuntimeContainer && s.Kind != SignoffQuestion {
		var decision string
		var reasons, files []byte
		var truncated bool
		var env signoff.EnvironmentChange
		err := tx.QueryRow(ctx, `SELECT decision, reasons, coalesce(files, '[]'::jsonb), truncated,
				environment_state, environment_reason, environment_fix, environment_change, environment_full, environment_scripts FROM signoff_reviews
			WHERE run_id = $1 AND step = $2 ORDER BY id DESC LIMIT 1`, r.ID, r.Step).Scan(&decision, &reasons, &files, &truncated,
			&env.State, &env.Reason, &env.Fix, &env.Diff, &env.Full, &env.Scripts)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
		case err != nil:
			return SignoffAsk{}, err
		default:
			rv := &SignoffReview{Decision: decision, More: truncated, Environment: env}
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
// under the run's lock). ErrNotSignoff when the run is not on a sign-off step, waits on no question
// and nothing is bound.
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
var ErrInlineLocked error = audit.Words("too many wrong passwords in inline panels; wait, or decide in Intelligence")

// SignoffDecision is what the owner decided in the inline panel: Action approve (Approve sign-off,
// with an optional note) or reply (never an approval), and the ask's secrets: a value for every one,
// or WithoutSecrets, which dismisses them. Choice is the key of one of a question's choices, whose
// text is then the reply: it takes no Text and no secrets.
type SignoffDecision struct {
	Version        string // the SignoffAsk.Version the panel showed
	Action, Text   string
	Secrets        []SecretSubmission // the slots filled in
	WithoutSecrets bool
	Choice         string
}

// MaxSignoffSecrets bounds the password comparisons for one sign-off form.
const MaxSignoffSecrets = maxSecretsPerAsk

// DecideSignoffInline answers account's run runID as the authenticated owner. The caller passes
// a zero lockedSince for a live browser session, or the start of the password failure window for
// password authentication. The run must still wait on the exact ask d.Version names. The
// decision, any secrets stored with it and its audit row (request.password_try, approved or
// replied) commit together, or none does.
func (e *Engine) DecideSignoffInline(ctx context.Context, account int64, actor, runID string, d SignoffDecision, lockedSince time.Time) error {
	action := d.Action
	if action != SignoffInlineApprove && action != SignoffInlineReply {
		return bad("unknown sign-off action %q: want approve or reply", action)
	}
	if !uuidRe.MatchString(runID) {
		return ErrNotFound
	}
	text := strings.TrimSpace(d.Text)
	if d.Choice != "" && (action != SignoffInlineReply || text != "" || len(d.Secrets) > 0 || d.WithoutSecrets) {
		return bad("a choice is the whole reply: send nothing else with it")
	}
	if action == SignoffInlineReply && text == "" && len(d.Secrets) == 0 && d.Choice == "" {
		return bad("write a reply, or approve the sign-off")
	}
	for _, sec := range d.Secrets {
		if secretInText(text, sec.Value) {
			return ErrSecretInText
		}
	}
	if apiActorFrom(ctx).KeyID != "" || agentTokenActorFrom(ctx).TokenID != "" {
		return forbidden("inline sign-off is the owner's alone")
	}
	return pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		r, err := e.lockQueueAndRun(ctx, tx, account, runID)
		if err != nil {
			return err
		}
		if !lockedSince.IsZero() {
			failures, err := inlinePasswordFailuresTx(ctx, tx, account, lockedSince)
			if err != nil {
				return err
			}
			if failures >= MaxInlinePasswordFailures {
				return ErrInlineLocked
			}
		}
		s, err := e.signoffAskTx(ctx, tx, r, 0)
		if errors.Is(err, ErrNotSignoff) {
			return ErrSignoffAskChanged
		}
		if err != nil {
			return err
		}
		if !s.Waiting || strings.TrimSpace(d.Version) == "" || d.Version != s.Version() {
			return ErrSignoffAskChanged
		}
		if s.SecretsElsewhere {
			return ErrSignoffSecretsElsewhere
		}
		ctx = withTagAskShown(ctx, s.AskEventID)
		if s.Kind == SignoffQuestion {
			switch {
			case !lockedSince.IsZero():
				return forbidden("a question is answered in a signed-in Intelligence browser session")
			case action != SignoffInlineReply:
				return bad("a question is answered, not approved")
			case s.OnItsPage:
				return conflict("answer this question on the run's page")
			}
			ctx = withExpectedAskEventID(ctx, s.AskEventID)
		}
		if d.Choice != "" {
			if text, err = choiceText(s.Choices, d.Choice); err != nil {
				return err
			}
		}
		if err := e.answerSignoffTx(ctx, tx, account, actor, runID, s, d, text); err != nil {
			return err
		}
		outcome := map[string]string{SignoffInlineApprove: "approved", SignoffInlineReply: "replied"}[action]
		return recordSignoffInlineAttemptTx(ctx, tx, account, runID, s.AskEventID, action, outcome, "", e.Now())
	})
}

// answerSignoffTx answers s as d says, with its secrets: all explicit ones stored or all dismissed,
// while an optional inferred Credential slot may be left blank in one tap or filled to seal a value.
func (e *Engine) answerSignoffTx(ctx context.Context, tx pgx.Tx, account int64, actor, runID string, s SignoffAsk, d SignoffDecision, text string) error {
	approve := d.Action == SignoffInlineApprove
	if len(s.Secrets) == 0 {
		if len(d.Secrets) > 0 {
			return ErrSignoffNeedsSecrets // values the answer would drop
		}
		return e.replyTx(ctx, tx, account, runID, text, true, approve)
	}
	if !s.HasExplicitSecrets() {
		if len(d.Secrets) == 0 {
			return e.replyTx(ctx, tx, account, runID, text, true, approve)
		}
		if d.WithoutSecrets {
			return ErrSignoffNeedsSecrets // values the answer would drop
		}
		byID, err := e.checkSecretSubmissions(d.Secrets, text)
		if err != nil {
			return err
		}
		return e.submitSecretsTx(ctx, tx, account, actor, runID, byID, text, approve)
	}
	if d.WithoutSecrets {
		if len(d.Secrets) > 0 {
			return ErrSignoffNeedsSecrets // values the answer would drop
		}
		return e.replyTx(ctx, tx, account, runID, text, true, approve)
	}
	given := make(map[string]bool, len(d.Secrets))
	for _, sec := range d.Secrets {
		given[sec.ID] = true
	}
	for _, slot := range s.Secrets {
		if !slot.Inferred && !given[slot.ID] {
			return ErrSignoffNeedsSecrets
		}
	}
	byID, err := e.checkSecretSubmissions(d.Secrets, text)
	if err != nil {
		return err
	}
	return e.submitSecretsTx(ctx, tx, account, actor, runID, byID, text, approve)
}

// RecordSignoffInlineAttempt records one decision on a sign-off, or answer to a question, tried and
// refused in the inline panel (bad_password, locked or refused, with why), for ask askEventID (0 when
// unknown). One that is taken is recorded by DecideSignoffInline, in its own transaction.
func (e *Engine) RecordSignoffInlineAttempt(ctx context.Context, account int64, runID string, askEventID int64, action, outcome string, detail audit.Words) error {
	return pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		return recordSignoffInlineAttemptTx(ctx, tx, account, runID, askEventID, action, outcome, detail, e.Now())
	})
}

func recordSignoffInlineAttemptTx(ctx context.Context, tx pgx.Tx, account int64, runID string, askEventID int64, action, outcome string, detail audit.Words, at time.Time) error {
	var theirs bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM workflow_runs WHERE id = $1 AND account_id = $2)`, runID, account).Scan(&theirs); err != nil || !theirs {
		return err
	}
	return audit.RecordTry(ctx, tx, audit.CardTry{At: at, Account: account, RunID: runID, Decision: action, Outcome: outcome, Detail: detail, AskEventID: askEventID})
}

// Wrong passwords the account's sign-off panels (InlinePasswordFailures) take in
// InlinePasswordFailureWindow before they refuse password-authenticated decisions (signed-in sessions
// still work). The agent token panel asks for no password and never locks.
const (
	MaxInlinePasswordFailures   = 5
	InlinePasswordFailureWindow = 15 * time.Minute
)

// InlinePasswordFailures is how many wrong passwords the account's inline panels took since since
// (the sign-off panel's, and any the agent token panel recorded before it stopped asking for one):
// past MaxInlinePasswordFailures the account's password-authenticated sign-off panels refuse decisions for a while.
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
	err := tx.QueryRow(ctx, `SELECT count(*) FROM audit
		WHERE account_id = $1 AND at > $2 AND action = $3 AND data->>'outcome' = 'bad_password'`, account, since, audit.ActionPasswordTry).Scan(&n)
	return n, err
}
