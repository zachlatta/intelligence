package workflow

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Whether the owner is needed for a proposal that a bot is about to file (README, Bots: Check before asking).

// FilingKey names what r would propose, the same for the same thing.
func FilingKey(r ProposalRequest) string {
	r.Check, r.ProposedBy, r.RunID, r.Reason = "", "", "", ""
	if r.Operation == "run" {
		r.Summary = ""
	}
	b, _ := json.Marshal(r)
	sum := sha256.Sum256(b)
	return strings.TrimSpace(r.Operation+" "+r.WorkflowID+r.BotID+r.BotSlug) + " " + hex.EncodeToString(sum[:8])
}

// ReadFiling is whether the owner is needed for the proposal r that bot is about to file: not when its session covers it,
// when the same waits already, or when they turned the same down and have said nothing since. bots reads what a bot
// operation would change.
func ReadFiling(ctx context.Context, tx pgx.Tx, account int64, bot string, r ProposalRequest, bots BotProposalHandler, now time.Time) (LiveState, error) {
	if !IsBotOperation(r.Operation) || r.BotIDs == nil {
		return readFiling(ctx, tx, account, bot, r, bots, now)
	}
	refs := r.BotIDs
	r.BotIDs = nil
	var out LiveState
	var states, revisions, settled []string
	for _, ref := range refs {
		r.BotID = strings.TrimSpace(ref)
		l, err := readFiling(ctx, tx, account, bot, r, bots, now)
		if err != nil {
			return l, err
		}
		if l.Outcome != LiveAsk {
			settled = append(settled, r.BotID)
			out.Outcome = l.Outcome
		}
		out.Source, out.Scope = l.Source, r.Operation+" "+strings.Join(refs, ", ")
		states, revisions = append(states, r.BotID+": "+l.State), append(revisions, l.Revision)
	}
	out.State, out.Revision = strings.Join(states, ". "), strings.Join(revisions, ", ")
	if len(settled) == 0 {
		out.Outcome = LiveAsk
	} else if len(settled) < len(refs) {
		out.State += ". File it without " + strings.Join(settled, ", ")
	}
	return out, nil
}

func readFiling(ctx context.Context, tx pgx.Tx, account int64, bot string, r ProposalRequest, bots BotProposalHandler, now time.Time) (LiveState, error) {
	out := LiveState{Outcome: LiveAsk, Source: "workflow_proposal_status", Scope: strings.TrimSpace(r.Operation + " " + r.WorkflowID + r.ScheduleID + r.ModelGroupID + r.BotID + r.BotSlug + " " + r.RoutineID + r.Repo),
		State: "the same is not proposed already, nor turned down by the owner"}
	var deps []resolvedDep
	if r.Operation == "run" {
		out.Source = "workflow_proposal_status, workflow_proposal_dependencies, agent_approval_tokens"
		var err error
		if deps, err = resolveDependencies(ctx, tx, account, r.DependsOn, r.DependencyCondition); err != nil {
			return out, err
		}
		if deps, err = dependsNow(ctx, tx, deps); err != nil {
			return out, err
		}
		if uuidRe.MatchString(r.WorkflowID) && r.OwnerNeed == "" && r.Host == "" && len(r.SecretSlots) == 0 && launchable(deps) {
			session, err := grantCoversRunTx(ctx, tx, account, bot, r.WorkflowID, r.Repo, now)
			if err != nil {
				return out, err
			}
			if session != "" {
				out.Outcome, out.Revision, out.State = LiveDone, "session "+session, launchIt(session, deps)
				return out, nil
			}
		}
		out.State = "nothing covers it, and " + out.State
	}
	list, err := sameProposalsTx(ctx, tx, account, r, deps, bots, now)
	if err != nil || len(list) == 0 {
		return out, err
	}
	p := list[0]
	if p.status == "pending" {
		out.Outcome, out.Revision, out.State = LivePending, "pending "+p.id, "proposal "+p.id+" is the same and waits already"
		return out, nil
	}
	// The newest decision of the owner's counts: they approved it since, or turned it down.
	i := slices.IndexFunc(list, func(p sameProposal) bool { return p.byOwner || p.status != "rejected" })
	if i < 0 || list[i].status != "rejected" || list[i].decided == nil {
		return out, nil
	}
	p = list[i]
	spoke, err := ownerSpokeSinceTx(ctx, tx, account, bot, *p.decided)
	if err != nil {
		return out, err
	}
	out.Revision = "rejected " + p.id
	if !spoke {
		out.Outcome, out.State = LiveRefused, "the owner turned the same down in proposal "+p.id+" and has said nothing to you since"
		return out, nil
	}
	out.State = strings.Replace(out.State, ", nor turned down by the owner", "", 1) + reopened("proposal "+p.id, *p.decided)
	return out, nil
}

// sameProposal is one that proposes the same. A rejection by an agent's token or a bot is not the owner's; one of theirs
// need not name them.
type sameProposal struct {
	id, status string
	byOwner    bool
	decided    *time.Time
}

