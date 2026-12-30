package workflow

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/audit"
)

// Pre-approved proposals (docs/workflows.md). Every change an agent makes is a proposal. One
// that a grant of the owner's covers is approved and applied in the transaction that files it, on the owner's
// behalf; any other waits for the owner. The grant is a live agent approval token shown with the request, or
// the live session of the bot whose turn files it. A grant covers:
//   - what it already lets its holder do directly: launch, create, bot_edit, bot_delete and bot_unarchive;
//   - with proposal-auto-approve, a run of a workflow, or in a repository, that it names, and with
//     proposal-auto-approve-privileged also a change to such a workflow;
//   - with bot_routine_edit, model_group_edit or plan_edit, a change to the routines of the bot, to the model group
//     or to the plan that it names (agent_token_settings.go).
//
// A bot needs no grant for its own routines (applyOwnRoutineTx).
//
// proposal-approve does not count: it is for the proposals of others. What preapprovalTx refuses for every
// grant (secrets, automatic triggers, a wider reach, a weaker sign-off) is the owner's alone to approve. No
// proposal makes, changes or approves a token, so none widens a grant.

// AgentTokenHeader carries an agent approval token beside the caller's own credential, on a request that
// files a proposal. A token is never an argument, where it would be kept with the request.
const AgentTokenHeader = "X-Intelligence-Agent-Token"

const (
	// AgentTokenProposalAutoApprove has the agent's own run proposals in scope apply as they are filed.
	AgentTokenProposalAutoApprove = "proposal-auto-approve"
	// AgentTokenProposalAutoApprovePrivileged does so for its workflow changes in scope.
	AgentTokenProposalAutoApprovePrivileged = "proposal-auto-approve-privileged"
)

// BotProposalGrants is the token action (of scope all) that covers each bot operation, as it does the direct
// bot route (bot.TokenGrants).
var BotProposalGrants = map[string]string{
	"bot_create":    AgentTokenCreate,
	"bot_update":    AgentTokenBotEdit,
	"bot_delete":    AgentTokenBotDelete,
	"bot_unarchive": AgentTokenBotUnarchive,
}

// Preapproval is what a request that files a proposal shows for having it approved at once.
type Preapproval struct {
	Token        AgentToken // ID "" for none
	AgentID      string     // who acts: the agent as it calls itself, or bot:<slug>
	Err          error      // why what was shown approves nothing (ErrAgentTokenInvalid, ErrNoBotAgentSession), with the Token if known
	CheckPending bool       // roll back a new question until the bot checks it
}

// errChannelPostOwnerOnly refuses a channel_post to any agent approval token or bot session, as an approval or a
// pre-approval: it is posted in the owner's name, and bots act on it as their word.
var errChannelPostOwnerOnly = forbidden("only the account owner approves a message to post in Channels: it is posted in their name")

// errScheduleUpdateOwnerOnly refuses schedule proposals to any agent approval token or bot session, as an approval or a
// pre-approval, as for a schedule changed with a host's key (schedule.Service.Approve).
var errScheduleUpdateOwnerOnly = forbidden("only the owner approves a change to a schedule, in Intelligence")

// ErrProposalNeedsCheck means File would have left a new proposal pending. Nothing was filed.
var ErrProposalNeedsCheck = errors.New("check whether the owner needs to decide this proposal")

// FiledProposal is one proposal of a request, and the bot it is for as a request for several names it.
type FiledProposal struct {
	Bot, ID, Status                 string
	StartedRunID, WorkflowID, BotID string
}

// Filing is what became of a request to propose.
type Filing struct {
	Proposals []FiledProposal
	// TokenID and Grant are the token (or session) and its action that pre-approved the proposals; "" for none.
	TokenID, Grant string
	OwnRoutine     bool   // applied at once as a bot's change to its own routine, which takes no grant
	Note           string // why they wait for the owner, when something could have pre-approved them
	Replayed       bool   // an earlier request with the same idempotency key filed them
}

// proposalRow is a proposal as filed, for a decision with an agent token.
type proposalRow struct {
	id, status, op                       string
	proposer, proposedBy, filedByAgentID string
	filedByBotID                         string
	summary, input, host, repo           string
	ownerBotID, ownerBotSlug             string
	wid, bid                             *string
	before, proposed                     []byte
	expired, hasSecretSlots              bool
	rev                                  int
}

func (p proposalRow) workflowID() string {
	if p.wid == nil {
		return ""
	}
	return *p.wid
}

func lockProposalTx(ctx context.Context, tx pgx.Tx, account int64, id string, now time.Time) (proposalRow, error) {
	p := proposalRow{id: id}
	err := tx.QueryRow(ctx, `SELECT status, operation, proposer, proposed_by, filed_by_agent_id, workflow_id::text, bot_id::text, summary, input, host, repo,
		before_state, proposed_state, expires_at <= $3, revision, coalesce(jsonb_array_length(secret_slots), 0) > 0, coalesce(owner_bot_id::text, ''), owner_bot_slug, coalesce(filed_by_bot_id::text, '')
		FROM workflow_proposals WHERE id = $1 AND account_id = $2 FOR UPDATE`, id, account, now).Scan(
		&p.status, &p.op, &p.proposer, &p.proposedBy, &p.filedByAgentID, &p.wid, &p.bid, &p.summary, &p.input, &p.host, &p.repo,
		&p.before, &p.proposed, &p.expired, &p.rev, &p.hasSecretSlots, &p.ownerBotID, &p.ownerBotSlug, &p.filedByBotID)
	if errors.Is(err, pgx.ErrNoRows) {
		return p, ErrNotFound
	}
	return p, err
}

