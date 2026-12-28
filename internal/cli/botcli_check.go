package cli

import (
	"context"
	"errors"
	"strings"
)

// The check before a bot asks its owner something (README, Bots: Check before asking), as its CLI sends it.

type botCheckArgs struct {
	ask, requests, queue, mode, actions, scope, repo, run, ttl, dir string
	workflows, launchRepos                                          listFlag
}

func botCheckCLI(ctx context.Context, a botCheckArgs, withKey func(action string, body any) int, usage func(error) int) int {
	req, err := botCheckRequest(ctx, a)
	if err != nil {
		return usage(err)
	}
	return withKey("/checks", req)
}

func botCheckRequest(ctx context.Context, a botCheckArgs) (map[string]any, error) {
	if strings.TrimSpace(a.ask) == "" {
		return nil, errors.New("check needs --ask: the notice's title, the topic or the goal's id")
	}
	req := map[string]any{"ask": a.ask}
	if a.requests != "" {
		req["requests"] = strings.Split(a.requests, ",")
	}
	if a.queue != "" || a.mode != "" {
		req["queue"] = map[string]string{"repo": a.queue, "mode": a.mode}
	}
	if a.actions != "" {
		scope, value, workflows, err := agentTokenScopeOf(ctx, a.scope, a.repo, a.workflows, a.run, a.dir)
		if err != nil {
			return nil, err
		}
		req["access"] = map[string]any{"scope": scope, "scopeValue": value, "workflows": workflows, "actions": strings.Split(a.actions, ","),
			"launchRepos": a.launchRepos.resolved(ctx, a.dir), "ttl": a.ttl}
	}
	return req, nil
}

// withCheck is body with the check it goes with. Without one it has no such field, which an older server refuses.
func withCheck[V any](body map[string]V, check V) map[string]V {
	if any(check) != any("") {
		body["check"] = check
	}
	return body
}
