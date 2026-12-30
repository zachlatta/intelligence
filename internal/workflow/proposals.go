package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/caller"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

// BotProposalHandler validates, applies, undoes and checks freshness of bot lifecycle proposals
// (bot_create, bot_update, bot_delete, bot_unarchive) and those of bots' routines (bot_routine_create,
// bot_routine_update, bot_routine_delete) inside workflow_proposals transactions.
type BotProposalHandler interface {
	// PrepareRoutineProposalTx is PrepareProposalTx for the routine routineID ("" for a new one) of the bot botRef names.
	PrepareRoutineProposalTx(ctx context.Context, tx pgx.Tx, account int64, op, botRef, routineID string, rawRoutine json.RawMessage) (botID string, beforeJSON, proposedJSON []byte, err error)
	PrepareProposalTx(ctx context.Context, tx pgx.Tx, account int64, op, botRef, baseUpdatedAt string, rawBot json.RawMessage) (botID string, beforeJSON, proposedJSON []byte, err error)
	// StaleUpdateTx is whether a bot_update proposal can no longer be applied because the bot changed. It changes nothing.
	StaleUpdateTx(ctx context.Context, tx pgx.Tx, account int64, botID string, beforeJSON, proposedJSON []byte) (bool, error)
	ApplyProposalTx(ctx context.Context, tx pgx.Tx, account int64, actorName, op, botID string, beforeJSON, proposedJSON []byte) (appliedBotID string, afterJSON []byte, stale bool, err error)
	UndoProposalTx(ctx context.Context, tx pgx.Tx, account int64, actorName, op, botID string, beforeJSON, afterJSON []byte) (undoJSON []byte, err error)
	CheckProposalFreshTx(ctx context.Context, tx pgx.Tx, account int64, op, botID string, beforeJSON []byte) (bool, error)
	// TellDecisionTx has bot botID go on with text, the owner's decision of what turn turnID (if any) asked.
	TellDecisionTx(ctx context.Context, tx pgx.Tx, account int64, botID, turnID, text string) error
	// TellAdviceTx delivers primary-bot advice, or word of a run that is blocked or waits long, to bot botID without answering or resuming any waiting goal.
	TellAdviceTx(ctx context.Context, tx pgx.Tx, account int64, botID, turnID, text string) error
	// WakeAdviceTx wakes the primary bot in its advice thread with a batched list of open requests to advise on.
	WakeAdviceTx(ctx context.Context, tx pgx.Tx, account int64, botID, text string) error
	// WakeProposalDecisionTx queues an isolated review and returns its message ID, or zero if unavailable.
	WakeProposalDecisionTx(ctx context.Context, tx pgx.Tx, account int64, botID, text string) (int64, error)
}

type ProposalRequest struct {
	Input       string         `json:"input,omitempty"`
	Operation   string         `json:"operation"`
	WorkflowID  string         `json:"workflowId,omitempty"`
	BaseVersion int            `json:"baseVersion,omitempty"`
	Summary     string         `json:"summary"`
	Workflow    *WorkflowState `json:"workflow,omitempty"`
	// Workflows and Schedules are what a workflow_update or schedule_update changes, all or none.
	Workflows  []WorkflowChange `json:"workflows,omitempty"`
	ScheduleID string           `json:"scheduleId,omitempty"`
	Schedules  []ScheduleChange `json:"schedules,omitempty"`
	// Bot lifecycle proposal fields (bot_create, bot_update, bot_delete, bot_unarchive).
	BotID         string          `json:"botId,omitempty"`
	BotSlug       string          `json:"botSlug,omitempty"`
	BotIDs        []string        `json:"botIds,omitempty"` // of a bot_update for several, ids or slugs: File
	BaseUpdatedAt string          `json:"baseUpdatedAt,omitempty"`
	Bot           json.RawMessage `json:"bot,omitempty"`
	Post          json.RawMessage `json:"post,omitempty"` // of a channel_post: bot.ProposedPost
	// RoutineID and Routine are a bot_routine_* proposal's, beside its bot: the routine it changes, and a new
	// routine's settings or those that change.
	RoutineID string          `json:"routineId,omitempty"`
	Routine   json.RawMessage `json:"routine,omitempty"`
	// ModelGroupID (an id or token), BaseRevision and ModelGroup are a model_group_* proposal's.
	ModelGroupID string           `json:"modelGroupId,omitempty"`
	BaseRevision int              `json:"baseRevision,omitempty"`
	ModelGroup   *ModelGroupPatch `json:"modelGroup,omitempty"`
	Plan         *PlanSetting     `json:"plan,omitempty"` // of a plan_update
	ReplacesID   string           `json:"replacesId,omitempty"`
	ProposedBy   string           `json:"proposedBy,omitempty"`
	RunID        string           `json:"runId,omitempty"`
	// Reason is a short plain note from the filer saying which request of the owner's this belongs to.
	Reason string `json:"reason,omitempty"`
	// OwnerNeed flags a run that should go directly to the owner.
	OwnerNeed string `json:"ownerNeed,omitempty"`
	// Host is the host a run proposal's run starts on, one of the account's ("": the workflow's).
	Host string `json:"host,omitempty"`
	// Repo is an optional explicit repository directory on the target host for a run proposal.
	// When set, match-mode workflows skip the project finder and start directly in this repository.
	Repo string `json:"repo,omitempty"`
	// DependsOn lists upstream run or proposal UUIDs this run proposal waits on after approval.
	DependsOn []string `json:"dependsOn,omitempty"`
	// DependencyCondition is "on_success" (default) or "on_any_finish".
	DependencyCondition string `json:"dependencyCondition,omitempty"`
	// SecretSlots declares metadata-only optional secret slots (name, purpose, username, multiline;
	// never values) that Zach may fill when approving a run proposal.
	SecretSlots []SecretRequest `json:"secretSlots,omitempty"`
	// Check is the check that a bot's turn made of it first (README, Bots: Check before asking). It grants nothing.
	Check string `json:"check,omitempty"`
	// AutoApprove says what becomes of a proposal that a grant shown with it could pre-approve (File): true claims
	// the approval, so the request is refused without it; false has it wait for the owner all the same; left out,
	// it is applied when a grant covers it and waits when none does.
	AutoApprove *bool `json:"autoApprove,omitempty"`
	// IdempotencyKey, once used, gives the same agent's same request the proposal it filed then.
	IdempotencyKey string `json:"idempotencyKey,omitempty"`
}

type proposalFilerAgentKey struct{}
type expectedProposalRevisionKey struct{}
type decidedTogetherKey struct{}

// WithProposalFilerAgent keeps the caller's agent header for attribution and replay.
func WithProposalFilerAgent(ctx context.Context, agentID string) context.Context {
	return context.WithValue(ctx, proposalFilerAgentKey{}, caller.Clean(agentID))
}

func proposalFilerAgentOf(ctx context.Context) string {
	if s, ok := ctx.Value(proposalFilerAgentKey{}).(string); ok {
		return s
	}
	return ""
}