// refusedAsNow is what of err an agent may be told in place of a decision: a refusal, not a failure.
func refusedAsNow(err error) (string, bool) {
	var ref *Refusal
	if errors.As(err, &ref) {
		return ref.Msg, true
	}
	if errors.Is(err, ErrAgentTokenInvalid) || errors.Is(err, ErrNoBotAgentSession) {
		return err.Error(), true
	}
	return "", false
}

// File files what r proposes as proposer's, and approves and applies it in the same transaction when with
// covers all of it. Otherwise it waits for the owner, unless r.AutoApprove claims an approval: then the
// request is refused, nothing is filed, and the refusal is in the token's log.
func (e *Engine) File(ctx context.Context, account int64, proposer string, r ProposalRequest, with Preapproval) (Filing, error) {
	key, err := CleanIdempotencyKey(r.IdempotencyKey)
	if err != nil {
		return Filing{}, err
	}
	hash := ""
	if key != "" {
		b, _ := json.Marshal(r)
		hash = agentTokenRequestHash(string(b))
	}
	claimed := r.AutoApprove != nil && *r.AutoApprove
	wanted := r.AutoApprove == nil || claimed
	record := func(err error) error {
		action, ok := BotProposalGrants[r.Operation]
		switch {
		case ok:
		case settingsActions(r.Operation) != nil:
			action = settingsActions(r.Operation)[0]
		case r.Operation == "run":
			action = AgentTokenProposalAutoApprove
		default:
			action = AgentTokenProposalAutoApprovePrivileged
		}
		return e.recordAgentTokenProposalRefusal(ctx, with.Token, action, with.AgentID, "", e.accountWorkflowRef(ctx, account, r.WorkflowID), err, "not found")
	}
	refuse := func(err error) error {
		if _, ok := refusedAsNow(err); !ok || !claimed || with.Token.ID == "" {
			return err
		}
		return record(err)
	}
	if wanted && with.Token.ID != "" { // a use of the token that names nobody files nothing, claimed or not
		name, err := e.tokenCaller(ctx, with.AgentID)
		with.AgentID = name
		if err != nil && with.Err == nil {
			return Filing{}, record(err)
		}
	}
	if claimed && IsScheduleAction(r.Operation) {
		return Filing{}, refuse(errScheduleUpdateOwnerOnly)
	}
	reqs, err := r.each()
	if err != nil {
		return Filing{}, err
	}
	if !wanted && r.Operation == "run" && strings.TrimSpace(r.OwnerNeed) == "" {
		reqs[0].OwnerNeed = "other" // the owner reviews it, not a bot
	}
	if with.Token.BotID != "" && with.Err == nil {
		ctx = withOwnerBot(ctx, with.Token.BotID, "")
	}

	// As for any approval of a run: what waits on a host is read before anything is locked.
	var verifyErr error
	if wanted && with.Token.ID != "" && with.Err == nil && r.Operation == "run" && len(r.DependsOn) == 0 {
		var vt *verifiedTreeData
		vt, verifyErr = e.verifiedTree(ctx, account, r.WorkflowID, r.Input, strings.TrimSpace(r.Host))
		ctx = withVerifiedTree(ctx, vt)
	}

	ctx, flushPushes := e.CollectPushes(ctx)
	var out Filing
	err = pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		cur, notLive := with.Token, with.Err
		if r.Operation == "bot_delete" { // it ends the bot's sessions
			if err := lockAgentTokens(ctx, tx, account, cur.ID, cmp.Or(strings.TrimSpace(r.BotID), strings.TrimSpace(r.BotSlug))); err != nil {
				return err
			}
		}
		if cur.ID != "" && notLive == nil { // before the account (LockForBotChange)
			var err error
			if cur, err = e.lockAgentToken(ctx, tx, account, with.Token.ID); err != nil {
				return err
			}
			if !agentTokenLive(cur, e.Now()) {
				notLive = ErrAgentTokenInvalid
			}
		}
		if err := lockWorkflowAccount(ctx, tx, account); err != nil {
			return err
		}
		if key != "" {
			var err error
			if out, err = filedBefore(ctx, tx, account, proposer, proposalFilerAgentOf(ctx), filingBotOf(ctx), key, hash); err != nil || out.Replayed {
				return err
			}
		}
		// Return a pending action before a bot's duplicate-question check. Preserve the
		// original filer's attribution and idempotency key.
		if IsScheduleAction(r.Operation) {
			pending, err := pendingActionTx(ctx, tx, account, r)
			if err != nil {
				return err
			}
			if pending != "" {
				if err := rememberActionKey(ctx, tx, account, proposer, key, hash, pending); err != nil {
					return err
				}
				r.ProposedBy, _, _, err = scheduleFilerTx(ctx, tx, account, proposer, r.ProposedBy)
				if err != nil {
					return err
				}
				out = Filing{Replayed: true, Proposals: []FiledProposal{{ID: pending, Status: "pending"}}}
				return e.auditProposal(ctx, tx, account, pending, "requested", actionDetails(pending, r, proposer))
			}
		}
		waits := with.CheckPending && !claimed && (!wanted || cur.ID == "" || notLive != nil)
		mayBeOwn := wanted && IsRoutineOperation(r.Operation) && provenTurnOf(ctx) != ""
		if waits && !mayBeOwn {
			return ErrProposalNeedsCheck
		}
		named := map[string]string{} // by the bot's id, how the request names it
		for _, one := range reqs {
			id, botID, err := e.proposeTx(ctx, tx, account, proposer, one)
			if err != nil {
				if r.BotIDs != nil {
					return ofBot(one.BotID, err)
				}
				return err
			}
			if r.BotIDs != nil {
				if other, twice := named[botID]; twice {
					return bad("botIds names one bot twice: %s and %s", other, one.BotID)
				}
				named[botID] = one.BotID
			}
			out.Proposals = append(out.Proposals, FiledProposal{Bot: named[botID], ID: id, Status: "pending", WorkflowID: one.WorkflowID, BotID: botID})
			if key != "" {
				if IsScheduleAction(r.Operation) {
					if err := rememberActionKey(ctx, tx, account, proposer, key, hash, id); err != nil {
						return err
					}
				}
				if _, err := tx.Exec(ctx, `UPDATE workflow_proposals SET idempotency_key = $2, request_hash = $3 WHERE id = $1`, id, key, hash); err != nil {
					return err
				}
			}
		}
		if !wanted {
			return nil
		}
		if mayBeOwn {
			if out.OwnRoutine, err = e.applyOwnRoutineTx(ctx, tx, account, filingHost(proposer), out.Proposals[0].ID); err != nil {
				return err
			}
			if out.OwnRoutine {
				out.Proposals[0].Status = "applied"
				return nil
			}
			if waits {
				return ErrProposalNeedsCheck
			}
		}
		if cur.ID == "" || notLive != nil {
			if notLive == nil {
				if !claimed {
					return nil
				}
				notLive = forbidden("nothing was filed: autoApprove needs the owner's pre-approval, a live agent approval token (%s) or the session of the bot whose turn files it. Leave autoApprove out to have the owner decide", AgentTokenHeader)
			}
			if claimed {
				return notLive
			}
			out.Note = notLive.Error()
			return nil
		}
		// The filing stays when the approval does not go through: a savepoint of its own.
		pctx, mergePushes := e.CollectPushes(withLaunchRepos(ctx, cur.LaunchRepos))
		applied := slices.Clone(out.Proposals)
		var grant string
		err := pgx.BeginFunc(pctx, tx, func(sp pgx.Tx) error {
			for i := range applied {
				p, err := lockProposalTx(pctx, sp, account, applied[i].ID, e.Now())
				if err != nil {
					return err
				}
				// a turn woken to decide a request does only that
				if err := e.checkDecisionTurnTx(pctx, sp, cur, p.id, p.rev); err != nil {
					return err
				}
				if err := checkOwnerDecidesTx(pctx, sp, p); err != nil {
					return err
				}
				if grant, err = e.preapprovalTx(pctx, sp, cur, p); err != nil {
					return err
				}
				if p.op == "run" { // as for a launch: another turn of the bot may have this request
					if _, err := oneJobTx(pctx, sp, account, false, e.Now()); err != nil {
						return err
					}
				}
				var refusal error
				res, err := e.applyProposalWithTokenTx(pctx, sp, cur, with.AgentID, grant, true, p, verifyErr, &refusal)
				if err = errors.Join(err, refusal); err != nil {
					return err
				}
				if applied[i].StartedRunID, applied[i].Status = res.StartedRunID, res.Status; res.WorkflowID != "" {
					applied[i].WorkflowID = res.WorkflowID
				}
				if res.BotID != "" {
					applied[i].BotID = res.BotID
				}
				if p.op == "run" {
					if err := checkPreapprovedRunTx(pctx, sp, cur, grant, p, res.StartedRunID); err != nil {
						return err
					}
				}
			}
			return nil
		})
		if err != nil {
			why, ok := refusedAsNow(err)
			if claimed || !ok {
				return err
			}
			if with.CheckPending {
				return ErrProposalNeedsCheck
			}
			out.Note = why
			return nil
		}
		mergePushes()
		out.Proposals, out.TokenID, out.Grant = applied, cur.ID, grant
		return nil
	})
	if err != nil {
		return Filing{}, refuse(err)
	}
	if out.Grant != "" && !out.Replayed {
		e.afterCommit(ctx, func(ctx context.Context) {
			e.sendFailureAlertsBestEffort(ctx)
			e.sendDependencyAlertsBestEffort(ctx)
			e.reconcileDependenciesBestEffort(ctx)
			flushPushes()
		})
	}
	return out, nil
}

