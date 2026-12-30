package bot

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Posts to the owner (README, Bots: The main chat): what a bot's background work brings to its main
// chat, and why (bot_owner_posts). A bot has one open decision at a time; the next waits for the owner's
// answer to it, and Engine.tendPosts posts it then.

// Why a post reaches the owner (bot_owner_posts.reason).
const (
	ReasonDecision = "decision" // only the owner can decide it
	ReasonAsked    = "asked"    // the outcome of something they asked for
	ReasonUrgent   = "urgent"   // harm or a missed deadline if they do not see it today
)

// Post statuses.
const (
	PostWaiting   = "waiting"
	PostPosted    = "posted"
	PostAnswered  = "answered"
	PostDismissed = "dismissed"
	PostWithdrawn = "withdrawn"
	PostReleased  = "released"
)

const (
	postAuthor     = "owner-post"
	maxPostAbout   = 10
	maxReportRunes = 6000 // an answer or outcome passed on to another chat
)

// reasonsHelp is what a refusal says of the reasons.
const reasonsHelp = "--reason decision (only the owner can decide it), asked (the outcome of something they asked for) or " +
	"urgent (harm or a missed deadline if they do not see it today)"

// ownerPost is one bot_owner_posts row. TurnID, ThreadID and GoalID are who asked.
type ownerPost struct {
	ID, Reason, Status, Title, Body, Urgency string
	TurnID, ThreadID, GoalID                 string
	About                                    []int64
	Asked, Message                           int64
	CreatedAt                                time.Time
	Request                                  postRequest // what a decision is about, when that waits by itself
	Named                                    string      // the request the bot named, not yet looked up (newPostTx)
	Kind                                     string      // why only the owner can decide it, as the bot named it, or none; "" of a goal's question
	Outcome                                  string      // what became of Request, when that closed the post
	Again                                    bool        // it was there already, about the same group of bot changes
	Joined                                   bool        // GoalID asked about its group while it was open for another (joinedPost)
	TopicID                                  string      // the topic that asks it too, and the message that does (one_question.go)
	TopicMessage                             int64
	behind                                   bool // another open question asks the same: it waits for that (behindAnotherTx)
}

// joinedPost picks the posts with a goal that did not ask in them, but whose notice about the same group of bot
// changes they took in (bot_owner_posts.goal_turn_id): they are the question of what did ask as well.
const joinedPost = `(goal_turn_id IS NOT NULL AND goal_id IS NOT NULL AND goal_id IS DISTINCT FROM (SELECT asked.goal_id FROM bot_turns asked WHERE asked.id = turn_id))`

const postColumns = `id::text, reason, status, title, body, urgency, coalesce(turn_id::text, ''), coalesce(thread_id::text, ''),
	coalesce(goal_id::text, ''), about_message_ids, coalesce(asked_message_id, 0), coalesce(message_id, 0), created_at,
	request_kind, coalesce(request_id::text, ''), request_ask_id, request_outcome, ` + joinedPost + `, coalesce(topic_id::text, ''), coalesce(topic_message_id, 0)`

func scanPost(row pgx.Row) (ownerPost, error) {
	var p ownerPost
	err := row.Scan(&p.ID, &p.Reason, &p.Status, &p.Title, &p.Body, &p.Urgency, &p.TurnID, &p.ThreadID, &p.GoalID, &p.About, &p.Asked, &p.Message, &p.CreatedAt,
		&p.Request.Kind, &p.Request.ID, &p.Request.Ask, &p.Outcome, &p.Joined, &p.TopicID, &p.TopicMessage)
	if errors.Is(err, pgx.ErrNoRows) {
		return p, ErrNotFound
	}
	return p, err
}

// opensBody reports whether title is the shortened start ("…") of what body begins with, so that the two
// together would say it twice.
func opensBody(title, body string) bool {
	prefix, cut := strings.CutSuffix(strings.TrimSpace(title), "…")
	return cut && prefix != "" && strings.HasPrefix(plainWords(body), prefix)
}

// postText is a post as its message in the main chat. When title was shortened with "…" and body
// already begins with that whole sentence, bold the body's first sentence instead of repeating the
// shortened title.
func postText(title, body string) string {
	body = strings.TrimSpace(body)
	if opensBody(title, body) {
		_, _, text := answerPost(body)
		return text
	}
	text := "**" + linkText(title) + "**"
	if body != "" {
		text += "\n\n" + body
	}
	return text
}

