package workflow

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

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

// Whoever asks the owner for a proposal or an agent approval token is told of the decision, so it
// goes on by itself and the owner need not say "Done" (README, Bots: Needs you). A goal's answer, a
// run's input and a sign-off reach the asker as they are given; these two did not.

const (
	// agentClaimGrace is how long the agent whose token was approved has to take it by itself
	// (intelligence agent-token request --wait does) before it is told to.
	agentClaimGrace = 20 * time.Second
	// tellAgentFor is how long a message to an asker's host may wait for the host to connect.
	tellAgentFor = 24 * time.Hour
	// tellAskersMost bounds one pass; the next one takes the rest.
	tellAskersMost = 50
)

// decidedAsk is a decision that its asker does not know of yet.
type decidedAsk struct {
	posted          string // the topic an approved channel_post was posted in
	proposal        bool
	id              string
	account         int64
	approved        bool
	what, note, run string
	host, agent     string // the asker, as it named itself
	bot, turn       string // the bot that asked, and the turn it asked from
	claimed         bool
	decider         string // the bot or agent that decided it for the owner; "" for the owner
	group           []groupMember
}

// groupMember is one of the proposals of a group of bot changes (bot_update_proposal_groups) that one message is about.
type groupMember struct{ ID, Bot, What string }

// forBots counts and names the bots of a group: "3 bots (Fern, Moss, Sage)".
func forBots(names []string) string {
	list := make([]string, 0, len(names))
	for _, n := range names {
		list = append(list, clipRunes(oneLine(n), 60))
	}
	return fmt.Sprintf("%d bots (%s)", len(names), strings.Join(list, ", "))
}

// askedInPost is the turn from which the bot that asked brought the request to the owner as a decision
// (bot_owner_posts), if it did: what waits for the answer is there.
const askedInPost = `SELECT o.turn_id FROM bot_owner_posts o WHERE o.reason = 'decision' AND o.turn_id IS NOT NULL AND`

// untoldAsks selects them. A bot or agent that decided its own ask with its token, or withdrew it,
// knows.
const untoldAsks = `SELECT true, p.id::text, p.account_id, p.status = 'applied', p.summary, p.reject_reason, coalesce(p.started_run_id::text, ''),
		CASE WHEN p.proposer LIKE 'host:%' THEN substr(p.proposer, 6) ELSE '' END, p.filed_by_agent_id,
		k.bot_id::text, coalesce(o.turn_id, k.turn_id)::text, false, p.decided_at,
		CASE WHEN p.decided_agent_token_id IS NULL THEN '' ELSE coalesce(
			(SELECT nullif(btrim(o.name), '') FROM bots o WHERE o.id = coalesce(d.bot_id, j.bot_id)),
			(SELECT nullif(btrim(g.title), '') FROM agents g WHERE g.host = d.requested_host AND g.id = d.agent), 'Another agent') END
	FROM workflow_proposals p
	LEFT JOIN LATERAL asking_bot(p.account_id, p.owner_bot_id, CASE WHEN p.proposer LIKE 'host:%' THEN substr(p.proposer, 6) END,
		p.filed_by_agent_id, p.proposed_by, p.created_at, p.id) k ON true
	LEFT JOIN LATERAL (` + askedInPost + ` o.request_id = p.id AND o.bot_id = k.bot_id ORDER BY o.created_at DESC LIMIT 1) o ON true
	LEFT JOIN LATERAL (SELECT n.bot_id, n.requested_host, coalesce(nullif(p.decided_agent_id, ''), n.requested_agent_id) AS agent
		FROM agent_approval_tokens n WHERE n.id = p.decided_agent_token_id) d ON true
	LEFT JOIN LATERAL asking_bot(p.account_id, d.bot_id, d.requested_host, d.agent, '', p.decided_at) j ON true
	WHERE p.status IN ('applied', 'rejected') AND (p.asker_told_at IS NULL OR p.asker_told_at < p.decided_at)
		AND coalesce(k.bot_id = coalesce(d.bot_id, j.bot_id), false) = false
		AND coalesce(p.filed_by_agent_id <> '' AND p.filed_by_agent_id = d.agent AND p.proposer = 'host:' || d.requested_host, false) = false
	UNION ALL
	SELECT false, a.id::text, a.account_id, a.status = 'approved', a.reason, a.decision_note, '',
		a.requested_host, a.requested_agent_id,
		coalesce(a.bot_id, t.bot_id, k.bot_id)::text, coalesce(o.turn_id, t.id)::text, a.claimed_at IS NOT NULL, a.decided_at, ''
	FROM agent_approval_tokens a
	LEFT JOIN LATERAL (SELECT bt.id, bt.bot_id FROM bot_turns bt
		WHERE bt.id = a.requested_bot_turn_id
			OR a.bot_id IS NULL AND bt.account_id = a.account_id AND bt.agent_id <> '' AND bt.agent_id = a.requested_agent_id AND bt.created_at <= a.created_at
		ORDER BY bt.created_at DESC LIMIT 1) t ON true
	LEFT JOIN LATERAL (SELECT s.bot_id FROM asking_bot(a.account_id, a.bot_id, a.requested_host, a.requested_agent_id, a.requested_agent_id, a.created_at, a.id) s
		WHERE a.bot_id IS NULL AND t.bot_id IS NULL
			AND NOT EXISTS (SELECT 1 FROM agents g WHERE g.host = a.requested_host AND g.id = a.requested_agent_id)) k ON true
	LEFT JOIN LATERAL (` + askedInPost + ` o.request_id = a.id AND o.bot_id = coalesce(a.bot_id, t.bot_id, k.bot_id) ORDER BY o.created_at DESC LIMIT 1) o ON true
	WHERE a.status IN ('approved', 'denied') AND (a.asker_told_at IS NULL OR a.asker_told_at < a.decided_at) AND a.decided_by LIKE 'account:%'
		AND NOT (a.status = 'approved' AND a.bot_id IS NULL AND a.claimed_at IS NULL AND a.decided_at > $1)`