// WithExpectedProposalRevision pins an approval in ctx to a specific proposal revision; if the
// proposal was edited since that revision, approval is refused with a conflict.
func WithExpectedProposalRevision(ctx context.Context, rev int) context.Context {
	return context.WithValue(ctx, expectedProposalRevisionKey{}, rev)
}

func expectedProposalRevisionOf(ctx context.Context) int {
	if r, ok := ctx.Value(expectedProposalRevisionKey{}).(int); ok && r > 0 {
		return r
	}
	return 0
}

// DecidedTogether marks a decision made with ctx as one of several that one act of the owner's makes. Its
// caller has the askers told after the last of them (TellOfDecisions), so that each hears of them once.
func DecidedTogether(ctx context.Context) context.Context {
	return context.WithValue(ctx, decidedTogetherKey{}, true)
}

// TellOfDecisions tells the askers of decisions made with DecidedTogether.
func (e *Engine) TellOfDecisions(ctx context.Context) { e.afterCommit(ctx, e.TellAskersBestEffort) }

// Withdraw only removes the caller's pending proposal; it never edits workflows.
func (e *Engine) Withdraw(ctx context.Context, account int64, proposer, id, reason string) error {
	if !uuidRe.MatchString(id) {
		return ErrNotFound
	}
	reason = strings.TrimSpace(reason)
	if reason == "" || len(reason) > 2000 {
		return bad("withdraw requires a reason (up to 2000 characters)")
	}
	err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		if err := lockWorkflowAccount(ctx, tx, account); err != nil {
			return err
		}
		return e.withdrawTx(ctx, tx, account, proposer, id, reason, false)
	})
	if err == nil {
		e.reconcileDependenciesBestEffort(ctx)
	}
	return err
}

// withdrawTx withdraws proposer's pending proposal id. When a new one is to replace it, the bot that files that (none
// for a host's agent) must be the bot that filed this: the bots and agents of a host share the proposer.
func (e *Engine) withdrawTx(ctx context.Context, tx pgx.Tx, account int64, proposer, id, reason string, replacing bool) error {
	var by, status, bot string
	var expired bool
	err := tx.QueryRow(ctx, "SELECT proposer,status,expires_at<=$3,coalesce(filed_by_bot_id::text,'') FROM workflow_proposals WHERE id=$1 AND account_id=$2 FOR UPDATE", id, account, e.Now()).Scan(&by, &status, &expired, &bot)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if by != proposer {
		return ErrNotFound
	}
	if replacing && bot != filingBotOf(ctx) {
		return forbidden("nothing was filed: a bot's turn may replace only a proposal that the same bot filed, and only that bot replaces one of its own. Leave replacesId out to file this beside proposal %s", id)
	}
	if status != "pending" || expired {
		return conflict("withdrawal or replacement requires your own pending, unexpired proposal")
	}
	if _, err = tx.Exec(ctx, "UPDATE workflow_proposals SET status='withdrawn',withdraw_reason=$2,decided_at=$3 WHERE id=$1", id, reason, e.Now()); err != nil {
		return err
	}
	return e.auditProposal(ctx, tx, account, id, "withdrawn", nil)
}

// auditProposal records what workflow_proposal_events does not: a proposal filed or withdrawn by
// its proposer, and its discussion. Its words are left out.
func (e *Engine) auditProposal(ctx context.Context, tx pgx.Tx, account int64, id, did string, summary map[string]any) error {
	return audit.RecordTx(ctx, tx, audit.Entry{
		CreatedAt: e.Now(), AccountID: audit.AccountID(account), Action: "workflow_proposal." + did, ObjectType: "workflow_proposal", ObjectID: id, Summary: summary,
	})
}

// MaxBotsAtOnce is the most bots that one request proposes a change for, and one decision takes.
const MaxBotsAtOnce = 100

// Propose records a reviewed workflow edit or run request without applying it, whatever the filer may do (File).
func (e *Engine) Propose(ctx context.Context, account int64, proposer string, r ProposalRequest) (string, error) {
	if r.BotIDs != nil {
		return "", bad("one proposal is for one bot: botIds files several")
	}
	if IsScheduleAction(r.Operation) {
		// Use the same account-serialized replay as the API. Schedule actions
		// always wait for the owner, even when filed with a grant.
		filing, err := e.File(ctx, account, proposer, r, Preapproval{})
		if err != nil {
			return "", err
		}
		return filing.Proposals[0].ID, nil
	}
	var id string
	err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		var err error
		id, _, err = e.proposeTx(ctx, tx, account, proposer, r)
		return err
	})
	return id, err
}

// ofBot says which of several bots err is about, and that none was proposed for.
func ofBot(ref string, err error) error {
	var refusal *Refusal
	switch {
	case errors.Is(err, ErrNotFound):
		return bad("no bot %s: nothing was proposed", ref)
	case errors.As(err, &refusal):
		return &Refusal{Conflict: refusal.Conflict, Forbidden: refusal.Forbidden, Msg: ref + ": " + refusal.Msg + " (nothing was proposed)"}
	default:
		return err
	}
}