// newPostTx records p for bot b and posts it in the main chat as text (postText when empty), or, a
// decision while another is open, has it wait: its text then stands in the thread that asked. A decision
// is about the request that p.Named names, or that its words link to (postRequestTx). A topic's question of a bot
// with one chat for all is posted nowhere else: its record is released from the start.
func newPostTx(ctx context.Context, tx pgx.Tx, b Bot, p ownerPost, text string, now time.Time) (ownerPost, error) {
	if err := lockBot(ctx, tx, b.ID); err != nil {
		return p, err
	}
	p.Status = PostPosted
	released := p.TopicMessage != 0 && !b.OwnerMain
	if released {
		p.Status = PostReleased
	} else if p.Reason == ReasonDecision && p.Urgency != UrgencyEmergency {
		var open bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM bot_owner_posts WHERE bot_id = $1 AND reason = 'decision' AND status IN ('waiting', 'posted'))`,
			b.ID).Scan(&open); err != nil {
			return p, err
		}
		if open || p.behind {
			p.Status = PostWaiting
		}
	}
	if p.Reason == ReasonDecision {
		var err error
		if p.Request, err = postRequestTx(ctx, tx, b.Account, p.Named, p.Title+"\n"+p.Body); err != nil {
			return p, err
		}
		if p.Request.ID != "" {
			if p.Kind, err = requestKindTx(ctx, tx, b.Account, p.Request); err != nil {
				return p, err
			}
		}
	}
	p.Urgency = cmp.Or(p.Urgency, UrgencyNormal)
	if p.About == nil {
		p.About = []int64{}
	}
	p.About = slices.DeleteFunc(p.About, func(id int64) bool { return id == 0 })
	if err := tx.QueryRow(ctx, `INSERT INTO bot_owner_posts (account_id, bot_id, reason, status, title, body, urgency, turn_id, thread_id, goal_id,
			about_message_ids, asked_message_id, created_at, request_kind, request_id, request_ask_id, topic_id, topic_message_id, decision_kind)
		VALUES ($1, $2, $3, CASE WHEN $18 THEN 'released' ELSE 'waiting' END, $4, $5, $6, nullif($7, '')::uuid, nullif($8, '')::uuid, nullif($9, '')::uuid, $10, nullif($11, 0), $12,
			$13, nullif($14, '')::uuid, $15, nullif($16, '')::uuid, nullif($17, 0), nullif($19, '')) RETURNING id::text`,
		b.Account, b.ID, p.Reason, hidePairing(p.Title), hidePairing(p.Body), p.Urgency, p.TurnID, p.ThreadID, p.GoalID, p.About, p.Asked, now,
		p.Request.Kind, p.Request.ID, p.Request.Ask, p.TopicID, p.TopicMessage, released, p.Kind).Scan(&p.ID); err != nil {
		return p, err
	}
	if p.Status == PostPosted {
		return postItTx(ctx, tx, b, p, text, now)
	}
	if p.GoalID == "" && p.ThreadID != "" && p.TopicMessage == 0 { // a goal's question is in its thread already, a topic's there
		return p, postNoticeMessageTx(ctx, tx, b, p.ThreadID, "Waits to be asked, behind an earlier question to you: "+postText(p.Title, p.Body), now)
	}
	return p, nil
}

func (p ownerPost) card() (kind, id string) {
	if p.Request.ID != "" {
		return p.Request.Kind, p.Request.ID
	}
	return "decision", p.ID
}

// postItTx puts waiting post p in b's main chat.
func postItTx(ctx context.Context, tx pgx.Tx, b Bot, p ownerPost, text string, now time.Time) (ownerPost, error) {
	// Automatic goal questions can arrive before a bot hands off the
	// decision. Keep the link for answer routing and recheck on promotion.
	if p.Reason == ReasonDecision {
		held, err := proposalNoticeHeldTx(ctx, tx, b.Account, p.Request.ID, p.Title+"\n"+p.Body)
		if err != nil || held {
			p.Status = PostWaiting
			return p, err
		}
	}
	if err := tx.QueryRow(ctx, `INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, created_at, asked_message_id)
		VALUES ($1, $2, $3, 'bot', 'bot', $4, $5, $6, nullif($7, 0)) RETURNING id`,
		b.Account, b.ID, b.DefaultThreadID, postAuthor, hidePairing(cmp.Or(text, postText(p.Title, p.Body))), now, p.Asked).Scan(&p.Message); err != nil {
		return p, err
	}
	if _, err := tx.Exec(ctx, `UPDATE bot_threads SET last_message_at = $2 WHERE id = $1`, b.DefaultThreadID, now); err != nil {
		return p, err
	}
	p.Status = PostPosted
	_, err := tx.Exec(ctx, `UPDATE bot_owner_posts SET status = 'posted', message_id = $2, posted_at = $3 WHERE id = $1`, p.ID, p.Message, now)
	return p, err
}

// postNoticeMessageTx writes body to b's thread as the bot, of no turn.
func postNoticeMessageTx(ctx context.Context, tx pgx.Tx, b Bot, thread, body string, now time.Time) error {
	if _, err := tx.Exec(ctx, `INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, created_at)
		VALUES ($1, $2, $3, 'bot', 'bot', $4, $5, $6)`, b.Account, b.ID, thread, postAuthor, hidePairing(body), now); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE bot_threads SET last_message_at = $2 WHERE id = $1`, thread, now)
	return err
}