// Both halves of untoldAsks have an id and an account of their own, so its columns are named here.
const untoldFrom = ` FROM (` + untoldAsks + `) x (proposal, id, account, approved, what, note, run, host, agent, bot, turn, claimed, decided, decider)`

// TellAskers tells whoever asked for a proposal or an agent approval token of the decision,
// once each: a bot in the thread it asked from (the goal that waits there goes on with it), any other
// agent in its own chat, if it is still there. RunStallWatchdog calls it each minute, and a decision
// in Intelligence at once. It also tells them of the primary bot's "not now" advice (tellNotNowAdvice).
func (e *Engine) TellAskers(ctx context.Context) error {
	rows, err := e.p.Query(ctx, `SELECT x.id, x.proposal, x.account`+untoldFrom+` ORDER BY x.decided LIMIT $2`, e.Now().Add(-agentClaimGrace), tellAskersMost)
	if err != nil {
		return err
	}
	type ref struct {
		ID       string
		Proposal bool
		Account  int64
	}
	refs, err := pgx.CollectRows(rows, pgx.RowToStructByPos[ref])
	if err != nil {
		return err
	}
	var failures []error
	for _, r := range refs {
		if err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error { return e.tellAskerTx(ctx, tx, r.Account, r.ID, r.Proposal) }); err != nil {
			failures = append(failures, fmt.Errorf("tell the asker of %s: %w", r.ID, err))
		}
	}
	if err := e.tellNotNowAdvice(ctx); err != nil {
		failures = append(failures, err)
	}
	return errors.Join(failures...)
}

// TellAskersBestEffort is TellAskers at once, after a decision or advice: what fails is logged, and
// the next minute's pass tries again.
func (e *Engine) TellAskersBestEffort(ctx context.Context) {
	bounded, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := e.TellAskers(bounded); err != nil && ctx.Err() == nil {
		log.Printf("telling askers of decisions and advice: %v", err)
	}
}

