package bot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/caller"
	"github.com/zachlatta/intelligence/internal/webpush"
)

// Turn statuses: queued -> starting -> running -> succeeded, failed or canceled.
const (
	TurnQueued    = "queued"
	TurnStarting  = "starting"
	TurnRunning   = "running"
	TurnSucceeded = "succeeded"
	TurnFailed    = "failed"
	TurnCanceled  = "canceled"
)

// Urgencies of a bot's notice, lowest first.
const (
	UrgencyLow       = "low"
	UrgencyNormal    = "normal"
	UrgencyUrgent    = "urgent"
	UrgencyEmergency = "emergency"
)

const (
	maxSummaryBytes     = 8 << 10
	maxNoticeTitle      = 200
	maxNoticeBodyRune   = 2000
	delegateLimitPerRun = 5
	maxChainRequests    = 5 // of one chain: a request to another bot, its answer, the next request, and so on
)

// Turn's Host is the only host whose key acts for it once it starts.
type Turn struct {
	ID          string     `json:"id"`
	Account     int64      `json:"-"`
	BotID       string     `json:"botId"`
	ThreadID    string     `json:"threadId"`
	Kind        string     `json:"kind"`
	ModelClass  string     `json:"modelClass"`
	RoutineID   *string    `json:"routineId,omitempty"`
	GoalID      *string    `json:"goalId,omitempty"`
	GoalRound   int        `json:"goalRound,omitempty"`
	GoalPhase   string     `json:"goalPhase,omitempty"`
	Status      string     `json:"status"`
	Outcome     string     `json:"outcome"`
	Replied     bool       `json:"replied"`
	NotifyCount int        `json:"notifyCount"`
	Host        string     `json:"host"`
	Provider    string     `json:"provider,omitempty"`
	Model       string     `json:"model,omitempty"`
	AgentID     string     `json:"agentId"`
	Summary     string     `json:"summary"`
	Error       string     `json:"error"`
	CreatedAt   time.Time  `json:"createdAt"`
	StartedAt   *time.Time `json:"startedAt,omitempty"`
	FinishedAt  *time.Time `json:"finishedAt,omitempty"`
	// StartFailures counts the starts that failed before an agent got the turn; a queued turn with
	// any is tried again at StartRetryAt (nil: as soon as its bot is free). StartFailed: it was given
	// up on, and RetryTurn tries it again; StartUncertain: its agent may have started all the same.
	StartFailures  int        `json:"startFailures,omitempty"`
	StartRetryAt   *time.Time `json:"startRetryAt,omitempty"`
	StartFailed    bool       `json:"startFailed,omitempty"`
	StartUncertain bool       `json:"startUncertain,omitempty"`
	// RetryOfTurnID is set on a retry queued after a provider/API error, or by the owner; ExcludeModel is
	// the failed provider/model route avoided when the bot uses a model group.
	RetryOfTurnID *string `json:"retryOfTurnId,omitempty"`
	ExcludeModel  string  `json:"excludeModel,omitempty"`
	// FromOwner: it has a message of the owner's. AskedMessageID is the owner's message it answers or
	// works for (0: none), and Reports that it hears the outcome of that (sides.go).
	FromOwner      bool  `json:"fromOwner,omitempty"`
	AskedMessageID int64 `json:"askedMessageId,omitempty"`
	Reports        bool  `json:"reports,omitempty"`
	// TopicID is the topic a comms turn answers in (comms.go).
	TopicID *string `json:"topicId,omitempty"`
	// Held: its reply was sent back as too long, and is posted when the turn ends with no other (tooLongTx).
	Held bool `json:"-"`
	// LimitMinutes is the owner's own limit for the turn (LimitTurn), 0 for its bot's; TimedOut: it ran
	// past its limit and was stopped (time_limit.go).
	LimitMinutes int  `json:"limitMinutes,omitempty"`
	TimedOut     bool `json:"timedOut,omitempty"`
}

const turnColumns = `id::text, account_id, bot_id::text, thread_id::text, kind, model_class, routine_id::text, goal_id::text, goal_round, goal_phase, status, outcome, replied,
	notify_count, host, provider, model, agent_id, summary, error, created_at, started_at, finished_at,
	start_failures, ` + startDue + `, start_failed, start_uncertain, retry_of_turn_id::text, exclude_model,
	from_owner, coalesce(asked_message_id, 0), reports, topic_id::text, reply_held_at IS NOT NULL AND NOT replied,
	coalesce(turn_limit_minutes, 0), timed_out`

// startDue is when a queued turn's next start is due (NULL: at once). A topic's turn has it in a
// column of its own: a server from before Channels, which must not start one, reads start_retry_at.
const startDue = `CASE WHEN kind = 'comms' THEN topic_due_at ELSE start_retry_at END`

func scanTurn(row pgx.Row) (Turn, error) {
	var t Turn
	err := row.Scan(&t.ID, &t.Account, &t.BotID, &t.ThreadID, &t.Kind, &t.ModelClass, &t.RoutineID, &t.GoalID, &t.GoalRound, &t.GoalPhase, &t.Status, &t.Outcome, &t.Replied,
		&t.NotifyCount, &t.Host, &t.Provider, &t.Model, &t.AgentID, &t.Summary, &t.Error, &t.CreatedAt, &t.StartedAt, &t.FinishedAt,
		&t.StartFailures, &t.StartRetryAt, &t.StartFailed, &t.StartUncertain, &t.RetryOfTurnID, &t.ExcludeModel, &t.FromOwner, &t.AskedMessageID, &t.Reports, &t.TopicID, &t.Held,
		&t.LimitMinutes, &t.TimedOut)
	if errors.Is(err, pgx.ErrNoRows) {
		return t, ErrNotFound
	}
	return t, err
}