// turnPostTx is the post turn t of b brings to the owner with notice n, whose title and body are checked.
func turnPostTx(ctx context.Context, tx pgx.Tx, b Bot, t Turn, n Notice, now time.Time) (ownerPost, error) {
	p := ownerPost{Reason: n.Reason, Title: n.Title, Body: n.Body, Urgency: n.Urgency, TurnID: t.ID, ThreadID: t.ThreadID, About: n.About, Named: n.Request}
	if p.Reason == ReasonDecision {
		p.Kind = namedKind(n.Kind)
	}
	var emergency, urgent, ordinary int
	if err := tx.QueryRow(ctx, `SELECT count(*) FILTER (WHERE urgency = 'emergency'), count(*) FILTER (WHERE urgency = 'urgent'), count(*) FILTER (WHERE urgency NOT IN ('urgent', 'emergency')) FROM bot_owner_posts WHERE turn_id = $1 AND topic_message_id IS NULL`,
		t.ID).Scan(&emergency, &urgent, &ordinary); err != nil {
		return p, err
	}
	if p.Urgency == UrgencyEmergency && emergency > 0 {
		return p, &Error{Status: 429, Msg: "a turn sends at most 1 emergency notice"}
	}
	if p.Urgency == UrgencyUrgent && urgent > 0 || (p.Urgency != UrgencyUrgent && p.Urgency != UrgencyEmergency) && ordinary > 0 {
		return p, &Error{Status: 429, Msg: "a turn brings the owner at most 1 ordinary and 1 urgent post: put it in one"}
	}
	switch p.Reason {
	case "":
		return p, bad("say why the owner is needed: %s. What needs them for none of these stays here, in the background", reasonsHelp)
	case ReasonDecision:
		if err := askedInTopicTx(ctx, tx, t); err != nil {
			return p, err
		}
		if p.Body == "" {
			return p, bad("a decision needs --body: what is to be decided, your advice, and enough to answer it on the spot")
		}
	case ReasonAsked:
		if t.Kind == KindComms {
			if err := toldAlreadyTx(ctx, tx, cmp.Or(n.Asked, t.AskedMessageID)); err != nil {
				return p, err
			}
		}
		if p.Asked = cmp.Or(n.Asked, t.AskedMessageID); p.Asked == 0 {
			return p, bad("this turn is not known to work for something the owner asked for: name their message with --asked <message id>, or give another reason")
		}
		var theirs, other string
		// An old request that was opened again with b is b's to answer.
		err := tx.QueryRow(ctx, `SELECT CASE WHEN m.bot_id = $2 OR EXISTS (SELECT 1 FROM bot_requests q
			WHERE q.asked_message_id = m.id AND q.state = 'open' AND q.opened_carrier_bot_id = $2) THEN 'yes' ELSE '' END, o.name FROM bot_messages m JOIN bots o ON o.id = m.bot_id
			WHERE m.id = $1 AND m.account_id = $3 AND m.role = 'user' AND m.origin_class = 'owner'`, p.Asked, b.ID, b.Account).Scan(&theirs, &other)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return p, bad("message %d is not one of the owner's", p.Asked)
		case err != nil:
			return p, err
		case theirs == "":
			return p, bad("the owner asked %s for this, not you: your answer here goes back to it by itself, and it tells them", other)
		}
	case ReasonUrgent:
	default:
		return p, bad("give %s, not %q", reasonsHelp, p.Reason)
	}
	if len(p.About) == 0 {
		p.About = []int64{turnMessageIDTx(ctx, tx, t.ID)}
	} else {
		var known int
		if err := tx.QueryRow(ctx, `SELECT count(DISTINCT id) FROM bot_messages WHERE bot_id = $1 AND id = ANY($2)`, b.ID, p.About).Scan(&known); err != nil {
			return p, err
		}
		slices.Sort(p.About)
		p.About = slices.Compact(p.About)
		if len(p.About) > maxPostAbout || known != len(p.About) {
			return p, bad("--about names up to %d messages of your own threads", maxPostAbout)
		}
	}
	if p.Reason == ReasonDecision && p.Urgency != UrgencyEmergency {
		q, err := postRequestTx(ctx, tx, b.Account, p.Named, p.Title+"\n"+p.Body)
		if err != nil {
			return p, err
		}
		if err := lockBot(ctx, tx, b.ID); err != nil {
			return p, err
		}
		if open, err := openGroupPostTx(ctx, tx, b, t, q); err != nil {
			return p, err
		} else if open != nil {
			open.Again = true
			return *open, nil
		}
		if _, err := askedAgainTx(ctx, tx, b, asking{title: p.Title, body: p.Body, urgency: p.Urgency, isNew: n.New}, now); err != nil {
			return p, err
		}
	}
	return newPostTx(ctx, tx, b, p, "", now)
}

