package bot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/workflow"
)

// The live check before a bot asks the owner (README, Bots: Check before asking). In its turn the bot names what the
// question is about. The server reads each from what holds it, just then, and keeps what it found (bot_ask_checks).
// A check is evidence of a read, and no permission: nothing that decides who may act looks at one.

// Kinds of what a check reads (bot_ask_checks.kind).
const (
	checkWords   = "words"
	checkRequest = "request"
	checkAccess  = "access"
	checkQueue   = "queue"
	checkFiling  = "filing"
)

const (
	maxCheckItems = 20
	wordsFor      = 24 * time.Hour // how far back a check shows the owner's words
	wordsShown    = 5
)

// CheckRequest is what a turn is about to ask, and of what. Ask is the notice's title, the topic or the goal's id.
type CheckRequest struct {
	Ask      string                      `json:"ask"`
	Requests []string                    `json:"requests,omitempty"` // proposals, permission requests and runs, by id
	Access   *workflow.AgentTokenRequest `json:"access,omitempty"`   // the agent session it would ask for
	Queue    *QueueWanted                `json:"queue,omitempty"`
}

// QueueWanted is the merge queue mode that a bot would have the owner choose.
type QueueWanted struct {
	Repo string `json:"repo"`
	Mode string `json:"mode"`
}

type CheckItem struct {
	Kind     string `json:"kind"`
	Target   string `json:"target"`
	Outcome  string `json:"outcome"`
	State    string `json:"state"`
	Revision string `json:"revision"`
	Scope    string `json:"scope,omitempty"`
	Source   string `json:"source"`

	wanted json.RawMessage
}

// OwnerSaid is a message of the owner's, cut short. It is what they said, not what a check allows.
type OwnerSaid struct {
	Ref string    `json:"ref"`
	At  time.Time `json:"at"`
	Say string    `json:"say"`
}

// AskCheck is one check: what each read found, the owner's newest words, and the questions they have or answered.
type AskCheck struct {
	ID         string      `json:"id"`
	Ask        string      `json:"ask"`
	At         time.Time   `json:"checkedAt"`
	NeedsOwner bool        `json:"needsOwner"`
	Items      []CheckItem `json:"items"`
	Said       []OwnerSaid `json:"ownerSaid"`
	Questions  string      `json:"questions,omitempty"`
	Next       string      `json:"next"`
}

type target struct {
	kind   string
	id     string // of a request
	access *workflow.AgentTokenRequest
	queue  *QueueWanted
	filing *workflow.ProposalRequest
	bots   workflow.BotProposalHandler // of a filing: what reads the change of a bot
}

func (t target) wanted() json.RawMessage {
	var v any = struct{}{}
	switch t.kind {
	case checkRequest:
		v = map[string]string{"id": t.id}
	case checkAccess:
		a := *t.access
		a.Reason = ""
		v = a
	case checkQueue:
		v = t.queue
	}
	b, _ := json.Marshal(v)
	return b
}

// targetOf is the target that item was read from, to read it again. A filing is not kept: it is read as it is filed.
func targetOf(item CheckItem) (target, bool) {
	t := target{kind: item.Kind}
	var err error
	switch item.Kind {
	case checkRequest:
		var v struct{ ID string }
		err = json.Unmarshal(item.wanted, &v)
		t.id = v.ID
	case checkAccess:
		err = json.Unmarshal(item.wanted, &t.access)
	case checkQueue:
		err = json.Unmarshal(item.wanted, &t.queue)
	default:
		return t, false
	}
	return t, err == nil && (t.id != "" || t.access != nil || t.queue != nil)
}

// name is the target's stable name (bot_ask_checks.target), but for a request's kind.
func (t target) name() string {
	switch t.kind {
	case checkAccess:
		return string(t.wanted())
	case checkQueue:
		return strings.ToLower(strings.TrimSpace(t.queue.Repo)) + " to " + t.queue.Mode
	case checkFiling:
		return workflow.FilingKey(*t.filing)
	}
	return t.id
}

