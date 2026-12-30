package workflow

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// proposalApproval is the same authorization decision at filing and at execution.
// The caller supplies the identity known at that point. A real approval always
// uses approverTx, including the acting turn and its caller.
type proposalApproval struct {
	operation, workflow, repo string
	before, proposed          []byte // its states, which say what else it is about
	secrets                   bool
	by                        proposalBy
}

func checkProposalGrant(cur AgentToken, now time.Time) error {
	if !agentTokenLive(cur, now) {
		return ErrAgentTokenInvalid
	}
	if !cur.HasAction(AgentTokenProposalApprove) {
		return forbidden("this agent approval token does not allow %s (it allows %s)", AgentTokenProposalApprove, strings.Join(cur.Actions, ", "))
	}
	return nil
}

// Only the owner decides proposals for the built-in setup workflow and its variants.
// Check the stored identity even if the owner has renamed or edited the workflow.
func checkSetupProposalTx(ctx context.Context, tx pgx.Tx, account int64, workflowID string) error {
	setup, err := isRepositorySetup(ctx, tx, account, workflowID)
	if err != nil {
		return err
	}
	if setup {
		return forbidden("only the owner can approve a repository setup proposal")
	}
	return nil
}

func (p proposalApproval) checkTx(ctx context.Context, tx pgx.Tx, cur AgentToken, who approver, now time.Time) error {
	if err := checkProposalGrant(cur, now); err != nil {
		return err
	}
	if !agentTokenProposalInScope(cur, p.operation, p.workflow, p.repo, p.before, p.proposed) {
		return forbidden("this proposal is outside the agent approval token's scope (%s)", AgentTokenScopeLabel(cur.Scope, cur.ScopeValue))
	}
	if err := who.checkNotOwnTx(ctx, tx, p.by); err != nil {
		return err
	}
	if p.secrets {
		// Only the owner can supply launch secrets.
		return forbidden("this proposal declares secret slots: the owner approves it in Intelligence, where they can fill them")
	}
	if p.operation == ChannelPost {
		// It is posted in the owner's name, and bots act on it as their word: no agent gives that.
		return errChannelPostOwnerOnly
	}
	if isPrivilegedProposal(p.operation) && !cur.HasAction(AgentTokenProposalApprovePrivileged) {
		return forbidden("approving a %s proposal (creating or changing a workflow, bot, schedule, secret, or token) requires the separate %s permission", p.operation, AgentTokenProposalApprovePrivileged)
	}
	if p.operation == OpScheduleUpdate || IsScheduleAction(p.operation) {
		return errScheduleUpdateOwnerOnly
	}
	if IsTargetOperation(p.operation) && cur.BotID != "" {
		// A bot's session never edits or deletes bots directly (bot_edit, bot_delete and
		// bot_unarchive are refused for it), so it never approves a bot lifecycle change either.
		return forbidden("a bot's agent session cannot approve a %s proposal: the owner, or an agent token granted %s, approves changes to bots, their routines, model groups and plans", p.operation, AgentTokenProposalApprovePrivileged)
	}

	if err := who.checkKnown(p.by); err != nil {
		return err
	}
	if p.operation == OpWorkflowUpdate { // each of its workflows, as for its update alone
		g, err := readGroupState(p.before)
		if err != nil {
			return err
		}
		for _, it := range g.Items {
			if err := checkSetupProposalTx(ctx, tx, cur.Account, it.ID); err != nil {
				return err
			}
		}
	}
	return checkSetupProposalTx(ctx, tx, cur.Account, p.workflow)
}

// Only the words on the card are evidence here. Instructions often mention
// these subjects as limits, even for an ordinary run.
var cardSeparators = regexp.MustCompile(`[^a-zA-Z0-9$€£¥]+`)