// answeredPostTx is post postID of b, which the owner's message in thread names as what it answers; nil
// when that is over, and the message an ordinary one.
func answeredPostTx(ctx context.Context, tx pgx.Tx, b Bot, thread, postID string) (*ownerPost, error) {
	if postID = strings.TrimSpace(postID); !uuidRe.MatchString(postID) {
		return nil, ErrNotFound
	}
	if thread != b.DefaultThreadID {
		return nil, bad("a post is answered in the main chat")
	}
	p, err := scanPost(tx.QueryRow(ctx, `SELECT `+postColumns+` FROM bot_owner_posts WHERE id = $1::uuid AND bot_id = $2 FOR UPDATE`, postID, b.ID))
	if err != nil {
		return nil, err
	}
	if p.Status != PostPosted && p.Status != PostAnswered {
		return nil, nil
	}
	return &p, nil
}

// closeAnsweredTx closes post p, which the owner's message answers.
func closeAnsweredTx(ctx context.Context, tx pgx.Tx, p ownerPost, message int64, now time.Time) error {
	_, err := tx.Exec(ctx, `UPDATE bot_owner_posts SET status = 'answered', answer_message_id = coalesce(answer_message_id, $2), closed_at = coalesce(closed_at, $3)
		WHERE id = $1`, p.ID, message, now)
	return err
}

