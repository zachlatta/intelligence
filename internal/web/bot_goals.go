package web

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/bot"
)

type botGoalListResponse struct {
	Goals []bot.Goal `json:"goals"`
}

type botGoalDetailResponse struct {
	Goal   bot.Goal        `json:"goal"`
	Events []bot.GoalEvent `json:"events"`
}

type botGoalActionRequest struct {
	Reason  string `json:"reason"`
	Preempt bool   `json:"preempt"`
}

type botGoalOp struct {
	Op           string  `json:"op"`
	ID           string  `json:"id"`
	Status       string  `json:"status"`
	Limit        int     `json:"limit"`
	Title        *string `json:"title"`
	Objective    *string `json:"objective"`
	Criteria     *string `json:"criteria"`
	ThreadID     string  `json:"threadId"`
	MaxRounds    *int    `json:"maxRounds"`
	StallLimit   *int    `json:"stallLimit"`
	Decision     string  `json:"decision"`
	Progress     string  `json:"progress"`
	MadeProgress *bool   `json:"madeProgress"`
	Reason       string  `json:"reason"`
	Preempt      bool    `json:"preempt"`
}

// resolveBotIDForViewer resolves a bot slug or UUID through the viewer's read-only RLS pool.
func resolveBotIDForViewer(r *http.Request, v viewer, ref string) (string, bool, error) {
	ref = strings.TrimSpace(ref)
	cond := "slug = $1 AND deleted_at IS NULL"
	if botIDRe.MatchString(ref) {
		cond = "id = $1::uuid"
	} else if !botSlugRe.MatchString(ref) {
		return "", false, nil
	}
	var id string
	err := v.pool.QueryRow(r.Context(), `SELECT id::text FROM bots WHERE `+cond+` ORDER BY deleted_at NULLS FIRST LIMIT 1`, ref).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	return id, err == nil, err
}

func readGoalsForViewer(r *http.Request, v viewer, botID, statusFilter string, limit int) ([]bot.Goal, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	cond := ""
	args := []any{botID}
	switch strings.TrimSpace(statusFilter) {
	case "", "all":
	case "open":
		cond = " AND status IN ('queued', 'active', 'auditing', 'needs_input', 'paused')"
	case bot.GoalQueued, bot.GoalActive, bot.GoalAuditing, bot.GoalNeedsInput, bot.GoalPaused, bot.GoalCompleted, bot.GoalCanceled:
		cond = " AND status = $2"
		args = append(args, strings.TrimSpace(statusFilter))
	default:
		return nil, &bot.Error{Status: http.StatusBadRequest, Msg: "unknown goal status filter"}
	}
	args = append(args, limit)
	limArg := "$" + strconv.Itoa(len(args))
	rows, err := v.pool.Query(r.Context(), `SELECT id::text, account_id, bot_id::text, thread_id::text, title, objective, criteria, status,
			created_by, created_by_bot_id::text, source_turn_id::text, source_routine_id::text,
			round_count, max_rounds, stall_count, stall_limit, audit_done, tokens_used, elapsed_ms,
			last_progress, blocked_reason, pause_reason, audit_summary, next_round_after,
			created_at, updated_at, completed_at
		FROM bot_goals WHERE bot_id = $1::uuid`+cond+`
		ORDER BY CASE status
			WHEN 'active' THEN 0
			WHEN 'auditing' THEN 1
			WHEN 'needs_input' THEN 2
			WHEN 'queued' THEN 3
			WHEN 'paused' THEN 4
			ELSE 5
		END,
		CASE WHEN status = 'queued' THEN extract(epoch FROM created_at) ELSE -extract(epoch FROM updated_at) END
		LIMIT `+limArg, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []bot.Goal{}
	for rows.Next() {
		var g bot.Goal
		if err := rows.Scan(
			&g.ID, &g.Account, &g.BotID, &g.ThreadID, &g.Title, &g.Objective, &g.Criteria, &g.Status,
			&g.CreatedBy, &g.CreatedByBotID, &g.SourceTurnID, &g.SourceRoutineID,
			&g.RoundCount, &g.MaxRounds, &g.StallCount, &g.StallLimit, &g.AuditDone, &g.TokensUsed, &g.ElapsedMs,
			&g.LastProgress, &g.BlockedReason, &g.PauseReason, &g.AuditSummary, &g.NextRoundAfter,
			&g.CreatedAt, &g.UpdatedAt, &g.CompletedAt,
		); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// listBotGoals: GET /api/bots/{id}/goals?status=open|all|...
func (a *app) listBotGoals(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		botID, ok, err := resolveBotIDForViewer(r, v, r.PathValue("id"))
		if err != nil {
			botAnswer(w, err)
			return
		}
		if !ok {
			workflowMessage(w, http.StatusNotFound, "not found")
			return
		}
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		goals, err := readGoalsForViewer(r, v, botID, r.URL.Query().Get("status"), limit)
		if err != nil {
			botAnswer(w, err)
			return
		}
		botJSON(w, http.StatusOK, botGoalListResponse{Goals: goals})
	}
}

// getBotGoal: GET /api/bots/{id}/goals/{goalId}
func (a *app) getBotGoal(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		botID, ok, err := resolveBotIDForViewer(r, v, r.PathValue("id"))
		if err != nil {
			botAnswer(w, err)
			return
		}
		if !ok {
			workflowMessage(w, http.StatusNotFound, "not found")
			return
		}
		g, events, err := a.bots.GetGoal(r.Context(), v.acct.ID, botID, r.PathValue("goalId"))
		if err != nil {
			botAnswer(w, err)
			return
		}
		botJSON(w, http.StatusOK, botGoalDetailResponse{Goal: g, Events: events})
	}
}

// createBotGoal: POST /api/bots/{id}/goals
func (a *app) createBotGoal(account int64, actor bot.Actor) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in bot.CreateGoalInput
		if !decodeBot(w, r, &in) {
			return
		}
		g, err := a.bots.CreateGoal(r.Context(), account, actor, r.PathValue("id"), in)
		if err != nil {
			botAnswer(w, err)
			return
		}
		a.botEngine.Kick()
		botJSON(w, http.StatusCreated, g)
	}
}

