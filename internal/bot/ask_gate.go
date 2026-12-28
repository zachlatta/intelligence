package bot

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// Where a check is held to (README, Bots: Check before asking). Every structured way to put something to the owner
// comes through gateAskTx, which reads what it is about once more: what needs no answer is not asked, and what does
// needs a check that this turn made of it. It only ever refuses. With Store.CheckAsks off none of it runs.

// checkFresh is how long a check of the same turn counts.
const checkFresh = 10 * time.Minute

// The ways to ask (bot_ask_log.path).
const (
	askNotice   = "notice"
	askTopic    = "topic"
	askSession  = "session"
	askProposal = "proposal"
	askEscalate = "escalate"
	askGoal     = "goal"
	askQueued   = "queued"
)

// structuredAsk is a question on its way to the owner.
type structuredAsk struct {
	path, name, text, urgency string
	named                     string // the request that it says it is about
	check                     string // the check it comes with
	targets                   []target
	also                      error // why else it is sent back (sentBackTx)
}

// queuePageRe is the merge queue's page in a text, by link or by path.
var queuePageRe = regexp.MustCompile("(?i)(?:^|[\\s(\"'`])(?:https?://[^\\s/)]+)?/queue(?:[\\s)\"'`.,:;!?#]|$)")

// linkedRequestsTx are the requests of the account that text links to, by id, with their kinds.
func linkedRequestsTx(ctx context.Context, tx pgx.Tx, account int64, text string) (map[string]string, error) {
	var ids []string
	for _, m := range requestLinkRe.FindAllStringSubmatch(text, maxCheckItems) {
		if id := strings.ToLower(m[1]); !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	out := map[string]string{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := tx.Query(ctx, `SELECT x.kind, x.id FROM (`+requestsSQL+`) x (kind, id, ask, outcome)`, account, ids)
	if err != nil {
		return nil, err
	}
	var kind, id string
	_, err = pgx.ForEachRow(rows, []any{&kind, &id}, func() error { out[id] = kind; return nil })
	return out, err
}

// heldCheck is a check that this turn made, or why the one named does not count.
type heldCheck struct {
	ask   string
	at    time.Time
	items []CheckItem
	why   string
}

func heldCheckTx(ctx context.Context, tx pgx.Tx, b Bot, t Turn, id string, now time.Time) (heldCheck, error) {
	var c heldCheck
	if id = strings.ToLower(strings.TrimSpace(id)); id == "" {
		c.why = "it came with no check"
		return c, nil
	}
	if !uuidRe.MatchString(id) {
		return c, bad("--check is the whole id of a check that this turn made")
	}
	rows, err := tx.Query(ctx, `SELECT ask, checked_at, kind, target, wanted, outcome, state, revision, scope, source FROM bot_ask_checks
		WHERE id = $1 AND account_id = $2 AND bot_id = $3::uuid AND turn_id = $4::uuid ORDER BY item`, id, b.Account, b.ID, t.ID)
	if err != nil {
		return c, err
	}
	c.items, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (CheckItem, error) {
		var x CheckItem
		return x, r.Scan(&c.ask, &c.at, &x.Kind, &x.Target, &x.wanted, &x.Outcome, &x.State, &x.Revision, &x.Scope, &x.Source)
	})
	switch {
	case err != nil:
	case len(c.items) == 0:
		c.why = "check " + id + " is not one that this turn made"
	case now.Sub(c.at) > checkFresh:
		c.why = "check " + id + " is from more than " + fmt.Sprint(int(checkFresh.Minutes())) + " minutes ago"
	}
	return c, err
}

func (c heldCheck) find(x CheckItem) (CheckItem, bool) {
	i := slices.IndexFunc(c.items, func(o CheckItem) bool { return o.Kind == x.Kind && o.Target == x.Target })
	if i < 0 {
		return CheckItem{}, false
	}
	return c.items[i], true
}

// gateAskTx lets a to the owner, with the id of the check it rests on, or says why not. The caller writes nothing of a
// refused question, commits, and then answers with the refusal. One that may be all that wakes the owner is never held.
// The account's questions go through here one at a time, so of two bots that ask one thing at once the second finds it asked.
func (s *Store) gateAskTx(ctx context.Context, tx pgx.Tx, b Bot, t Turn, a structuredAsk, now time.Time) (check string, refusal, err error) {
	if !s.CheckAsks {
		return "", a.also, nil
	}
	if a.urgency == UrgencyUrgent || a.urgency == UrgencyEmergency {
		return "", nil, logAskTx(ctx, tx, b, t.ID, "", a.path, "urgent", "", now)
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('bot_ask_checks:' || $1::text, 0))`, fmt.Sprint(b.Account)); err != nil {
		return "", nil, err
	}
	held, err := heldCheckTx(ctx, tx, b, t, a.check, now)
	if err != nil {
		return "", nil, err
	}
	targets := slices.Clone(a.targets)
	linked, err := linkedRequestsTx(ctx, tx, b.Account, a.text)
	if err != nil {
		return "", nil, err
	}
	if named := strings.ToLower(strings.TrimSpace(a.named)); named != "" {
		if !uuidRe.MatchString(named) {
			return "", nil, bad("--request names a proposal, a permission request or a run by its whole id")
		}
		targets = append(targets, target{kind: checkRequest, id: named})
		delete(linked, named)
	}
	background := map[string]bool{} // runs that the text only links to
	for id, kind := range linked {
		targets = append(targets, target{kind: checkRequest, id: id})
		background[kind+":"+id] = kind == "run"
	}
	needed := len(targets) // what the question itself says it is about; the rest is what its check was of
	for _, x := range held.items {
		if y, ok := targetOf(x); ok {
			targets = append(targets, y)
			if strings.HasPrefix(x.Target, "run:") {
				if _, is := background[x.Target]; !is && x.Target != "run:"+strings.ToLower(strings.TrimSpace(a.named)) {
					background[x.Target] = x.Outcome != workflow.LiveAsk // the check showed it so, and it was asked all the same
				}
			}
		}
	}
	var items, settled []CheckItem
	var changed string
	unreadable, asks := false, false
	for i, y := range targets {
		x, err := readTargetTx(ctx, tx, b, y, now)
		if err != nil {
			return "", nil, err
		}
		if slices.ContainsFunc(slices.Concat(items, settled), func(o CheckItem) bool { return o.Kind == x.Kind && o.Target == x.Target }) {
			continue
		}
		// A goal cannot join a question: its own waits behind that one, unseen (behindAnotherTx). And the request for a session
		// is what a bot's question about its access leads to.
		if a.path != askGoal && a.path != askSession {
			if x, err = askedByAnotherTx(ctx, tx, b, x, ""); err != nil {
				return "", nil, err
			}
		}
		switch {
		case a.path == askEscalate:
			x = handedOver(x)
		case a.path == askGoal && x.Outcome == workflow.LiveBot && strings.HasPrefix(x.Target, "proposal:"):
			x.Outcome = workflow.LiveAsk // the goal waits for that decision, and asks only if it is handed back (goalReviewTx)
		}
		was, ok := held.find(x)
		if changed == "" && (ok && was.Revision != x.Revision || !ok && i < needed && held.why == "") {
			changed = "check " + a.check + " has no such reading of " + oneLiner(x.Target, 120)
			if ok {
				changed = oneLiner(x.Target, 120) + " changed since the check"
			}
		}
		switch {
		case x.Outcome == workflow.LiveUnreadable:
			unreadable = true
			settled = append(settled, x)
		case x.Outcome == workflow.LiveAsk:
			asks = true
			items = append(items, x)
		case background[x.Target]:
			items = append(items, x)
		default:
			settled = append(settled, x)
		}
	}
	switch {
	case unreadable:
		return "", &Error{Status: 503, Msg: "Nothing was asked: what this is about cannot be read now.\n" + AskCheck{Items: settled}.words() +
				"Try once more. If it still cannot, leave the work as it is, say what it waits for, and check again in your next turn. Do not ask the owner to look for you"},
			logAskTx(ctx, tx, b, t.ID, "", a.path, "blocked", stateOf(settled), now)
	case len(settled) > 0 && !asks:
		c, err := keepCheckTx(ctx, tx, b, t, a.name, settled, now)
		if err != nil {
			return "", nil, err
		}
		return "", &Error{Status: 409, Msg: "Nothing was asked: the owner is not needed for this.\n" + c.words() +
				"Go on with what you may do already: this allows nothing new. If yours is another question, ask it without these"},
			logAskTx(ctx, tx, b, t.ID, c.ID, a.path, "suppressed", stateOf(settled), now)
	}
	why := held.why
	if why == "" && a.path != askSession && a.path != askEscalate && a.path != askProposal && held.ask != askName(a.name) {
		why = "check " + a.check + " is of another question, " + fmt.Sprintf("%q", held.ask)
	}
	if why == "" {
		words, _, err := readWordsTx(ctx, tx, b, now)
		if err != nil {
			return "", nil, err
		}
		if was, _ := held.find(words); was.Revision != words.Revision {
			why = "the owner said something since the check"
		}
	}
	if why == "" {
		why = changed
	}
	aboutQueue := queuePageRe.MatchString(a.text) && !slices.ContainsFunc(items, func(x CheckItem) bool { return x.Kind == checkQueue })
	if why == "" && aboutQueue {
		why = "it is about the merge queue, whose mode was not checked"
	}
	switch {
	case len(settled) > 0:
		why = "part of it needs no answer"
	case b.LegacyPrompt && why != "": // it was told of none of this
		return "", a.also, logAskTx(ctx, tx, b, t.ID, "", a.path, "unchecked", why, now)
	case why == "" && a.also == nil:
		return a.check, nil, logAskTx(ctx, tx, b, t.ID, a.check, a.path, "asked", "", now)
	case why == "":
		why = "it was sent back for another reason"
	}
	c, err := keepCheckTx(ctx, tx, b, t, a.name, items, now)
	if err != nil {
		return "", nil, err
	}
	var msg strings.Builder
	msg.WriteString("Not asked yet: " + why + ". This is how it stands now:\n" + c.words())
	if len(settled) > 0 {
		msg.WriteString("Leave these out, they need no answer:\n" + AskCheck{Items: settled}.words())
	}
	if aboutQueue {
		msg.WriteString("Check the mode you want of it first: `intelligence bot check --ask <the same title> --queue <host/owner/name> --mode land|shadow|off`.\n")
	} else {
		msg.WriteString("If the owner is still needed, send it again in this turn with `--check " + c.ID + "`, only for what says `ask`, and say what is new or why only they can.")
	}
	if a.also != nil {
		msg.WriteString("\n\n" + a.also.Error())
	}
	return "", &Error{Status: 422, Msg: msg.String()}, logAskTx(ctx, tx, b, t.ID, c.ID, a.path, "sent_back", why, now)
}

// handedOver is x for a bot that hands a run's ask over to the owner: that a bot answers it now is why it is handed over, and
// one that waits for the owner is with them already.
func handedOver(x CheckItem) CheckItem {
	switch x.Outcome {
	case workflow.LiveBot:
		x.Outcome = workflow.LiveAsk
	case workflow.LiveAsk:
		x.Outcome = workflow.LivePending
	}
	return x
}

func stateOf(items []CheckItem) string {
	var out []string
	for _, x := range items {
		out = append(out, x.Target+" "+x.Outcome)
	}
	return oneLiner(strings.Join(out, "; "), 500)
}

func logAskTx(ctx context.Context, tx pgx.Tx, b Bot, turn, check, path, verdict, why string, now time.Time) error {
	_, err := tx.Exec(ctx, `INSERT INTO bot_ask_log (account_id, bot_id, turn_id, check_id, path, verdict, why, at) VALUES ($1, $2, nullif($3, '')::uuid, nullif($4, '')::uuid, $5, $6, $7, $8)`,
		b.Account, b.ID, turn, check, path, verdict, oneLiner(why, 500), now)
	return err
}

// restsOnTx keeps with a question the check that it rests on, to read again.
func restsOnTx(ctx context.Context, tx pgx.Tx, post, check string) error {
	if post == "" || check == "" {
		return nil
	}
	_, err := tx.Exec(ctx, `UPDATE bot_owner_posts SET check_id = $2::uuid WHERE id = $1::uuid`, post, check)
	return err
}

// AskGate is a question that is recorded elsewhere than in this package: a request for an agent session, a proposal
// or a run's ask handed over.
type AskGate struct {
	Check   string
	Session *workflow.AgentTokenRequest
	Filing  *workflow.ProposalRequest
	Run     string
}

// GateAsk checks a for the turn host is running, before it is recorded. The state it answers with is the one that a run's ask was at.
func (s *Store) GateAsk(ctx context.Context, account int64, host, turnID string, a AskGate) (state string, err error) {
	if !s.CheckAsks {
		return "", nil
	}
	ask := structuredAsk{check: a.Check}
	switch {
	case a.Session != nil:
		ask.path, ask.name, ask.targets = askSession, "an agent session", []target{{kind: checkAccess, access: a.Session}}
	case a.Filing != nil:
		ask.path, ask.name, ask.targets = askProposal, "a proposal", []target{{kind: checkFiling, filing: a.Filing, bots: s}}
	default:
		ask.path, ask.name, ask.named = askEscalate, "a run's ask", a.Run
	}
	var refusal error
	_, err = s.outwardTurn(ctx, account, host, turnID, func(tx pgx.Tx, t *Turn, now time.Time) error {
		b, err := loadBot(ctx, tx, account, t.BotID, false)
		if err != nil {
			return err
		}
		var check string
		if check, refusal, err = s.gateAskTx(ctx, tx, b, *t, ask, now); err != nil || refusal != nil || a.Run == "" {
			return err
		}
		if check == "" { // a legacy bot's, which came with none
			return nil
		}
		return tx.QueryRow(ctx, `SELECT coalesce((SELECT revision FROM bot_ask_checks WHERE id = $1::uuid AND target = 'run:' || $2), '')`, check, strings.ToLower(a.Run)).Scan(&state)
	})
	if err == nil {
		err = refusal
	}
	return state, err
}

// AgentTurn is the running turn of the account whose agent on host is agent, or "": what files a proposal says
// which agent it is, and no more.
func (s *Store) AgentTurn(ctx context.Context, account int64, host, agent string) (turn, bot string, err error) {
	if agent == "" {
		return "", "", nil
	}
	err = s.DB.QueryRow(ctx, `SELECT id::text, bot_id::text FROM bot_turns WHERE account_id = $1 AND host = $2 AND agent_id = $3 AND status IN ('starting', 'running') ORDER BY started_at DESC LIMIT 1`,
		account, host, agent).Scan(&turn, &bot)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", nil
	}
	return turn, bot, err
}

// standing is how what a question rests on stands now.
type standing struct {
	items      []CheckItem
	settled    bool // none of it needs the owner any more
	part       bool // some of it does not, so that they are not to be asked it as it is written
	unreadable bool // of some of it that cannot be told now
}

func settledItem(x CheckItem) bool {
	return x.Outcome == workflow.LiveDone || x.Outcome == workflow.LiveRefused || x.Outcome == workflow.LiveOver
}

// standsTx reads again what the question of check rests on. What cannot be read settles nothing, nor does a session
// that was asked for since: that is how the question goes on. Its requests close a question themselves as they are decided
// (settlePostsTx), but for what a grant covers since.
func standsTx(ctx context.Context, tx pgx.Tx, b Bot, check string, now time.Time) (standing, error) {
	var s standing
	rows, err := tx.Query(ctx, `SELECT kind, wanted FROM bot_ask_checks WHERE id = $1::uuid AND account_id = $2 AND outcome IN ('ask', 'pending') AND kind <> 'words' ORDER BY item`, check, b.Account)
	if err != nil {
		return s, err
	}
	was, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (CheckItem, error) {
		var x CheckItem
		return x, r.Scan(&x.Kind, &x.wanted)
	})
	if err != nil {
		return s, err
	}
	n := 0
	for _, w := range was {
		y, ok := targetOf(w)
		if !ok {
			return standing{}, nil
		}
		x, err := readTargetTx(ctx, tx, b, y, now)
		var gone *Error
		if errors.As(err, &gone) { // what it named is there no more
			x.Outcome, x.State = workflow.LiveOver, gone.Msg
		} else if err != nil {
			return standing{}, err
		}
		s.unreadable = s.unreadable || x.Outcome == workflow.LiveUnreadable
		if settledItem(x) {
			n++
		}
		s.items = append(s.items, x)
	}
	s.settled, s.part = n > 0 && n == len(was), n > 0 && n < len(was)
	return s, nil
}

// words say what of it needs no answer, and what is left to ask.
func (s standing) words() string {
	if !s.part {
		return itemStates(s.items)
	}
	var done, left []CheckItem
	for _, x := range s.items {
		if settledItem(x) {
			done = append(done, x)
		} else {
			left = append(left, x)
		}
	}
	return "This needs no answer any more:\n" + itemStates(done) + "This is left:\n" + itemStates(left)
}

// closeSettledTx closes question p of b, whose row is locked: what it asked for is settled, in whole or in part, as at says. What asked
// hears it, and asks for the rest anew; its topic, its joins and its notice close with it.
func (s *Store) closeSettledTx(ctx context.Context, tx pgx.Tx, b Bot, p ownerPost, check string, at standing, now time.Time) error {
	why, told := "settled already: ", "needs no answer any more.\n\n%s\nGo on"
	if at.part {
		why, told = "partly settled already: ", "was not to be asked as it is written: part of it is settled.\n\n%s\nIf the owner is still needed for the rest, check it and ask only for that. Go on"
	}
	why = clipReason(why+at.words(), maxWithdrawReason)
	tag, err := tx.Exec(ctx, `UPDATE bot_owner_posts p SET status = 'withdrawn', closed_at = $2, withdraw_reason = $3 WHERE p.id = $1::uuid AND `+openQuestion, p.ID, now, why)
	if err != nil || tag.RowsAffected() == 0 {
		return err
	}
	if err := logAskTx(ctx, tx, b, p.TurnID, check, askQueued, "closed", stateOf(at.items), now); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, fleet.NotifySQL, fleet.BotPostsTopic()); err != nil { // the next decision can be posted
		return err
	}
	text := fmt.Sprintf("Your question to the owner, %q, is closed: it "+told+" with what you may do already: this allows nothing new. This message is from Intelligence.",
		oneLiner(p.Title, 200), at.words())
	if p.GoalID != "" {
		g, err := scanGoal(tx.QueryRow(ctx, `SELECT `+goalColumns+` FROM bot_goals WHERE id = $1::uuid AND status = 'needs_input' FOR UPDATE`, p.GoalID))
		if err == nil {
			return s.answerWithDecisionTx(ctx, tx, b.Account, b, g, text, now)
		}
		if !errors.Is(err, ErrNotFound) {
			return err
		}
	}
	turn := p.TurnID
	if p.TopicMessage != 0 { // its thread is the topic's hidden one: the topic is told by endClosedQuestions
		turn = ""
	}
	return tellBotTx(ctx, tx, b.Account, b, turn, text, now)
}

func itemStates(items []CheckItem) string {
	var out strings.Builder
	for _, x := range items {
		fmt.Fprintf(&out, "- %s: %s\n", oneLiner(x.Target, 200), x.State)
	}
	return out.String()
}

func clipReason(s string, most int) string {
	if s = strings.Join(strings.Fields(s), " "); len(s) > most {
		s = strings.TrimSpace(strings.ToValidUTF8(s[:most], ""))
	}
	return s
}

// closeSettledAsks closes the open questions about a setting or an access whose answer came about elsewhere: no row of a
// request says so. It reads each without a lock, and once more under the bot's before it closes one.
func (e *Engine) closeSettledAsks(ctx context.Context) error {
	if !e.Store.CheckAsks {
		return nil
	}
	rows, err := e.Store.DB.Query(ctx, `SELECT p.id::text, p.account_id, p.bot_id::text, p.check_id::text FROM bot_owner_posts p JOIN bots b ON b.id = p.bot_id AND b.deleted_at IS NULL
		WHERE p.reason = 'decision' AND p.check_id IS NOT NULL AND `+openQuestion+`
		  AND EXISTS (SELECT 1 FROM bot_ask_checks c WHERE c.id = p.check_id AND c.outcome IN ('ask', 'pending') AND c.kind <> 'words') ORDER BY p.created_at, p.id LIMIT $1`, engineBatch)
	if err != nil {
		return err
	}
	type open struct {
		ID      string
		Account int64
		Bot     string
		Check   string
	}
	list, err := pgx.CollectRows(rows, pgx.RowToStructByPos[open])
	if err != nil {
		return err
	}
	var errs []error
	for _, p := range list {
		errs = append(errs, e.inTx(ctx, func(tx pgx.Tx, now time.Time) ([]pending, error) {
			b, err := loadBot(ctx, tx, p.Account, p.Bot, false)
			if errors.Is(err, ErrNotFound) {
				return nil, nil
			}
			if err != nil {
				return nil, err
			}
			if at, err := standsTx(ctx, tx, b, p.Check, now); err != nil || !at.settled {
				return nil, err
			}
			if err := lockPostTopicTx(ctx, tx, p.Account, p.ID); err != nil {
				return nil, err
			}
			if b, err = loadBot(ctx, tx, p.Account, p.Bot, true); err != nil {
				return nil, err
			}
			post, err := scanPost(tx.QueryRow(ctx, `SELECT `+postColumns+` FROM bot_owner_posts WHERE id = $1::uuid FOR UPDATE`, p.ID))
			if err != nil {
				return nil, err
			}
			at, err := standsTx(ctx, tx, b, p.Check, now)
			if err != nil || !at.settled {
				return nil, err
			}
			return nil, e.Store.closeSettledTx(ctx, tx, b, post, p.Check, at, now)
		}))
	}
	return errors.Join(errs...)
}

// unreadableFor is how long what a question that waits rests on may be unreadable before it counts as blocked.
const unreadableFor = 10 * time.Minute

// readAgainTx reads what queued question p rests on before it is shown. False: it is not to be shown now, and the next
// one may be. One that cannot be read is read again in each pass, however long that takes: what asked is told, once,
// after unreadableFor, and nothing waits for it.
func (s *Store) readAgainTx(ctx context.Context, tx pgx.Tx, b Bot, p ownerPost, now time.Time) (bool, error) {
	if !s.CheckAsks || p.Urgency == UrgencyUrgent || p.Urgency == UrgencyEmergency {
		return true, nil
	}
	var check string
	var since, blocked *time.Time
	if err := tx.QueryRow(ctx, `SELECT coalesce(check_id::text, ''), unreadable_since, blocked_at FROM bot_owner_posts WHERE id = $1::uuid`, p.ID).Scan(&check, &since, &blocked); err != nil || check == "" {
		return err == nil, err
	}
	at, err := standsTx(ctx, tx, b, check, now)
	items := at.items
	switch {
	case err != nil:
		return false, err
	case at.settled, at.part && !at.unreadable:
		return false, s.closeSettledTx(ctx, tx, b, p, check, at, now)
	case at.unreadable:
		if since != nil {
			if blocked != nil || now.Sub(*since) < unreadableFor {
				return false, nil
			}
			return false, blockedTx(ctx, tx, b, p, check, items, now)
		}
		if _, err := tx.Exec(ctx, `UPDATE bot_owner_posts SET unreadable_since = $2 WHERE id = $1::uuid`, p.ID, now); err != nil {
			return false, err
		}
		return false, logAskTx(ctx, tx, b, p.TurnID, check, askQueued, "blocked", stateOf(items), now)
	case since != nil:
		if _, err := tx.Exec(ctx, `UPDATE bot_owner_posts SET unreadable_since = NULL, blocked_at = NULL WHERE id = $1::uuid`, p.ID); err != nil {
			return false, err
		}
	}
	behind, err := behindAnotherTx(ctx, tx, b, items, p.ID)
	return !behind, err
}

// blockedTx keeps question p, which waits, as blocked, and says so where it was asked. A goal goes on waiting for it.
func blockedTx(ctx context.Context, tx pgx.Tx, b Bot, p ownerPost, check string, items []CheckItem, now time.Time) error {
	if _, err := tx.Exec(ctx, `UPDATE bot_owner_posts SET blocked_at = $2 WHERE id = $1::uuid`, p.ID, now); err != nil {
		return err
	}
	if err := logAskTx(ctx, tx, b, p.TurnID, check, askQueued, "blocked", "for too long: "+stateOf(items), now); err != nil {
		return err
	}
	text := fmt.Sprintf("The question to the owner %q is blocked: what it is about could not be read for %d minutes, so they were not asked.\n\n%s\n"+
		"It is read again by itself, and asked once it can be if it still needs an answer.", oneLiner(p.Title, 200), int(unreadableFor.Minutes()), itemStates(items))
	if p.GoalID != "" {
		if _, err := tx.Exec(ctx, `UPDATE bot_goals SET blocked_reason = $2, updated_at = $3 WHERE id = $1::uuid`, p.GoalID, clipText(text, maxGoalProgressBytes), now); err != nil {
			return err
		}
		if err := postNoticeMessageTx(ctx, tx, b, p.ThreadID, text, now); err != nil {
			return err
		}
		return publish(ctx, tx, b.Account, b.ID)
	}
	turn := p.TurnID
	if p.TopicMessage != 0 {
		turn = ""
	}
	return tellBotTx(ctx, tx, b.Account, b, turn, text+" Leave what waits for it as it is, and do not ask the owner to look for you. If you need it no more, take it back: `intelligence bot notify --withdraw "+p.ID+"`. This message is from Intelligence.", now)
}

// behindAnotherTx reports whether an older open question, but post, asks one of items already. A goal's then waits for that,
// and is shown only if it still needs an answer afterwards.
func behindAnotherTx(ctx context.Context, tx pgx.Tx, b Bot, items []CheckItem, post string) (bool, error) {
	for _, x := range items {
		x, err := askedByAnotherTx(ctx, tx, b, x, post)
		if err != nil || x.Outcome == workflow.LivePending {
			return err == nil, err
		}
	}
	return false, nil
}

// goalAsk is what goal g's question of turn t rests on, read again as the turn settles.
type goalAsk struct {
	standing
	check string
}

func goalAskTx(ctx context.Context, tx pgx.Tx, b Bot, t Turn, g Goal, now time.Time) (goalAsk, error) {
	var a goalAsk
	err := tx.QueryRow(ctx, `SELECT l.check_id::text FROM bot_ask_log l JOIN bot_ask_checks c ON c.id = l.check_id AND c.item = 0
		WHERE l.turn_id = $1::uuid AND l.path = 'goal' AND l.verdict = 'asked' AND c.ask = $2 ORDER BY l.id DESC LIMIT 1`, t.ID, g.ID).Scan(&a.check)
	if errors.Is(err, pgx.ErrNoRows) {
		return a, nil
	}
	if err != nil {
		return a, err
	}
	if a.standing, err = standsTx(ctx, tx, b, a.check, now); err != nil {
		return a, err
	}
	switch {
	case a.settled, a.part && !a.unreadable:
		err = logAskTx(ctx, tx, b, t.ID, a.check, askGoal, "closed", stateOf(a.items), now)
	case a.unreadable:
		err = logAskTx(ctx, tx, b, t.ID, a.check, askGoal, "blocked", stateOf(a.items), now)
	}
	return a, err
}

// blockedGoalTx pauses goal g, whose question has no post to wait in: what it is about cannot be read. Its turn settles,
// and the goal says on its page and in its thread why it stands still.
func blockedGoalTx(ctx context.Context, tx pgx.Tx, b Bot, t Turn, g Goal, a goalAsk, blocked string, now time.Time) error {
	why := clipText("Blocked: what its question is about cannot be read, so the owner was not asked. Resume it to have it look again.\n\n"+itemStates(a.items)+"\nThe question: "+blocked, maxGoalProgressBytes)
	if _, err := tx.Exec(ctx, `UPDATE bot_goals SET status = 'paused', round_count = $2, pause_reason = $3, blocked_reason = $3, pause_alerted_at = $4, next_round_after = NULL, updated_at = $4 WHERE id = $1::uuid`,
		g.ID, g.RoundCount, why, now); err != nil {
		return err
	}
	if err := insertGoalEventTx(ctx, tx, b.Account, g.ID, b.ID, t.ID, g.RoundCount, "paused", GoalDecisionNeedsInput, true, why, blocked, now); err != nil {
		return err
	}
	if err := postGoalNoticeMessageTx(ctx, tx, b.Account, g, t.ID, why, now); err != nil {
		return err
	}
	return publish(ctx, tx, b.Account, b.ID)
}