// each is r for each proposal it files: one, or one for each bot that BotIDs names.
func (r ProposalRequest) each() ([]ProposalRequest, error) {
	r.IdempotencyKey, r.AutoApprove = "", nil
	if r.BotIDs == nil {
		return []ProposalRequest{r}, nil
	}
	switch {
	case r.Operation != "bot_update":
		return nil, bad("botIds is only supported for bot_update")
	case r.BotID != "" || r.BotSlug != "":
		return nil, bad("give either botIds, or botId or botSlug for one bot")
	case r.BaseUpdatedAt != "" || r.ReplacesID != "":
		return nil, bad("baseUpdatedAt and replacesId go with one bot, not with botIds")
	case len(r.BotIDs) == 0 || len(r.BotIDs) > MaxBotsAtOnce:
		return nil, bad("botIds names 1 to %d bots", MaxBotsAtOnce)
	}
	out := make([]ProposalRequest, 0, len(r.BotIDs))
	for _, ref := range r.BotIDs {
		one := r
		one.BotIDs = nil
		if one.BotID = strings.TrimSpace(ref); one.BotID == "" {
			return nil, bad("botIds names each bot by its id or slug")
		}
		out = append(out, one)
	}
	return out, nil
}

// filedBefore is what the same agent, of the same bot if it is a bot's, filed with key before (Replayed), or nothing.
func filedBefore(ctx context.Context, tx pgx.Tx, account int64, proposer, agent, bot, key, hash string) (Filing, error) {
	rows, err := tx.Query(ctx, `WITH matches AS (
 SELECT id, request_hash FROM workflow_proposals
 WHERE account_id=$1 AND proposer=$2 AND filed_by_agent_id=$3 AND idempotency_key=$4
 AND filed_by_bot_id IS NOT DISTINCT FROM $5::uuid
 AND operation NOT IN ('schedule_pause','schedule_resume','schedule_run','schedule_delete')
 UNION ALL
 SELECT proposal_id,request_hash FROM workflow_schedule_action_keys
 WHERE account_id=$1 AND proposer=$2 AND caller_agent=$3 AND idempotency_key=$4 AND caller_bot=coalesce($5::uuid::text,'')
 )
 SELECT p.id::text, p.status, coalesce(p.started_run_id::text, ''), coalesce(p.workflow_id::text, ''), coalesce(p.bot_id::text, ''),
			CASE WHEN p.auto_approved_action <> '' THEN coalesce(p.decided_agent_token_id::text, '') ELSE '' END, p.auto_approved_action, p.pre_approval = 'own_routine', m.request_hash, coalesce(b.slug, '')
		FROM matches m JOIN workflow_proposals p ON p.id=m.id AND p.account_id=$1 LEFT JOIN bots b ON b.id = p.bot_id
 ORDER BY p.created_at, p.id`, account, proposer, agent, key, nullableUUID(bot))
	if err != nil {
		return Filing{}, err
	}
	var out Filing
	var p FiledProposal
	var have string
	if _, err := pgx.ForEachRow(rows, []any{&p.ID, &p.Status, &p.StartedRunID, &p.WorkflowID, &p.BotID, &out.TokenID, &out.Grant, &out.OwnRoutine, &have, &p.Bot}, func() error {
		out.Replayed = true
		if have != hash {
			return conflict("idempotency key %q was already used for a different proposal", key)
		}
		out.Proposals = append(out.Proposals, p)
		return nil
	}); err != nil {
		return Filing{}, err
	}
	return out, nil
}