func lockTurn(ctx context.Context, tx pgx.Tx, account int64, id string) (Turn, error) {
	id = strings.TrimSpace(id)
	if !uuidRe.MatchString(id) {
		return Turn{}, ErrNotFound
	}
	return scanTurn(tx.QueryRow(ctx, `SELECT `+turnColumns+` FROM bot_turns WHERE id = $1::uuid AND account_id = $2 FOR UPDATE`, id, account))
}

// GetTurn reads any status; another account's turn is ErrNotFound.
func (s *Store) GetTurn(ctx context.Context, account int64, id string) (Turn, error) {
	if !uuidRe.MatchString(strings.TrimSpace(id)) {
		return Turn{}, ErrNotFound
	}
	return scanTurn(s.DB.QueryRow(ctx, `SELECT `+turnColumns+` FROM bot_turns WHERE id = $1::uuid AND account_id = $2`, strings.TrimSpace(id), account))
}

// NextTurn is the oldest queued turn of the account's bot botID, or ErrNotFound.
func (s *Store) NextTurn(ctx context.Context, account int64, botID string) (Turn, error) {
	return scanTurn(s.DB.QueryRow(ctx, `SELECT `+turnColumns+` FROM bot_turns WHERE account_id = $1 AND bot_id = $2::uuid AND status = 'queued'
		ORDER BY created_at, id LIMIT 1`, account, botID))
}

// StartTurn moves the account's queued turn id to starting on host (the execution engine's
// claim): only host's key acts for it from then on. A bot runs one turn at a time in each lane (a
// thread, or a routine), and only while active.
func (s *Store) StartTurn(ctx context.Context, account int64, id, host, agentID string) (Turn, error) {
	host = strings.TrimSpace(host)
	if host == "" {
		return Turn{}, bad("a turn starts on a host")
	}
	return s.moveTurn(ctx, account, id, func(tx pgx.Tx, t *Turn, now time.Time) error {
		if t.Status != TurnQueued {
			return conflict("turn %s is %s, not queued", t.ID, t.Status)
		}
		var status string
		if err := tx.QueryRow(ctx, `SELECT status FROM bots WHERE id = $1 AND deleted_at IS NULL`, t.BotID).Scan(&status); err != nil || status != StatusActive {
			return conflict("the bot is not active")
		}
		_, err := tx.Exec(ctx, `UPDATE bot_turns SET status = 'starting', host = $2, agent_id = $3, started_at = $4 WHERE id = $1`, t.ID, host, caller.Clean(agentID), now)
		if isUnique(err, "bot_turns_one_active") {
			return conflict("the bot is already running a turn of this thread or routine")
		}
		return err
	})
}

// RunTurn moves the account's starting turn id, on host, to running.
func (s *Store) RunTurn(ctx context.Context, account int64, id, host string) (Turn, error) {
	return s.moveTurn(ctx, account, id, func(tx pgx.Tx, t *Turn, now time.Time) error {
		if t.Host != host {
			return ErrNotFound
		}
		if t.Status != TurnStarting {
			return conflict("turn %s is %s, not starting", t.ID, t.Status)
		}
		_, err := tx.Exec(ctx, `UPDATE bot_turns SET status = 'running', running_at = $2 WHERE id = $1`, t.ID, now)
		return err
	})
}

// moveTurn runs fn on the account's turn id under its row lock, then announces its bot and
// returns the turn as fn left it.
func (s *Store) moveTurn(ctx context.Context, account int64, id string, fn func(tx pgx.Tx, t *Turn, now time.Time) error) (Turn, error) {
	var out Turn
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		t, err := lockTurn(ctx, tx, account, id)
		if err != nil {
			return err
		}
		if err := fn(tx, &t, s.now()); err != nil {
			return err
		}
		if err := publish(ctx, tx, account, t.BotID); err != nil {
			return err
		}
		out, err = scanTurn(tx.QueryRow(ctx, `SELECT `+turnColumns+` FROM bot_turns WHERE id = $1`, t.ID))
		return err
	})
	return out, err
}

// hostTurn runs fn for host on the account's turn id, which host must be running (starting or
// running). A turn another host runs, or another account's, is ErrNotFound; one that has
// finished or not started is a conflict. The bot is the turn's own: a caller never names one.
func (s *Store) hostTurn(ctx context.Context, account int64, host, id string, fn func(tx pgx.Tx, t *Turn, now time.Time) error) (Turn, error) {
	return s.moveTurn(ctx, account, id, func(tx pgx.Tx, t *Turn, now time.Time) error {
		if host == "" || t.Host != host {
			return ErrNotFound
		}
		if t.Status != TurnStarting && t.Status != TurnRunning {
			return conflict("turn %s is %s: a host acts only for a turn it is running", t.ID, t.Status)
		}
		if t.Status == TurnStarting {
			if _, err := tx.Exec(ctx, `UPDATE bot_turns SET status = 'running', running_at = $2 WHERE id = $1`, t.ID, now); err != nil {
				return err
			}
			t.Status = TurnRunning
		}
		return fn(tx, t, now)
	})
}

// HostTurn is the account's turn id, when host is running it (else ErrNotFound or a conflict).
func (s *Store) HostTurn(ctx context.Context, account int64, host, id string) (Turn, error) {
	var out Turn
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		t, err := lockTurn(ctx, tx, account, id)
		if err != nil {
			return err
		}
		if host == "" || t.Host != host {
			return ErrNotFound
		}
		if t.Status != TurnStarting && t.Status != TurnRunning {
			return conflict("turn %s is %s: a host acts only for a turn it is running", t.ID, t.Status)
		}
		out = t
		return nil
	})
	return out, err
}

