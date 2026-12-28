package cli

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
)

type botGoalCLIArgs struct {
	sub, botFlag, turn                        string
	goalID, objective, title, criteria        string
	decision, progress, reason, status, check string
	thread                                    string
	maxRounds, stallLimit                     int
	madeProgress, preempt, inContainer        bool
	pos                                       []string
	visited                                   map[string]bool
	getenv                                    func(string) string
	readText                                  func(flagName, raw string) (string, error)
	withKey                                   func(action string, body any) int
	withToken                                 func(method, path string, body any) int
	usage                                     func(err error) int
}

func runBotGoalCLI(c agentTokenClient, a botGoalCLIArgs) int {
	targetBot := strings.TrimSpace(a.botFlag)
	useTurn := targetBot == "" && (a.inContainer || strings.TrimSpace(a.turn) != "" || currentBotTurn(a.getenv) != "")
	if a.sub == "checkpoint" {
		useTurn = true
	}
	goalRef := func() string {
		id := strings.TrimSpace(a.goalID)
		if id == "" && len(a.pos) > 0 {
			id = strings.TrimSpace(a.pos[0])
		}
		return id
	}
	if useTurn {
		return runBotGoalTurnCLI(a, goalRef())
	}
	if !botRefRe.MatchString(targetBot) {
		return a.usage(errors.New("goal outside a turn needs --bot <slug|id>"))
	}
	return runBotGoalHostCLI(c, a, targetBot, goalRef())
}

func runBotGoalTurnCLI(a botGoalCLIArgs, id string) int {
	switch a.sub {
	case "ls", "list":
		return a.withKey("/goals", map[string]any{"op": "list", "status": a.status})
	case "show":
		if id == "" {
			return a.usage(errors.New("goal show needs <id-or-prefix>"))
		}
		return a.withKey("/goals", map[string]any{"op": "show", "id": id})
	case "create":
		obj, err := a.readText("--objective", a.objective)
		if err != nil || strings.TrimSpace(obj) == "" {
			return a.usage(errors.Join(errors.New("goal create needs --objective <text>|@<file>|-"), err))
		}
		req := map[string]any{"op": "create", "objective": obj}
		if a.visited["title"] {
			req["title"] = a.title
		}
		if a.visited["criteria"] {
			cText, err := a.readText("--criteria", a.criteria)
			if err != nil {
				return a.usage(err)
			}
			req["criteria"] = cText
		}
		if a.visited["max-rounds"] {
			req["maxRounds"] = a.maxRounds
		}
		if a.visited["stall-limit"] {
			req["stallLimit"] = a.stallLimit
		}
		if a.visited["thread"] {
			req["threadId"] = a.thread
		}
		return a.withKey("/goals", req)
	case "checkpoint":
		prog, err := a.readText("--progress", a.progress)
		if err != nil || strings.TrimSpace(prog) == "" {
			return a.usage(errors.Join(errors.New("goal checkpoint needs --progress <text>|@<file>|-"), err))
		}
		req := map[string]any{
			"op":       "checkpoint",
			"id":       strings.TrimSpace(a.goalID),
			"decision": strings.TrimSpace(a.decision),
			"progress": prog,
		}
		if a.visited["made-progress"] {
			req["madeProgress"] = a.madeProgress
		}
		if a.visited["reason"] {
			rText, err := a.readText("--reason", a.reason)
			if err != nil {
				return a.usage(err)
			}
			req["reason"] = rText
		}
		if a.visited["criteria"] {
			cText, err := a.readText("--criteria", a.criteria)
			if err != nil {
				return a.usage(err)
			}
			req["criteria"] = cText
		}
		if a.check != "" {
			req["check"] = a.check
		}
		return a.withKey("/goals", req)
	case "pause", "resume", "cancel":
		req := map[string]any{"op": a.sub, "id": id}
		if a.visited["reason"] {
			req["reason"] = a.reason
		}
		if a.sub == "resume" && a.preempt {
			req["preempt"] = true
		}
		return a.withKey("/goals", req)
	}
	return a.usage(fmt.Errorf("goal %q: want ls, show, create, checkpoint, pause, resume or cancel", a.sub))
}

func sqlQuote(s string) string {
	return "'" + strings.ReplaceAll(strings.ReplaceAll(s, "\x00", ""), "'", "''") + "'"
}