// readTargetTx reads t for bot b. What the database cannot answer now is unreadable, and leaves tx as it was; what the bot
// named wrongly is an error.
func readTargetTx(ctx context.Context, tx pgx.Tx, b Bot, t target, now time.Time) (CheckItem, error) {
	item := CheckItem{Kind: t.kind, Target: t.name(), wanted: t.wanted()}
	var l workflow.LiveState
	err := pgx.BeginFunc(ctx, tx, func(sp pgx.Tx) error { // a savepoint
		var err error
		switch t.kind {
		case checkRequest:
			var kind string
			if err = sp.QueryRow(ctx, `SELECT coalesce((SELECT x.kind FROM (`+requestsSQL+`) x LIMIT 1), '')`, b.Account, []string{t.id}).Scan(&kind); err != nil {
				return err
			}
			item.Target = kind + ":" + t.id
			switch kind {
			case "proposal":
				l, err = workflow.ReadProposal(ctx, sp, b.Account, b.ID, t.id, now)
			case "permission":
				l, err = workflow.ReadPermission(ctx, sp, b.Account, t.id, now)
			case "run":
				l, err = workflow.ReadRunAsk(ctx, sp, b.Account, t.id, now)
			default:
				err = &Error{Status: 404, Msg: "no proposal, permission request or run " + t.id}
			}
		case checkAccess:
			l, err = workflow.ReadBotAccess(ctx, sp, b.Account, b.ID, *t.access, now)
		case checkQueue:
			l, err = workflow.ReadQueueMode(ctx, sp, b.Account, t.queue.Repo, t.queue.Mode)
		case checkFiling:
			l, err = workflow.ReadFiling(ctx, sp, b.Account, b.ID, *t.filing, t.bots, now)
		}
		return err
	})
	var named *workflow.Refusal
	var own *Error
	switch {
	case errors.As(err, &named):
		return item, bad("%s", named.Msg)
	case errors.As(err, &own):
		return item, own
	case errors.Is(err, workflow.ErrNotFound):
		return item, &Error{Status: 404, Msg: "there is no such workflow, bot or request in this account"}
	case ctx.Err() != nil:
		return item, ctx.Err()
	case err != nil:
		log.Printf("bot %s: check of a %s before asking: %v", b.ID, t.kind, err)
		l.Outcome, l.State, l.Revision = workflow.LiveUnreadable, "it could not be read now", ""
	}
	item.Outcome, item.State, item.Revision, item.Scope, item.Source = l.Outcome, l.State, l.Revision, l.Scope, l.Source
	return item, nil
}

// readWordsTx is how far the owner's own words to b go: in its chats, in topics once it is let into Channels, and in
// About you. A new one can change what is asked, so it makes a check out of date.
func readWordsTx(ctx context.Context, tx pgx.Tx, b Bot, now time.Time) (CheckItem, []OwnerSaid, error) {
	item := CheckItem{Kind: checkWords, Target: "owner", Outcome: workflow.LiveAsk, Source: "bot_messages, comms_messages, bot_owner_rule_revisions", wanted: json.RawMessage(`{}`)}
	var chat, topics, rules int64
	if err := tx.QueryRow(ctx, `SELECT coalesce((SELECT max(id) FROM bot_messages WHERE bot_id = $2 AND role = 'user' AND origin_class = 'owner' AND copy_of_message_id IS NULL), 0),
			coalesce((SELECT max(id) FROM comms_messages WHERE $3 AND account_id = $1 AND sender_type = 'owner'), 0),
			coalesce((SELECT max(id) FROM bot_owner_rule_revisions WHERE account_id = $1), 0)`, b.Account, b.ID, b.CommsWakesEnabled).Scan(&chat, &topics, &rules); err != nil {
		return item, nil, err
	}
	item.Revision = fmt.Sprintf("chat %d, topics %d, rules %d", chat, topics, rules)
	rows, err := tx.Query(ctx, `SELECT ref, created_at, body FROM (
			SELECT id::text AS ref, created_at, body FROM bot_messages WHERE bot_id = $2 AND role = 'user' AND origin_class = 'owner' AND copy_of_message_id IS NULL AND created_at > $4
			UNION ALL SELECT 'm' || id, created_at, body FROM comms_messages WHERE $3 AND account_id = $1 AND sender_type = 'owner' AND created_at > $4) w
		ORDER BY created_at DESC, ref DESC LIMIT $5`, b.Account, b.ID, b.CommsWakesEnabled, now.Add(-wordsFor), wordsShown)
	if err != nil {
		return item, nil, err
	}
	said, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (OwnerSaid, error) {
		var s OwnerSaid
		err := r.Scan(&s.Ref, &s.At, &s.Say)
		s.Say = oneLiner(s.Say, 300)
		return s, err
	})
	item.State = fmt.Sprintf("%d of the owner's messages within a day were shown", len(said))
	return item, said, err
}