// citedMessage finds text that says which numbered message an order came from:
// "(message 12)" with at most a place or an item, or "asked by Fern in message 12"
// where the phrase ends. Everything else, like "message 12" alone or after a comma,
// may be an order to write to a person and stays with the owner.
var citedMessage = func() *regexp.Regexp {
	const (
		name   = `[\w-]+`
		num    = `[1-9][0-9]{0,5}`
		cited  = `messages?\s+` + num + `(?:(?:,\s+and\s+|,\s+|\s+and\s+)` + num + `)*`
		topic  = `(?:channels\s+)?topic\s+[0-9a-f]{8}`
		place  = `(?:` + topic + `|channels(?:\s+[0-9a-f]{8})?|main\s+chat)`
		in     = `\s+in\s+(?:` + place + `\s+)?`
		agreed = `(?:asked|requested|approved|agreed|decided|confirmed|ordered|said)(?:\s+(?:for|this|it|yes|separately))?(?:\s+by\s+` + name + `)?` + in
		order  = `(?:go|order|request|decision)\s+from\s+` + name + `(?:` + in + `|,\s+` + topic + `\s+)`
	)
	return regexp.MustCompile(`(?i)\((?:(?:` + name + `,\s+)?` + place + `,?\s+)?` + cited + `(?:,\s+item\s+[0-9]+)?\)|` +
		`\b(?:` + agreed + `|` + order + `)` + cited + `(?:[.;:)](?:\s|$)|,\s+[a-z]|\s*$)`)
}()

var citedWord = regexp.MustCompile(`(?i)\bmessages?(\s+[0-9])`)

func cardNeedsOwner(text string) bool {
	// Only the word "message" is swapped, so every other word still counts.
	text = citedMessage.ReplaceAllStringFunc(text, func(c string) string {
		return citedWord.ReplaceAllString(c, "citation$1")
	})
	return proposalNeedsOwner.MatchString(cardSeparators.ReplaceAllString(text, " "))
}

var proposalNeedsOwner = regexp.MustCompile(`(?i)(?:[$€£¥]|\b(?:` +
	`wir(?:e[sd]?|ing)|transfers?|funds?|bank(?:ing)?|cash|money|spend(?:s|ing)?|spent|pay(?:s|ing|ments?)?|paid|purchas(?:e[sd]?|ing)|buy(?:s|ing)?|costs?|charg(?:e[sd]?|ing)|bill(?:ing|s)?|refunds?|invoices?|budgets?|rent(?:al|ing)?|dollars?|usd|eur|subscriptions?|fees?|price|prices|donat(?:e[sd]?|ing|ions?)|` +
	`admins?|administrators?|sudo|ssh|passkeys?|access|permissions?|credentials?|secrets?|passwords?|tokens?|logins?|sign ?in|api ?keys?|grant(?:s|ed|ing)?|revok(?:e[sd]?|ing)|invit(?:e[sd]?|ing)|privileges?|` +
	`sms|repl(?:y|ies|ied|ying)|whatsapp|e ?mail(?:s|ing|ed)?|messag(?:e[sd]?|ing)|contact(?:s|ed|ing)?|dms?|slack|notif(?:y|ied|ying)|ping(?:s|ed|ing)?|reach out|send(?:s|ing)?|text (?:a|the|to|[[:alpha:]]+)|call (?:a|the|[[:alpha:]]+)|` +
	`trash(?:es|ed|ing)?|delet(?:e[sd]?|ing|ions?)|remov(?:e[sd]?|ing|al)|destruct(?:ion|ive)|destroy(?:s|ed|ing)?|wip(?:e[sd]?|ing)|purg(?:e[sd]?|ing)|drop(?:s|ped|ping)?|eras(?:e[sd]?|ing)|shred(?:s|ded|ding)?|overwrit(?:e[sn]?|ing)|truncate|` +
	`two (?:factor|step)|multi factor|2 (?:fa|factor|step)|otp|totp|security|secure|vulnerabilit(?:y|ies)|breach|authentication|authorization|auth|oauth|mfa|2fa|encryption|firewall|malware|exploit` +
	`)\b)`)