// turnActor is the turn as the author of what it writes: a chat or goal turn's are the bot's, a
// reflection's the reflection's, a routine's or heartbeat's the routine's.
func turnActor(t Turn) Actor {
	origin := OriginRoutine
	switch t.Kind {
	case "message", "goal":
		origin = OriginBot
	case KindReflect:
		origin = OriginReflect
	}
	return Actor{Name: "turn:" + t.ID, Origin: origin, TurnID: t.ID}
}

// Reply posts text to the thread of the turn host is running, as the bot, and marks the turn
// replied so the agent's final transcript message is not posted again; in a topic's turn, to the topic.
// One that is too long for the owner is sent back once instead (tooLongTx), but not a topic's.
func (s *Store) Reply(ctx context.Context, account int64, host, turnID, text string) (Message, error) {
	return s.reply(ctx, account, host, turnID, text, false, "")
}

// AckReply posts a short word of what the turn is checking or, once per request at most, before a step that will
// likely take over 20 s, the part of the answer it has already checked: in at most 60 words, only facts that no
// later step should change, and what it is still checking. An urgent step (an alert, heat, a lockout) always goes
// first, and after only these a turn is never to end with NO_REPLY: its full answer is still owed. ackPrompt asks for
// all that: nothing here counts or checks it, and both are stored alike, as bot_messages.ack. Neither is its answer,
// which is still complete, does not repeat that part at length, and says first if a later check changed it: the turn
// has not replied, so the owner's follow-ups still steer into it, its final answer is still posted and told to the
// owner, and failing after it is failing to answer. A topic's turn has none.
func (s *Store) AckReply(ctx context.Context, account int64, host, turnID, text string) (Message, error) {
	return s.reply(ctx, account, host, turnID, text, true, "")
}

func (s *Store) reply(ctx context.Context, account int64, host, turnID, text string, ack bool, later string) (Message, error) {
	text, err := checkBody(text)
	if err != nil {
		return Message{}, err
	}
	var out Message
	var refusal error
	_, err = s.outwardTurn(ctx, account, host, turnID, func(tx pgx.Tx, t *Turn, now time.Time) error {
		var due time.Time
		if later != "" {
			var err error
			if err = mayPromise(*t); err == nil {
				due, err = followupTime(later, now)
			}
			if err != nil {
				return err
			}
		}
		if t.Kind == KindComms {
			if ack { // the topic would take it for what the bot said
				return conflict("a topic's turn posts no ack: go on, and answer in the topic")
			}
			a := turnActor(*t)
			posted, err := replyInTopicTx(ctx, tx, account, *t, text, now)
			out = Message{ID: posted.Message.ID, BotID: t.BotID, ThreadID: t.ThreadID, Role: "bot", Origin: a.Origin, Author: a.Name, Body: text, TurnID: t.ID, CreatedAt: now}
			return err
		}
		// A short word of what it is checking is no answer to send back, and a reply that promises is posted as it is:
		// kept back, and posted for the bot later (postHeld), it would have lost its promise.
		_, asks, looked := s.replyAskTx(ctx, tx, *t, text, now)
		if !ack && later == "" {
			var err error
			if refusal, err = s.tooLongTx(ctx, tx, *t, text, now); err != nil {
				return err
			}
			if refusal, err = s.askSettledTx(ctx, tx, *t, text, asks, refusal, now); err != nil || refusal != nil {
				return err
			}
		}
		var err error
		if out, err = postReplyTx(ctx, tx, *t, text, ack, now); err != nil {
			return err
		}
		if looked {
			recordReplyTx(ctx, tx, *t, pathReply, out.ID, asks, false, now)
		}
		if later == "" {
			return nil
		}
		return promiseTx(ctx, tx, *t, &out, due, now)
	})
	if err == nil && refusal != nil {
		return Message{}, refusal
	}
	return out, err
}

