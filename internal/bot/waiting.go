package bot

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/audit"
)

// A message of the owner's that waits for its turn can be changed, removed, or sent into the reply under
// way (README, Bots: Changing a message that waits). The bot's row is locked first, as it is when a turn
// starts and when a message is posted, so either the change comes first, whole, or the turn has the
// message as it was and the change is refused (WaitingError).

// Why a message that waits was left as it is.
const (
	WaitingTaken   = "taken"    // the bot has it: it waits no more
	WaitingChanged = "changed"  // its words are others than the change was made on
	WaitingNotNow  = "not_now"  // the reply under way cannot take it: it goes on waiting
	WaitingAnswers = "answered" // it is an answer that was passed on
	WaitingHeard   = "heard"    // the bot's other work has heard it already, and may act on it
)

// WaitingError refuses a change to a message, which stays as Current says.
type WaitingError struct {
	refusal *Error
	Reason  string
	Current Message
}

func (e *WaitingError) Error() string { return e.refusal.Msg }
func (e *WaitingError) Unwrap() error { return e.refusal }

func refuseWaiting(reason string, m Message, msg string) error {
	return &WaitingError{&Error{Status: 409, Msg: msg}, reason, m}
}

// Who canceled a turn whose last message was removed, or sent into the reply under way: nobody stopped it.
const (
	waitingRemovedBy = "message:removed"
	waitingMovedBy   = "message:sent-now"
)

// What audit_events keeps of a changed message: never its words. The stream tells open pages from it, and
// Post knows from it that a message sent again was removed.
const (
	MessageAuditType   = "bot_message"
	MessageAuditEdit   = "bot_message.edit"
	MessageAuditRemove = "bot_message.remove"
)

// EditWaiting changes the words of the owner's message id, which waits, from was to text. Its files stay.
func (s *Store) EditWaiting(ctx context.Context, account int64, actor Actor, ref string, id int64, was, text string) (Message, error) {
	text, err := checkBody(text)
	if err != nil {
		return Message{}, err
	}
	return s.changeWaiting(ctx, account, actor, ref, id, func(tx pgx.Tx, b Bot, m *Message, now time.Time) error {
		if m.Body == text { // done already: an earlier try whose answer was lost
			return nil
		}
		if m.Body != was {
			return refuseWaiting(WaitingChanged, *m, "This message was changed somewhere else in the meantime.")
		}
		if err := unheardTx(ctx, tx, b, *m); err != nil {
			return err
		}
		if isGoalCommand(text) {
			return bad("a message that waits cannot become a /goal command: remove it, and send the command")
		}
		had, has := attachmentIDs(m.Body), attachmentIDs(text)
		slices.Sort(had)
		slices.Sort(has)
		if !slices.Equal(had, has) {
			return bad("an edit keeps the message's files: remove the message to send others")
		}
		if _, err := tx.Exec(ctx, `UPDATE bot_messages SET body = $2 WHERE id = $1`, m.ID, text); err != nil {
			return err
		}
		m.Body = text
		return auditWaiting(ctx, tx, account, MessageAuditEdit, *m, now)
	})
}

// RemoveWaiting deletes the owner's message id, which waits; its turn goes too when it has no other.
func (s *Store) RemoveWaiting(ctx context.Context, account int64, actor Actor, ref string, id int64) error {
	_, err := s.changeWaiting(ctx, account, actor, ref, id, func(tx pgx.Tx, b Bot, m *Message, now time.Time) error {
		if err := unheardTx(ctx, tx, b, *m); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM bot_messages WHERE id = $1`, m.ID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE bot_threads th SET last_message_at = (SELECT max(created_at) FROM bot_messages WHERE thread_id = th.id) WHERE id = $1`, m.ThreadID); err != nil {
			return err
		}
		if err := leftTurnTx(ctx, tx, m.TurnID, waitingRemovedBy, now); err != nil {
			return err
		}
		return auditWaiting(ctx, tx, account, MessageAuditRemove, *m, now)
	})
	return err
}

// SendWaitingNow sends the owner's message id, which waits, into the reply its thread's bot is working on, as
// a follow-up sent then goes (steerTx). When that reply cannot take it, nothing changes and why is said. One
// that its host then does not deliver waits again (Engine.steered).
func (s *Store) SendWaitingNow(ctx context.Context, account int64, actor Actor, ref string, id int64) (Message, error) {
	return s.changeWaiting(ctx, account, actor, ref, id, func(tx pgx.Tx, b Bot, m *Message, now time.Time) error {
		var wanted bool
		if err := tx.QueryRow(ctx, `SELECT `+messageInputSQL+` FROM bot_messages m WHERE m.id=$1`, id).Scan(&wanted); err != nil {
			return err
		}
		if !wanted {
			return refuseWaiting(WaitingNotNow, *m, "This request has already closed.")
		}
		if len(attachmentIDs(m.Body)) > 0 {
			return refuseWaiting(WaitingNotNow, *m, "A message with files cannot join a reply under way. It goes next.")
		}
		turn, command, err := steerTx(ctx, tx, account, b, m.ThreadID, *m, nil, true, now)
		switch {
		case errors.Is(err, errNoReplyTakes):
			why, err := WhyNotNow(ctx, tx, m.ThreadID)
			if err != nil {
				return err
			}
			if why == "" { // it takes messages, but something has its turn for a moment, such as a word it posts
				why = "The bot is busy for a moment. Try again, or leave it: it goes next."
			}
			return refuseWaiting(WaitingNotNow, *m, why)
		case err != nil:
			return err
		case turn == "": // its computer's queue refused it
			return refuseWaiting(WaitingNotNow, *m, "The bot could not be reached just now. This message goes next.")
		}
		left := m.TurnID
		m.TurnID = turn
		if _, err := tx.Exec(ctx, `UPDATE bot_messages SET turn_id = $2, steer_command_id = $3 WHERE id = $1`, m.ID, turn, command); err != nil {
			return err
		}
		return leftTurnTx(ctx, tx, left, waitingMovedBy, now)
	})
}