// retireProposalPostsTx retires the previous revision's question even when
// the new revision still needs review. A goal can ask again on its own row.
func retireProposalPostsTx(ctx context.Context, tx pgx.Tx, id string) error {
	_, err := tx.Exec(ctx, `WITH closed AS (
 UPDATE bot_owner_posts SET status='withdrawn',closed_at=now()
 WHERE request_kind='proposal' AND request_id=$1 AND status IN ('waiting','posted')
 RETURNING bot_id,account_id)
 SELECT pg_notify('fleet','botposts'), pg_notify('fleet','bot:'||bot_id), pg_notify('fleet','bots:'||account_id)
 FROM closed`, id)
	return err
}

// routeProposalTx runs once after filing or recording a new run revision,
// under the same account and proposal locks as the write. An explicit
// replacement carries the original deadline even across pre-upgrade filings.
func (e *Engine) routeProposalTx(ctx context.Context, tx pgx.Tx, account int64, id, need string) error {
	// A later edit or replacement must neither reset the clock nor erase
	// an explicit owner requirement or a previous handoff.
	var first time.Time
	var prior, summary, reason, workflowID, repo, proposer, claims, agent, filingBot string
	var revision int
	var before []byte
	var pass *string
	var secrets, rented, posted bool
	err := tx.QueryRow(ctx, `WITH RECURSIVE lineage AS (
   SELECT id,replaces_id,created_at FROM workflow_proposals WHERE account_id=$1 AND id=$2
   UNION
   SELECT p.id,p.replaces_id,p.created_at FROM workflow_proposals p JOIN lineage l ON p.id=l.replaces_id WHERE p.account_id=$1
 ), history AS (
   SELECT least(min(l.created_at),min(d.first_filed_at)) AS first,
     coalesce(max(nullif(d.owner_need,'')),'') AS need, max(d.pass_reason) AS passed
   FROM lineage l LEFT JOIN workflow_proposal_routes d ON d.proposal_id=l.id
 )
 SELECT h.first,h.need,h.passed,p.revision,p.summary,p.reason,p.workflow_id::text,p.repo,p.before_state,
   p.proposer,p.proposed_by,p.filed_by_agent_id,coalesce(p.filed_by_bot_id::text,''),jsonb_array_length(p.secret_slots)>0,
   EXISTS (SELECT 1 FROM hosts b WHERE b.name=coalesce(nullif(p.host,''),p.before_state->'definition'->>'host') AND b.ephemeral),
   EXISTS (SELECT 1 FROM bot_owner_posts o WHERE o.request_id=p.id AND o.request_kind='proposal' AND o.status IN ('posted','waiting'))
 FROM workflow_proposals p CROSS JOIN history h WHERE p.account_id=$1 AND p.id=$2`, account, id).Scan(
		&first, &prior, &pass, &revision, &summary, &reason, &workflowID, &repo, &before, &proposer, &claims, &agent, &filingBot, &secrets, &rented, &posted)
	if err != nil {
		return err
	}
	need = strings.ToLower(strings.TrimSpace(need))
	switch need {
	case "":
		need = prior
	case "money", "access", "message", "destructive", "security", "other":
	default:
		need = "other"
	}
	var chosen AgentToken
	var released *time.Time
	now := e.Now()
	if pass != nil {
		released = &now
	}
	if need == "" && !rented && !posted && pass == nil && now.Before(first.Add(2*time.Hour)) &&
		!cardNeedsOwner(summary) && !cardNeedsOwner(reason) {
		by, err := proposalByTx(ctx, tx, account, id, proposer, claims, agent, filingBot)
		if err != nil {
			return err
		}
		p := proposalApproval{operation: "run", workflow: workflowID, repo: repo, before: before, secrets: secrets, by: by}
		chosen, err = e.decidingSessionTx(ctx, tx, account, p)
		if err != nil {
			return err
		}
	}
	if chosen.BotID != "" {
		text, err := decisionTextTx(ctx, tx, chosen, id, revision, first.Add(2*time.Hour))
		if err != nil {
			return err
		}
		if text == "" {
			chosen = AgentToken{}
		}
	}
	_, err = tx.Exec(ctx, `INSERT INTO workflow_proposal_routes
 (account_id,proposal_id,revision,first_filed_at,owner_need,bot_id,session_id,released_at,pass_reason)
 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9) ON CONFLICT (proposal_id,revision) DO NOTHING`, account, id, revision, first, need, nullableUUID(chosen.BotID), nullableUUID(chosen.ID), released, pass)
	return err
}