// proposeTx checks and records r, and is the proposal's id and that of the bot it changes, if any.
func (e *Engine) proposeTx(ctx context.Context, tx pgx.Tx, account int64, proposer string, r ProposalRequest) (string, string, error) {
	if r.ReplacesID != "" && !uuidRe.MatchString(r.ReplacesID) {
		return "", "", bad("replacesId must be a proposal UUID")
	}
	if len(r.ProposedBy) > 500 || len(r.RunID) > 200 {
		return "", "", bad("proposedBy or runId is too long")
	}
	r.Reason = strings.TrimSpace(r.Reason)
	if strings.ContainsRune(r.Reason, 0) {
		return "", "", bad("reason cannot contain a NUL character")
	}
	if len(r.Reason) > 500 {
		return "", "", bad("reason is longer than 500 bytes")
	}
	if strings.TrimSpace(r.Summary) == "" || len(r.Summary) > 2000 {
		return "", "", bad("summary is required (up to 2000 characters)")
	}
	filedByAgent, filedByBot := proposalFilerAgentOf(ctx), filingBotOf(ctx)
	if IsScheduleAction(r.Operation) {
		var err error
		r.ProposedBy, filedByAgent, filedByBot, err = scheduleFilerTx(ctx, tx, account, proposer, r.ProposedBy)
		if err != nil {
			return "", "", err
		}
	}
	isBot := IsBotOperation(r.Operation)
	isPost, hasPost := r.Operation == ChannelPost, given(r.Post)
	hasBot := given(r.Bot)
	if err := r.checkTarget(); err != nil {
		return "", "", err
	}
	switch r.Operation {
	case "create":
		if r.WorkflowID != "" || r.BaseVersion != 0 {
			return "", "", bad("create takes no workflowId or baseVersion")
		}
	case "update", "delete":
		if !uuidRe.MatchString(r.WorkflowID) || r.BaseVersion < 1 {
			return "", "", bad("workflowId and baseVersion are required")
		}
	case "run": // baseVersion is an optional drift guard; the current state is snapshotted.
		if !uuidRe.MatchString(r.WorkflowID) || r.BaseVersion < 0 {
			return "", "", bad("run requires workflowId; baseVersion is optional")
		}
		if strings.TrimSpace(r.Input) == "" || len(r.Input) > 1<<20 {
			return "", "", bad("run input must contain 1 to 1048576 bytes")
		}
	case "bot_create":
		if r.BotID != "" || r.BotSlug != "" || r.BaseUpdatedAt != "" {
			return "", "", bad("bot_create takes no botId, botSlug or baseUpdatedAt")
		}
		if !hasBot {
			return "", "", bad("bot is required for bot_create")
		}
	case "bot_update":
		if strings.TrimSpace(r.BotID) != "" && strings.TrimSpace(r.BotSlug) != "" {
			return "", "", bad("give either botId or botSlug, not both")
		}
		if strings.TrimSpace(r.BotID) == "" && strings.TrimSpace(r.BotSlug) == "" {
			return "", "", bad("botId or botSlug is required for bot_update")
		}
		if !hasBot {
			return "", "", bad("bot is required for bot_update")
		}
	case "bot_delete":
		if strings.TrimSpace(r.BotID) != "" && strings.TrimSpace(r.BotSlug) != "" {
			return "", "", bad("give either botId or botSlug, not both")
		}
		if strings.TrimSpace(r.BotID) == "" && strings.TrimSpace(r.BotSlug) == "" {
			return "", "", bad("botId or botSlug is required for bot_delete")
		}
		if hasBot {
			return "", "", bad("bot_delete takes no bot")
		}
	case "bot_unarchive": // bot is optional: {"slug": <a new short name>} when a live bot has its own
		if strings.TrimSpace(r.BotID) != "" && strings.TrimSpace(r.BotSlug) != "" {
			return "", "", bad("give either botId or botSlug, not both")
		}
		if strings.TrimSpace(r.BotID) == "" && strings.TrimSpace(r.BotSlug) == "" {
			return "", "", bad("botId or botSlug is required for bot_unarchive")
		}
	case ChannelPost:
		if !hasPost {
			return "", "", bad("post is required for channel_post: {channel, topic, text} starts a topic, {topicId, text} replies in one")
		}
		if e.PostProposals == nil {
			return "", "", bad("proposals to post in Channels are not enabled on this server")
		}
	case OpWorkflowUpdate, OpScheduleUpdate:
		if err := checkGroupRequest(r, e.ScheduleProposals); err != nil {
			return "", "", err
		}
	default:
		if !IsRoutineOperation(r.Operation) && !IsSettingsOperation(r.Operation) && !IsScheduleAction(r.Operation) { // checkTarget has checked those
			return "", "", bad("operation must be create, update, delete, run, workflow_update, schedule_update, %s or channel_post", strings.Join(targetOperations, ", "))
		}
	}
	if hasPost && !isPost {
		return "", "", bad("post is only supported for channel_post proposals")
	}
	if isPost && (r.WorkflowID != "" || r.BaseVersion != 0 || r.Workflow != nil) {
		return "", "", bad("channel_post takes no workflowId, baseVersion or workflow")
	}
	if !IsGroupOperation(r.Operation) && (r.Workflows != nil || r.Schedules != nil) {
		return "", "", bad("workflows goes with workflow_update, and schedules with schedule_update")
	}
	if IsTargetOperation(r.Operation) {
		if r.WorkflowID != "" || r.BaseVersion != 0 || r.Workflow != nil {
			return "", "", bad("%s takes no workflowId, baseVersion or workflow", r.Operation)
		}
		if isBot && e.BotProposals == nil {
			return "", "", bad("bot proposals are not enabled on this server")
		}
	}
	if !isBot {
		if r.BotID != "" || r.BotSlug != "" || r.BaseUpdatedAt != "" || hasBot {
			return "", "", bad("botId, botSlug, baseUpdatedAt and bot are only supported for proposals about a bot")
		}
	}
	if r.Operation != "run" && r.Input != "" {
		return "", "", bad("input is only supported for run proposals")
	}
	if r.Operation != "run" && (len(r.DependsOn) > 0 || strings.TrimSpace(r.DependencyCondition) != "") {
		return "", "", bad("dependsOn and dependencyCondition are only supported for run proposals")
	}
	if len(r.SecretSlots) > 0 {
		if r.Operation != "run" {
			return "", "", bad("secretSlots is only supported for run proposals")
		}
		var err error
		r.SecretSlots, err = ValidateSecretSlots(r.SecretSlots)
		if err != nil {
			return "", "", err
		}
	}
	if len(r.DependsOn) > 0 || strings.TrimSpace(r.DependencyCondition) != "" {
		if _, err := NormalizeDependencyCondition(r.DependencyCondition); err != nil {
			return "", "", err
		}
	}
	r.Host = strings.TrimSpace(r.Host)
	if r.Host != "" {
		if r.Operation != "run" {
			return "", "", bad("host is only supported for run proposals")
		}
		if !hostclient.ValidName(r.Host) {
			return "", "", bad("%q is not a host's name", r.Host)
		}
	}
	r.Repo = strings.TrimSpace(r.Repo)
	if r.Repo != "" {
		if r.Operation != "run" {
			return "", "", bad("repo is only supported for run proposals")
		}
		if strings.ContainsRune(r.Repo, 0) {
			return "", "", bad("repo cannot contain a NUL character")
		}
	}
	switch {
	case isPost: // PreparePostTx validates the payload in the transaction.
	case IsTargetOperation(r.Operation): // prepareTargetTx validates the payload in the transaction.
	case IsGroupOperation(r.Operation): // prepareGroupTx validates each item in the transaction.
		r.Workflows = copyWorkflowChanges(r.Workflows) // as below, for each
	case r.Operation == "delete" || r.Operation == "run":
		if r.Workflow != nil {
			return "", "", bad("%s takes no workflow", r.Operation)
		}
	default:
		if r.Workflow != nil {
			// Version and defaults belong to the proposed state. Keep the caller's
			// request intact if File rolls back for a bot's check before asking.
			target := *r.Workflow
			r.Workflow = &target
		}
		if err := checkProposedWorkflow(r.Workflow); err != nil {
			return "", "", err
		}
	}
	var id, botID string
	err := func() error { // what follows is one transaction, tx, of the caller's
		// Use the same lock order as decisions, including replacement withdrawal.
		if err := lockWorkflowAccount(ctx, tx, account); err != nil {
			return err
		}
		if err := filingStillAsks(ctx, tx, account, r, e.BotProposals, e.Now()); err != nil {
			return err
		}
		var b, p []byte
		var deps []resolvedDep
		if isPost {
			var err error
			if p, err = e.PostProposals.PreparePostTx(ctx, tx, account, r.Post); err != nil {
				return err
			}
			// Not null: a server from before channel_post finds it stale, rather than making a workflow of it.
			b = []byte("{}")
		} else if IsTargetOperation(r.Operation) {
			var err error
			if botID, b, p, err = e.prepareTargetTx(ctx, tx, account, r); err != nil {
				return err
			}
		} else if IsGroupOperation(r.Operation) {
			before, proposed, err := prepareGroupTx(ctx, tx, account, r, e.ScheduleProposals, false)
			if err != nil {
				return err
			}
			b, _ = json.Marshal(before)
			p, _ = json.Marshal(proposed)
		} else {
			var before *WorkflowState
			if r.Operation != "create" {
				var err error
				before, err = workflowState(ctx, tx, account, r.WorkflowID)
				if err != nil {
					return err
				}
				if before.Deleted || (r.BaseVersion != 0 && before.Version != r.BaseVersion) {
					return conflict("workflow changed; read its latest state and propose again")
				}
			}
			// Store the exact target, including automatic revision/default changes.
			switch r.Operation {
			case "create":
				if err := checkProposedDefinitionTx(ctx, tx, account, "", r.Workflow.Definition); err != nil {
					return err
				}
				r.Workflow.Version = 1
			case "update":
				if err := checkWorkflowUpdateTx(ctx, tx, account, r.WorkflowID, before, r.Workflow); err != nil {
					return err
				}
			case "delete":
				copy := *before
				r.Workflow = &copy
				r.Workflow.Deleted, r.Workflow.IsDefault = true, false
			case "run": // The reviewed workflow is unchanged; approval refuses drift from it.
				if before.Definition.IsV2() {
					// A V2 run is checked as it will start (startContainerRunTx): any container host
					// of the pool, and its repository's URL rather than a host's directory.
					if err := checkV2RunProposal(ctx, tx, account, before.Definition.normalized(), &r); err != nil {
						return err
					}
					copy := *before
					r.Workflow = &copy
					break
				}
				if before.Definition.Host == "" {
					return bad("workflow must name a host before proposing a run")
				}
				if err := ownsHost(ctx, tx, account, before.Definition.Host); err != nil {
					return err
				}
				if r.Host == HostAuto {
					// Placed when approved: the run's repository must be on some host of the account's.
					norm := before.Definition.normalized()
					required, _, err := placementRepos(norm, r.Input, r.Repo)
					if err != nil {
						return err
					}
					if len(r.DependsOn) == 0 {
						for _, repo := range required {
							has, err := RepoReportedFor(ctx, tx, account, HostAuto, repo.dir)
							if err != nil {
								return err
							}
							if !has {
								return bad("host auto: no host of this account's reports the repository %s", repo.dir)
							}
						}
					}
				} else if r.Host != "" {
					if err := ownsHost(ctx, tx, account, r.Host); err != nil {
						return err
					}
					if len(r.DependsOn) == 0 && r.Host != before.Definition.Host {
						if err := hasFixedDirectory(ctx, tx, account, before.Definition.normalized(), r.Host); err != nil {
							return err
						}
					}
				}
				if r.Repo != "" {
					norm := before.Definition.normalized()
					if norm.Project.Mode == ProjectMap {
						return bad("mapped project workflows do not accept an explicit repo")
					}
					if norm.Project.Mode == ProjectMatch && len(r.DependsOn) == 0 && r.Host != HostAuto {
						targetHost := before.Definition.Host
						if r.Host != "" {
							targetHost = r.Host
						}
						_, has, err := namedRepoOn(ctx, tx, account, targetHost, before.Definition.Host, r.Repo)
						if err != nil {
							return err
						}
						if !has {
							hint, err := ReportedReposHint(ctx, tx, targetHost, r.Repo)
							if err != nil {
								return err
							}
							return bad("host %s has not reported the repository %s%s", targetHost, r.Repo, hint)
						}
					}
				}
				copy := *before
				r.Workflow = &copy
			}
			if len(r.DependsOn) > 0 {
				var err error
				deps, err = resolveDependencies(ctx, tx, account, r.DependsOn, r.DependencyCondition)
				if err != nil {
					return err
				}
			}
			b, _ = json.Marshal(before)
			p, _ = json.Marshal(r.Workflow)
		}
		slotsJSON := []byte("[]")
		if len(r.SecretSlots) > 0 {
			slotsJSON, _ = json.Marshal(r.SecretSlots)
		}
		if r.ReplacesID != "" {
			if err := e.withdrawTx(ctx, tx, account, proposer, r.ReplacesID, "Replaced: "+r.Summary, true); err != nil {
				return err
			}
		}
		var ownerBotID, ownerBotSlug string
		if r.Operation == "run" {
			var oerr error
			sessionBot, _ := ownerBotFrom(ctx)
			if sessionBot == "" {
				sessionBot = filingBotOf(ctx)
			}
			ownerBotID, ownerBotSlug, oerr = resolveBotOwnerTx(ctx, tx, account, sessionBot, filedByAgent, r.ProposedBy, proposer)
			if oerr != nil {
				return oerr
			}
		}
		if err := tx.QueryRow(ctx, `INSERT INTO workflow_proposals(account_id,proposer,operation,workflow_id,summary,before_state,proposed_state,created_at,expires_at,proposed_by,run_id,replaces_id,input,host,repo,secret_slots,filed_by_agent_id,bot_id,owner_bot_id,owner_bot_slug,reason,filed_by_bot_id,object_id)
   VALUES($1,$2,$3,NULLIF($4,'')::uuid,$5,$6,$7,$8::timestamptz,$8::timestamptz+interval '7 days',$9,$10,NULLIF($11,'')::uuid,$12,$13,$14,$15,$16,NULLIF($17,'')::uuid,NULLIF($18,'')::uuid,$19,$20,NULLIF($21,'')::uuid,$22) RETURNING id::text`, account, proposer, r.Operation, r.WorkflowID, r.Summary, b, p, e.Now(), r.ProposedBy, r.RunID, r.ReplacesID, r.Input, r.Host, r.Repo, slotsJSON, filedByAgent, botID, ownerBotID, ownerBotSlug, r.Reason, filedByBot, targetObjectID(r.Operation, b)).Scan(&id); err != nil {
			return err
		}
		if len(deps) > 0 {
			if err := checkNoDependencyCycle(ctx, tx, account, "proposal", id, deps); err != nil {
				return err
			}
			if err := insertProposalDependenciesTx(ctx, tx, account, id, deps, e.Now()); err != nil {
				return err
			}
		}
		if r.Operation == "run" {
			if err := e.routeProposalTx(ctx, tx, account, id, r.OwnerNeed); err != nil {
				return err
			}
		}
		filed := map[string]any{"operation": r.Operation}
		if IsScheduleAction(r.Operation) {
			filed = actionDetails(id, r, proposer)
		}
		for key, about := range map[string]string{"workflow_id": r.WorkflowID, "bot_id": botID, "replaces_id": r.ReplacesID} {
			if about != "" {
				filed[key] = about
			}
		}
		return e.auditProposal(ctx, tx, account, id, "created", filed)
	}()
	return id, botID, err
}