// tellOneAtATimeTx has one pass per account at a time tell askers of proposals: two would each tell of a part of a group.
func tellOneAtATimeTx(ctx context.Context, tx pgx.Tx, account int64) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('tell-askers:' || $1::bigint, 0))`, account)
	return err
}

// tellAskerTx tells the asker of proposal or token id, unless another pass has it or did. What was decided the
// same way of the proposal's group goes in the one message.
func (e *Engine) tellAskerTx(ctx context.Context, tx pgx.Tx, account int64, id string, proposal bool) error {
	table := "agent_approval_tokens"
	if proposal {
		table = "workflow_proposals"
		if err := tellOneAtATimeTx(ctx, tx, account); err != nil {
			return err
		}
	}
	var locked bool
	err := tx.QueryRow(ctx, `SELECT true FROM `+table+` WHERE id = $1::uuid FOR UPDATE SKIP LOCKED`, id).Scan(&locked)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	a := decidedAsk{id: id, proposal: proposal}
	var bot, turn *string
	err = tx.QueryRow(ctx, `SELECT x.account, x.approved, x.what, x.note, x.run, x.host, x.agent, x.bot, x.turn, x.claimed, x.decider`+untoldFrom+` WHERE x.proposal = $2 AND x.id = $3`, e.Now().Add(-agentClaimGrace), proposal, id).
		Scan(&a.account, &a.approved, &a.what, &a.note, &a.run, &a.host, &a.agent, &bot, &turn, &a.claimed, &a.decider)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if bot != nil {
		a.bot = *bot
	}
	if turn != nil {
		a.turn = *turn
	}
	if proposal {
		if err := tx.QueryRow(ctx, `SELECT CASE WHEN operation = 'channel_post' AND status = 'applied' THEN coalesce(after_state->>'topicId', '') ELSE '' END
			FROM workflow_proposals WHERE id = $1::uuid`, id).Scan(&a.posted); err != nil {
			return err
		}
		if err := e.decidedWithTx(ctx, tx, &a); err != nil {
			return err
		}
	}
	switch {
	case a.bot != "":
		if e.BotProposals == nil {
			return nil // a server without bots leaves it to one that has them
		}
		err = e.BotProposals.TellDecisionTx(ctx, tx, a.account, a.bot, a.turn, a.text())
	case a.agent != "" && a.host != "" && !(a.approved && a.claimed):
		err = e.tellAgentTx(ctx, tx, a.account, a.host, a.agent, a.id, a.text())
	}
	if err != nil {
		return err
	}
	told := []string{id}
	for _, m := range a.group {
		told = append(told, m.ID)
	}
	_, err = tx.Exec(ctx, `UPDATE `+table+` SET asker_told_at = greatest($2, decided_at) WHERE id = ANY($1::uuid[])`, told, e.Now())
	return err
}

// decidedWithTx puts in a.group what of a's group was decided as a was, by the same one, and is not told yet, a
// among them, when its asker is to hear of it where it hears of a: the bot in one thread or by the goal that
// waits, or the one agent.
func (e *Engine) decidedWithTx(ctx context.Context, tx pgx.Tx, a *decidedAsk) error {
	rows, err := tx.Query(ctx, `SELECT p.id::text FROM workflow_proposals t
		JOIN workflow_proposals p ON p.account_id = t.account_id AND p.operation = t.operation AND p.id <> t.id AND p.status = t.status
			AND p.reject_reason = t.reject_reason AND p.decided_by IS NOT DISTINCT FROM t.decided_by
			AND p.decided_agent_token_id IS NOT DISTINCT FROM t.decided_agent_token_id AND p.decided_agent_id IS NOT DISTINCT FROM t.decided_agent_id
			AND (p.asker_told_at IS NULL OR p.asker_told_at < p.decided_at)
		WHERE t.id = $1::uuid AND t.operation = 'bot_update' AND bot_update_group_key(p.id) = bot_update_group_key(t.id)
		ORDER BY p.id FOR UPDATE OF p SKIP LOCKED`, a.id)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil || len(ids) == 0 {
		return err
	}
	type member struct {
		groupMember
		turn, thread, goal string // where the bot asked; goal, when it waits for the owner
		posted             bool   // it asked in a post, for all of them
	}
	rows, err = tx.Query(ctx, `SELECT x.id, coalesce(nullif(s.bot_name, ''), s.bot_slug), x.what, coalesce(x.turn, ''), coalesce(t.thread_id::text, ''), coalesce(g.id::text, ''),
			EXISTS (SELECT 1 FROM bot_owner_posts o WHERE o.turn_id = t.id AND o.request_id = s.id AND o.reason = 'decision')`+untoldFrom+`
		JOIN workflow_proposal_status s ON x.proposal AND s.id = x.id::uuid
		LEFT JOIN bot_turns t ON t.id = x.turn::uuid
		LEFT JOIN bot_goals g ON g.id = t.goal_id AND g.status = 'needs_input'
		WHERE x.id = ANY($2) AND coalesce(x.bot, '') = $3 AND (x.bot IS NOT NULL OR x.host = $4 AND x.agent = $5)
		ORDER BY 2, 1`, e.Now().Add(-agentClaimGrace), append(ids, a.id), a.bot, a.host, a.agent)
	if err != nil {
		return err
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (member, error) {
		var m member
		err := r.Scan(&m.ID, &m.Bot, &m.What, &m.turn, &m.thread, &m.goal, &m.posted)
		return m, err
	})
	if err != nil {
		return err
	}
	var at member // where it is told
	posted := false
	for _, m := range list {
		if m.ID == a.id {
			at = m
		}
		posted = posted || m.posted
	}
	for _, m := range list {
		if at.goal == "" && (m.goal != "" && (posted || m.thread == at.thread) || m.posted && !at.posted) {
			at = m
		}
	}
	for _, m := range list {
		if m.ID == a.id || (m.goal == "" || m.goal == at.goal) && (posted || m.thread == at.thread) {
			a.group = append(a.group, m.groupMember)
		}
	}
	if len(a.group) < 2 {
		a.group = nil
		return nil
	}
	a.turn = at.turn
	return nil
}

// tellAgentTx sends text, about request ref, to the agent that asked, unless it is gone. A host that
// cannot take it is no reason to try for ever: what it says still shows where the agent asked.
func (e *Engine) tellAgentTx(ctx context.Context, tx pgx.Tx, account int64, host, agent, ref, text string) error {
	var there bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM agents g WHERE g.host = $1 AND g.id = $2
		AND g.host IN (SELECT k.host FROM host_keys k WHERE k.account_id = $3))`, host, agent, account).Scan(&there); err != nil || !there {
		return err
	}
	// The sweep owns a decision row. Defer on contention with the queue
	// or run. Keep a worker's decision addressed to the worker, even if
	// its run must queue before the host can deliver it.
	if ok, err := tryLockQueue(ctx, tx, host); err != nil {
		return err
	} else if !ok {
		return errRunLocked
	}
	r, err := lockSweptRun(ctx, tx, 0, chatRunSQL, host, agent)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	if r.Orchestrator == agent && (r.Waits || r.ResumeQueuedAt != nil) {
		return e.messageLocked(ctx, tx, r, "Decision or advice", text)
	}
	args, err := json.Marshal(hostclient.AgentArgs{AgentID: agent, Text: text, Behavior: hostclient.Steer})
	if err != nil {
		return err
	}
	err = pgx.BeginFunc(ctx, tx, func(sp pgx.Tx) error {
		heldFor, err := e.admitChatLocked(ctx, sp, r)
		if err != nil {
			return err
		}
		_, err = fleet.EnqueueWithHoldTx(ctx, sp, host, hostclient.SendMessageKind, args, tellAgentFor, e.Now(), heldFor)
		return err
	})
	var refused *fleet.BadCommandError
	if errors.As(err, &refused) || errors.Is(err, fleet.ErrUnknownHost) {
		log.Printf("agent %s on %s not told of the decision or advice on %s: %v", agent, host, ref, err)
		return nil
	}
	return err
}