// sameProposalsTx are the account's proposals that would do what r would, those that wait first and then by when they were
// decided, newest first. Their words (summary, reason) make no difference.
func sameProposalsTx(ctx context.Context, tx pgx.Tx, account int64, r ProposalRequest, deps []resolvedDep, bots BotProposalHandler, now time.Time) ([]sameProposal, error) {
	botID, objectID, wanted, err := filingChange(ctx, tx, account, r, bots, now)
	if err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `SELECT id::text, effective_status, decided_agent_token_id IS NULL AND coalesce(decided_by, '') NOT LIKE 'bot:%', decided_at, before_state, proposed_state
		FROM workflow_proposal_status WHERE account_id = $1 AND operation = $2 AND coalesce(workflow_id::text, '') = CASE WHEN $2 = 'create' THEN coalesce(workflow_id::text, '') ELSE $3 END
		  AND coalesce(bot_id::text, '') = CASE WHEN $2 = 'bot_create' THEN coalesce(bot_id::text, '') ELSE $4 END AND id::text <> $5
		  AND object_id = CASE WHEN $2 IN ('bot_routine_create', 'model_group_create') THEN object_id ELSE $9 END
		  AND ($2 <> 'run' OR input = $6 AND coalesce(repo, '') = $7 AND coalesce(host, '') = $8)
		  AND effective_status IN ('pending', 'rejected', 'applied', 'undone') ORDER BY effective_status = 'pending' DESC, decided_at DESC NULLS LAST, created_at DESC LIMIT 200`,
		account, r.Operation, strings.ToLower(r.WorkflowID), botID, strings.ToLower(r.ReplacesID), r.Input, strings.TrimSpace(r.Repo), strings.TrimSpace(r.Host), objectID)
	if err != nil {
		return nil, err
	}
	type found struct {
		sameProposal
		before, proposed []byte
	}
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (found, error) {
		var f found
		return f, row.Scan(&f.id, &f.status, &f.byOwner, &f.decided, &f.before, &f.proposed)
	})
	if err != nil {
		return nil, err
	}
	var out []sameProposal
	for _, f := range list {
		switch r.Operation {
		case "run":
			theirs, err := proposalDepsTx(ctx, tx, f.id)
			if err != nil {
				return nil, err
			}
			if !slices.Equal(theirs, deps) {
				continue
			}
		case "delete", "bot_delete", "schedule_pause", "schedule_resume", "schedule_run", "schedule_delete": // there is one way to
		case ChannelPost:
			if !bytes.Equal(postChange(f.proposed), wanted) {
				continue
			}
		case OpWorkflowUpdate, OpScheduleUpdate:
			was, err := readGroupState(f.before)
			if err != nil {
				return nil, err
			}
			will, err := readGroupState(f.proposed)
			if err != nil {
				return nil, err
			}
			if !bytes.Equal(groupChange(was, will), wanted) {
				continue
			}
		default:
			if !bytes.Equal(changeOf(f.before, f.proposed), wanted) {
				continue
			}
		}
		out = append(out, f.sameProposal)
	}
	return out, nil
}

var errUndo = errors.New("undo")

// filingChange is the bot that r is about, its routine, model group or plan (targetObjectID), and what r would change (changeOf). Reading that locks its workflow or bot, for no longer than this.
func filingChange(ctx context.Context, tx pgx.Tx, account int64, r ProposalRequest, bots BotProposalHandler, now time.Time) (botID, objectID string, change []byte, err error) {
	err = pgx.BeginFunc(ctx, tx, func(sp pgx.Tx) error { // a savepoint, taken back: its locks go with it
		var before, proposed []byte
		switch {
		case r.Operation == ChannelPost:
			posts, ok := bots.(PostProposalHandler)
			if !ok {
				return bad("proposals to post in Channels are not enabled on this server")
			}
			snapshot, err := posts.PreparePostTx(ctx, sp, account, r.Post)
			if err != nil {
				return err
			}
			change = postChange(snapshot)
			return errUndo
		case IsGroupOperation(r.Operation):
			var err error
			if change, err = groupFiling(ctx, sp, account, r, bots); err != nil {
				return err
			}
			return errUndo
		case IsScheduleAction(r.Operation):
			objectID = strings.ToLower(r.ScheduleID)
			return errUndo
		case IsTargetOperation(r.Operation):
			if err := r.checkTarget(); err != nil {
				return err
			}
			e := &Engine{BotProposals: bots, Now: func() time.Time { return now }}
			var err error
			if botID, before, proposed, err = e.prepareTargetTx(ctx, sp, account, r); err != nil {
				return err
			}
			objectID = targetObjectID(r.Operation, before)
		case (r.Operation == "create" || r.Operation == "update") && r.Workflow != nil:
			if r.Operation == "update" && uuidRe.MatchString(r.WorkflowID) {
				was, err := workflowState(ctx, sp, account, r.WorkflowID)
				if err != nil {
					return err
				}
				before, _ = json.Marshal(was)
			}
			next := *r.Workflow
			next.Name, next.Description = strings.TrimSpace(next.Name), strings.TrimSpace(next.Description)
			proposed, _ = json.Marshal(next)
		}
		change = changeOf(before, proposed)
		return errUndo
	})
	if errors.Is(err, errUndo) {
		err = nil
	}
	return botID, objectID, change, err
}

// changeOf is what a proposal from before to proposed changes, in one form for the same change: each setting with its new
// value, and of a bot's files those written and those deleted. What follows from any change is left out.
func changeOf(before, proposed []byte) []byte {
	var was, will map[string]any
	_ = json.Unmarshal(before, &was)
	_ = json.Unmarshal(proposed, &will)
	out := map[string]any{}
	for _, key := range []string{"version", "revision", "isDefault", "updatedAt"} {
		delete(will, key)
	}
	for key, value := range will {
		a, _ := json.Marshal(was[key])
		b, _ := json.Marshal(value)
		if !bytes.Equal(a, b) {
			out[key] = value
		}
	}
	files, _ := will["files"].(map[string]any)
	if had, ok := was["files"].(map[string]any); ok {
		var gone []string
		for path := range had {
			if _, kept := files[path]; !kept {
				gone = append(gone, path)
			}
		}
		if slices.Sort(gone); len(gone) > 0 {
			out["deletedFiles"] = gone
		}
	}
	b, _ := json.Marshal(out)
	return b
}
