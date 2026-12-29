package web

import (
	"net/http"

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
	Check        string  `json:"check"`
	ThreadID     string  `json:"threadId"`
	MaxRounds    *int    `json:"maxRounds"`
	StallLimit   *int    `json:"stallLimit"`
	Decision     string  `json:"decision"`
	Progress     string  `json:"progress"`
	MadeProgress *bool   `json:"madeProgress"`
	Reason       string  `json:"reason"`
	Preempt      bool    `json:"preempt"`
	WaitsFor     string  `json:"waitsFor"` // of a pause: run:<id>, routine:<id> or time:<RFC 3339>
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
				Check:        op.Check,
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
			g, err := a.bots.HostPauseGoal(ctx, acct.ID, host, turnID, op.ID, op.WaitsFor, op.Reason)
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