// checkTx reads targets for turn t of b, with the owner's words, and keeps what it found.
func checkTx(ctx context.Context, tx pgx.Tx, b Bot, t Turn, ask string, targets []target, now time.Time) (AskCheck, error) {
	if len(targets) > maxCheckItems {
		return AskCheck{}, bad("a check is of %d things at most: ask about fewer", maxCheckItems)
	}
	items := make([]CheckItem, 0, len(targets))
	for _, x := range targets {
		item, err := readTargetTx(ctx, tx, b, x, now)
		if err != nil {
			return AskCheck{}, err
		}
		if slices.ContainsFunc(items, func(o CheckItem) bool { return o.Kind == item.Kind && o.Target == item.Target }) {
			continue
		}
		if item, err = askedByAnotherTx(ctx, tx, b, item, ""); err != nil {
			return AskCheck{}, err
		}
		items = append(items, item)
	}
	return keepCheckTx(ctx, tx, b, t, ask, items, now)
}

// keepCheckTx keeps items as a check of turn t, with the owner's words as they are now.
func keepCheckTx(ctx context.Context, tx pgx.Tx, b Bot, t Turn, ask string, items []CheckItem, now time.Time) (AskCheck, error) {
	c := AskCheck{Ask: askName(ask), At: now}
	words, said, err := readWordsTx(ctx, tx, b, now)
	if err != nil {
		return c, err
	}
	c.Said, c.Items = said, append([]CheckItem{words}, items...)
	if err := tx.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&c.ID); err != nil {
		return c, err
	}
	for i, x := range c.Items {
		if _, err := tx.Exec(ctx, `INSERT INTO bot_ask_checks (id, item, account_id, bot_id, turn_id, ask, kind, target, wanted, outcome, state, revision, scope, source, checked_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)`,
			c.ID, i, b.Account, b.ID, t.ID, c.Ask, x.Kind, x.Target, x.wanted, x.Outcome, x.State, x.Revision, x.Scope, x.Source, now); err != nil {
			return c, err
		}
	}
	c.NeedsOwner = len(items) == 0 || slices.ContainsFunc(items, asksOwner)
	return c, nil
}

func askName(s string) string { return clipText(oneLineText(hidePairing(s)), 300) }

func asksOwner(x CheckItem) bool { return x.Outcome == workflow.LiveAsk }

