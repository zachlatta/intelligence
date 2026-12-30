package workflow

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/audit"
)

// Proposals about something other than a workflow: a bot, a bot's routine, a model group or a provider's
// plan. Each has a state before and after, and is prepared, applied, undone and checked for being out of
// date here, whoever decides it: the owner, an agent token, or no one when it was approved in advance.

var scheduleActions = []string{"schedule_pause", "schedule_resume", "schedule_run", "schedule_delete"}

// targetOperations excludes workflow changes, runs and Channels posts, which have their own handlers.
var targetOperations = slices.Concat([]string{"bot_create", "bot_update", "bot_delete", "bot_unarchive",
	"bot_routine_create", "bot_routine_update", "bot_routine_delete",
	"model_group_create", "model_group_update", "model_group_delete", "plan_update"}, scheduleActions)

func IsScheduleAction(op string) bool {
	return slices.Contains(scheduleActions, op)
}

// IsTargetOperation reports whether op changes one non-workflow target.
func IsTargetOperation(op string) bool { return slices.Contains(targetOperations, op) }

// IsRoutineOperation reports whether op is about a bot's routine.
func IsRoutineOperation(op string) bool {
	return IsTargetOperation(op) && strings.HasPrefix(op, "bot_routine_")
}

// IsSettingsOperation reports whether op is about a model group or a provider's plan.
func IsSettingsOperation(op string) bool {
	return IsTargetOperation(op) && !strings.HasPrefix(op, "bot_") && !IsScheduleAction(op)
}

// IsBotOperation reports whether op is about a bot or one of its routines.
func IsBotOperation(op string) bool { return IsTargetOperation(op) && strings.HasPrefix(op, "bot_") }

// ProposalNoun is what op changes, in a word or two.
func ProposalNoun(op string) string {
	switch {
	case IsRoutineOperation(op):
		return "routine"
	case IsBotOperation(op):
		return "bot"
	case op == "plan_update":
		return "plan"
	case IsSettingsOperation(op):
		return "model group"
	case op == OpScheduleUpdate || IsScheduleAction(op):
		return "schedule"
	case op == ChannelPost:
		return "channel or topic"
	}
	return "workflow"
}

func given(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	return len(raw) > 0 && string(raw) != "null"
}

// checkTarget checks that r has the fields its operation takes, of those about routines, model groups and plans.
func (r ProposalRequest) checkTarget() error {
	op := r.Operation
	routine, group := IsRoutineOperation(op), strings.HasPrefix(op, "model_group_") && IsTargetOperation(op)
	if !routine && (r.RoutineID != "" || given(r.Routine)) {
		return bad("routineId and routine are only supported for bot_routine_create, bot_routine_update and bot_routine_delete proposals")
	}
	if IsScheduleAction(op) {
		if !uuidRe.MatchString(r.ScheduleID) || r.BaseRevision < 0 {
			return bad("%s requires scheduleId and accepts an optional baseRevision", op)
		}
	} else if r.ScheduleID != "" {
		return bad("scheduleId is only for a single schedule action")
	}
	if !group && (r.ModelGroupID != "" || r.BaseRevision != 0 && !IsScheduleAction(op) || r.ModelGroup != nil) {
		return bad("modelGroupId and modelGroup require a model group proposal. baseRevision is for model groups and schedule actions")
	}
	if op != "plan_update" && r.Plan != nil {
		return bad("plan is only supported for plan_update proposals")
	}
	switch {
	case routine:
		id, slug := strings.TrimSpace(r.BotID), strings.TrimSpace(r.BotSlug)
		switch {
		case id != "" && slug != "":
			return bad("give either botId or botSlug, not both")
		case id == "" && slug == "":
			return bad("botId or botSlug is required for %s", op)
		case given(r.Bot) || r.BaseUpdatedAt != "":
			return bad("%s takes routine, not bot or baseUpdatedAt", op)
		case op == "bot_routine_create" && r.RoutineID != "":
			return bad("bot_routine_create takes no routineId")
		case op != "bot_routine_create" && strings.TrimSpace(r.RoutineID) == "":
			return bad("routineId is required for %s", op)
		case op == "bot_routine_delete" && given(r.Routine):
			return bad("bot_routine_delete takes no routine")
		case op != "bot_routine_delete" && !given(r.Routine):
			return bad("routine is required for %s", op)
		}
	case group:
		switch {
		case r.BaseRevision < 0:
			return bad("baseRevision is the group's model_groups.revision")
		case op == "model_group_create" && (r.ModelGroupID != "" || r.BaseRevision != 0):
			return bad("model_group_create takes no modelGroupId or baseRevision")
		case op != "model_group_create" && strings.TrimSpace(r.ModelGroupID) == "":
			return bad("modelGroupId is required for %s: the group's id or token", op)
		case op == "model_group_delete" && r.ModelGroup != nil:
			return bad("model_group_delete takes no modelGroup")
		case op != "model_group_delete" && r.ModelGroup == nil:
			return bad("modelGroup is required for %s", op)
		}
	case op == "plan_update":
		if r.Plan == nil {
			return bad("plan is required for plan_update: {provider, enabled}")
		}
		if r.Plan.Enabled == nil {
			return bad("plan.enabled is required for plan_update: true or false")
		}
	}
	return nil
}