// answerPostTx records the owner's message m, their answer to post p of b, in the main chat, and gives it
// to what asked, as an answer to a goal goes to the goal: the main chat has no turn for it, and its next one is
// told. With OwnerMain off the main chat is what asked, but for a goal that waits.
func answerPostTx(ctx context.Context, tx pgx.Tx, account int64, b Bot, p ownerPost, m Message, ids []string, now time.Time) (Message, error) {
	if !b.OwnerMain && p.TopicMessage == 0 {
		var waits bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM bot_goals WHERE id::text = $1 AND status = 'needs_input')`, p.GoalID).Scan(&waits); err != nil {
			return m, err
		}
		if !waits {
			m, err := postUserMessage(ctx, tx, account, b, m, "", true, ids, now)
			if err != nil {
				return m, err
			}
			return m, closeAnsweredTx(ctx, tx, p, m.ID, now)
		}
	}
	m.BotID, m.Role, m.CreatedAt = b.ID, "user", now
	if err := insertUserMessageTx(ctx, tx, account, &m); err != nil {
		return m, err
	}
	return m, passAnswerOnTx(ctx, tx, account, b, p, []Message{m}, ids, now)
}

// passAnswerOnTx gives the thread or goal that asked post p the owner's messages list, their words as they
// are, and closes the post. The copies are of one turn, which goes before the bot's other background work. A goal
// that joined the post has them, and the thread that asked in it too.
func passAnswerOnTx(ctx context.Context, tx pgx.Tx, account int64, b Bot, p ownerPost, list []Message, ids []string, now time.Time) error {
	last := list[len(list)-1]
	if err := closeAnsweredTx(ctx, tx, p, last.ID, now); err != nil {
		return err
	}
	thread, goal := "", (*Goal)(nil)
	if p.GoalID != "" {
		g, err := scanGoal(tx.QueryRow(ctx, `SELECT `+goalColumns+` FROM bot_goals WHERE id = $1::uuid AND status = 'needs_input' FOR UPDATE`, p.GoalID))
		if err == nil {
			thread, goal = g.ThreadID, &g
		} else if !errors.Is(err, ErrNotFound) {
			return err
		}
	}
	if goal == nil {
		// a topic's question is answered there, whatever thread asked it: also when the bot is not to be woken
		// there now, and then has the words beside its main chat as well
		topic, err := askingTopicTx(ctx, tx, b, p.ThreadID)
		if err != nil {
			return err
		}
		if topic = cmp.Or(p.TopicID, topic); topic != "" {
			said, err := answerInTopicTx(ctx, tx, account, b, topic, p.TopicMessage, list, now)
			if err != nil {
				return err
			}
			// all of them, where the chat has only the last one's id
			if _, err := tx.Exec(ctx, `UPDATE bot_owner_posts SET answer_topic_message_id = coalesce(answer_topic_message_id, $2) WHERE id = $1`, p.ID, said); err != nil {
				return err
			}
			if b.CommsWakesEnabled && b.Status == StatusActive {
				return nil
			}
		}
		if thread, err = liveThreadTx(ctx, tx, b, p.ThreadID); err != nil {
			return err
		}
	}
	copyOf := func(m Message) Message {
		c := Message{BotID: b.ID, ThreadID: thread, Origin: OriginSystem, Author: decisionAuthor, Body: m.Body, CreatedAt: now, copyOf: m.ID, urgent: true}
		if goal == nil {
			c.askedID, c.reports = m.ID, true
		}
		return c
	}
	var before []int64
	for _, m := range list[:len(list)-1] {
		c := copyOf(m)
		if err := insertUserMessageTx(ctx, tx, account, &c); err != nil {
			return err
		}
		before = append(before, c.ID)
	}
	c := copyOf(last)
	var err error
	if goal != nil {
		if err = insertUserMessageTx(ctx, tx, account, &c); err == nil {
			err = answerGoalTx(ctx, tx, account, b, *goal, &c, now)
		}
	} else {
		c, err = postUserMessage(ctx, tx, account, b, c, "", true, ids, now)
	}
	if err != nil {
		return err
	}
	if len(before) > 0 {
		if _, err := tx.Exec(ctx, `UPDATE bot_messages m SET turn_id = c.turn_id, goal_id = c.goal_id FROM bot_messages c WHERE m.id = ANY($1) AND c.id = $2`, before, c.ID); err != nil {
			return err
		}
	}
	if goal != nil && p.Joined && p.ThreadID != goal.ThreadID {
		p.GoalID, p.Joined = "", false
		return passAnswerOnTx(ctx, tx, account, b, p, list, ids, now)
	}
	return nil
}

// PassAnswerOn gives what asked decision id the owner's own messages of the main chat turn host is running,
// word for word: the bot says which post they answer, and has no say in the words. Those passed on already are
// not passed on again.
func (s *Store) PassAnswerOn(ctx context.Context, account int64, host, turnID, id string) (Notified, error) {
	id = strings.TrimSpace(id)
	if !uuidRe.MatchString(id) {
		return Notified{}, ErrNotFound
	}
	_, err := s.outwardTurn(ctx, account, host, turnID, func(tx pgx.Tx, t *Turn, now time.Time) error {
		if err := lockPostTopicTx(ctx, tx, account, id); err != nil {
			return err
		}
		b, err := loadBot(ctx, tx, account, t.BotID, true)
		if err != nil {
			return err
		}
		if !b.OwnerMain || t.Kind != "message" || t.ThreadID != b.DefaultThreadID {
			return bad("only a turn of the main chat passes the owner's answer on")
		}
		p, err := scanPost(tx.QueryRow(ctx, `SELECT `+postColumns+` FROM bot_owner_posts WHERE id = $1::uuid AND bot_id = $2 AND reason = 'decision' FOR UPDATE`, id, b.ID))
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT m.id, m.body, EXISTS (SELECT 1 FROM bot_messages c WHERE c.copy_of_message_id = m.id) FROM bot_messages m
			WHERE m.turn_id = $1 AND m.role = 'user' AND m.origin_class = 'owner' AND `+messageInputSQL+` ORDER BY m.id`, t.ID)
		if err != nil {
			return err
		}
		var list []Message
		var m Message
		var passed, some bool
		if _, err := pgx.ForEachRow(rows, []any{&m.ID, &m.Body, &passed}, func() error {
			if some = some || passed; !passed {
				list = append(list, m)
			}
			return nil
		}); err != nil {
			return err
		}
		switch {
		case p.Status == PostAnswered && some && len(list) == 0:
			return nil // the same again
		case p.Status == PostAnswered && some: // they said more on it in this turn
		case p.Status != PostPosted:
			return conflict("this post was %s already", p.Status)
		case len(list) == 0:
			return bad("the owner said nothing in this turn: there is no answer to pass on")
		}
		var ids []string
		for _, m := range list {
			ids = append(ids, attachmentIDs(m.Body)...)
		}
		slices.Sort(ids)
		if err := passAnswerOnTx(ctx, tx, account, b, p, list, slices.Compact(ids), now); err != nil {
			return err
		}
		return publish(ctx, tx, account, b.ID)
	})
	return Notified{PostID: id, Post: PostAnswered}, err
}