func (e *Engine) decidingSessionTx(ctx context.Context, tx pgx.Tx, account int64, p proposalApproval) (AgentToken, error) {
	rows, err := tx.Query(ctx, `SELECT `+agentTokenColumns+` FROM (
 SELECT s.*, b.is_primary FROM agent_approval_token_status s
 JOIN bots b ON b.id=s.bot_id AND b.account_id=s.account_id
 WHERE s.account_id=$1 AND s.active AND b.deleted_at IS NULL AND b.status='active'
 ) sessions ORDER BY is_primary DESC,bot_id`, account)
	if err != nil {
		return AgentToken{}, err
	}
	candidates, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (AgentToken, error) { return scanAgentToken(row) })
	if err != nil {
		return AgentToken{}, err
	}
	for _, t := range candidates {
		// Only the bot identity is known before its turn. No turn or caller
		// credentials are inferred, and this path cannot execute an approval.
		a := approver{party: party{bots: []string{t.BotID}}, tokenID: t.ID}
		who, err := a.withNamesTx(ctx, tx, account)
		if err != nil {
			return AgentToken{}, err
		}
		err = p.checkTx(ctx, tx, t, who, e.Now())
		if err == nil {
			return t, nil
		}
		var denied *Refusal
		if !errors.As(err, &denied) && !errors.Is(err, ErrAgentTokenInvalid) {
			return AgentToken{}, err
		}
	}
	return AgentToken{}, nil
}

// A turn woken for a decision may act only on that live assignment. Lock
// the route after the proposal so release and decision cannot race. Ordinary
// turns have no matching wake and keep their usual session permissions.
func (e *Engine) checkDecisionTurnTx(ctx context.Context, tx pgx.Tx, cur AgentToken, id string, revision int) error {
	turn := botTurnOf(ctx)
	if turn == nil {
		return nil
	}
	var allowed bool
	err := tx.QueryRow(ctx, `SELECT coalesce(
    d.proposal_id=$3 AND d.revision=$4 AND d.session_id=$5 AND d.bot_id=$6
    AND t.bot_id=d.bot_id AND d.released_at IS NULL
    AND EXISTS (SELECT 1 FROM workflow_proposal_bot_waits w
        WHERE w.proposal_id=d.proposal_id AND w.revision=d.revision AND w.due_at>$7), false)
 FROM bot_turns t JOIN workflow_proposal_routes d
 ON d.account_id=t.account_id AND d.wake_message_id=t.trigger_message_id
 WHERE t.id=$1 AND t.account_id=$2 FOR UPDATE OF d`, turn, cur.Account, id, revision, cur.ID, cur.BotID, e.Now()).Scan(&allowed)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if !allowed {
		return conflict("this decision turn requires its assigned proposal and revision while still waiting")
	}
	return nil
}