// Decide serializes on the proposal and workflow. The before/after comparison includes
// metadata and default state as well as the definition, so undo cannot overwrite later work.
func (e *Engine) Decide(ctx context.Context, account int64, id, action string) error {
	return e.DecideWithReason(ctx, account, id, action, "")
}

// DecideWithReason is Decide with an optional reason recorded when action is "reject".
func (e *Engine) DecideWithReason(ctx context.Context, account int64, id, action, reason string) error {
	return e.DecideWithSecrets(ctx, account, "", id, action, reason, nil)
}

// DecideWithSecrets is DecideWithReason with optional encrypted secrets attached at approval of a
// run proposal. Secrets are only allowed when action == "approve" on an operation == "run" proposal.
func (e *Engine) DecideWithSecrets(ctx context.Context, account int64, actorUsername, id, action, reason string, secrets []LaunchSecretSubmission) error {
	// An agent or bot must pass ApproveProposalWithAgentToken's scope, ownership
	// and recorded-filer checks. A verified panel acts as the human reader.
	switch audit.ActorFrom(ctx).Kind {
	case audit.ActorBrowser, audit.ActorServer:
	default:
		return forbidden("only the owner can decide a proposal here")
	}
	var after func(context.Context)
	var refusal error
	err := e.CheckingRepository(ctx, func(ctx context.Context) error {
		var err error
		after, refusal, err = e.decideOn(ctx, e.p, account, actorUsername, id, action, reason, secrets)
		return err
	})
	if err != nil {
		return err
	}
	together, _ := ctx.Value(decidedTogetherKey{}).(bool)
	// the decision has committed; the owner's answer need not wait for what follows it
	e.afterCommit(ctx, func(ctx context.Context) {
		after(ctx)
		if !together {
			e.TellAskersBestEffort(ctx)
		}
	})
	return refusal
}

