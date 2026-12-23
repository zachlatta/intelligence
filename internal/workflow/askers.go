package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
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
	proposal        bool
	id              string
	account         int64
	approved        bool
	what, note, run string
	host, agent     string // the asker, as it named itself
	bot, turn       string // the bot that asked, and the turn it asked from
	claimed         bool
	decider         string // the bot or agent that decided it for the owner; "" for the owner
}

// untoldAsks selects them. A bot or agent that decided its own ask with its token, or withdrew it,
// knows.
const untoldAsks = `SELECT true, p.id::text, p.account_id, p.status = 'applied', p.summary, p.reject_reason, coalesce(p.started_run_id::text, ''),
		CASE WHEN p.proposer LIKE 'host:%' THEN substr(p.proposer, 6) ELSE '' END, p.filed_by_agent_id,
		k.bot_id::text, k.turn_id::text, false, p.decided_at,
		CASE WHEN p.decided_agent_token_id IS NULL THEN '' ELSE coalesce(
			(SELECT nullif(btrim(o.name), '') FROM bots o WHERE o.id = coalesce(d.bot_id, j.bot_id)),
			(SELECT nullif(btrim(g.title), '') FROM agents g WHERE g.host = d.requested_host AND g.id = d.agent), 'Another agent') END
	FROM workflow_proposals p
	LEFT JOIN LATERAL asking_bot(p.account_id, p.owner_bot_id, CASE WHEN p.proposer LIKE 'host:%' THEN substr(p.proposer, 6) END,
		p.filed_by_agent_id, p.proposed_by, p.created_at) k ON true
	LEFT JOIN LATERAL (SELECT n.bot_id, n.requested_host, coalesce(nullif(p.decided_agent_id, ''), n.requested_agent_id) AS agent
		FROM agent_approval_tokens n WHERE n.id = p.decided_agent_token_id) d ON true
	LEFT JOIN LATERAL asking_bot(p.account_id, d.bot_id, d.requested_host, d.agent, '', p.decided_at) j ON true
	WHERE p.status IN ('applied', 'rejected') AND (p.asker_told_at IS NULL OR p.asker_told_at < p.decided_at)
		AND coalesce(k.bot_id = coalesce(d.bot_id, j.bot_id), false) = false
		AND coalesce(p.filed_by_agent_id <> '' AND p.filed_by_agent_id = d.agent AND p.proposer = 'host:' || d.requested_host, false) = false
	UNION ALL
	SELECT false, a.id::text, a.account_id, a.status = 'approved', a.reason, a.decision_note, '',
		a.requested_host, a.requested_agent_id,
		coalesce(a.bot_id, t.bot_id)::text, t.id::text, a.claimed_at IS NOT NULL, a.decided_at, ''
	FROM agent_approval_tokens a
	LEFT JOIN LATERAL (SELECT bt.id, bt.bot_id FROM bot_turns bt
		WHERE bt.id = a.requested_bot_turn_id
			OR a.bot_id IS NULL AND bt.account_id = a.account_id AND bt.agent_id <> '' AND bt.agent_id = a.requested_agent_id AND bt.created_at <= a.created_at
		ORDER BY bt.created_at DESC LIMIT 1) t ON true
	WHERE a.status IN ('approved', 'denied') AND (a.asker_told_at IS NULL OR a.asker_told_at < a.decided_at) AND a.decided_by LIKE 'account:%'
		AND NOT (a.status = 'approved' AND a.bot_id IS NULL AND a.claimed_at IS NULL AND a.decided_at > $1)`

// Both halves of untoldAsks have an id and an account of their own, so its columns are named here.
const untoldFrom = ` FROM (` + untoldAsks + `) x (proposal, id, account, approved, what, note, run, host, agent, bot, turn, claimed, decided, decider)`