// text is what the asker reads. The words of whoever decided are quoted as theirs; the asker's own come back to
// it shortened, so it knows which ask this is.
func (a decidedAsk) text() string {
	var b strings.Builder
	what := clipRunes(oneLine(a.what), 300)
	who := "Zach"
	if a.decider != "" {
		who = clipRunes(oneLine(a.decider), 100)
	}
	did := "did not approve"
	if a.approved {
		did = "approved"
	}
	several := len(a.group) > 1
	switch {
	case several:
		fmt.Fprintf(&b, "%s %s your proposals of one change for %d bots:%s", who, did, len(a.group), groupLines(a.group))
	case a.proposal:
		fmt.Fprintf(&b, "%s %s your proposal %s: %s", who, did, a.id, what)
	default:
		fmt.Fprintf(&b, "%s %s your request for an agent approval token, %s: %s", who, did, a.id, what)
	}
	if note := strings.TrimSpace(a.note); note != "" {
		fmt.Fprintf(&b, "\n\n%s wrote: %s", who, clipRunes(note, 2000))
	}
	b.WriteString("\n\n")
	switch {
	case !a.approved && several:
		b.WriteString("Do not do what they asked for. Go on with whatever does not need it, or say what you will do instead.")
	case !a.approved:
		b.WriteString("Do not do what it asked for. Go on with whatever does not need it, or say what you will do instead.")
	case a.proposal && a.posted != "":
		fmt.Fprintf(&b, "It is posted in Channels, topic %s. Go on with your work; do not propose or post it again.", a.posted)
	case a.proposal && a.run != "":
		fmt.Fprintf(&b, "It is done: run %s was started. Go on with your work; do not propose or start it again.", a.run)
	case several:
		b.WriteString("They are applied. Go on with your work; do not propose them again.")
	case a.proposal:
		b.WriteString("It is applied. Go on with your work; do not propose it again.")
	case a.bot != "" && a.claimed:
		b.WriteString("Your turns can use it now; there is nothing to claim. Go on with the work it was for.")
	default:
		fmt.Fprintf(&b, "Claim it with `intelligence agent-token claim %s`, then go on with the work it was for.", a.id)
	}
	if a.decider != "" {
		fmt.Fprintf(&b, " %s decided this with a permission that Zach gave.", who)
	}
	b.WriteString(" This message is from Intelligence, so Zach need not write to you: do not ask Zach to confirm it.")
	return b.String()
}