// liveThreadTx is the thread of b beside its main chat that hears what thread waits for: thread, or the
// background one when it is the main chat, archived or gone.
func liveThreadTx(ctx context.Context, tx pgx.Tx, b Bot, thread string) (string, error) {
	if thread == "" || thread == b.DefaultThreadID {
		return b.workThread(), nil
	}
	var live bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM bot_threads WHERE id = $1::uuid AND bot_id = $2 AND archived_at IS NULL)`, thread, b.ID).Scan(&live); err != nil {
		return "", err
	}
	if !live {
		return b.workThread(), nil
	}
	return thread, nil
}

// goalAnsweredTx closes the post of goal, which goes on with the owner's message m given in its thread. One that
// it only joined stays open for what asked in it.
func goalAnsweredTx(ctx context.Context, tx pgx.Tx, goal string, m Message, now time.Time) error {
	if _, err := tx.Exec(ctx, `UPDATE bot_owner_posts SET goal_id = NULL, goal_turn_id = NULL
		WHERE goal_id = $1::uuid AND reason = 'decision' AND status IN ('waiting', 'posted') AND `+joinedPost, goal); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE bot_owner_posts SET status = 'answered', answer_message_id = $2, closed_at = $3
		WHERE goal_id = $1::uuid AND reason = 'decision' AND status IN ('waiting', 'posted')`, goal, cmp.Or(m.copyOf, m.ID), now)
	return err
}

// DismissPost closes post id of the account's bot ref names, which the owner will not answer: the next
// decision need not wait for it. What asked is told in its next turn's prompt; a goal that waited for it is paused.
func (s *Store) DismissPost(ctx context.Context, account int64, actor Actor, ref, id string) error {
	return s.closePost(ctx, account, id, PostDismissed, "", func(tx pgx.Tx) (Bot, error) {
		if err := lockPostTopicTx(ctx, tx, account, id); err != nil {
			return Bot{}, err
		}
		return loadBot(ctx, tx, account, ref, true)
	})
}

// WithdrawPost closes post id of the bot whose turn host is running: it needs the owner no more.
func (s *Store) WithdrawPost(ctx context.Context, account int64, host, turnID, id string) error {
	return s.WithdrawPostWithReason(ctx, account, host, turnID, id, "")
}

// WithdrawPostWithReason keeps the bot's optional explanation on the post it took back.
func (s *Store) WithdrawPostWithReason(ctx context.Context, account int64, host, turnID, id, reason string) error {
	reason = hidePairing(strings.TrimSpace(reason))
	if len(reason) > maxWithdrawReason || strings.ContainsRune(reason, 0) {
		return bad("withdrawal reason must be at most %d bytes", maxWithdrawReason)
	}
	return s.closePost(ctx, account, id, PostWithdrawn, reason, func(tx pgx.Tx) (Bot, error) {
		t, err := lockTurn(ctx, tx, account, turnID)
		if err != nil {
			return Bot{}, err
		}
		if host == "" || t.Host != host {
			return Bot{}, ErrNotFound
		}
		if t.Status != TurnStarting && t.Status != TurnRunning {
			return Bot{}, conflict("turn %s is %s: a host acts only for a turn it is running", t.ID, t.Status)
		}
		if err := lockPostTopicTx(ctx, tx, account, id); err != nil {
			return Bot{}, err
		}
		return loadBot(ctx, tx, account, t.BotID, true)
	})
}