// askedByAnotherTx makes item pending when an open question to the owner is of it already. The bot's own question about
// one of a group of bot changes is no other: those stay one post (openGroupPostTx). Of an open question post only older ones count.
func askedByAnotherTx(ctx context.Context, tx pgx.Tx, b Bot, item CheckItem, post string) (CheckItem, error) {
	if item.Outcome != workflow.LiveAsk || item.Kind == checkFiling {
		return item, nil
	}
	_, id, _ := strings.Cut(item.Target, ":")
	var slug string
	var seen bool
	err := tx.QueryRow(ctx, `SELECT p.id::text, o.slug, `+seenBy(6)+` FROM bot_owner_posts p JOIN bots o ON o.id = p.bot_id
		WHERE p.account_id = $1 AND p.reason = 'decision' AND `+openQuestion+`
		  AND ($2 = 'request' AND p.request_id::text = $4 OR EXISTS (SELECT 1 FROM bot_ask_checks c WHERE c.id = p.check_id AND c.kind = $2 AND c.target = $3))
		  AND ($2 <> 'access' OR p.bot_id = $5::uuid) -- a session is one bot's: what another asks for is its own
		  AND NOT (p.bot_id = $5::uuid AND EXISTS (SELECT 1 FROM bot_update_proposal_groups g WHERE g.account_id = $1 AND g.proposal_id = p.request_id AND g.group_count > 1))
		  AND ($8 = '' OR (p.created_at, p.id) < (SELECT o.created_at, o.id FROM bot_owner_posts o WHERE o.id::text = $8))
		ORDER BY p.created_at LIMIT 1`, b.Account, item.Kind, item.Target, id, b.ID, b.Runtime == RuntimeContainer, b.ID, post).Scan(&post, &slug, &seen)
	if errors.Is(err, pgx.ErrNoRows) {
		return item, nil
	}
	if err != nil {
		return item, err
	}
	item.Outcome = workflow.LivePending
	if !seen { // a container bot may not know of the other bots' chats
		item.State = "the owner is asked this already, by another bot: its outcome is where you would act on it"
		return item, nil
	}
	if item.Kind == checkAccess {
		item.State = "you ask the owner this already, in post " + post + ". The request for the session itself can still go out: `intelligence bot session request`, with this check"
		return item, nil
	}
	item.State = "@" + slug + " asks the owner this already, in post " + post + ": wait for the same answer with `intelligence bot notify --join " + post + "`"
	return item, nil
}

// targets are the things r names to check.
func (r CheckRequest) targets() ([]target, error) {
	var out []target
	for _, id := range r.Requests {
		if id = strings.ToLower(strings.TrimSpace(id)); !uuidRe.MatchString(id) {
			return nil, bad("a request is a proposal, a permission request or a run, by its whole id")
		}
		out = append(out, target{kind: checkRequest, id: id})
	}
	if r.Access != nil {
		out = append(out, target{kind: checkAccess, access: r.Access})
	}
	if r.Queue != nil {
		out = append(out, target{kind: checkQueue, queue: r.Queue})
	}
	return out, nil
}

// CheckAsk reads, for the turn host is running, what it is about to ask the owner about, and keeps what it found.
func (s *Store) CheckAsk(ctx context.Context, account int64, host, turnID string, r CheckRequest) (AskCheck, error) {
	targets, err := r.targets()
	if err != nil {
		return AskCheck{}, err
	}
	if askName(r.Ask) == "" {
		return AskCheck{}, bad("say what you are about to ask: the notice's title, the topic or the goal's id")
	}
	var out AskCheck
	_, err = s.outwardTurn(ctx, account, host, turnID, func(tx pgx.Tx, t *Turn, now time.Time) error {
		b, err := loadBot(ctx, tx, account, t.BotID, false)
		if err != nil {
			return err
		}
		if out, err = checkTx(ctx, tx, b, *t, r.Ask, targets, now); err != nil {
			return err
		}
		list, more, err := askedQuestionsTx(ctx, tx, b, now)
		if err == nil && len(list) > 0 {
			out.Questions = questionsNote(list, more)
		}
		return err
	})
	out.Next = "Nothing here needs the owner: do not ask. It allows nothing either: go on only with what you may do already."
	if out.NeedsOwner {
		out.Next = "Ask only for what says `ask`, and send it with `--check " + out.ID + "` in this turn. The check allows nothing by itself."
	}
	return out, err
}

// words are the check for the bot, one line for each thing, with what the owner said lately as quotes.
func (c AskCheck) words() string {
	var b strings.Builder
	for _, x := range c.Items {
		if x.Kind != checkWords {
			fmt.Fprintf(&b, "- %s, %s: %s\n", oneLiner(x.Target, 200), x.Outcome, x.State)
		}
	}
	if len(c.Said) > 0 {
		b.WriteString("The owner's newest words to you (read them again before you ask):\n")
		for _, s := range c.Said {
			fmt.Fprintf(&b, "- owner_message:%s, %s: %q\n", s.Ref, clockUTC(s.At), s.Say)
		}
	}
	return b.String()
}