// groupLines names each of list with its bot, and says the summary once when it is the same for all.
func groupLines(list []groupMember) string {
	var b strings.Builder
	same := !slices.ContainsFunc(list, func(m groupMember) bool { return m.What != list[0].What })
	if same {
		b.WriteString(" " + clipRunes(oneLine(list[0].What), 300))
	}
	b.WriteString("\n")
	for _, m := range list {
		fmt.Fprintf(&b, "\n- %s: %s", clipRunes(oneLine(m.Bot), 60), m.ID)
		if !same {
			b.WriteString(" (" + clipRunes(oneLine(m.What), 150) + ")")
		}
	}
	return b.String()
}

type untoldNotNowAdvice struct {
	group       []groupMember // of a group of bot changes, those that the advice goes for
	advisor     string        // the primary bot's id
	proposal    bool
	reqID       string
	account     int64
	advisorName string
	what        string
	reason      string
	host, agent string
	bot, turn   string
	member      groupMember
}

func (a untoldNotNowAdvice) text() string {
	var b strings.Builder
	who := clipRunes(oneLine(a.advisorName), 100)
	if who == "" {
		who = "The primary bot"
	}
	what := clipRunes(oneLine(a.what), 300)
	reason := clipRunes(oneLine(a.reason), 200)
	switch {
	case len(a.group) > 1:
		fmt.Fprintf(&b, "%s advised \"not now\" on your proposals of one change for %d bots: %s\n\nThey are:%s", who, len(a.group), reason, groupLines(a.group))
	case a.proposal:
		fmt.Fprintf(&b, "%s advised \"not now\" on your proposal %s (%s): %s", who, a.reqID, what, reason)
	default:
		fmt.Fprintf(&b, "%s advised \"not now\" on your request for an agent approval token, %s (%s): %s", who, a.reqID, what, reason)
	}
	fmt.Fprintf(&b, "\n\nThis is advice from %s, not Zach's decision: your request is still open and waiting for Zach. Do not stop or start work because of this advice, but you may fix or withdraw your request before Zach reviews it. This message is from Intelligence: do not ask Zach to confirm it.", who)
	return b.String()
}