// TellAskers tells whoever asked for a proposal or an agent approval token of the decision,
// once each: a bot in the thread it asked from (the goal that waits there goes on with it), any other
// agent in its own chat, if it is still there. RunStallWatchdog calls it each minute, and a decision
// in Intelligence at once.
func (e *Engine) TellAskers(ctx context.Context) error {
	rows, err := e.p.Query(ctx, `SELECT x.id, x.proposal`+untoldFrom+` ORDER BY x.decided LIMIT $2`, e.Now().Add(-agentClaimGrace), tellAskersMost)
	if err != nil {
		return err
	}
	type ref struct {
		ID       string
		Proposal bool
	}
	refs, err := pgx.CollectRows(rows, pgx.RowToStructByPos[ref])
	if err != nil {
		return err
	}
	var failures []error
	for _, r := range refs {
		if err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error { return e.tellAskerTx(ctx, tx, r.ID, r.Proposal) }); err != nil {
			failures = append(failures, fmt.Errorf("tell the asker of %s: %w", r.ID, err))
		}
	}
	return errors.Join(failures...)
}

func (e *Engine) tellAskersBestEffort(ctx context.Context) {
	bounded, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := e.TellAskers(bounded); err != nil && ctx.Err() == nil {
		log.Printf("telling askers of decisions: %v", err)
	}
}

// tellAskerTx tells the asker of proposal or token id, unless another pass has it or did.
func (e *Engine) tellAskerTx(ctx context.Context, tx pgx.Tx, id string, proposal bool) error {
	table := "agent_approval_tokens"
	if proposal {
		table = "workflow_proposals"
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
	switch {
	case a.bot != "":
		if e.BotProposals == nil {
			return nil // a server without bots leaves it to one that has them
		}
		err = e.BotProposals.TellDecisionTx(ctx, tx, a.account, a.bot, a.turn, a.text())
	case a.agent != "" && a.host != "" && !(a.approved && a.claimed):
		err = e.tellAgentTx(ctx, tx, a)
	}
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE `+table+` SET asker_told_at = greatest($2, decided_at) WHERE id = $1::uuid`, id, e.Now())
	return err
}

// tellAgentTx sends the decision to the agent that asked, unless it is gone. A host that cannot take
// it is no reason to try for ever: the decision still shows where the agent asked.
func (e *Engine) tellAgentTx(ctx context.Context, tx pgx.Tx, a decidedAsk) error {
	var there bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM agents g WHERE g.host = $1 AND g.id = $2
		AND g.host IN (SELECT k.host FROM host_keys k WHERE k.account_id = $3))`, a.host, a.agent, a.account).Scan(&there); err != nil || !there {
		return err
	}
	args, err := json.Marshal(hostclient.AgentArgs{AgentID: a.agent, Text: a.text(), Behavior: hostclient.Steer})
	if err != nil {
		return err
	}
	err = pgx.BeginFunc(ctx, tx, func(sp pgx.Tx) error {
		_, err := fleet.EnqueueTx(ctx, sp, a.host, hostclient.SendMessageKind, args, tellAgentFor, e.Now())
		return err
	})
	var refused *fleet.BadCommandError
	if errors.As(err, &refused) || errors.Is(err, fleet.ErrUnknownHost) {
		log.Printf("agent %s on %s not told of the decision on %s: %v", a.agent, a.host, a.id, err)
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
	if a.proposal {
		fmt.Fprintf(&b, "%s %s your proposal %s: %s", who, did, a.id, what)
	} else {
		fmt.Fprintf(&b, "%s %s your request for an agent approval token, %s: %s", who, did, a.id, what)
	}
	if note := strings.TrimSpace(a.note); note != "" {
		fmt.Fprintf(&b, "\n\n%s wrote: %s", who, clipRunes(note, 2000))
	}
	b.WriteString("\n\n")
	switch {
	case !a.approved:
		b.WriteString("Do not do what it asked for. Go on with whatever does not need it, or say what you will do instead.")
	case a.proposal && a.run != "":
		fmt.Fprintf(&b, "It is done: run %s was started. Go on with your work; do not propose or start it again.", a.run)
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