// closePost closes post id of the bot that bot loads, locked, after the post's topic (lockPostTopicTx). The question
// of a topic ends there too.
func (s *Store) closePost(ctx context.Context, account int64, id, status, reason string, bot func(tx pgx.Tx) (Bot, error)) error {
	id = strings.TrimSpace(id)
	if !uuidRe.MatchString(id) {
		return ErrNotFound
	}
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		b, err := bot(tx)
		if err != nil {
			return err
		}
		p, err := scanPost(tx.QueryRow(ctx, `SELECT `+postColumns+` FROM bot_owner_posts WHERE id = $1::uuid AND bot_id = $2 FOR UPDATE`, id, b.ID))
		if err != nil {
			return err
		}
		if p.Status == status {
			return nil
		}
		if p.Status != PostPosted && p.Status != PostWaiting {
			if waits, err := waitsInTopicTx(ctx, tx, p); err != nil {
				return err
			} else if p.Status != PostReleased || !waits {
				return conflict("this post was %s already", p.Status)
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE bot_owner_posts SET status = $2, closed_at = $3,withdraw_reason=nullif($4,'') WHERE id = $1`, p.ID, status, s.now(), reason); err != nil {
			return err
		}
		p.Status = status
		note := p.closedNote(b.Slug)
		if status == PostWithdrawn {
			note = decisionNote("@"+b.Slug+" took back its question to the owner", reason)
		}
		if _, err := endInTopicTx(ctx, tx, account, p, note, s.now()); err != nil {
			return err
		}
		if status == PostDismissed && p.GoalID != "" { // it would wait for ever, with nothing to show for it
			var waits bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM bot_goals WHERE id = $1::uuid AND status = 'needs_input')`, p.GoalID).Scan(&waits); err != nil {
				return err
			}
			if waits {
				if _, err := pauseGoalTx(ctx, tx, account, b.ID, "", p.GoalID, "the owner dismissed its question", "owner", s.now()); err != nil {
					return err
				}
			}
		}
		return publish(ctx, tx, account, b.ID)
	})
}

// tendPosts closes the decisions whose request was settled (settlePostsTx) and those of goals that wait for
// the owner no more, and posts the oldest that waits of each bot with none open, telling the owner.
func (e *Engine) tendPosts(ctx context.Context) error {
	// Catch posts left open by an older writer, including waiting decisions. A topic's question goes back to its
	// topic, which has its row, unless its bot is gone.
	if _, err := e.Store.DB.Exec(ctx, `UPDATE bot_owner_posts p SET closed_at=now(),
 status=CASE WHEN p.topic_message_id IS NOT NULL AND b.deleted_at IS NULL THEN 'released' ELSE 'withdrawn' END FROM bots b
 WHERE p.bot_id=b.id AND p.reason='decision' AND p.status IN ('waiting','posted')
 AND (b.deleted_at IS NOT NULL OR NOT b.owner_main)`); err != nil {
		return err
	}
	rows, err := e.Store.DB.Query(ctx, `SELECT DISTINCT p.bot_id::text, p.account_id FROM bot_owner_posts p JOIN bots b ON b.id = p.bot_id AND b.deleted_at IS NULL
			LEFT JOIN bot_goals g ON g.id = p.goal_id
		WHERE p.status IN ('posted','waiting') AND p.reason = 'decision' AND g.status <> 'needs_input'
		   OR p.status = 'waiting' AND NOT EXISTS (SELECT 1 FROM workflow_proposal_bot_waits w WHERE w.proposal_id=p.request_id)
              AND NOT EXISTS (SELECT 1 FROM bot_owner_posts o WHERE o.bot_id = p.bot_id AND o.reason = 'decision' AND o.status = 'posted')
		   OR p.request_id IS NOT NULL AND p.status IN ('waiting', 'posted') AND owner_request_outcome(p.request_kind, p.request_id, p.request_ask_id) <> ''
		   OR `+settledGoals+`
		LIMIT $1`, engineBatch)
	if err != nil {
		return err
	}
	type ref struct {
		ID      string
		Account int64
	}
	bots, err := pgx.CollectRows(rows, pgx.RowToStructByPos[ref])
	if err != nil {
		return err
	}
	var errs []error
	for _, r := range bots {
		if err := e.inTx(ctx, func(tx pgx.Tx, now time.Time) ([]pending, error) {
			return e.Store.tendPostsTx(ctx, tx, r.Account, r.ID, now)
		}); err != nil {
			errs = append(errs, fmt.Errorf("posts of bot %s: %w", r.ID, err))
		}
	}
	return errors.Join(errs...)
}