// updateBotGoal: PATCH /api/bots/{id}/goals/{goalId}
func (a *app) updateBotGoal(account int64, actor bot.Actor) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in bot.UpdateGoalInput
		if !decodeBot(w, r, &in) {
			return
		}
		g, err := a.bots.UpdateGoal(r.Context(), account, actor, r.PathValue("id"), r.PathValue("goalId"), in)
		if err != nil {
			botAnswer(w, err)
			return
		}
		botJSON(w, http.StatusOK, g)
	}
}

// pauseBotGoal: POST /api/bots/{id}/goals/{goalId}/pause
func (a *app) pauseBotGoal(account int64, actor bot.Actor) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req botGoalActionRequest
		if r.ContentLength > 0 && !decodeBot(w, r, &req) {
			return
		}
		g, err := a.bots.PauseGoal(r.Context(), account, actor, r.PathValue("id"), r.PathValue("goalId"), req.Reason)
		if err != nil {
			botAnswer(w, err)
			return
		}
		botJSON(w, http.StatusOK, g)
	}
}

// resumeBotGoal: POST /api/bots/{id}/goals/{goalId}/resume
func (a *app) resumeBotGoal(account int64, actor bot.Actor) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req botGoalActionRequest
		if r.ContentLength > 0 && !decodeBot(w, r, &req) {
			return
		}
		g, err := a.bots.ResumeGoal(r.Context(), account, actor, r.PathValue("id"), r.PathValue("goalId"), req.Preempt)
		if err != nil {
			botAnswer(w, err)
			return
		}
		a.botEngine.Kick()
		botJSON(w, http.StatusOK, g)
	}
}

// cancelBotGoal: POST /api/bots/{id}/goals/{goalId}/cancel
func (a *app) cancelBotGoal(account int64, actor bot.Actor) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req botGoalActionRequest
		if r.ContentLength > 0 && !decodeBot(w, r, &req) {
			return
		}
		g, err := a.bots.CancelGoal(r.Context(), account, actor, r.PathValue("id"), r.PathValue("goalId"), req.Reason)
		if err != nil {
			botAnswer(w, err)
			return
		}
		a.botEngine.Kick()
		botJSON(w, http.StatusOK, g)
	}
}