func runBotGoalHostCLI(c agentTokenClient, a botGoalCLIArgs, targetBot, id string) int {
	botWhere := "b.slug = " + sqlQuote(targetBot) + " AND b.deleted_at IS NULL"
	if uuidRe.MatchString(targetBot) {
		botWhere = "b.id = " + sqlQuote(targetBot) + "::uuid"
	}
	switch a.sub {
	case "ls", "list":
		statusCond := ""
		switch st := strings.TrimSpace(a.status); st {
		case "", "all":
		case "open":
			statusCond = " AND g.status IN ('queued', 'active', 'auditing', 'needs_input', 'paused')"
		case "queued", "active", "auditing", "needs_input", "paused", "completed", "canceled":
			statusCond = " AND g.status = " + sqlQuote(st)
		default:
			return a.usage(fmt.Errorf("unknown goal status %q", st))
		}
		return c.botSQL(`SELECT left(g.id::text, 8) AS id, g.status, g.created_by, g.title,
			g.round_count || '/' || g.max_rounds AS rounds, g.tokens_used AS tokens, g.elapsed_ms, g.updated_at
			FROM bot_goals g JOIN bots b ON b.id = g.bot_id
			WHERE ` + botWhere + statusCond + `
			ORDER BY CASE g.status WHEN 'active' THEN 0 WHEN 'auditing' THEN 1 WHEN 'needs_input' THEN 2 WHEN 'queued' THEN 3 WHEN 'paused' THEN 4 ELSE 5 END, g.updated_at DESC
			LIMIT 50`)
	case "show":
		if id == "" {
			return a.usage(errors.New("goal show needs <id-or-prefix>"))
		}
		ref := strings.ToLower(strings.TrimSpace(id))
		for _, r := range ref {
			if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || r == '-') {
				return a.usage(fmt.Errorf("invalid goal id or prefix %q", id))
			}
		}
		idCond := "g.id::text LIKE " + sqlQuote(ref+"%")
		if uuidRe.MatchString(ref) {
			idCond = "g.id = " + sqlQuote(ref) + "::uuid"
		}
		if code := c.botSQL(`SELECT g.id::text, g.status, g.created_by, g.title, g.objective, g.criteria,
			g.round_count, g.max_rounds, g.stall_count, g.stall_limit, g.audit_done, g.tokens_used, g.elapsed_ms,
			g.last_progress, g.blocked_reason, g.pause_reason, g.audit_summary, g.created_at, g.updated_at, g.completed_at
			FROM bot_goals g JOIN bots b ON b.id = g.bot_id
			WHERE ` + botWhere + ` AND ` + idCond + ` LIMIT 5`); code != 0 {
			return code
		}
		return c.botSQL(`SELECT e.id, e.round, e.kind, e.decision, e.made_progress, e.reason, e.summary, e.created_at
			FROM bot_goal_events e JOIN bot_goals g ON g.id = e.goal_id JOIN bots b ON b.id = g.bot_id
			WHERE ` + botWhere + ` AND ` + idCond + ` ORDER BY e.id DESC LIMIT 30`)
	case "create":
		obj, err := a.readText("--objective", a.objective)
		if err != nil || strings.TrimSpace(obj) == "" {
			return a.usage(errors.Join(errors.New("goal create needs --objective <text>|@<file>|-"), err))
		}
		req := map[string]any{"objective": obj}
		if a.visited["title"] {
			req["title"] = a.title
		}
		if a.visited["criteria"] {
			cText, err := a.readText("--criteria", a.criteria)
			if err != nil {
				return a.usage(err)
			}
			req["criteria"] = cText
		}
		if a.visited["max-rounds"] {
			req["maxRounds"] = a.maxRounds
		}
		if a.visited["stall-limit"] {
			req["stallLimit"] = a.stallLimit
		}
		if a.visited["thread"] {
			req["threadId"] = a.thread
		}
		return a.withToken(http.MethodPost, "/api/bots/"+targetBot+"/goals", req)
	case "pause", "resume", "cancel":
		if id == "" {
			return a.usage(fmt.Errorf("goal %s needs <id-or-prefix>", a.sub))
		}
		req := map[string]any{}
		if a.visited["reason"] {
			req["reason"] = a.reason
		}
		if a.sub == "resume" && a.preempt {
			req["preempt"] = true
		}
		return a.withToken(http.MethodPost, "/api/bots/"+targetBot+"/goals/"+id+"/"+a.sub, req)
	}
	return a.usage(fmt.Errorf("goal %q: want ls, show, create, pause, resume or cancel", a.sub))
}