// postReplyTx posts text to turn t's thread as its reply, or as an ack, which is not one (AckReply).
func postReplyTx(ctx context.Context, tx pgx.Tx, t Turn, text string, ack bool, now time.Time) (Message, error) {
	a := turnActor(t)
	out := Message{BotID: t.BotID, ThreadID: t.ThreadID, Role: "bot", Origin: a.Origin, Author: a.Name, Body: text, TurnID: t.ID, CreatedAt: now}
	if err := tx.QueryRow(ctx, `INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, turn_id, created_at, ack)
		VALUES ($1, $2, $3, 'bot', $4, $5, $6, $7, $8, $9) RETURNING id`, t.Account, t.BotID, t.ThreadID, a.Origin, a.Name, text, t.ID, now, ack).Scan(&out.ID); err != nil {
		return out, err
	}
	if !ack { // the turn's cards go with its answer
		if _, err := captureTurnMCPAppsTx(ctx, tx, t.Account, t, out.ID, now); err != nil {
			return out, err
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE bot_threads SET last_message_at = $2 WHERE id = $1`, t.ThreadID, now); err != nil || ack {
		return out, err
	}
	_, err := tx.Exec(ctx, `UPDATE bot_turns SET replied = true, outcome = 'replied' WHERE id = $1`, t.ID)
	return out, err
}

func clipSummary(s string) (string, error) {
	s = strings.TrimSpace(s)
	if len(s) > maxSummaryBytes || !utf8Valid(s) {
		return "", bad("the summary must be UTF-8 text of at most %d bytes", maxSummaryBytes)
	}
	return s, nil
}

// Quiet marks the routine or heartbeat turn host is running as having found nothing new
// (outcome no_change), without posting to its thread.
func (s *Store) Quiet(ctx context.Context, account int64, host, turnID, summary string) (Turn, error) {
	summary, err := clipSummary(summary)
	if err != nil {
		return Turn{}, err
	}
	return s.hostTurn(ctx, account, host, turnID, func(tx pgx.Tx, t *Turn, now time.Time) error {
		if t.Replied || t.Kind == KindComms && t.Outcome == "replied" {
			return conflict("turn %s already replied: it changed something", t.ID)
		}
		if t.Held {
			return conflict("the reply of turn %s was sent back, not dropped: send it again, or it is posted as it is", t.ID)
		}
		_, err := tx.Exec(ctx, `UPDATE bot_turns SET outcome = 'no_change', summary = CASE WHEN $2 = '' THEN summary ELSE $2 END WHERE id = $1`, t.ID, summary)
		return err
	})
}

// finish ends the turn host is running as status (succeeded or failed). A routine's turn counts
// toward its consecutive failures; past its limit the routine pauses itself.
func (s *Store) finish(ctx context.Context, account int64, host, turnID, status, summary, errText string) (Turn, error) {
	summary, err := clipSummary(summary)
	if err != nil {
		return Turn{}, err
	}
	errText, err = clipSummary(errText)
	if err != nil {
		return Turn{}, err
	}
	if status == TurnFailed && errText == "" {
		errText = "failed"
	}
	var pushes []pending
	out, err := s.hostTurn(ctx, account, host, turnID, func(tx pgx.Tx, t *Turn, now time.Time) error {
		pushes = nil
		outcome := t.Outcome
		switch {
		case status == TurnFailed:
			outcome = "failed"
		case outcome == "":
			outcome = "done"
		}
		if _, err := tx.Exec(ctx, `UPDATE bot_turns SET status = $2, outcome = $3,
			-- Keep the quiet reason of a run wake, even an empty one.
			-- A later done summary cannot supply a missing reason.
			summary = CASE WHEN $4 = '' OR $3 = 'no_change' AND (
				summary <> '' AND main_seen_id IS NOT NULL OR EXISTS (
					SELECT 1 FROM bot_messages m JOIN bot_run_outcomes o ON o.message_id=m.id
					WHERE m.turn_id=$1)) THEN summary ELSE $4 END,
			error = $5, finished_at = $6 WHERE id = $1`, t.ID, status, outcome, summary, errText, now); err != nil {
			return err
		}
		if status == TurnSucceeded {
			return turnSucceededTx(ctx, tx, *t, now)
		}
		t.Replied = t.Replied || t.Held // posted as its status changed
		p, err := finishFailedRetryNoticeTx(ctx, tx, account, *t, errText, false, now)
		pushes = addPending(pushes, p)
		return err
	})
	if err == nil {
		s.sendPushes(ctx, pushes)
	}
	return out, err
}

// Done ends the turn host is running as succeeded.
func (s *Store) Done(ctx context.Context, account int64, host, turnID, summary string) (Turn, error) {
	return s.finish(ctx, account, host, turnID, TurnSucceeded, summary, "")
}

// Fail ends the turn host is running as failed, with why.
func (s *Store) Fail(ctx context.Context, account int64, host, turnID, why string) (Turn, error) {
	return s.finish(ctx, account, host, turnID, TurnFailed, "", why)
}

// CancelTurn cancels the account's unfinished turn turnID of the bot ref names.
func (s *Store) CancelTurn(ctx context.Context, account int64, actor Actor, ref, turnID string) (Turn, error) {
	return s.changeBotTurn(ctx, account, actor, ActionBotTurnCancel, ref, turnID, func(tx pgx.Tx, _ Bot, t Turn, now time.Time) error {
		switch t.Status {
		case TurnQueued, TurnStarting, TurnRunning:
		default:
			return conflict("turn %s already %s", t.ID, t.Status)
		}
		if _, err := tx.Exec(ctx, `UPDATE bot_turns SET status = 'canceled', outcome = 'canceled', canceled_by = $2, finished_at = $3, start_retry_at = NULL WHERE id = $1`,
			t.ID, actor.Name, now); err != nil {
			return err
		}
		return stopAgent(ctx, tx, t, now)
	})
}

// stopAgent asks canceled turn t's host to stop its Paseo agent, which would else work on in the
// folder the lane's next turn gets. One still starting has none yet: turnStarted stops it. A
// container turn's goes with its container.
func stopAgent(ctx context.Context, tx pgx.Tx, t Turn, now time.Time) error {
	if t.Host == "" || t.AgentID == "" {
		return nil
	}
	var known bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM bot_turns t JOIN agents a ON a.host = t.host AND a.id = t.agent_id
		WHERE t.id = $1 AND t.runtime = 'paseo')`, t.ID).Scan(&known); err != nil || !known {
		return err
	}
	if err := pgx.BeginFunc(ctx, tx, func(sp pgx.Tx) error { // a savepoint: a refusal leaves the turn canceled all the same
		return stopAgentTx(ctx, sp, t.Host, t.AgentID, now)
	}); err != nil {
		log.Printf("bot %s turn %s: its agent was not stopped: %v", t.BotID, t.ID, err)
	}
	return nil
}

// Notice is what a turn asks to tell the owner.
type Notice struct {
	Title   string `json:"title"`
	Body    string `json:"body"`
	Urgency string `json:"urgency"`

	// With OwnerMain it is a post in the main chat too, from a turn that works elsewhere (turnPostTx).
	Reason         string  `json:"reason"`  // decision, asked or urgent: why it needs the owner
	About          []int64 `json:"about"`   // the messages it is about; the turn's newest when none
	Asked          int64   `json:"asked"`   // the owner's message it is the outcome of; the turn's own when 0
	Request        string  `json:"request"` // the proposal, permission request or run at its sign-off a decision is about (postRequestTx)
	WithdrawReason string  `json:"withdrawReason,omitempty"`
	Withdraw       string  `json:"withdraw"` // a post of the bot's it needs answered no more (WithdrawPost), and nothing else
	PassOn         string  `json:"passOn"`   // a post that the owner's messages of this turn answer (PassAnswerOn), and nothing else
	Kind           string  `json:"kind"`     // why only they can make a decision: one of decisionKinds (question_kinds.go)
	New            bool    `json:"new"`      // a decision that is none of what the owner is asked already (question_joins.go)
	Join           string  `json:"join"`     // a question of the account's whose answer the turn waits for as well (JoinQuestion), and nothing else
	Settle         string  `json:"settle"`   // a question of the account's that the owner's own message Ref answered (SettlePost), and nothing else
	Ref            Ref     `json:"ref"`
	Check          string  `json:"check"` // the check that this turn made of what a decision is about (ask_gate.go)
}

// Notified is what became of a notice: delivered (a notification_events row, and a Web Push)
// or held back by the bot's notify policy or quiet hours (Reason).
type Notified struct {
	Notified bool   `json:"notified"`
	EventID  int64  `json:"eventId,omitempty"`
	Reason   string `json:"reason,omitempty"`
	PostID   string `json:"postId,omitempty"`     // the post in the main chat (bot_owner_posts)
	Post     string `json:"postStatus,omitempty"` // posted, waiting (a decision behind an open one) or released (asked in its topic alone)
	Answer   string `json:"answer,omitempty"`     // the owner's, to a question that was joined after it (JoinQuestion)
}

// passes: emergency always passes; all lets everything through, important drops low,
// urgent_only keeps urgent, none holds back everything else.
func passes(policy, urgency string) bool {
	if urgency == UrgencyEmergency {
		return true
	}
	switch policy {
	case NotifyAll:
		return true
	case NotifyImportant:
		return urgency != UrgencyLow
	case NotifyUrgentOnly:
		return urgency == UrgencyUrgent
	}
	return false
}

// noticeHeldBackReason returns the reason a bot's notify policy or quiet hours hold back a notice
// at urgency, or "" when it is allowed through. Emergency notices are never held back.
func noticeHeldBackReason(policy string, quietRaw json.RawMessage, urgency string, now time.Time) string {
	if urgency == UrgencyEmergency {
		return ""
	}
	var quiet QuietHours
	_ = json.Unmarshal(quietRaw, &quiet)
	switch {
	case !passes(policy, urgency):
		return "held back: the bot's notify policy is " + policy
	case urgency != UrgencyUrgent && quiet.quiet(now):
		return "held back: quiet hours"
	default:
		return ""
	}
}

// Notify tells the account's owner what the turn host is running asks: a notification_events
// row (kind bot_alert, conversation bot-<bot id>, link /bots/<slug>) and a Web Push, unless the
// bot's notify policy or quiet hours hold it back. A turn sends at most one ordinary notice and
// one urgent notice (never refusing urgent because an ordinary notice was already sent). From a turn
// beside the main chat of a bot with OwnerMain it is a post there too, which says why it needs the owner
// (Notice.Reason), and the notice links to the post. A decision that waits behind an open one is told of when posted.
// A decision that a topic's turn needs is asked in the topic, which then waits on the owner, and its record is the post
// (one_question.go). An urgent one that waits behind an open decision is told of at once, and not again when posted.
func (s *Store) Notify(ctx context.Context, account int64, host, turnID string, n Notice) (Notified, error) {
	title, err := oneLine("title", n.Title, maxNoticeTitle, true)
	if err != nil {
		return Notified{}, err
	}
	body := strings.TrimSpace(n.Body)
	if len([]rune(body)) > maxNoticeBodyRune || !utf8Valid(body) {
		return Notified{}, bad("the body is longer than %d characters", maxNoticeBodyRune)
	}
	urgency, reason := strings.TrimSpace(n.Urgency), strings.TrimSpace(n.Reason)
	switch reason {
	case "", ReasonDecision, ReasonAsked, ReasonUrgent:
	default:
		return Notified{}, bad("give %s, not %q", reasonsHelp, reason)
	}
	if reason == "" && (urgency == UrgencyUrgent || urgency == UrgencyEmergency) {
		reason = ReasonUrgent
	}
	if strings.TrimSpace(n.Request) != "" && reason != ReasonDecision {
		return Notified{}, bad("--request goes with --reason decision: it is what the owner is to decide")
	}
	if reason == ReasonUrgent && urgency == "" {
		urgency = UrgencyUrgent
	}
	if urgency == "" {
		urgency = UrgencyNormal
	}
	switch urgency {
	case UrgencyLow, UrgencyNormal, UrgencyUrgent, UrgencyEmergency:
	default:
		return Notified{}, bad("urgency is low, normal, urgent or emergency, not %q", urgency)
	}
	var out Notified
	var b Bot
	var refusal error
	var formattedTitle, formattedBody, noticeURL, cardKey, check string
	_, err = s.outwardTurn(ctx, account, host, turnID, func(tx pgx.Tx, t *Turn, now time.Time) error {
		var err error
		if b, err = loadBot(ctx, tx, account, t.BotID, false); err != nil {
			return err
		}
		held, err := proposalNoticeHeldTx(ctx, tx, account, n.Request, title+"\n"+body)
		if err != nil {
			return err
		}
		if held {
			return conflict("this proposal is waiting for a bot decision")
		}
		isEmergency := urgency == UrgencyEmergency
		if isEmergency && !b.AllowEmergencyNotices {
			return forbidden("this bot does not have permission to send emergency notices; use --urgency urgent instead")
		}
		var urgentNotified, emergencyNotified bool
		if err := tx.QueryRow(ctx, `SELECT urgent_notified, emergency_notified FROM bot_turns WHERE id = $1`, t.ID).Scan(&urgentNotified, &emergencyNotified); err != nil {
			return err
		}
		isUrgent := urgency == UrgencyUrgent
		sent := t.NotifyCount // without the emergency one, which takes nothing from the others
		if emergencyNotified {
			sent--
		}
		switch {
		case isEmergency && emergencyNotified:
			return &Error{Status: 429, Msg: "a turn sends at most 1 emergency notice"}
		case isEmergency:
			// An emergency notice is never blocked by ordinary or urgent notices already sent in this turn.
		case isUrgent && urgentNotified:
			return &Error{Status: 429, Msg: "a turn sends at most 1 urgent notice"}
		case !isUrgent && sent >= notifyLimitPerRun && urgentNotified:
			return &Error{Status: 429, Msg: "a turn already sent an urgent notice"}
		case !isUrgent && sent >= notifyLimitPerRun:
			return &Error{Status: 429, Msg: "a turn sends at most 1 ordinary notice (an urgent notice is still allowed)"}
		}
		if reason == ReasonDecision {
			also, err := sentBackTx(ctx, tx, b, *t, asking{title: title, body: body, urgency: urgency, kind: n.Kind, request: n.Request, isNew: n.New}, now)
			if err != nil {
				return err
			}
			if check, refusal, err = s.gateAskTx(ctx, tx, b, *t, structuredAsk{path: askNotice, name: title, text: title + "\n" + body, urgency: urgency, named: n.Request, check: n.Check, also: also}, now); err != nil || refusal != nil {
				return err
			}
		}
		// Record that this turn asked the owner even if policy or quiet hours hold the push back,
		// so the bot's reply stays visible in unread_count.
		if _, err := tx.Exec(ctx, `UPDATE bot_turns SET asked_owner = true WHERE id = $1`, t.ID); err != nil {
			return err
		}
		thread, msgID := t.ThreadID, int64(0)
		var cardKind, cardID string
		if t.Kind == KindComms && reason == ReasonDecision {
			p, err := askInTopicTx(ctx, tx, account, b, *t, Notice{Title: title, Body: body, Urgency: urgency, Kind: n.Kind, Request: n.Request, New: n.New}, now)
			if err != nil {
				return err
			}
			out.PostID, out.Post = p.ID, p.Status
			if err := restsOnTx(ctx, tx, p.ID, check); err != nil {
				return err
			}
			if p.Status == PostWaiting && urgency != UrgencyUrgent {
				out.Reason = "asked in the topic. An earlier decision is still open in your main chat: this one is posted there, and told, once that is answered"
				_, err := tx.Exec(ctx, `UPDATE bot_turns SET notify_count = notify_count + 1 WHERE id = $1`, t.ID) // its one notice comes later
				return err
			}
			if kind, topic, is := p.topicCard(); is {
				cardKind, cardID = kind, topic
			} else {
				cardKind, cardID = p.card()
				thread, msgID = b.DefaultThreadID, p.Message
			}
		} else if b.OwnerMain && t.ThreadID != b.DefaultThreadID {
			p, err := turnPostTx(ctx, tx, b, *t, Notice{Title: title, Body: body, Urgency: urgency, Reason: reason, Kind: n.Kind, About: n.About, Asked: n.Asked, Request: n.Request, New: n.New}, now)
			if err != nil {
				return err
			}
			out.PostID, out.Post = p.ID, p.Status
			if reason == ReasonDecision {
				cardKind, cardID = p.card()
				if !p.Again {
					if err := restsOnTx(ctx, tx, p.ID, check); err != nil {
						return err
					}
				}
			}
			thread, msgID = b.DefaultThreadID, p.Message
			if err := publish(ctx, tx, account, b.ID); err != nil {
				return err
			}
			if p.Again {
				out.Reason = "you asked the owner about this group of bot changes already, in that post: one goes for all of them, and nothing more was sent"
				return nil
			}
			if p.Status == PostWaiting {
				out.Reason = "an earlier decision is still open: this one is posted, and told, once that is answered"
				return nil
			}
		}
		if reason == ReasonDecision && t.Kind != KindComms && out.PostID == "" {
			q, err := postRequestTx(ctx, tx, account, n.Request, title+"\n"+body)
			if err != nil {
				return err
			}
			cardKind, cardID = q.Kind, q.ID
		}
		postMsgID := msgID // the turn's own message comes when it ends
		if msgID == 0 {
			msgID = turnMessageIDTx(ctx, tx, t.ID)
		}
		if reason := noticeHeldBackReason(b.NotifyPolicy, b.QuietHours, urgency, now); reason != "" {
			out.Reason = reason
			return nil
		}
		formattedTitle = clipText(noticeTitle(b.Name, title), maxNoticeTitle)
		formattedBody = clipText(webpush.PlainText(InView(body)), maxNoticeBodyRune)
		if noticeURL, err = noticeURLTx(ctx, tx, b, thread, msgID); err != nil {
			return err
		}
		eventUrgency := urgency
		alertLevel := ""
		if isEmergency {
			// Keep urgency = "urgent" so older Android app versions (v3) treat it as urgent, not normal.
			eventUrgency = UrgencyUrgent
			alertLevel = webpush.AlertLevelEmergency
		}
		id, err := webpush.RecordEvent(ctx, tx, account, webpush.NotificationEvent{
			Kind: "bot_alert", ConversationID: "bot-" + b.ID, ConversationTitle: b.Name,
			Title: formattedTitle, Body: formattedBody, URL: noticeURL, Tag: "bot-" + b.ID,
			Urgency: eventUrgency, AlertLevel: alertLevel, CreatedAt: now, TurnID: t.ID, MessageID: postMsgID,
		})
		if err != nil {
			return err
		}
		cardKey, err = webpush.LinkCard(ctx, tx, account, id, cardKind, cardID, out.PostID)
		if err != nil {
			return err
		}
		out.Notified, out.EventID = true, id
		_, err = tx.Exec(ctx, `UPDATE bot_turns
			SET notify_count = notify_count + 1,
			    urgent_notified = urgent_notified OR $2,
			    emergency_notified = emergency_notified OR $3,
			    outcome = CASE WHEN outcome = '' THEN 'notified' ELSE outcome END
			WHERE id = $1`, t.ID, isUrgent, isEmergency)
		return err
	})
	if err == nil && refusal != nil { // committed: it is sent back once
		return Notified{}, refusal
	}
	if err != nil || !out.Notified || s.Push == nil {
		return out, err
	}
	if _, _, perr := s.Push.SendAccount(ctx, account, webpush.Message{Title: formattedTitle, Body: formattedBody, URL: noticeURL,
		Tag: "bot-" + b.ID, CardKey: cardKey, SuppressAndroidBrowserIfSSE: true}); perr != nil {
		log.Printf("bot %s: push: %v", b.ID, perr)
	}
	return out, nil
}

// HostFiles is the files of the bot whose turn host is running, without content.
func (s *Store) HostFiles(ctx context.Context, account int64, host, turnID, prefix string) ([]File, error) {
	t, err := s.HostTurn(ctx, account, host, turnID)
	if err != nil {
		return nil, err
	}
	return s.listFiles(ctx, account, t.BotID, prefix)
}

// HostReadFile is one file of the bot whose turn host is running.
func (s *Store) HostReadFile(ctx context.Context, account int64, host, turnID, path string) (File, error) {
	t, err := s.HostTurn(ctx, account, host, turnID)
	if err != nil {
		return File{}, err
	}
	return s.readFile(ctx, account, t.BotID, path)
}

// HostSearchFiles searches the files of the bot whose turn host is running, and no other bot's.
func (s *Store) HostSearchFiles(ctx context.Context, account int64, host, turnID, query string, limit int) ([]SearchHit, error) {
	t, err := s.HostTurn(ctx, account, host, turnID)
	if err != nil {
		return nil, err
	}
	return s.searchFiles(ctx, account, t.BotID, query, limit)
}

// HostWriteFile writes a file of the bot whose turn host is running, as the turn. With no
// expectSHA256 it is merged with what others saved there since the turn started (turnWrite).
// Its Warning is for the turn, when the file came near the limit.
func (s *Store) HostWriteFile(ctx context.Context, account int64, host, turnID, path, content, expectSHA256 string) (File, error) {
	path, err := CleanPath(path)
	if err != nil {
		return File{}, err
	}
	if err := checkContent(content); err != nil {
		return File{}, err
	}
	var out File
	expect := strings.TrimSpace(expectSHA256)
	_, err = s.hostTurn(ctx, account, host, turnID, func(tx pgx.Tx, t *Turn, now time.Time) error {
		var err error
		if out, err = turnWrite(ctx, tx, *t, path, content, expect, now); err != nil {
			return err
		}
		out.Warning, err = warnNearLimit(ctx, tx, *t, out)
		return err
	})
	return out, err
}

// HostDeleteFile deletes a file of the bot whose turn host is running, as the turn.
func (s *Store) HostDeleteFile(ctx context.Context, account int64, host, turnID, path string) error {
	path, err := CleanPath(path)
	if err != nil {
		return err
	}
	_, err = s.hostTurn(ctx, account, host, turnID, func(tx pgx.Tx, t *Turn, now time.Time) error {
		return turnDelete(ctx, tx, *t, path, now)
	})
	return err
}

// DelegateOptions configures optional goal creation when the primary bot delegates to a specialist.
type DelegateOptions struct {
	AsGoal    bool
	Title     string
	Criteria  string
	MaxRounds int
	NoAnswer  bool // it wants no answer sent back
	Urgent    bool // it cannot wait behind the bot's other background work
}

// DelegateResult is what DelegateWithOptions returns: the posted message and, when AsGoal is true,
// the tracked goal created on the target specialist bot.
type DelegateResult struct {
	Message Message `json:"message"`
	Goal    *Goal   `json:"goal,omitempty"`
}

// Delegate posts text from an active turn of the account's primary bot to another live bot, in its
// background thread or main chat (threadFor; origin_class = 'bot'), queuing or steering a turn on the target bot.
func (s *Store) Delegate(ctx context.Context, account int64, host, turnID, targetRef, text string) (Message, error) {
	res, err := s.DelegateWithOptions(ctx, account, host, turnID, targetRef, text, DelegateOptions{})
	return res.Message, err
}

// mayHandOnTx refuses to have turn ask another bot for something when another bot asked it for something: that
// one does its work itself. The answer to a request of the turn's own bot is no such thing, so with it the bot
// may take the next step, until the chain of requests and answers that led here has maxChainRequests.
func mayHandOnTx(ctx context.Context, tx pgx.Tx, turn string) error {
	var asked bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM bot_messages m WHERE m.turn_id = $1 AND m.role = 'user' AND m.origin_class = 'bot'
		AND NOT EXISTS (SELECT 1 FROM bot_messages q JOIN bot_turns s ON s.id = q.from_turn_id JOIN bot_turns w ON w.id = m.from_turn_id
			WHERE q.id = m.answer_to_message_id AND s.bot_id = m.bot_id AND w.bot_id = q.bot_id))`, turn).Scan(&asked); err != nil {
		return err
	}
	if asked {
		return forbidden("delegation depth limit reached: a delegated turn cannot delegate again")
	}
	// Back from the turn: an answer it had, the request that answers, the turn that made it (n more), and
	// so on. A turn that was tried again has its messages in the later try; before keeps the way going back.
	var n int
	if err := tx.QueryRow(ctx, `WITH RECURSIVE chain (turn, before, n) AS (
			SELECT $1::uuid, 9223372036854775807::bigint, 0
			UNION
			SELECT s.turn, s.before, chain.n + s.step FROM chain CROSS JOIN LATERAL (
				SELECT q.from_turn_id, q.id, 1 FROM bot_messages a JOIN bot_messages q ON q.id = a.answer_to_message_id
				WHERE a.turn_id = chain.turn AND a.id < chain.before AND a.role = 'user' AND a.origin_class = 'bot' AND q.from_turn_id IS NOT NULL
				UNION ALL
				SELECT r.id, chain.before, 0 FROM bot_turns r WHERE r.retry_of_turn_id = chain.turn
			) s (turn, before, step) WHERE chain.n < $2)
		SELECT max(n) FROM chain`, turn, maxChainRequests).Scan(&n); err != nil {
		return err
	}
	if n >= maxChainRequests {
		return forbidden("this is a chain of %d requests to other bots, each made with the answer to the one before, and that is the most: "+
			"do not ask another. Instead tell the owner what came of it and what is missing, or stop", n)
	}
	return nil
}

// DelegateWithOptions delegates text from an active turn of the account's primary bot to another
// live bot. When opts.AsGoal is true, it creates a tracked goal on the target bot (created_by =
// 'delegate') instead of a plain one-off message turn.
func (s *Store) DelegateWithOptions(ctx context.Context, account int64, host, turnID, targetRef, text string, opts DelegateOptions) (DelegateResult, error) {
	text, err := checkBody(text)
	if err != nil {
		return DelegateResult{}, err
	}
	var res DelegateResult
	_, err = s.outwardTurn(ctx, account, host, turnID, func(tx pgx.Tx, t *Turn, now time.Time) error {
		src, err := loadBot(ctx, tx, account, t.BotID, false)
		if err != nil {
			return err
		}
		if !src.Primary {
			return forbidden("only the account's primary bot can delegate to another bot")
		}
		if t.Kind == KindComms { // a topic's budget counts what it starts
			return forbidden("a topic's turn does not delegate: mention the bot in the topic")
		}
		if err := mayHandOnTx(ctx, tx, t.ID); err != nil {
			return err
		}
		author := "bot:" + src.Slug + ":turn:" + t.ID
		var used int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM bot_messages WHERE account_id = $1 AND role = 'user' AND origin_class = 'bot' AND author = $2`,
			account, author).Scan(&used); err != nil {
			return err
		}
		if used >= delegateLimitPerRun {
			return &Error{Status: 429, Msg: fmt.Sprintf("a turn delegates at most %d times", delegateLimitPerRun)}
		}
		dst, err := loadBot(ctx, tx, account, targetRef, true)
		if err != nil {
			return err
		}
		if dst.ID == src.ID {
			return bad("a bot cannot delegate to itself")
		}
		if opts.AsGoal {
			g, err := createGoalTx(ctx, tx, account, dst, CreateGoalInput{
				Title:          opts.Title,
				Objective:      text,
				Criteria:       opts.Criteria,
				MaxRounds:      opts.MaxRounds,
				CreatedBy:      GoalCreatedByDelegate,
				CreatedByBotID: src.ID,
				SourceTurnID:   t.ID,
				asked:          t.AskedMessageID,
				opened:         true,
			}, author, now)
			if err != nil {
				return err
			}
			// the request opens the goal's thread
			msg := Message{BotID: dst.ID, ThreadID: g.ThreadID, Role: "user", Origin: OriginBot, Author: author, Body: text, CreatedAt: now,
				askedID: t.AskedMessageID, fromTurn: t.ID, noAnswer: opts.NoAnswer}
			if err := insertUserMessageTx(ctx, tx, account, &msg); err != nil {
				return err
			}
			res = DelegateResult{Message: msg, Goal: &g}
			return publish(ctx, tx, account, dst.ID)
		}
		msg, err := postUserMessage(ctx, tx, account, dst, Message{ThreadID: dst.threadFor(OriginBot), Origin: OriginBot, Author: author, Body: text,
			askedID: t.AskedMessageID, fromTurn: t.ID, noAnswer: opts.NoAnswer, urgent: opts.Urgent}, "", false, nil, now)
		if err != nil {
			return err
		}
		res = DelegateResult{Message: msg}
		return publish(ctx, tx, account, dst.ID)
	})
	return res, err
}
