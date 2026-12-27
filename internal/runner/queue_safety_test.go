package runner

import (
	"os"
	"testing"
)

func TestQueueSoloCoverage(t *testing.T) {
	src, err := os.ReadFile("../../" + QueueFile)
	if err != nil {
		t.Fatal(err)
	}
	c, err := ParseQueueFile(src)
	if err != nil {
		t.Fatal(err)
	}
	for group, paths := range map[string][]string{
		"login":       {"internal/paseo/local.go", "internal/usage/switch.go", "internal/web/logins.go", "internal/subbroker/broker.go", "internal/workflow/devbox_logins.go", "internal/web/auth.go", "internal/accounts/accounts.go"},
		"tokens":      {"internal/workflow/agent_token_grants.go", "internal/workflow/agent_token_cli.go", "internal/web/sql_tokens.go", "internal/bot/tokens.go", "internal/pdwtokens/pdwtokens.go"},
		"gateway":     {"internal/gateway/gateway.go", "internal/gatewayauth/gatewayauth.go", "internal/hostclient/gatewayrelay.go", "internal/clientgw/clientgw.go", "internal/web/ts/lib/gatewaytokens.ts"},
		"secrets":     {"internal/workflow/secrets.go", "internal/web/proxy_secrets.go", "internal/secretbroker/github.go", "internal/devboxsecrets/devboxsecrets.go", "internal/web/secret_broker.go"},
		"credentials": {"internal/runtimeimage/store.go", "internal/paseo/commands.go", "internal/web/run_credentials.go", "internal/runcreds/runcreds.go", "internal/gitcredential/gitcredential.go", "internal/sandbox/credentials.go"},
		"inline":      {"internal/web/mcp_embed_agent_token.go", "internal/web/mcpapp/embed_signoff.html", "internal/workflow/agent_token_inline.go", "internal/workflow/signoff_inline.go", "internal/web/mcp_show_signoff.go"},
		"preapproval": {"internal/workflow/preapproval.go"},
		"signoff":     {"internal/workflow/signoff_hold.go", "internal/runner/signoff_change.go", "internal/workflow/signoff.go"},
		"landing":     {"internal/workflow/land_cli.go", "internal/workflow/land_rule.go", "internal/workflow/merge_queue.go", "internal/runner/rebuild.go", "internal/runner/queue_schema.go", "internal/hostclient/queueplan.go", "internal/web/merge_queue.go", "internal/runner/land.go"},
		"push":        {"internal/workflow/push.go", "internal/hostclient/worktree.go", "internal/hostclient/devbox_ops.go"},
	} {
		for _, p := range paths {
			t.Run(group+"/"+p, func(t *testing.T) {
				if c.soloWhy([]string{p}) == "" {
					t.Error("would batch", p)
				}
			})
		}
	}
	if c.soloWhy([]string{"README.md"}) != "" {
		t.Error("unrelated change isolated")
	}
}

func TestQueueEscapeContinuation(t *testing.T) {
	for _, gap := range []string{"\n", "\r", "\r\n\t", " -- note\n  ", "\n-- two\r\n"} {
		for _, prefix := range []string{"E", "e"} {
			sql := "COMMENT ON TABLE x IS " + prefix + "'a'" + gap + "'b\\' --'; DROP TABLE x; --'"
			if why, _ := MigrationProblems(sql); why == "" {
				t.Errorf("missed drop after %q", sql)
			}
		}
	}
	for _, sql := range []string{"ALTER TABLE x ADD c text NOT NULL DEFAULT 'bad' CHECK (c <> 'bad')", "ALTER TABLE x ADD c mystery_type", "ALTER TABLE x ADD c int CHECK (false)", "CREATE TABLE z AS TABLE x", "CREATE TABLE z(a int DEFAULT opaque())", "CREATE TABLE z(a int); ALTER TABLE z ENABLE TRIGGER ALL", "ALTER TABLE x ADD a text DEFAULT opaque()", "ALTER TABLE x ADD b int NOT NULL DEFAULT (NULL)", "CREATE MATERIALIZED VIEW a AS SELECT opaque()", "ALTER TABLE x ADD b int CHECK (opaque())", "GRANT something", "COMMENT ON nonsense", "ALTER TABLE x ADD b int);", "CREATE TABLE z (a int); ALTER TABLE z INHERIT x"} {
		if why, _ := MigrationProblems(sql); why == "" {
			t.Errorf("accepted %q", sql)
		}
	}
}

func TestQueueUsesRemoteDefault(t *testing.T) {
	g := newPlanRig(t, nil)
	gitT(t, g.remote, "branch", "stable", "main")
	gitT(t, g.remote, "symbolic-ref", "HEAD", "refs/heads/stable")
	g.moveMain("different", map[string]string{QueueFile: "mode off\n"})
	p, err := PlanQueue(t.Context(), PlanRequest{Remote: g.remote}, PlanOptions{Env: g.env(), Dir: g.dir})
	if err != nil || p.Mode != QueueShadow {
		t.Fatalf("%+v %v", p, err)
	}
}