// targetObjectID is workflow_proposals.object_id of a proposal of op with state (before or after it).
func targetObjectID(op string, state []byte) string {
	if !IsRoutineOperation(op) && !IsSettingsOperation(op) && !IsScheduleAction(op) {
		return ""
	}
	var s struct{ ID, Provider string }
	if json.Unmarshal(state, &s) != nil {
		return ""
	}
	return cmp.Or(s.ID, s.Provider)
}

var errNoBotProposals = bad("bot proposals are not enabled on this server")

// prepareTargetTx validates r and is the bot it is about, if any, and the states before and after.
func (e *Engine) prepareTargetTx(ctx context.Context, tx pgx.Tx, account int64, r ProposalRequest) (string, []byte, []byte, error) {
	if IsScheduleAction(r.Operation) {
		if e.ScheduleProposals == nil {
			return "", nil, nil, bad("schedule proposals are not enabled on this server")
		}
		before, proposed, err := e.ScheduleProposals.PrepareActionTx(ctx, tx, account, r)
		return "", before, proposed, err
	}
	if IsSettingsOperation(r.Operation) {
		before, proposed, err := e.prepareSettingsTx(ctx, tx, account, r)
		return "", before, proposed, err
	}
	if e.BotProposals == nil {
		return "", nil, nil, errNoBotProposals
	}
	bot := cmp.Or(strings.TrimSpace(r.BotID), strings.TrimSpace(r.BotSlug))
	if IsRoutineOperation(r.Operation) {
		return e.BotProposals.PrepareRoutineProposalTx(ctx, tx, account, r.Operation, bot, strings.TrimSpace(r.RoutineID), r.Routine)
	}
	return e.BotProposals.PrepareProposalTx(ctx, tx, account, r.Operation, bot, strings.TrimSpace(r.BaseUpdatedAt), r.Bot)
}

// applyTargetTx makes the change, unless what it is about changed since (stale).
func (e *Engine) applyTargetTx(ctx context.Context, tx pgx.Tx, account int64, actor, op, botID string, before, proposed []byte) (appliedBotID string, after []byte, stale bool, err error) {
	if IsSettingsOperation(op) {
		after, stale, err = e.applySettingsTx(ctx, tx, account, op, before, proposed)
		return "", after, stale, err
	}
	if e.BotProposals == nil {
		return "", nil, false, errNoBotProposals
	}
	return e.BotProposals.ApplyProposalTx(ctx, tx, account, actor, op, botID, before, proposed)
}

func (e *Engine) undoTargetTx(ctx context.Context, tx pgx.Tx, account int64, actor, op, botID string, before, after []byte) ([]byte, error) {
	if IsSettingsOperation(op) {
		return e.undoSettingsTx(ctx, tx, account, op, before, after)
	}
	if e.BotProposals == nil {
		return nil, errNoBotProposals
	}
	return e.BotProposals.UndoProposalTx(ctx, tx, account, actor, op, botID, before, after)
}

func (e *Engine) targetFreshTx(ctx context.Context, tx pgx.Tx, account int64, op, botID string, before []byte) (bool, error) {
	if IsScheduleAction(op) {
		if e.ScheduleProposals == nil {
			return false, bad("schedule proposals are not enabled on this server")
		}
		return e.ScheduleProposals.ActionFreshTx(ctx, tx, account, op, before)
	}
	if IsSettingsOperation(op) {
		return e.settingsFreshTx(ctx, tx, account, op, before)
	}
	if e.BotProposals == nil {
		return false, errNoBotProposals
	}
	return e.BotProposals.CheckProposalFreshTx(ctx, tx, account, op, botID, before)
}

// OwnRoutineChange is what a bot did to one of its own routines in its turn, which every bot may without asking.
// It is on record as a proposal with pre_approval own_routine.
type OwnRoutineChange struct {
	Account            int64
	Operation, Summary string
	BotID, BotSlug     string
	Host               string // whose key the request came with
	TurnID, AgentID    string // the turn, and its agent
	Before, After      []byte
	At                 time.Time
}

