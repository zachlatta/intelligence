package workflow

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
)

type botGoalCLIArgs struct {
	sub, botFlag, turn                 string
	goalID, objective, title, criteria string
	decision, progress, reason, status string
	thread                             string
	maxRounds, stallLimit              int
	madeProgress, preempt, inContainer bool
	pos                                []string
	visited                            map[string]bool
	getenv                             func(string) string
	readText                           func(flagName, raw string) (string, error)
	withKey                            func(action string, body any) int
	withToken                          func(method, path string, body any) int
	usage                              func(err error) int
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

func runBotGoalHostCLI(c agentTokenClient, a botGoalCLIArgs, targetBot, id string) int {
	switch a.sub {
	case "ls", "list":
		q := ""
		if strings.TrimSpace(a.status) != "" {
			q = "?status=" + strings.TrimSpace(a.status)
		}
		return c.printJSON(c.do(http.MethodGet, "/api/bots/"+targetBot+"/goals"+q, "", nil))
	case "show":
		if id == "" {
			return a.usage(errors.New("goal show needs <id-or-prefix>"))
		}
		return c.printJSON(c.do(http.MethodGet, "/api/bots/"+targetBot+"/goals/"+id, "", nil))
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