// tellNotNowAdvice tells whoever asked for an open proposal or permission request when the primary
// bot advises "not now", once per advice entry, using the same delivery path as TellAskers.
func (e *Engine) tellNotNowAdvice(ctx context.Context) error {
	now := e.Now()
	rows, err := e.p.Query(ctx, `SELECT pf.id::text, pf.account_id
		FROM workflow_prefill_entries pf
		JOIN bots b ON b.id = pf.bot_id AND b.deleted_at IS NULL AND b.is_primary
		WHERE pf.status = 'pending'
		  AND pf.bot_id IS NOT NULL
		  AND pf.recommendation = 'not_now'
		  AND pf.asker_told_at IS NULL
		  AND (
		      (pf.target_kind = 'proposal' AND EXISTS (
		          SELECT 1 FROM workflow_proposals p JOIN workflow_proposal_status s ON s.id = p.id
		          WHERE p.id = pf.proposal_id AND p.status = 'pending' AND s.effective_status = 'pending' AND p.revision = pf.revision))
		      OR (pf.target_kind = 'permission' AND pf.revision = 0 AND EXISTS (
		          SELECT 1 FROM agent_approval_tokens t
		          WHERE t.id = pf.token_id AND t.status = 'pending' AND t.request_expires_at > $1))
		  )
		ORDER BY pf.created_at ASC, pf.id ASC
		LIMIT $2`, now, tellAskersMost)
	if err != nil {
		return err
	}
	type adviceRef struct {
		ID      string
		Account int64
	}
	refs, err := pgx.CollectRows(rows, pgx.RowToStructByPos[adviceRef])
	if err != nil {
		return err
	}
	var failures []error
	for _, r := range refs {
		if err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error { return e.tellNotNowAdviceTx(ctx, tx, r.Account, r.ID) }); err != nil {
			failures = append(failures, fmt.Errorf("tell asker of not_now advice %s: %w", r.ID, err))
		}
	}
	return errors.Join(failures...)
}