// RecordOwnRoutineTx records p, which was made in tx, as a proposal that was filed, approved and applied at once.
func RecordOwnRoutineTx(ctx context.Context, tx pgx.Tx, p OwnRoutineChange) error {
	var id string
	if err := tx.QueryRow(ctx, `INSERT INTO workflow_proposals (account_id, proposer, operation, summary, before_state, proposed_state, created_at, expires_at,
			proposed_by, filed_by_agent_id, bot_id, object_id, owner_bot_id, owner_bot_slug, filed_by_bot_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7::timestamptz, $7::timestamptz + interval '7 days', $8, $9, $10, $11, $10, $12, $10) RETURNING id::text`,
		p.Account, "host:"+p.Host, p.Operation, p.Summary, p.Before, p.After, p.At, "bot:"+p.BotSlug+" (turn "+p.TurnID+")", p.AgentID, p.BotID,
		targetObjectID(p.Operation, p.After), p.BotSlug).Scan(&id); err != nil {
		return err
	}
	return settleOwnRoutineTx(ctx, tx, id, p)
}

// settleOwnRoutineTx marks pending proposal id applied as p was. Its asker is not told: it knows.
func settleOwnRoutineTx(ctx context.Context, tx pgx.Tx, id string, p OwnRoutineChange) error {
	by := "bot:" + p.BotSlug
	if _, err := tx.Exec(ctx, `UPDATE workflow_proposals SET status = 'applied', after_state = $2, decided_at = $3, approved_at = $3, approved_by = $4, decided_by = $4,
			decided_agent_id = $5, asker_told_at = $3, pre_approval = 'own_routine', object_id = $6 WHERE id = $1`,
		id, p.After, p.At, by, p.AgentID, targetObjectID(p.Operation, p.After)); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `INSERT INTO workflow_proposal_events (proposal_id, account_id, kind, actor, actor_agent_id, bot_id, bot_turn_id, revision, reason, on_behalf_of, at, caller)
		VALUES ($1, $2, 'approved', $3, $4, $5, $6, 1, 'Approved in advance: a bot may change its own routines', true, $7, $8)`,
		id, p.Account, by, p.AgentID, nullableUUID(p.BotID), nullableUUID(p.TurnID), p.At, audit.Caller(ctx))
	return err
}

// postsToMainChanges reports whether a proposal of op would choose what reaches a bot's main chat. The owner does,
// or a token with bot_edit; nothing else that approves a proposal may.
func postsToMainChanges(op string, before, proposed []byte) (bool, error) {
	if !IsRoutineOperation(op) || op == "bot_routine_delete" {
		return false, nil
	}
	var was, will struct {
		PostsToMain bool `json:"postsToMain"`
	}
	err := errors.Join(json.Unmarshal(before, &was), json.Unmarshal(proposed, &will))
	return was.PostsToMain != will.PostsToMain, err
}

type routineTurnKey struct{}

// RoutineTurnOf is the bot's turn that a routine is made in, by a proposal that was applied with ctx as its own; else "".
func RoutineTurnOf(ctx context.Context) string {
	id, _ := ctx.Value(routineTurnKey{}).(string)
	return id
}

// applyOwnRoutineTx applies proposal id, just filed in tx, when it is a bot's change to its own routine: the request
// showed the key of a live turn of that very bot on host. An agent's name in it is no proof: all agents of a host share
// the host's key. What only the owner chooses, that a routine posts to the main chat, waits for them.
func (e *Engine) applyOwnRoutineTx(ctx context.Context, tx pgx.Tx, account int64, host, id string) (bool, error) {
	filed, err := lockProposalTx(ctx, tx, account, id, e.Now())
	if err != nil || filed.bid == nil || host == "" {
		return false, err
	}
	if owners, err := postsToMainChanges(filed.op, filed.before, filed.proposed); err != nil || owners {
		return false, err
	}
	p := OwnRoutineChange{Account: account, Operation: filed.op, BotID: *filed.bid, TurnID: provenTurnOf(ctx), At: e.Now()}
	err = tx.QueryRow(ctx, `SELECT t.agent_id, b.slug FROM bot_turns t JOIN bots b ON b.id = t.bot_id
		WHERE t.id = $1 AND t.account_id = $2 AND t.bot_id = $3 AND t.host = $4 AND t.status IN ('starting', 'running') AND t.kind <> 'reflect'`,
		p.TurnID, account, p.BotID, host).Scan(&p.AgentID, &p.BotSlug)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	ctx = context.WithValue(audit.WithActor(ctx, audit.Actor{Kind: audit.ActorBotTurn, ID: p.TurnID}), routineTurnKey{}, p.TurnID)
	_, after, stale, err := e.applyTargetTx(ctx, tx, account, "turn:"+p.TurnID, p.Operation, p.BotID, filed.before, filed.proposed)
	if err != nil {
		return false, err
	}
	if stale {
		return false, conflict("%s changed; read its latest state and propose again", ProposalNoun(p.Operation))
	}
	p.After = after
	return true, settleOwnRoutineTx(ctx, tx, id, p)
}