// HeardOfMain is a turn t beside the main chat whose agent was told of the main chat up to t.main_seen_id: in its
// prompt, or by a note as the owner spoke (tellRunning). One that ended has heard it all the same.
const HeardOfMain = `t.main_seen_id IS NOT NULL AND t.lane_id <> t.main_lane AND (t.status IN ('starting', 'running', 'succeeded') OR t.status <> 'queued' AND t.agent_id <> '')`

// unheardTx refuses to take back message m, which waits, once other work of the bot has its words: a turn beside
// the main chat, or one that began in m's thread after it was sent, whose prompt has the thread. They may act on it, and only a new message reaches them.
func unheardTx(ctx context.Context, tx pgx.Tx, b Bot, m Message) error {
	var heard bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM (SELECT x.*, $2::uuid AS main_lane FROM bot_turns x WHERE x.bot_id = $1 AND x.id <> $5::uuid) t
		WHERE $3::uuid = $2::uuid AND t.main_seen_id >= $4 AND `+HeardOfMain+`
			OR t.thread_id = $3::uuid AND t.kind IN ('message', 'goal') AND t.started_at > $6 AND (t.status IN ('starting', 'running') OR t.agent_id <> '' AND t.status <> 'queued'))`,
		b.ID, b.DefaultThreadID, m.ThreadID, m.ID, m.TurnID, m.CreatedAt).Scan(&heard); err != nil {
		return err
	}
	if heard {
		return refuseWaiting(WaitingHeard, m, "The bot's other work has heard this message already, so it stays as it was. A new message can correct it.")
	}
	return nil
}

// errNoReplyTakes: no reply under way takes the message, or its turn is locked by something else right now.
var errNoReplyTakes = errors.New("no reply under way takes this message")

// WhyNotNow is why the reply under way in thread cannot take a message now, in words for the owner; "" when it can.
func WhyNotNow(ctx context.Context, q querier, thread string) (string, error) {
	var kind, status, runtime, agent string
	var answered, reports bool
	err := q.QueryRow(ctx, `SELECT t.kind, t.status, t.runtime, coalesce(a.status, ''), t.replied OR t.reply_held_at IS NOT NULL OR t.outcome <> '', t.reports
		FROM bot_turns t LEFT JOIN agents a ON a.host = t.host AND a.id = t.agent_id
		WHERE t.thread_id = $1 AND t.kind <> 'reflect' AND t.status IN ('starting', 'running')
		ORDER BY t.kind = 'message' DESC, t.created_at DESC LIMIT 1`, thread).Scan(&kind, &status, &runtime, &agent, &answered, &reports)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return "The bot is between replies. This message goes next.", nil
	case err != nil:
		return "", err
	case kind == "goal":
		return "The bot is working on a goal, which takes no messages. This one goes next.", nil
	case kind != "message":
		return "The bot is running a routine, which takes no messages. This one goes next.", nil
	case runtime != RuntimePaseo:
		return "This bot works in a container, which takes no messages while it works. This one goes next.", nil
	case answered:
		return "The bot has answered and is finishing up. This message goes next.", nil
	case reports:
		return "The bot is passing on an answer. This message goes next.", nil
	case status == TurnStarting:
		return "The bot is only getting started. Try again in a moment, or leave it: it goes next.", nil
	case agent != "running":
		return "The bot takes no messages at this moment. This one goes next.", nil
	}
	return "", nil
}

// changeWaiting runs fn on the owner's message id of the bot ref names, with the bot, the message and its
// turn locked, while it waits for that turn; and answers the message as fn left it.
func (s *Store) changeWaiting(ctx context.Context, account int64, actor Actor, ref string, id int64,
	fn func(tx pgx.Tx, b Bot, m *Message, now time.Time) error) (Message, error) {
	var m Message
	if actor.Origin != OriginOwner {
		return m, forbidden("only the bot's owner changes a message that waits")
	}
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		b, err := loadBot(ctx, tx, account, ref, true)
		if err != nil {
			return err
		}
		// Looked at first, and locked only while it waits. A turn at work, whose reply has it, and a message on its way
		// into a reply, which goes back to the queue when that fails, may be locked by what needs the bot next. While
		// the bot is locked a queued turn does not start, but it may be canceled until it is locked too.
		var bound, waits bool
		look := func(lock string) error {
			m = Message{ID: id, BotID: b.ID}
			return tx.QueryRow(ctx, `SELECT thread_id::text, role, origin_class, author, body, coalesce(turn_id::text, ''), coalesce(client_message_id, ''), created_at,
				steer_command_id IS NULL AND EXISTS (SELECT 1 FROM bot_turns t WHERE t.id = m.turn_id AND t.status = 'queued' AND t.kind = 'message' AND t.retry_of_turn_id IS NULL),
				goal_id IS NOT NULL OR EXISTS (SELECT 1 FROM bot_owner_posts p WHERE p.answer_message_id = m.id) OR EXISTS (SELECT 1 FROM bot_messages c WHERE c.copy_of_message_id = m.id)
			FROM bot_messages m WHERE id = $1 AND bot_id = $2 AND account_id = $3 AND role = 'user' AND origin_class = 'owner'`+lock, id, b.ID, account).
				Scan(&m.ThreadID, &m.Role, &m.Origin, &m.Author, &m.Body, &m.TurnID, &m.ClientID, &m.CreatedAt, &waits, &bound)
		}
		if err = look(""); err == nil && waits && !bound {
			err = look(" FOR UPDATE")
		}
		if errors.Is(err, pgx.ErrNoRows) {
			return &Error{Status: 404, Msg: "This message is not here any more."}
		}
		if err != nil {
			return err
		}
		if bound {
			return refuseWaiting(WaitingAnswers, m, "This message is an answer that has been passed on, so it cannot be changed.")
		}
		if waits {
			if err := tx.QueryRow(ctx, `SELECT status = 'queued' FROM bot_turns WHERE id = $1 FOR UPDATE`, m.TurnID).Scan(&waits); err != nil {
				return err
			}
		}
		if !waits {
			return refuseWaiting(WaitingTaken, m, "The bot already has this message.")
		}
		if err := fn(tx, b, &m, s.now()); err != nil {
			return err
		}
		return publish(ctx, tx, account, b.ID)
	})
	return m, err
}

// leftTurnTx follows a message that left queued turn id: with none left the turn is canceled, else it is
// the turn of those that are left.
func leftTurnTx(ctx context.Context, tx pgx.Tx, id, by string, now time.Time) error {
	left, err := tx.Exec(ctx, `UPDATE bot_turns t SET from_owner = l.from_owner, trigger_message_id = l.first, asked_message_id = l.asked
		FROM (SELECT min(m.id) AS first, bool_or(m.origin_class = 'owner') AS from_owner,
				coalesce(max(m.id) FILTER (WHERE m.origin_class = 'owner'), min(m.asked_message_id)) AS asked
			FROM bot_messages m WHERE m.turn_id = $1 AND m.role = 'user' AND `+messageInputSQL+`) l
		WHERE t.id = $1 AND l.first IS NOT NULL`, id)
	if err != nil || left.RowsAffected() > 0 {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE bot_turns SET status = 'canceled', outcome = 'canceled', canceled_by = $2, finished_at = $3, start_retry_at = NULL WHERE id = $1`, id, by, now)
	return err
}