// checkOwnerDecidesTx refuses to pre-approve run proposal p when its route has the owner decide it: its filer said
// so (ownerNeed), or a reviewer passed it on, for this or for one that it replaces.
func checkOwnerDecidesTx(ctx context.Context, tx pgx.Tx, p proposalRow) error {
	var owner bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM workflow_proposal_routes
 WHERE proposal_id=$1 AND revision=$2 AND (owner_need<>'' OR pass_reason IS NOT NULL))`, p.id, p.rev).Scan(&owner); err != nil {
		return err
	}
	if owner {
		return forbidden("this agent's grant does not pre-approve this proposal: it was put to the owner to decide")
	}
	return nil
}

// PassProposal hands a live assignment back to the owner without deciding it.
func (e *Engine) PassProposal(ctx context.Context, t AgentToken, id string, rev int, reason, agentID string) error {
	id = strings.ToLower(strings.TrimSpace(id))
	reason = strings.TrimSpace(reason)
	refuse := func(err error) error {
		return e.recordAgentTokenProposalRefusal(ctx, t, "proposal-pass", agentID, id, e.lookupProposalWorkflowRef(ctx, t.Account, id), err, "no such proposal in this account")
	}
	agentID, err := e.tokenCaller(ctx, agentID)
	if err != nil {
		return refuse(err)
	}
	if !uuidRe.MatchString(id) {
		return refuse(ErrNotFound)
	}
	if rev <= 0 || reason == "" || len(reason) > 500 || strings.ContainsRune(reason, 0) {
		return refuse(bad("pass requires the revision and a reason up to 500 bytes"))
	}
	if t.BotID == "" || botTurnOf(ctx) == nil {
		return refuse(forbidden("only the assigned bot may pass a proposal"))
	}
	err = pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		cur, err := e.lockAgentToken(ctx, tx, t.Account, t.ID)
		if err != nil {
			return err
		}
		now := e.Now()
		if !agentTokenLive(cur, now) || cur.BotID != t.BotID {
			return ErrAgentTokenInvalid
		}
		if err := lockWorkflowAccount(ctx, tx, t.Account); err != nil {
			return err
		}
		_, _, unknown, err := turnPartyTx(ctx, tx, cur)
		if err != nil {
			return err
		}
		if unknown != nil {
			return unknown
		}
		var session string
		var wid *string
		var replay, waiting bool
		err = tx.QueryRow(ctx, `SELECT p.workflow_id::text, coalesce(d.session_id::text,''),
  EXISTS(SELECT 1 FROM agent_approval_token_uses u
    WHERE u.account_id=p.account_id AND u.proposal_id=p.id AND u.token_id=d.session_id
      AND u.action='proposal-pass' AND u.allowed AND u.bot_turn_id=$4
      AND u.at=d.released_at AND d.pass_reason=$5 AND d.bot_id=$6),
  EXISTS(SELECT 1 FROM workflow_proposal_bot_waits w WHERE w.proposal_id=p.id AND w.revision=p.revision)
 FROM workflow_proposals p JOIN workflow_proposal_status s ON s.id=p.id
 LEFT JOIN workflow_proposal_routes d ON d.proposal_id=p.id AND d.revision=p.revision
 WHERE p.id=$1 AND p.account_id=$2 AND s.effective_status='pending' AND p.revision=$3
 FOR UPDATE OF p`, id, t.Account, rev, botTurnOf(ctx), reason, cur.BotID).Scan(&wid, &session, &replay, &waiting)
		if errors.Is(err, pgx.ErrNoRows) {
			return conflict("proposal changed or is no longer pending")
		}
		if err != nil {
			return err
		}
		// The release and its audit entry share the same timestamp. Only
		// the turn that recorded this exact handoff can retry it.
		if session == cur.ID && replay {
			return nil
		}
		if err := e.checkDecisionTurnTx(ctx, tx, cur, id, rev); err != nil {
			return err
		}
		if session != cur.ID {
			return forbidden("only the assigned bot may pass a proposal")
		}
		if !waiting {
			return conflict("this proposal is already with the owner")
		}
		if _, err = tx.Exec(ctx, `UPDATE workflow_proposal_routes SET released_at=$3,pass_reason=$4 WHERE proposal_id=$1 AND revision=$2`, id, rev, now, reason); err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, `UPDATE agent_approval_tokens SET use_count=use_count+1,last_used_at=$2 WHERE id=$1`, cur.ID, now); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO agent_approval_token_uses
			(token_id, account_id, workflow_id, proposal_id, action, agent_id, at, allowed, bot_turn_id)
			VALUES ($1, $2, $3, $4, 'proposal-pass', $5, $6, true, $7)`,
			cur.ID, cur.Account, wid, id, agentID, now, botTurnOf(ctx))
		return err
	})
	if err != nil && !errors.Is(err, ErrAgentTokenInvalid) {
		return refuse(err)
	}
	return err
}