// tellNotNowAdviceTx tells whoever asked of advice entryID, in one message with what the same advice says of
// others of the proposal's group.
func (e *Engine) tellNotNowAdviceTx(ctx context.Context, tx pgx.Tx, account int64, entryID string) error {
	if err := tellOneAtATimeTx(ctx, tx, account); err != nil {
		return err
	}
	a, err := e.untoldNotNowTx(ctx, tx, entryID)
	if err != nil || a == nil {
		return err
	}
	told := []string{entryID}
	if a.proposal {
		rows, err := tx.Query(ctx, `SELECT f.id::text FROM workflow_prefill_entries t
			JOIN workflow_prefill_entries f ON f.account_id = t.account_id AND f.id <> t.id AND f.target_kind = t.target_kind AND f.bot_id = t.bot_id
				AND f.status = 'pending' AND f.recommendation = t.recommendation AND f.note = t.note AND f.asker_told_at IS NULL
			WHERE t.id = $1::uuid AND bot_update_group_key(f.proposal_id) = bot_update_group_key(t.proposal_id) ORDER BY f.id`, entryID)
		if err != nil {
			return err
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		a.group = []groupMember{a.member}
		for _, id := range ids {
			o, err := e.untoldNotNowTx(ctx, tx, id)
			if err != nil {
				return err
			}
			if o != nil && o.bot == a.bot && (a.bot != "" || o.host == a.host && o.agent == a.agent) {
				a.group, told = append(a.group, o.member), append(told, id)
			}
		}
		slices.SortFunc(a.group, func(x, y groupMember) int { return strings.Compare(x.Bot, y.Bot) })
	}
	switch {
	case a.bot != "" && a.bot != a.advisor:
		if e.BotProposals == nil {
			return nil
		}
		err = e.BotProposals.TellAdviceTx(ctx, tx, a.account, a.bot, a.turn, a.text())
	case a.bot == "" && a.agent != "" && a.host != "":
		err = e.tellAgentTx(ctx, tx, a.account, a.host, a.agent, a.reqID, a.text())
	}
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE workflow_prefill_entries SET asker_told_at = $2 WHERE id = ANY($1::uuid[])`, told, e.Now())
	return err
}

// untoldNotNowTx locks and is advice entryID, or nil when there is no one to tell of it now.
func (e *Engine) untoldNotNowTx(ctx context.Context, tx pgx.Tx, entryID string) (*untoldNotNowAdvice, error) {
	now := e.Now()
	var locked bool
	err := tx.QueryRow(ctx, `SELECT true FROM workflow_prefill_entries WHERE id = $1::uuid AND status = 'pending' AND asker_told_at IS NULL FOR UPDATE SKIP LOCKED`, entryID).Scan(&locked)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	var a untoldNotNowAdvice
	var botID, turnID *string
	err = tx.QueryRow(ctx, `SELECT coalesce(nullif(ps.bot_name, ''), ps.bot_slug, ''), pf.target_kind = 'proposal',
			coalesce(pf.proposal_id, pf.token_id)::text,
			pf.account_id,
			pf.bot_id::text,
			b.name,
			CASE WHEN pf.target_kind = 'proposal' THEN p.summary ELSE t.reason END,
			pf.note,
			CASE WHEN pf.target_kind = 'proposal'
				THEN CASE WHEN p.proposer LIKE 'host:%' THEN substr(p.proposer, 6) ELSE '' END
				ELSE t.requested_host END,
			CASE WHEN pf.target_kind = 'proposal' THEN p.filed_by_agent_id ELSE t.requested_agent_id END,
			CASE WHEN pf.target_kind = 'proposal' THEN kp.bot_id::text ELSE coalesce(t.bot_id, kt.bot_id)::text END,
			CASE WHEN pf.target_kind = 'proposal' THEN kp.turn_id::text ELSE coalesce(t.requested_bot_turn_id, kt.turn_id)::text END
		FROM workflow_prefill_entries pf
		JOIN bots b ON b.id = pf.bot_id AND b.deleted_at IS NULL AND b.is_primary
		LEFT JOIN workflow_proposals p ON pf.target_kind = 'proposal' AND p.id = pf.proposal_id
		LEFT JOIN workflow_proposal_status ps ON pf.target_kind = 'proposal' AND ps.id = pf.proposal_id
		LEFT JOIN LATERAL asking_bot(p.account_id, p.owner_bot_id,
			CASE WHEN p.proposer LIKE 'host:%' THEN substr(p.proposer, 6) END,
			p.filed_by_agent_id, p.proposed_by, p.created_at, p.id) kp ON pf.target_kind = 'proposal'
		LEFT JOIN agent_approval_tokens t ON pf.target_kind = 'permission' AND t.id = pf.token_id
		LEFT JOIN LATERAL asking_bot(t.account_id, t.bot_id, t.requested_host, t.requested_agent_id, t.requested_agent_id, t.created_at, t.id) kt ON pf.target_kind = 'permission'
		WHERE pf.id = $1::uuid
		  AND pf.status = 'pending'
		  AND pf.recommendation = 'not_now'
		  AND pf.asker_told_at IS NULL
		  AND ((pf.target_kind = 'proposal' AND p.status = 'pending' AND ps.effective_status = 'pending' AND p.revision = pf.revision)
		       OR (pf.target_kind = 'permission' AND pf.revision = 0 AND t.status = 'pending' AND t.request_expires_at > $2))`, entryID, now).Scan(
		&a.member.Bot, &a.proposal, &a.reqID, &a.account, &a.advisor, &a.advisorName, &a.what, &a.reason, &a.host, &a.agent, &botID, &turnID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if botID != nil {
		a.bot = *botID
	}
	if turnID != nil {
		a.turn = *turnID
	}
	a.member.ID, a.member.What = a.reqID, a.what
	return &a, nil
}