// botTurnGoalsGet: GET /api/bot-turns/{id}/goals (?status=..., ?id=...)
func (a *app) botTurnGoalsGet(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		turnID := r.PathValue("id")
		if id := strings.TrimSpace(q.Get("id")); id != "" {
			g, events, err := a.bots.HostGetGoal(r.Context(), acct.ID, host, turnID, id)
			if err != nil {
				botAnswer(w, err)
				return
			}
			botJSON(w, http.StatusOK, botGoalDetailResponse{Goal: g, Events: events})
			return
		}
		limit, _ := strconv.Atoi(q.Get("limit"))
		goals, err := a.bots.HostGoals(r.Context(), acct.ID, host, turnID, q.Get("status"), limit)
		if err != nil {
			botAnswer(w, err)
			return
		}
		botJSON(w, http.StatusOK, botGoalListResponse{Goals: goals})
	}
}

// botTurnGoalsPost: POST /api/bot-turns/{id}/goals {"op": "list"|"show"|"create"|"checkpoint"|"update"|"pause"|"resume"|"cancel", ...}
func (a *app) botTurnGoalsPost(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var op botGoalOp
		if !decodeBot(w, r, &op) {
			return
		}
		ctx, turnID := r.Context(), r.PathValue("id")
		switch op.Op {
		case "list":
			goals, err := a.bots.HostGoals(ctx, acct.ID, host, turnID, op.Status, op.Limit)
			if err != nil {
				botAnswer(w, err)
				return
			}
			botJSON(w, http.StatusOK, botGoalListResponse{Goals: goals})
		case "show":
			g, events, err := a.bots.HostGetGoal(ctx, acct.ID, host, turnID, op.ID)
			if err != nil {
				botAnswer(w, err)
				return
			}
			botJSON(w, http.StatusOK, botGoalDetailResponse{Goal: g, Events: events})
		case "create":
			in := bot.CreateGoalInput{ThreadID: op.ThreadID}
			if op.Title != nil {
				in.Title = *op.Title
			}
			if op.Objective != nil {
				in.Objective = *op.Objective
			}
			if op.Criteria != nil {
				in.Criteria = *op.Criteria
			}
			if op.MaxRounds != nil {
				in.MaxRounds = *op.MaxRounds
			}
			if op.StallLimit != nil {
				in.StallLimit = *op.StallLimit
			}
			g, err := a.bots.HostCreateGoal(ctx, acct.ID, host, turnID, in)
			if err != nil {
				botAnswer(w, err)
				return
			}
			a.botEngine.Kick()
			botJSON(w, http.StatusCreated, g)
		case "checkpoint":
			g, err := a.bots.CheckpointGoal(ctx, acct.ID, host, turnID, bot.CheckpointInput{
				GoalID:       op.ID,
				Decision:     op.Decision,
				Progress:     op.Progress,
				MadeProgress: op.MadeProgress,
				Reason:       op.Reason,
				Criteria:     op.Criteria,
			})
			if err != nil {
				botAnswer(w, err)
				return
			}
			a.botEngine.Kick()
			botJSON(w, http.StatusOK, g)
		case "update":
			g, err := a.bots.HostUpdateGoal(ctx, acct.ID, host, turnID, op.ID, bot.UpdateGoalInput{
				Title:      op.Title,
				Objective:  op.Objective,
				Criteria:   op.Criteria,
				MaxRounds:  op.MaxRounds,
				StallLimit: op.StallLimit,
			})
			if err != nil {
				botAnswer(w, err)
				return
			}
			botJSON(w, http.StatusOK, g)
		case "pause":
			g, err := a.bots.HostPauseGoal(ctx, acct.ID, host, turnID, op.ID, op.Reason)
			if err != nil {
				botAnswer(w, err)
				return
			}
			botJSON(w, http.StatusOK, g)
		case "resume":
			g, err := a.bots.HostResumeGoal(ctx, acct.ID, host, turnID, op.ID, op.Preempt)
			if err != nil {
				botAnswer(w, err)
				return
			}
			a.botEngine.Kick()
			botJSON(w, http.StatusOK, g)
		case "cancel":
			g, err := a.bots.HostCancelGoal(ctx, acct.ID, host, turnID, op.ID, op.Reason)
			if err != nil {
				botAnswer(w, err)
				return
			}
			a.botEngine.Kick()
			botJSON(w, http.StatusOK, g)
		default:
			workflowMessage(w, http.StatusBadRequest, "op is list, show, create, checkpoint, update, pause, resume or cancel")
		}
	}
}