func (s *Store) tendPostsTx(ctx context.Context, tx pgx.Tx, account int64, id string, now time.Time) ([]pending, error) {
	b, err := loadBot(ctx, tx, account, id, true)
	if err != nil {
		return nil, err
	}
	if err := s.settlePostsTx(ctx, tx, account, b, now); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `UPDATE bot_owner_posts p SET goal_id = NULL, goal_turn_id = NULL FROM bot_goals g
		WHERE p.bot_id = $1 AND g.id = p.goal_id AND p.reason = 'decision' AND p.status IN ('waiting', 'posted') AND g.status <> 'needs_input'
		  AND `+joinedPost, b.ID); err != nil { // it stays the question of what asked in it
		return nil, err
	}
	if _, err := tx.Exec(ctx, `UPDATE bot_owner_posts p SET status = 'withdrawn', closed_at = $2 FROM bot_goals g
		WHERE p.bot_id = $1 AND g.id = p.goal_id AND p.reason = 'decision' AND p.status IN ('waiting', 'posted') AND g.status <> 'needs_input'`, b.ID, now); err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `SELECT `+postColumns+` FROM bot_owner_posts w WHERE bot_id = $1 AND status = 'waiting'
        AND NOT EXISTS (SELECT 1 FROM workflow_proposal_bot_waits d WHERE d.proposal_id=w.request_id)
		AND NOT EXISTS (SELECT 1 FROM bot_owner_posts o WHERE o.bot_id = $1 AND o.reason = 'decision' AND o.status = 'posted')
		ORDER BY created_at, id LIMIT $2 FOR UPDATE`, b.ID, engineBatch)
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (ownerPost, error) { return scanPost(r) })
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, publish(ctx, tx, account, b.ID)
	}
	var p ownerPost
	for _, w := range list { // the oldest that can be shown: one that cannot holds up none
		show, err := s.readAgainTx(ctx, tx, b, w, now)
		if err != nil {
			return nil, err
		}
		if show {
			p = w
			break
		}
	}
	if p.ID == "" {
		return nil, nil // what became of any of them was published with it
	}
	if p, err = postItTx(ctx, tx, b, p, "", now); err != nil || p.Status != PostPosted {
		return nil, err
	}
	if told, err := noticeOfTx(ctx, tx, account, p); err != nil {
		return nil, err
	} else if told { // while it waited: an urgent question of a topic's
		return nil, publish(ctx, tx, account, b.ID)
	}
	noticeTitle := p.Title
	if opensBody(p.Title, p.Body) {
		noticeTitle = ""
	}
	n, err := noticeMessageTx(ctx, tx, b, b.DefaultThreadID, p.Message, "bot_alert", noticeTitle, p.Body, p.Urgency, now)
	if err != nil {
		return nil, err
	}
	kind, source := p.card()
	if err := n.linkCardTx(ctx, tx, kind, source, p.ID); err != nil {
		return nil, err
	}
	return addPending(nil, n), publish(ctx, tx, account, b.ID)
}

// goalAsksTx brings the owner goal g's question, asked in turn t: its answer in the main chat goes to
// the goal. A decision the turn posted itself is the goal's, and so is the open one that took in its notice.
func goalAsksTx(ctx context.Context, tx pgx.Tx, b Bot, t Turn, g Goal, question string, behind bool, now time.Time) (*pending, error) {
	if _, err := tx.Exec(ctx, `UPDATE bot_turns SET asked_owner = true WHERE id = $1`, t.ID); err != nil {
		return nil, err
	}
	tag, err := tx.Exec(ctx, `UPDATE bot_owner_posts SET goal_id = $2::uuid WHERE (turn_id = $1 OR goal_turn_id = $1) AND reason = 'decision' AND status IN ('waiting', 'posted')`, t.ID, g.ID)
	if err != nil || tag.RowsAffected() > 0 {
		return nil, err
	}
	p, err := newPostTx(ctx, tx, b, ownerPost{Reason: ReasonDecision, Title: g.Title, Body: clipText(question, maxReportRunes), TurnID: t.ID,
		ThreadID: g.ThreadID, GoalID: g.ID, behind: behind, About: []int64{turnMessageIDTx(ctx, tx, t.ID)}}, "", now)
	if err != nil || p.Status != PostPosted {
		return nil, err
	}
	notice, err := turnNoticeMessageTx(ctx, tx, b, t.ID, b.DefaultThreadID, p.Message, "bot_alert", b.Name+": needs your input",
		fmt.Sprintf("%s — %s", g.Title, oneLineText(clipText(question, 240))), now)
	if err != nil {
		return nil, err
	}
	kind, id := p.card()
	return notice, notice.linkCardTx(ctx, tx, kind, id, p.ID)
}
