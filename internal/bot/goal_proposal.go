package bot

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// goalReviewTx keeps the assignment even if the proposal was decided between
// the checkpoint and turn settlement. An old decision cited for context does
// not hold up a new question.
func goalReviewTx(ctx context.Context, tx pgx.Tx, account int64, t Turn, text string) (string, error) {
	ids := proposalNoticeIDs("", text)
	if len(ids) == 0 {
		return "", nil
	}
	var id string
	err := tx.QueryRow(ctx, `SELECT p.id::text FROM workflow_proposals p
		JOIN workflow_proposal_routes r ON r.proposal_id=p.id AND r.revision=p.revision
		LEFT JOIN workflow_proposal_bot_waits w ON w.proposal_id=p.id
		WHERE p.account_id=$1 AND p.id=ANY($2::uuid[]) AND r.bot_id IS NOT NULL
		  AND (w.proposal_id IS NOT NULL OR (coalesce(p.decided_at,p.expires_at)>=$3
		    AND owner_request_outcome('proposal',p.id,0)<>''))
		ORDER BY w.due_at DESC NULLS LAST, p.id LIMIT 1`, account, ids, t.CreatedAt).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// advanceProposalGoals only revisits a pause made by a needs_input checkpoint.
// The pause identifies the proposal, the checkpoint keeps the question, and a
// later owner action supersedes the pause even within the same goal round.
func (e *Engine) advanceProposalGoals(ctx context.Context) error {
	rows, err := e.Store.DB.Query(ctx, `SELECT g.account_id, g.bot_id::text, g.id::text, p.id, p.turn_id::text, p.reason
		FROM bot_goals g JOIN bots b ON b.id=g.bot_id
		CROSS JOIN LATERAL (SELECT id, kind, decision, turn_id, reason FROM bot_goal_events
			WHERE goal_id=g.id ORDER BY id DESC LIMIT 1) p
		WHERE g.status='paused' AND g.pause_reason='proposal_review' AND b.status='active' AND b.deleted_at IS NULL
		  AND p.kind='paused' AND p.decision='needs_input' AND p.turn_id IS NOT NULL
		  AND NOT EXISTS (SELECT 1 FROM workflow_proposal_bot_waits w
			WHERE w.account_id=g.account_id AND w.proposal_id::text=p.reason)
		LIMIT $1`, engineBatch)
	if err != nil {
		return err
	}
	type review struct {
		Account        int64
		Bot, Goal      string
		Pause          int64
		Turn, Proposal string
	}
	reviews, err := pgx.CollectRows(rows, pgx.RowToStructByPos[review])
	if err != nil {
		return err
	}
	var errs []error
	for _, r := range reviews {
		err := e.inTx(ctx, func(tx pgx.Tx, now time.Time) ([]pending, error) {
			// Lock the request before the bot, as for delivery of its decision.
			if _, err := tx.Exec(ctx, `SELECT 1 FROM workflow_proposals WHERE id=$1 AND account_id=$2 FOR UPDATE`, r.Proposal, r.Account); err != nil {
				return nil, err
			}
			b, err := loadBot(ctx, tx, r.Account, r.Bot, true)
			if err != nil || b.Status != StatusActive {
				return nil, err
			}
			g, err := scanGoal(tx.QueryRow(ctx, `SELECT `+goalColumns+` FROM bot_goals WHERE id=$1 AND status='paused'
				AND (SELECT max(id) FROM bot_goal_events WHERE goal_id=$1)=$2 FOR UPDATE`, r.Goal, r.Pause))
			if errors.Is(err, ErrNotFound) {
				return nil, nil
			}
			if err != nil {
				return nil, err
			}
			var t Turn
			var reason, summary string
			err = tx.QueryRow(ctx, `SELECT t.id::text,t.replied,c.reason,c.summary FROM bot_turns t
				JOIN bot_goal_events c ON c.turn_id=t.id AND c.kind='checkpoint' AND c.goal_id=$2
				WHERE t.id=$1 ORDER BY c.id DESC LIMIT 1`, r.Turn, g.ID).Scan(&t.ID, &t.Replied, &reason, &summary)
			if err != nil {
				return nil, err
			}
			blocked := cmp.Or(strings.TrimSpace(reason), summary)
			if held, err := proposalNoticeHeldTx(ctx, tx, r.Account, r.Proposal, g.Title+"\n"+blocked); err != nil || held {
				return nil, err
			}
			var outcome string
			if err := tx.QueryRow(ctx, `SELECT owner_request_outcome('proposal',id,0) FROM workflow_proposals
				WHERE id=$1 AND account_id=$2`, r.Proposal, r.Account).Scan(&outcome); err != nil {
				return nil, err
			}
			if outcome == "" {
				return askGoalQuestionTx(ctx, tx, b, t, g, blocked, summary, now)
			}
			// No owner question or synthetic reply. Let the normal scheduler take
			// the next round with the decision, behind any other active goal.
			progress := postRequest{Kind: "proposal", ID: r.Proposal}.settledWords(outcome)
			if _, err := tx.Exec(ctx, `UPDATE bot_goals SET status='queued',pause_reason='',stall_count=0,
				last_progress=$2, updated_at=$3 WHERE id=$1`, g.ID, progress, now); err != nil {
				return nil, err
			}
			if err := insertGoalEventTx(ctx, tx, b.Account, g.ID, b.ID, t.ID, g.RoundCount, "resumed", "", true, "", progress, now); err != nil {
				return nil, err
			}
			return nil, publish(ctx, tx, b.Account, b.ID)
		})
		if err != nil {
			errs = append(errs, fmt.Errorf("goal %s proposal review: %w", r.Goal, err))
		}
	}
	return errors.Join(errs...)
}

// askGoalQuestionTx publishes an ordinary question or one handed back by a bot.
func askGoalQuestionTx(ctx context.Context, tx pgx.Tx, b Bot, t Turn, g Goal, blocked, summary string, now time.Time) ([]pending, error) {
	ask, err := goalAskTx(ctx, tx, b, t, g, now)
	if err != nil {
		return nil, err
	}
	posts := b.OwnerMain && g.ThreadID != b.DefaultThreadID
	if ask.unreadable && !posts {
		return nil, blockedGoalTx(ctx, tx, b, t, g, ask, blocked, now)
	}
	if ask.settled || ask.part && !ask.unreadable { // it goes on by itself, as after a decision, and asks for what is left
		progress := "The owner is not needed for it: " + ask.words()
		if ask.part {
			progress = "The owner was not asked, as part of it is settled. Check the rest, and ask only for that if they are still needed. " + ask.words()
		}
		progress = clipText(progress, maxGoalProgressBytes)
		if _, err := tx.Exec(ctx, `UPDATE bot_goals SET status='queued', round_count=$2, pause_reason='', stall_count=0, last_progress=$3, next_round_after=NULL, updated_at=$4 WHERE id=$1`,
			g.ID, g.RoundCount, progress, now); err != nil {
			return nil, err
		}
		if err := insertGoalEventTx(ctx, tx, b.Account, g.ID, b.ID, t.ID, g.RoundCount, "resumed", "", true, "", progress, now); err != nil {
			return nil, err
		}
		return nil, publish(ctx, tx, b.Account, b.ID)
	}
	if _, err := tx.Exec(ctx, `UPDATE bot_goals SET status='needs_input', round_count=$2, blocked_reason=$3,
		pause_reason='', next_round_after=NULL, updated_at=$4 WHERE id=$1`, g.ID, g.RoundCount, clipText(blocked, maxGoalProgressBytes), now); err != nil {
		return nil, err
	}
	if err := insertGoalEventTx(ctx, tx, b.Account, g.ID, g.BotID, t.ID, g.RoundCount, "needs_input", GoalDecisionNeedsInput, true, blocked, summary, now); err != nil {
		return nil, err
	}
	if !t.Replied || ask.unreadable {
		msg := fmt.Sprintf("Goal `%s` (**%s**) needs your input: %s", g.ID[:8], g.Title, blocked)
		if ask.unreadable {
			msg = fmt.Sprintf("Goal `%s` (**%s**) is blocked: what its question is about cannot be read now, so it is not asked yet. It is read again by itself.\n\n%s\nThe question: %s",
				g.ID[:8], g.Title, itemStates(ask.items), blocked)
		}
		if err := postGoalNoticeMessageTx(ctx, tx, b.Account, g, t.ID, msg, now); err != nil {
			return nil, err
		}
	}
	var p *pending
	if posts {
		behind, err := behindAnotherTx(ctx, tx, b, ask.items, "")
		if err != nil {
			return nil, err
		}
		p, err = goalAsksTx(ctx, tx, b, t, g, blocked, behind || ask.unreadable, now)
		if err == nil && ask.check != "" {
			_, err = tx.Exec(ctx, `UPDATE bot_owner_posts SET check_id = $2::uuid WHERE goal_id = $1::uuid AND check_id IS NULL AND reason = 'decision' AND status IN ('waiting', 'posted')`, g.ID, ask.check)
		}
		if err != nil {
			return nil, err
		}
	} else {
		if err := goalNoteTx(ctx, tx, b, g, "Needs your input on", blocked, now); err != nil {
			return nil, err
		}
		p, err = goalAlertTx(ctx, tx, b, t, g, b.Name+": needs your input", blocked, now)
		if err == nil {
			err = p.linkCardTx(ctx, tx, "goal", g.ID, "")
		}
	}
	if err != nil {
		return nil, err
	}
	return addPending(nil, p), publish(ctx, tx, b.Account, g.BotID)
}

// The turn's messages count as unread even when its notice is held back.
func goalAlertTx(ctx context.Context, tx pgx.Tx, b Bot, t Turn, g Goal, title, detail string, now time.Time) (*pending, error) {
	if _, err := tx.Exec(ctx, `UPDATE bot_turns SET asked_owner = true WHERE id = $1`, t.ID); err != nil {
		return nil, err
	}
	body := fmt.Sprintf("%s — %s", g.Title, oneLineText(clipText(detail, 240)))
	return turnNoticeTx(ctx, tx, b, t.ID, g.ThreadID, "bot_alert", title, body, now)
}