// accountWorkflowRef is workflow id for a log row, or nil when the account has none by it.
func (e *Engine) accountWorkflowRef(ctx context.Context, account int64, id string) any {
	if !uuidRe.MatchString(id) {
		return nil
	}
	var ok bool
	if err := e.p.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM workflows WHERE id = $1 AND account_id = $2)`, id, account).Scan(&ok); err != nil || !ok {
		return nil
	}
	return id
}

// preapprovalTx is the action of live token t that covers proposal p, which t's holder files, or why none does.
func (e *Engine) preapprovalTx(ctx context.Context, tx pgx.Tx, t AgentToken, p proposalRow) (string, error) {
	no := func(why string) (string, error) {
		return "", forbidden("this agent's grant does not pre-approve this proposal: %s", why)
	}
	if p.op == ChannelPost {
		return "", errChannelPostOwnerOnly
	}
	if p.op == OpScheduleUpdate || IsScheduleAction(p.op) {
		return "", errScheduleUpdateOwnerOnly
	}
	if p.hasSecretSlots {
		return no("it declares secret slots, which only the owner fills")
	}
	outside := "it allows " + strings.Join(t.Actions, ", ") + " in its scope (" + AgentTokenScopeLabel(t.Scope, t.ScopeValue) + ")"
	if settingsActions(p.op) != nil {
		return preapproveSetting(t, p)
	}
	if IsBotOperation(p.op) {
		grant := BotProposalGrants[p.op]
		switch {
		case t.BotID != "":
			return no("a bot's own session never changes bots")
		case t.Scope != AgentTokenScopeAll || !t.HasAction(grant):
			return no(p.op + " needs " + grant + " with scope all; " + outside)
		}
		var will struct {
			Primary bool `json:"primary"`
		}
		if err := json.Unmarshal(p.proposed, &will); err != nil {
			return "", err
		}
		if p.op == "bot_create" && will.Primary && !t.HasAction(AgentTokenBotEdit) {
			return no("making a primary bot needs bot_edit too")
		}
		return grant, nil
	}

	if p.op == OpWorkflowUpdate {
		return e.preapproveGroupTx(ctx, tx, t, p)
	}
	if err := checkSetupProposalTx(ctx, tx, t.Account, p.workflowID()); err != nil {
		return "", err
	}
	var was, will *WorkflowState
	if err := errors.Join(json.Unmarshal(p.before, &was), json.Unmarshal(p.proposed, &will)); err != nil {
		return "", err
	}
	if will == nil || was == nil && p.op != "create" {
		return no("it has no workflow")
	}
	inScope := agentTokenProposalScopeMatches(t, p.workflowID(), proposalScopeRepo(p.op, p.repo, p.before, p.proposed))
	if p.op == "run" {
		if was == nil {
			return no("it has no workflow")
		}
		if p.host != "" && p.host != was.Definition.Host {
			return no("it names a host for the run, which only the owner approves")
		}
		if slices.Contains(t.LaunchTargets(), strings.ToLower(p.workflowID())) {
			return AgentTokenLaunch, nil
		}
		if t.HasAction(AgentTokenProposalAutoApprove) && inScope {
			return AgentTokenProposalAutoApprove, nil
		}
		return no("starting this run needs launch for this workflow, or proposal-auto-approve; " + outside)
	}
	if p.op != "delete" {
		if why := beyondPreapproval(was, will); why != "" {
			return no(why + ", which only the owner approves")
		}
	}
	if p.op == "create" && t.HasAction(AgentTokenCreate) {
		return AgentTokenCreate, nil
	}
	if !t.HasAction(AgentTokenProposalAutoApprovePrivileged) || !inScope {
		return no("this change needs proposal-auto-approve-privileged; " + outside)
	}
	if p.op != "create" {
		// What changes a workflow changes the variants that follow it.
		rows, err := tx.Query(ctx, `SELECT w.id::text, v.definition FROM workflows w JOIN workflow_versions v ON v.workflow_id = w.id AND v.version = w.version
			WHERE w.variant_of = $1 AND w.account_id = $2 AND w.deleted_at IS NULL`, p.workflowID(), t.Account)
		if err != nil {
			return "", err
		}
		var id string
		var def json.RawMessage
		covered := true
		if _, err := pgx.ForEachRow(rows, []any{&id, &def}, func() error {
			covered = covered && agentTokenProposalScopeMatches(t, id, fixedRepoFromStateJSON([]byte(`{"definition":`+string(def)+`}`)))
			return nil
		}); err != nil {
			return "", err
		}
		if !covered {
			return no("model variants outside its scope follow this workflow")
		}
	}
	return AgentTokenProposalAutoApprovePrivileged, nil
}

// preapproveGroupTx is the action of t that covers workflow_update p: it covers the update of each workflow
// alone, or none of them is pre-approved.
func (e *Engine) preapproveGroupTx(ctx context.Context, tx pgx.Tx, t AgentToken, p proposalRow) (grant string, err error) {
	was, err := readGroupState(p.before)
	if err != nil {
		return "", err
	}
	will, err := readGroupState(p.proposed)
	if err != nil {
		return "", err
	}
	if len(was.Items) != len(will.Items) {
		return "", errors.New("the group's snapshots differ in their items")
	}
	for i, it := range was.Items {
		if will.Items[i].ID != it.ID {
			return "", errors.New("the group's snapshots differ in their items")
		}
		one := p
		one.op, one.wid, one.before, one.proposed = "update", &it.ID, it.State, will.Items[i].State
		if grant, err = e.preapprovalTx(ctx, tx, t, one); err != nil {
			return "", ofItem(p.op, it.Name, err, "so none of the group is pre-approved")
		}
	}
	return grant, nil
}

// beyondPreapproval is what in a new or changed workflow no grant pre-approves, or "": was is nil for a new one.
func beyondPreapproval(was, will *WorkflowState) string {
	next := will.Definition.normalized()
	if was == nil {
		switch {
		case next.Trigger == TriggerEmail || next.Trigger == TriggerVoiceMemo || next.Email != nil || next.VoiceMemo != nil || next.APITrigger:
			return "it has an automatic trigger"
		case len(next.Secrets) > 0:
			return "it uses secrets"
		case next.PDW == PDWWrite:
			return "it may write to PDW"
		}
		return ""
	}
	prev := was.Definition.normalized()
	switch {
	case next.Trigger != prev.Trigger || next.APITrigger != prev.APITrigger || !reflect.DeepEqual(next.Email, prev.Email) || !reflect.DeepEqual(next.VoiceMemo, prev.VoiceMemo):
		return "it changes what starts the workflow"
	case next.Project.Mode != prev.Project.Mode || next.Project.Directory != prev.Project.Directory ||
		!reflect.DeepEqual(next.Project.Routes, prev.Project.Routes) || !reflect.DeepEqual(next.Project.TreeSource, prev.Project.TreeSource):
		return "it changes the workflow's project"
	case next.Host != prev.Host || next.Runtime != prev.Runtime:
		return "it changes where the workflow runs"
	case !slices.Equal(next.Secrets, prev.Secrets) || next.PDW != prev.PDW:
		return "it changes what secrets or data the workflow reaches"
	case next.Signoff != prev.Signoff || !keepsSignoffs(prev.Steps, next.Steps):
		return "it changes a sign-off, or the steps before one"
	}
	return ""
}

// keepsSignoffs reports whether next has every step of prev up to its last human check, each as it was but for its
// words: with none left out, put in or moved, the same work still waits for the same person.
func keepsSignoffs(prev, next []Step) bool {
	last := -1
	for i, s := range prev {
		if s.Kind == KindSignoff || s.RequireHumanSignoff {
			last = i
		}
	}
	if len(next) <= last {
		return false
	}
	for i := range prev[:last+1] {
		if a, b := prev[i], next[i]; a.ID != b.ID || a.Kind != b.Kind || a.RequireHumanSignoff && !b.RequireHumanSignoff ||
			(a.Kind == KindSignoff || a.RequireHumanSignoff) && a.Instructions != b.Instructions {
			return false
		}
	}
	return true
}

// checkPreapprovedRunTx refuses run, which grant of t started for proposal p, when it would work elsewhere than t
// allows: its project was chosen only as it started.
func checkPreapprovedRunTx(ctx context.Context, tx pgx.Tx, t AgentToken, grant string, p proposalRow, run string) error {
	have, waits, err := runRepoTx(ctx, tx, run)
	if err != nil {
		return err
	}
	if err := t.checkLaunchRepo(have, waits); err != nil {
		return err
	}
	if grant != AgentTokenProposalAutoApprove || t.Scope != AgentTokenScopeRepo || have == t.ScopeValue || have == "" && waits {
		return nil // one that waits works where its proposal says, which preapprovalTx checked
	}
	return forbidden("this agent's grant does not pre-approve this proposal: it covers runs in %s, and this one would work in %s", t.ScopeValue, have)
}

// runRepoTx is the repository run works in, as a token names it ("": not chosen yet), and whether it waits for others.
func runRepoTx(ctx context.Context, tx pgx.Tx, run string) (repo string, waits bool, err error) {
	var runRepo, repoURL, requested string
	err = tx.QueryRow(ctx, `SELECT coalesce(repo, ''), coalesce(repo_url, ''), coalesce(requested_repo, ''),
		EXISTS (SELECT 1 FROM workflow_run_dependencies d WHERE d.run_id = r.id) FROM workflow_runs r WHERE id = $1`, run).Scan(&runRepo, &repoURL, &requested, &waits)
	if repo = runAgentTokenRepo(runRepo, repoURL); repo == "" {
		repo = runAgentTokenRepo(requested, "")
	}
	return repo, waits, err
}

// checkLaunchRepo refuses a run in repo when t's launches are kept to other repositories.
func (t AgentToken) checkLaunchRepo(repo string, waits bool) error {
	only := strings.Join(t.LaunchRepos, ", ")
	switch {
	case len(t.LaunchRepos) == 0 || slices.Contains(t.LaunchRepos, repo):
		return nil
	case repo == "" && waits: // known only when it is released, which no one checks against the token
		return forbidden("this agent approval token launches only in %s, and this run's repository would be chosen only once it starts: name it (repo), or launch it when the runs before it have ended", only)
	case repo == "":
		return forbidden("this agent approval token launches only in %s: name the repository (repo)", only)
	}
	return forbidden("this agent approval token launches only in %s; this run would work in %s", only, repo)
}

// applyProposalWithTokenTx approves and applies pending proposal p for live token cur, whose permission, scope and
// actor the caller has checked: action is what allows it, and auto whether that pre-approved the proposal, being
// filed now. A stale proposal is marked stale and refused through refusal. The proposal, its event and the
// token's log say who acted, with which token, on the owner's behalf.
func (e *Engine) applyProposalWithTokenTx(ctx context.Context, tx pgx.Tx, cur AgentToken, agentID, action string, auto bool, p proposalRow, verifyErr error, refusal *error) (AgentTokenProposalResult, error) {
	if p.op == ChannelPost { // posted in the owner's name: never by a grant, whatever checked it
		return AgentTokenProposalResult{}, errChannelPostOwnerOnly
	}
	if p.op == OpScheduleUpdate || IsScheduleAction(p.op) {
		return AgentTokenProposalResult{}, errScheduleUpdateOwnerOnly
	}
	now := e.Now()
	actor := agentTokenActorLabel(cur, agentID)
	out := AgentTokenProposalResult{ProposalID: p.id, Status: "applied", Revision: p.rev, WorkflowID: p.workflowID()}
	stale := func(what string) (AgentTokenProposalResult, error) {
		*refusal = conflict("proposal is stale; %s changed", what)
		_, err := tx.Exec(ctx, `UPDATE workflow_proposals SET status = 'stale', decided_at = $2 WHERE id = $1`, p.id, now)
		return AgentTokenProposalResult{}, err
	}
	var after []byte
	if IsTargetOperation(p.op) {
		var isStale bool
		var err error
		if out.BotID, after, isStale, err = e.applyBotProposalWithTokenTx(ctx, tx, cur, actor, auto, p); err != nil {
			return AgentTokenProposalResult{}, err
		}
		if isStale {
			return stale(ProposalNoun(p.op))
		}
	} else if IsGroupOperation(p.op) {
		var changed string
		var err error
		if after, changed, err = e.applyGroupTx(ctx, tx, cur.Account, "", p.op, p.before, p.proposed); err != nil {
			return AgentTokenProposalResult{}, err
		}
		if changed != "" {
			*refusal = conflict("proposal is stale; %s %s changed (nothing was changed)", groupNoun(p.op), changed)
			_, err = tx.Exec(ctx, `UPDATE workflow_proposals SET status = 'stale', decided_at = $2 WHERE id = $1`, p.id, now)
			return AgentTokenProposalResult{}, err
		}
	} else {
		var current, base, target *WorkflowState
		var err error
		if p.wid != nil {
			if current, err = workflowState(ctx, tx, cur.Account, *p.wid); err != nil {
				return AgentTokenProposalResult{}, err
			}
		}
		if err := errors.Join(json.Unmarshal(p.before, &base), json.Unmarshal(p.proposed, &target)); err != nil {
			return AgentTokenProposalResult{}, err
		}
		if !reflect.DeepEqual(current, base) {
			return stale("workflow")
		}
		if p.op == "run" {
			if out.StartedRunID, err = e.startProposedRunWithTokenTx(ctx, tx, cur, agentID, p, verifyErr); err != nil {
				return AgentTokenProposalResult{}, err
			}
			after, _ = json.Marshal(current)
		} else {
			if target == nil {
				return AgentTokenProposalResult{}, bad("the proposal has no workflow")
			}
			if out.WorkflowID, target, err = e.applyWorkflowState(ctx, tx, cur.Account, p.workflowID(), current, target); err != nil {
				return AgentTokenProposalResult{}, err
			}
			if auto && p.op == "create" {
				if _, err := tx.Exec(ctx, `UPDATE workflows SET created_by_agent_token_id = $2 WHERE id = $1`, out.WorkflowID, cur.ID); err != nil {
					return AgentTokenProposalResult{}, err
				}
			}
			after, _ = json.Marshal(target)
		}
	}
	granted := ""
	if auto {
		granted = action
	}
	// Who files a pre-approved proposal hears of it in the answer, not as the asker of one that waited.
	if _, err := tx.Exec(ctx, `UPDATE workflow_proposals
		SET status = 'applied', workflow_id = $2, bot_id = $3, after_state = $4, decided_at = $5, started_run_id = $6,
		    approved_at = $5, approved_by = $7, decided_by = $7, decided_agent_token_id = $8, decided_agent_id = $9,
		    auto_approved_action = $10, asker_told_at = CASE WHEN $10 <> '' THEN $5 ELSE asker_told_at END, object_id = $11
		WHERE id = $1`, p.id, nullableUUID(out.WorkflowID), nullableUUID(out.BotID), after, now, nullableUUID(out.StartedRunID), actor, cur.ID, agentID, granted, targetObjectID(p.op, after)); err != nil {
		return AgentTokenProposalResult{}, err
	}
	if auto && p.op == "run" { // it has no reviewer
		if _, err := tx.Exec(ctx, `UPDATE workflow_proposal_routes SET bot_id = NULL, session_id = NULL WHERE proposal_id = $1`, p.id); err != nil {
			return AgentTokenProposalResult{}, err
		}
	}
	if out.StartedRunID != "" { // the runs that waited for this proposal wait for its run
		if _, err := tx.Exec(ctx, `UPDATE workflow_run_dependencies SET depends_on_run_id = $2
			WHERE depends_on_proposal_id = $1 AND depends_on_run_id IS NULL`, p.id, out.StartedRunID); err != nil {
			return AgentTokenProposalResult{}, err
		}
	}
	if err := approvedWithTokenTx(ctx, tx, cur, actor, agentID, p.id, p.rev, now); err != nil {
		return AgentTokenProposalResult{}, err
	}
	if _, err := tx.Exec(ctx, `UPDATE agent_approval_tokens SET use_count = use_count + 1, last_used_at = $2 WHERE id = $1`, cur.ID, now); err != nil {
		return AgentTokenProposalResult{}, err
	}
	_, err := tx.Exec(ctx, `INSERT INTO agent_approval_token_uses
		(token_id, account_id, run_id, workflow_id, proposal_id, bot_id, action, agent_id, at, allowed, bot_turn_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, true, $10)`,
		cur.ID, cur.Account, nullableUUID(out.StartedRunID), nullableUUID(out.WorkflowID), p.id, nullableUUID(out.BotID), action, agentID, now, botTurnOf(ctx))
	return out, err
}

func approvedWithTokenTx(ctx context.Context, tx pgx.Tx, cur AgentToken, actor, agentID, proposalID string, rev int, now time.Time) error {
	_, err := tx.Exec(ctx, `INSERT INTO workflow_proposal_events
		(proposal_id, account_id, kind, actor, actor_agent_id, agent_token_id, bot_id, bot_turn_id, revision, on_behalf_of, at, caller)
		VALUES ($1, $2, 'approved', $3, $4, $5, $6, $7, $8, true, $9, $10)`,
		proposalID, cur.Account, actor, agentID, cur.ID, nullableUUID(cur.BotID), botTurnOf(ctx), rev, now, audit.Caller(ctx))
	return err
}

func (e *Engine) startProposedRunWithTokenTx(ctx context.Context, tx pgx.Tx, cur AgentToken, agentID string, p proposalRow, verifyErr error) (string, error) {
	deps, err := loadProposalDependenciesTx(ctx, tx, cur.Account, p.id)
	if err != nil {
		return "", err
	}
	if len(deps) == 0 && verifyErr != nil {
		return "", verifyErr
	}
	if p.ownerBotID == "" && p.ownerBotSlug == "" {
		if p.ownerBotID, p.ownerBotSlug, err = resolveBotOwnerTx(ctx, tx, cur.Account, cur.BotID, agentID, cur.RequestedAgentID); err != nil {
			return "", err
		}
	}
	runCtx := withAgentLaunch(withOwnerBot(withProposal(WithInitialSummary(ctx, normalizeProposalSummary(p.summary)), p.id), p.ownerBotID, p.ownerBotSlug), cur.ID, p.input)
	return e.startRunWithDepsAndSecretsTx(runCtx, tx, cur.Account, p.workflowID(), p.input, p.host, p.repo, time.Time{}, deps, nil)
}

// applyBotProposalWithTokenTx leaves old prompt changes and grants of emergency
// notice permission to the owner. A token may take that permission away. What reaches a bot's main chat takes bot_edit.
func (e *Engine) applyBotProposalWithTokenTx(ctx context.Context, tx pgx.Tx, cur AgentToken, actor string, auto bool, p proposalRow) (string, []byte, bool, error) {
	var was, will struct {
		LegacyPrompt          bool `json:"legacyPrompt"`
		AllowEmergencyNotices bool `json:"allowEmergencyNotices"`
	}
	if err := errors.Join(json.Unmarshal(p.before, &was), json.Unmarshal(p.proposed, &will)); err != nil {
		return "", nil, false, err
	}
	if was.LegacyPrompt != will.LegacyPrompt && p.op != "bot_delete" {
		return "", nil, false, forbidden("this proposal changes legacyPrompt, a setting that is gone (every bot has the one prompt): only Zach decides it")
	}
	if will.AllowEmergencyNotices && !was.AllowEmergencyNotices && p.op != "bot_delete" {
		return "", nil, false, forbidden("only the owner can approve a proposal that grants emergency notice permission")
	}
	if owners, err := postsToMainChanges(p.op, p.before, p.proposed); err != nil {
		return "", nil, false, err
	} else if owners && !cur.HasAction(AgentTokenBotEdit) {
		return "", nil, false, forbidden("this proposal chooses whether a routine posts to the main chat: only the owner, or a token with %s, approves it", AgentTokenBotEdit)
	}
	botID := ""
	if p.bid != nil {
		botID = *p.bid
	}
	if auto { // no one read the agent's words: they are kept as its own
		ctx, actor = context.WithValue(ctx, preapprovedByKey{}, cur.ID), "agent-token:"+cur.ID
	}
	return e.applyTargetTx(ctx, tx, cur.Account, actor, p.op, botID, p.before, p.proposed)
}

type preapprovedByKey struct{}

// PreapprovedBy is the agent token whose grant alone approved the proposal being applied with ctx, or "" when
// someone read and approved it.
func PreapprovedBy(ctx context.Context) string {
	id, _ := ctx.Value(preapprovedByKey{}).(string)
	return id
}

// DirectWrite is a change an agent token made through a route of its own (a launch, a new workflow, a bot's
// settings or files), for the record all changes share.
type DirectWrite struct {
	Account                         int64
	TokenID, AgentID, Grant         string // AgentID as the token's use has it
	Operation, Summary, Input, Repo string
	WorkflowID, BotID, RunID        string
	Before, Proposed, After         []byte // snapshots as a proposal of Operation has them
	OwnerBotID, OwnerBotSlug        string
	TokenBotID                      string // for a bot's own session
}

// RecordDirectWriteTx keeps w as a proposal that its grant pre-approved, applied as it was made, and links the
// token's use of it, which the caller recorded last in tx under the token's lock.
func RecordDirectWriteTx(ctx context.Context, tx pgx.Tx, now time.Time, w DirectWrite) error {
	agentID := w.AgentID
	actor := agentTokenActorLabel(AgentToken{ID: w.TokenID}, agentID)
	if len(bytes.TrimSpace(w.Before)) == 0 {
		w.Before = []byte("null")
	}
	proposedBy := ""
	if w.TokenBotID != "" {
		proposedBy = agentID // bot:<slug>, which the server set
	}
	var id string
	if err := tx.QueryRow(ctx, `INSERT INTO workflow_proposals (account_id, proposer, operation, workflow_id, bot_id, summary, input, repo,
			before_state, proposed_state, after_state, status, created_at, expires_at, decided_at, approved_at, approved_by, decided_by,
			decided_agent_token_id, decided_agent_id, filed_by_agent_id, proposed_by, started_run_id, auto_approved_action, asker_told_at, owner_bot_id, owner_bot_slug, filed_by_bot_id, object_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, 'applied', $12, $12, $12, $12, $13, $13, $14, $15, $15, $16, $17, $18, $12, $19, $20, $21, $22)
		RETURNING id::text`,
		w.Account, "agent-token:"+w.TokenID, w.Operation, nullableUUID(w.WorkflowID), nullableUUID(w.BotID), shortSummary(w.Summary), w.Input, w.Repo,
		w.Before, w.Proposed, w.After, now, actor, w.TokenID, agentID, proposedBy, nullableUUID(w.RunID), w.Grant, nullableUUID(w.OwnerBotID), w.OwnerBotSlug, nullableUUID(w.TokenBotID),
		cmp.Or(targetObjectID(w.Operation, w.After), targetObjectID(w.Operation, w.Before))).Scan(&id); err != nil {
		return err
	}
	if err := approvedWithTokenTx(ctx, tx, AgentToken{ID: w.TokenID, Account: w.Account, BotID: w.TokenBotID}, actor, agentID, id, 1, now); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE agent_approval_token_uses SET proposal_id = $2
		WHERE id = (SELECT max(id) FROM agent_approval_token_uses WHERE token_id = $1 AND allowed)`, w.TokenID, id)
	return err
}

// shortSummary is s as a proposal's one-line summary.
func shortSummary(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > 200 {
		s = string(r[:199]) + "…"
	}
	return s
}