// decisionDB is where a decision begins its transaction: the pool, or one it is a part of.
type decisionDB interface {
	Begin(ctx context.Context) (pgx.Tx, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// decideOn decides one proposal in a transaction begun on db. after is for once that has committed.
// refusal is why it was not decided when saying so (it expired, or is stale) is itself to be kept.
func (e *Engine) decideOn(ctx context.Context, db decisionDB, account int64, actorUsername, id, action, reason string, secrets []LaunchSecretSubmission) (after func(context.Context), refusal, err error) {
	if !uuidRe.MatchString(id) {
		return nil, nil, ErrNotFound
	}
	reason = strings.TrimSpace(reason)
	if action == "reject" {
		if strings.ContainsRune(reason, 0) {
			return nil, nil, bad("reject reason cannot contain a NUL character")
		}
		if len(reason) > 2000 {
			return nil, nil, bad("reject reason is longer than 2000 bytes")
		}
	} else if reason != "" {
		return nil, nil, bad("reason is only valid when rejecting a proposal")
	}
	if len(secrets) > 0 && action != "approve" {
		return nil, nil, bad("secrets can only be attached when approving a run proposal")
	}
	secrets, err = validateLaunchSecrets(secrets)
	if err != nil {
		return nil, nil, err
	}
	if len(secrets) > 0 && e.SecretBox == nil {
		return nil, nil, ErrSecretsNotConfigured
	}
	// Approving a run proposal starts the run exactly as a direct start does, so a workflow whose
	// project map uses treeSource needs its outline verified against Git first. That waits on the
	// host, so it happens here, before the transaction takes any locks. Its refusal is held until
	// the transaction has ruled out an expired or stale proposal, which keep their own outcome.
	var verifyErr error
	if action == "approve" {
		var operation, input, host, repo string
		var wid *string
		err := db.QueryRow(ctx, "SELECT operation,workflow_id::text,input,host,repo FROM workflow_proposals WHERE id=$1 AND account_id=$2 AND status='pending'",
			id, account).Scan(&operation, &wid, &input, &host, &repo)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, nil, err
		}
		if err == nil && operation == "run" && wid != nil {
			var hasDeps bool
			_ = db.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM workflow_proposal_dependencies WHERE proposal_id=$1)", id).Scan(&hasDeps)
			if !hasDeps {
				var vt *verifiedTreeData
				vt, verifyErr = e.verifiedTree(ctx, account, *wid, input, host)
				ctx = withVerifiedTree(ctx, vt)
			}
			ctx = e.checkSetupRepository(ctx, account, *wid, input, repo)
		}
	}
	ctx, flushPushes := e.CollectPushes(ctx)
	posted := false
	err = pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		if err := lockGroupSchedulesTx(ctx, tx, account, id); err != nil {
			return err
		}
		if err := lockSessionsOfProposal(ctx, tx, account, "", id); err != nil {
			return err
		}
		// Account lock serializes proposal creates/restores and default restoration.
		if err := lockWorkflowAccount(ctx, tx, account); err != nil {
			return err
		}
		var status, operation, summary, input, host, repo, ownerBotID, ownerBotSlug string
		var wid, bid *string
		var before, proposed, after, secretSlotsJSON []byte
		var expired bool
		var rev int
		err := tx.QueryRow(ctx, `SELECT status,workflow_id::text,bot_id::text,before_state,proposed_state,after_state,expires_at <= $3,operation,summary,input,host,repo,secret_slots,revision,coalesce(owner_bot_id::text,''),owner_bot_slug
   FROM workflow_proposals WHERE id=$1 AND account_id=$2 FOR UPDATE`, id, account, e.Now()).Scan(&status, &wid, &bid, &before, &proposed, &after, &expired, &operation, &summary, &input, &host, &repo, &secretSlotsJSON, &rev, &ownerBotID, &ownerBotSlug)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if len(secrets) > 0 && operation != "run" {
			return bad("secrets can only be attached to run proposals")
		}
		set := func(s string) error {
			_, err := tx.Exec(ctx, "UPDATE workflow_proposals SET status=$2,decided_at=$3 WHERE id=$1", id, s, e.Now())
			return err
		}
		if action == "undo" {
			if operation == "run" {
				return conflict("run proposals cannot be undone; cancel the run separately")
			}
			if operation == ChannelPost {
				return conflict("a message posted in Channels cannot be undone; write in its topic instead")
			}
			if status != "applied" {
				return conflict("only an applied proposal can be undone")
			}
			if wantRev := expectedProposalRevisionOf(ctx); wantRev > 0 && rev != wantRev {
				return conflict("proposal changed (now revision %d, you reviewed revision %d); reload and review it again", rev, wantRev)
			}
		} else {
			if status != "pending" {
				return conflict("proposal is %s", status)
			}
			if expired {
				refusal = conflict("proposal expired; propose again")
				return set("expired")
			}
			if action == "reject" {
				if wantRev := expectedProposalRevisionOf(ctx); wantRev > 0 && rev != wantRev {
					return conflict("proposal changed (now revision %d, you reviewed revision %d); reload and review it again", rev, wantRev)
				}
				now := e.Now()
				decidedBy := ""
				if actorUsername != "" {
					decidedBy = "account:" + actorUsername
				}
				if _, err := tx.Exec(ctx, "UPDATE workflow_proposals SET status='rejected', decided_at=$2, reject_reason=$3, decided_by=$4 WHERE id=$1", id, now, reason, decidedBy); err != nil {
					return err
				}
				_, err := tx.Exec(ctx, `INSERT INTO workflow_proposal_events (proposal_id, account_id, kind, actor, reason, on_behalf_of, at, caller)
					VALUES ($1, $2, 'rejected', $3, $4, false, $5, $6)`, id, account, decidedBy, reason, now, audit.Caller(ctx))
				return err
			}
			if action != "approve" {
				return bad("unknown decision")
			}
			if wantRev := expectedProposalRevisionOf(ctx); wantRev > 0 && rev != wantRev {
				return conflict("proposal changed (now revision %d, you reviewed revision %d); reload and review it again", rev, wantRev)
			}
		}
		if IsScheduleAction(operation) {
			stale, err := e.decideScheduleTx(ctx, tx, account, actorUsername, id, operation, action, rev, before, after)
			if err != nil {
				return err
			}
			if stale {
				refusal = conflict("proposal is stale; schedule changed")
				return set("stale")
			}
			return nil
		}
		if IsTargetOperation(operation) {
			botID := ""
			if bid != nil {
				botID = *bid
			}
			actorName := "account:owner"
			if strings.TrimSpace(actorUsername) != "" {
				actorName = "account:" + strings.TrimSpace(actorUsername)
			}
			decidedBy := ""
			if actorUsername != "" {
				decidedBy = "account:" + actorUsername
			}
			now := e.Now()
			if action == "undo" {
				undoState, err := e.undoTargetTx(ctx, tx, account, actorName, operation, botID, before, after)
				if err != nil {
					return err
				}
				if _, err = tx.Exec(ctx, "UPDATE workflow_proposals SET status='undone',undo_state=$2,undone_at=$3 WHERE id=$1", id, undoState, now); err != nil {
					return err
				}
				_, err = tx.Exec(ctx, `INSERT INTO workflow_proposal_events (proposal_id, account_id, kind, actor, on_behalf_of, at, caller)
					VALUES ($1, $2, 'undone', $3, false, $4, $5)`, id, account, decidedBy, now, audit.Caller(ctx))
				return err
			}
			appliedBotID, afterState, stale, err := e.applyTargetTx(ctx, tx, account, actorName, operation, botID, before, proposed)
			if err != nil {
				return err
			}
			if stale {
				refusal = conflict("proposal is stale; %s changed", ProposalNoun(operation))
				return set("stale")
			}
			if _, err = tx.Exec(ctx, `UPDATE workflow_proposals SET status='applied',bot_id=NULLIF($2,'')::uuid,after_state=$3,decided_at=$4,
				approved_at=$4,approved_by=$5,decided_by=$5,object_id=$6 WHERE id=$1`, id, appliedBotID, afterState, now, decidedBy, targetObjectID(operation, afterState)); err != nil {
				return err
			}
			_, err = tx.Exec(ctx, `INSERT INTO workflow_proposal_events (proposal_id, account_id, kind, actor, revision, on_behalf_of, at, caller)
				VALUES ($1, $2, 'approved', $3, $4, false, $5, $6)`, id, account, decidedBy, rev, now, audit.Caller(ctx))
			return err
		}
		if operation == ChannelPost {
			stale, err := e.approvePostTx(ctx, tx, account, actorUsername, id, proposed, rev)
			if stale {
				refusal = conflict("proposal is stale; its channel or topic changed")
				return set("stale")
			}
			posted = err == nil
			return err
		}
		if IsGroupOperation(operation) {
			from, to := before, proposed
			if action == "undo" {
				from, to = after, before
			}
			state, changed, err := e.applyGroupTx(ctx, tx, account, actorUsername, operation, from, to)
			if err != nil {
				return err
			}
			now := e.Now()
			decidedBy := ""
			if actorUsername != "" {
				decidedBy = "account:" + actorUsername
			}
			if action == "undo" {
				if changed != "" {
					return conflict("%s %s changed after approval; cannot undo (nothing was changed)", groupNoun(operation), changed)
				}
				if _, err = tx.Exec(ctx, "UPDATE workflow_proposals SET status='undone',undo_state=$2,undone_at=$3 WHERE id=$1", id, state, now); err != nil {
					return err
				}
				_, err = tx.Exec(ctx, `INSERT INTO workflow_proposal_events (proposal_id, account_id, kind, actor, on_behalf_of, at, caller)
					VALUES ($1, $2, 'undone', $3, false, $4, $5)`, id, account, decidedBy, now, audit.Caller(ctx))
				return err
			}
			if changed != "" {
				refusal = conflict("proposal is stale; %s %s changed (nothing was changed)", groupNoun(operation), changed)
				return set("stale")
			}
			if _, err = tx.Exec(ctx, `UPDATE workflow_proposals SET status='applied',after_state=$2,decided_at=$3,
				approved_at=$3,approved_by=$4,decided_by=$4 WHERE id=$1`, id, state, now, decidedBy); err != nil {
				return err
			}
			_, err = tx.Exec(ctx, `INSERT INTO workflow_proposal_events (proposal_id, account_id, kind, actor, revision, on_behalf_of, at, caller)
				VALUES ($1, $2, 'approved', $3, $4, false, $5, $6)`, id, account, decidedBy, rev, now, audit.Caller(ctx))
			return err
		}
		var current, base, target *WorkflowState
		if wid != nil {
			current, err = workflowState(ctx, tx, account, *wid)
			if err != nil {
				return err
			}
		}
		if action == "undo" {
			if err = json.Unmarshal(after, &base); err != nil {
				return err
			}
			if err = json.Unmarshal(before, &target); err != nil {
				return err
			}
		} else {
			if err = json.Unmarshal(before, &base); err != nil {
				return err
			}
			if err = json.Unmarshal(proposed, &target); err != nil {
				return err
			}
		}
		if !reflect.DeepEqual(current, base) {
			if action == "undo" {
				return conflict("workflow changed after approval; cannot undo")
			}
			refusal = conflict("proposal is stale; workflow changed")
			return set("stale")
		}
		if operation == "run" {
			deps, err := loadProposalDependenciesTx(ctx, tx, account, id)
			if err != nil {
				return err
			}
			if len(deps) == 0 && verifyErr != nil {
				return verifyErr
			}
			var declaredSlots []SecretRequest
			if len(secretSlotsJSON) > 0 {
				if err := json.Unmarshal(secretSlotsJSON, &declaredSlots); err != nil {
					return err
				}
			}
			var launch *launchSecretsContext
			if len(declaredSlots) > 0 || len(secrets) > 0 {
				launch = &launchSecretsContext{
					Actor:       actorUsername,
					Summary:     summary,
					Slots:       declaredSlots,
					Submissions: secrets,
				}
			}
			runCtx := withOwnerBot(withProposal(WithInitialSummary(ctx, normalizeProposalSummary(summary)), id), ownerBotID, ownerBotSlug)
			run, err := e.startRunWithDepsAndSecretsTx(runCtx, tx, account, *wid, input, host, repo, time.Time{}, deps, launch)
			if err != nil {
				return err
			}
			state, _ := json.Marshal(current)
			now := e.Now()
			decidedBy := ""
			if actorUsername != "" {
				decidedBy = "account:" + actorUsername
			}
			if _, err := tx.Exec(ctx, "UPDATE workflow_proposals SET status='applied',after_state=$2,decided_at=$3,started_run_id=$4,approved_at=$3,approved_by=$5,decided_by=$5 WHERE id=$1", id, state, now, run, decidedBy); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO workflow_proposal_events (proposal_id, account_id, kind, actor, on_behalf_of, at, caller)
				VALUES ($1, $2, 'approved', $3, false, $4, $5)`, id, account, decidedBy, now, audit.Caller(ctx)); err != nil {
				return err
			}
			// Link any runs that were already waiting on this proposal to the newly created run.
			_, err = tx.Exec(ctx, `UPDATE workflow_run_dependencies SET depends_on_run_id = $2
				WHERE depends_on_proposal_id = $1 AND depends_on_run_id IS NULL`, id, run)
			return err
		}
		if target == nil { // Undo a create: retain history and definition.
			copy := *current
			target = &copy
			target.Deleted = true
			target.IsDefault = false
		}
		workflowID := ""
		if wid != nil {
			workflowID = *wid
		}
		workflowID, target, err = e.applyWorkflowState(ctx, tx, account, workflowID, current, target)
		if err != nil {
			return err
		}
		wid = &workflowID
		state, _ := json.Marshal(target)
		now := e.Now()
		decidedBy := ""
		if actorUsername != "" {
			decidedBy = "account:" + actorUsername
		}
		if action == "undo" {
			if _, err = tx.Exec(ctx, "UPDATE workflow_proposals SET status='undone',undo_state=$2,undone_at=$3 WHERE id=$1", id, state, now); err != nil {
				return err
			}
			_, err = tx.Exec(ctx, `INSERT INTO workflow_proposal_events (proposal_id, account_id, kind, actor, on_behalf_of, at, caller)
				VALUES ($1, $2, 'undone', $3, false, $4, $5)`, id, account, decidedBy, now, audit.Caller(ctx))
		} else {
			if _, err = tx.Exec(ctx, "UPDATE workflow_proposals SET status='applied',workflow_id=$2,after_state=$3,decided_at=$4,approved_at=$4,approved_by=$5,decided_by=$5 WHERE id=$1", id, *wid, state, now, decidedBy); err != nil {
				return err
			}
			_, err = tx.Exec(ctx, `INSERT INTO workflow_proposal_events (proposal_id, account_id, kind, actor, on_behalf_of, at, caller)
				VALUES ($1, $2, 'approved', $3, false, $4, $5)`, id, account, decidedBy, now, audit.Caller(ctx))
		}
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	// Only bot_update can run inside a group, so a post has committed here.
	if posted && e.Posted != nil {
		e.Posted() // the bots it wakes start now, not at the next tick
	}
	return func(ctx context.Context) {
		e.sendFailureAlertsBestEffort(ctx)
		e.sendDependencyAlertsBestEffort(ctx)
		e.reconcileDependenciesBestEffort(ctx)
		flushPushes()
	}, refusal, nil
}

// BotChange names one member of a group as it appears in the review panel.
type BotChange struct {
	ID, Name string
	Revision int
}

// BotChangeGroup returns the pending requests that make the same change as id.
func (e *Engine) BotChangeGroup(ctx context.Context, account int64, id string) ([]BotChange, error) {
	return botChangeGroup(ctx, e.p, account, id)
}

func botChangeGroup(ctx context.Context, db interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}, account int64, id string) ([]BotChange, error) {
	rows, err := db.Query(ctx, `SELECT m.proposal_id::text,m.bot_name,m.revision FROM bot_update_proposal_groups g
 JOIN bot_update_proposal_groups m ON m.account_id=g.account_id AND m.group_key=g.group_key
 WHERE g.account_id=$1 AND g.proposal_id=$2 ORDER BY lower(m.bot_name),m.created_at DESC,m.proposal_id`, account, id)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[BotChange])
}

// SeenProposal is a proposal and the revision of it that was read.
type SeenProposal struct {
	ID       string `json:"id"`
	Revision int    `json:"revision"`
}

// DecideBotChanges approves or rejects (action) all of the account's changes to bots that seen names, in one
// transaction, each only at the revision read. All of them are checked before the first is decided, and when
// one of them cannot be, for any reason, none is.
func (e *Engine) DecideBotChanges(ctx context.Context, account int64, actorUsername, action, reason string, group []BotChange, seen []SeenProposal) error {
	if audit.ActorFrom(ctx).Kind != audit.ActorBrowser {
		return forbidden("only the owner can decide a group of bot changes")
	}
	if action != "approve" && action != "reject" {
		return bad("unknown decision %q: want approve or reject", action)
	}
	if len(seen) == 0 || len(seen) > MaxBotsAtOnce {
		return bad("items: name 1 to %d requests", MaxBotsAtOnce)
	}
	ids := make([]string, 0, len(seen))
	for i, p := range seen {
		if !uuidRe.MatchString(p.ID) {
			return bad("items[%d]: %q is not a proposal id", i, p.ID)
		}
		if p.Revision <= 0 {
			return bad("items[%d]: say which revision was read", i)
		}
		if slices.Contains(ids, p.ID) {
			return bad("items[%d]: %s is listed twice", i, p.ID)
		}
		ids = append(ids, p.ID)
	}
	var done []func(context.Context)
	err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		if err := lockWorkflowAccount(ctx, tx, account); err != nil {
			return err
		}
		// Re-read the entire signed set, including unchecked members, after taking
		// the same account lock that serializes filings and revisions.
		current, err := botChangeGroup(ctx, tx, account, ids[0])
		if err != nil {
			return err
		}
		if len(current) < 2 || !slices.Equal(current, group) {
			return conflict("these requests changed; review them again")
		}
		for _, item := range seen {
			if !slices.ContainsFunc(group, func(member BotChange) bool { return member.ID == item.ID && member.Revision == item.Revision }) {
				return conflict("choose only requests in this group")
			}
		}
		names, err := e.checkBotChangesTx(ctx, tx, account, action, ids, seen)
		if err != nil {
			return err
		}
		// Record the set once, on the first decision in this transaction.
		// It stays identifiable after applied requests leave the pending view.
		first := ctx
		if actor := audit.ActorFrom(ctx); actor.Via == audit.ViaBotsChat {
			receipt := &audit.BotGroup{Selected: make(map[string]int, len(seen))}
			for _, m := range group {
				receipt.Members = append(receipt.Members, m.ID)
			}
			for _, p := range seen {
				receipt.Selected[p.ID] = p.Revision
			}
			actor.BotGroup = receipt
			first = audit.WithActor(ctx, actor)
		}
		for i, p := range seen {
			decisionCtx := ctx
			if i == 0 {
				decisionCtx = first
			}
			after, refusal, err := e.decideOn(WithExpectedProposalRevision(decisionCtx, p.Revision), tx, account, actorUsername, p.ID, action, reason, nil)
			if err == nil {
				err = refusal
			}
			var ref *Refusal
			if errors.As(err, &ref) && ref.Conflict {
				return conflict("%s: %s. Nothing was decided.", names[p.ID], ref.Msg)
			}
			if err != nil {
				return err
			}
			done = append(done, after)
		}
		return nil
	})
	if err != nil {
		return err
	}
	e.afterCommit(ctx, func(ctx context.Context) {
		for _, after := range done {
			after(ctx)
		}
		e.TellAskersBestEffort(ctx)
	})
	return nil
}

// checkBotChangesTx locks the proposals ids names and checks that action can decide every one of them as seen
// has it. It returns the names of their bots, by proposal, and changes nothing.
func (e *Engine) checkBotChangesTx(ctx context.Context, tx pgx.Tx, account int64, action string, ids []string, seen []SeenProposal) (map[string]string, error) {
	type change struct {
		ID, Name, Operation, Status, BotID string
		Revision                           int
		Expired                            bool
		Before, Proposed                   []byte
	}
	rows, err := tx.Query(ctx, `SELECT id::text, coalesce(before_state->>'name', proposed_state->>'name', 'a bot'), operation, status,
			coalesce(bot_id::text, ''), revision, expires_at <= $3, before_state, proposed_state FROM workflow_proposals
		WHERE account_id = $1 AND id = ANY($2::uuid[]) ORDER BY id FOR UPDATE`, account, ids, e.Now())
	if err != nil {
		return nil, err
	}
	changes, err := pgx.CollectRows(rows, pgx.RowToStructByPos[change])
	if err != nil {
		return nil, err
	}
	if len(changes) != len(ids) {
		return nil, ErrNotFound
	}
	names, bots := map[string]string{}, map[string]bool{}
	for _, c := range changes {
		names[c.ID] = c.Name
		if c.Operation != "bot_update" {
			return nil, bad("only changes to bots are decided together")
		}
	}
	if action == "approve" && e.BotProposals == nil {
		return nil, bad("bot proposals are not enabled on this server")
	}
	for _, c := range changes {
		no := ""
		want := seen[slices.IndexFunc(seen, func(p SeenProposal) bool { return p.ID == c.ID })].Revision
		switch {
		case c.Status != "pending":
			no = "proposal is " + c.Status
		case c.Expired:
			no = "proposal expired; propose again"
		case c.Revision != want:
			no = fmt.Sprintf("proposal changed (now revision %d, you reviewed revision %d); reload and review it again", c.Revision, want)
		case action == "approve" && bots[c.BotID]:
			no = "another request here changes the same bot"
		case action == "approve":
			stale, err := e.BotProposals.StaleUpdateTx(ctx, tx, account, c.BotID, c.Before, c.Proposed)
			if err != nil {
				return nil, err
			}
			if stale {
				no = "proposal is stale; bot changed"
			}
		}
		if no != "" {
			return nil, conflict("%s: %s. Nothing was decided.", c.Name, no)
		}
		bots[c.BotID] = true
	}
	return names, nil
}

// checkV2RunProposal checks a run proposal of V2 workflow d as its run will start
// (startContainerRunTx): its host and repo follow v2ProposalHostRepo, so the proposal shows, and
// its approval starts, the repository the secret broker will authorize. Its dependencies are
// resolved as any run proposal's are.
func checkV2RunProposal(ctx context.Context, tx pgx.Tx, account int64, d Definition, r *ProposalRequest) error {
	host, repo, err := v2ProposalHostRepo(ctx, tx, account, d, r.Host, r.Repo)
	if err != nil {
		return err
	}
	r.Host, r.Repo = host, repo
	return nil
}

// v2ProposalHostRepo is the host and repo a run proposal of V2 workflow d keeps, whether proposed,
// edited on its review page or prefilled: the host "" (the workflow's own, or any container host),
// auto, or one of the account's, with no V1 check that it reports a directory; the repo resolved
// to the URL its container clones (resolveV2Repo), and none on a fixed project.
func v2ProposalHostRepo(ctx context.Context, tx pgx.Tx, account int64, d Definition, host, repo string) (string, string, error) {
	host, repo = strings.TrimSpace(host), strings.TrimSpace(repo)
	if host == d.Host {
		host = "" // the workflow's own host is the default, not a choice
	}
	if host != "" && host != HostAuto {
		if !hostclient.ValidName(host) {
			return "", "", bad("%q is not a host's name", host)
		}
		if err := ownsHost(ctx, tx, account, host); err != nil {
			return "", "", err
		}
	}
	if repo == "" {
		return host, "", nil
	}
	switch d.Project.Mode {
	case ProjectMap:
		return "", "", bad("mapped project workflows do not accept an explicit repo")
	case ProjectFixed:
		return "", "", bad("this V2 workflow always works in %s: propose its run without a repo", d.Project.Directory)
	}
	clone, err := resolveV2Repo(ctx, tx, account, repo)
	if err != nil {
		return "", "", err
	}
	return host, clone, nil
}

// proposalV2Definition is the workflow definition a run proposal snapshotted (before_state) and
// whether it is V2: a V2 proposal's edits and prefills follow v2ProposalHostRepo.
func proposalV2Definition(ctx context.Context, tx pgx.Tx, proposalID string) (Definition, bool, error) {
	var raw []byte
	if err := tx.QueryRow(ctx, `SELECT coalesce(before_state->'definition', 'null'::jsonb) FROM workflow_proposals WHERE id = $1`,
		proposalID).Scan(&raw); err != nil {
		return Definition{}, false, err
	}
	var d Definition
	if err := json.Unmarshal(raw, &d); err != nil {
		return Definition{}, false, err
	}
	return d.normalized(), d.IsV2(), nil
}

// asPrefillRefusal is err as the prefill and proposal-edit routes answer it: a refusal is a 400
// with its reason.
func asPrefillRefusal(err error) error {
	var r *Refusal
	if errors.As(err, &r) {
		return prefillBad("%s", r.Msg)
	}
	return err
}