func auditWaiting(ctx context.Context, tx pgx.Tx, account int64, action string, m Message, now time.Time) error {
	return audit.RecordTx(ctx, tx, audit.Entry{
		CreatedAt: now, AccountID: audit.AccountID(account), Action: action, ObjectType: MessageAuditType, ObjectID: strconv.FormatInt(m.ID, 10),
		Summary: map[string]any{"bot_id": m.BotID, "thread_id": m.ThreadID, "client_id": m.ClientID},
	})
}

// removedClientTx reports whether the owner removed the bot's message its sender named clientID.
func removedClientTx(ctx context.Context, tx pgx.Tx, account int64, botID, clientID string) (bool, error) {
	var gone bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM audit_events WHERE account_id = $1 AND object_type = $2 AND action = $3
		AND summary->>'bot_id' = $4 AND summary->>'client_id' = $5)`, account, MessageAuditType, MessageAuditRemove, botID, clientID).Scan(&gone)
	return gone, err
}

// editedTx reports whether the owner changed message id after it was sent.
func editedTx(ctx context.Context, tx pgx.Tx, account, id int64) (bool, error) {
	var yes bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM audit_events WHERE account_id = $1 AND object_type = $2 AND object_id = $3 AND action = $4)`,
		account, MessageAuditType, strconv.FormatInt(id, 10), MessageAuditEdit).Scan(&yes)
	return yes, err
}

// isGoalCommand reports whether text is a /goal command (handleGoalSlashCommand).
func isGoalCommand(text string) bool {
	text = strings.TrimSpace(text)
	return text == "/goal" || strings.HasPrefix(text, "/goal ") || strings.HasPrefix(text, "/goal\n")
}
