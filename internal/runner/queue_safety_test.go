package runner

import (
	"os"
	"strings"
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
		"admission":   {"internal/repolimit/repolimit.go", "internal/workflow/repository_limit.go", "internal/workflow/most_room.go"},
		"host":        {"internal/capacity/discover.go", "internal/probe/bpf_linux.go", "internal/probe/probe.go", "internal/resources/proc.go", "AGENTS.md"},
		"owners":      {"internal/workflow/run_owner.go", "internal/workflow/decision_wake.go", "internal/workflow/askers.go"},
		"transfer":    {"internal/workflow/devbox_return.go", "internal/workflow/live_checks.go", "internal/workflow/v2_instructions.go"},
		"roles":       {"internal/db/accounts.go", "internal/db/db.go", "internal/db/pool.go"},
		"mail":        {"internal/email/google.go", "internal/email/service.go", "internal/email/continuity.go"},
		"mobile":      {"android/app/src/main/java/com/zachlatta/intelligence/WebViewConfigurator.kt", "android/app/src/main/java/com/zachlatta/intelligence/NotificationActions.kt", "android/app/src/main/java/com/zachlatta/intelligence/NotificationStreamService.kt"},
		"runtime":     {"Dockerfile.runner", "internal/hygiene/hygiene.go", "internal/voicememo/service.go", "internal/promptcache/promptcache.go", "internal/web/pdw_settings.html", "internal/web/sw.js"},
		"login":       {"internal/paseo/local.go", "internal/usage/switch.go", "internal/web/logins.go", "internal/subbroker/broker.go", "internal/workflow/devbox_logins.go", "internal/web/auth.go", "internal/accounts/accounts.go"},
		"tokens":      {"internal/workflow/agent_token_grants.go", "internal/workflow/agent_token_proposals.go", "internal/workflow/agent_token_cli.go", "internal/web/sql_tokens.go", "internal/bot/tokens.go", "internal/pdwtokens/pdwtokens.go"},
		"gateway":     {"internal/gateway/gateway.go", "internal/gatewayauth/gatewayauth.go", "internal/hostclient/gatewayrelay.go", "internal/clientgw/clientgw.go", "internal/web/ts/lib/gatewaytokens.ts"},
		"secrets":     {"internal/workflow/secrets.go", "internal/web/proxy_secrets.go", "internal/secretbroker/github.go", "internal/devboxsecrets/devboxsecrets.go", "internal/web/secret_broker.go"},
		"credentials": {"internal/runtimeimage/store.go", "internal/paseo/commands.go", "internal/web/run_credentials.go", "internal/runcreds/runcreds.go", "internal/gitcredential/gitcredential.go", "internal/sandbox/credentials.go"},
		"inline":      {"internal/web/mcp_embed_agent_token.go", "internal/web/mcpapp/embed_signoff.html", "internal/workflow/agent_token_inline.go", "internal/workflow/signoff_inline.go", "internal/web/mcp_show_signoff.go"},
		"preapproval": {"internal/workflow/preapproval.go"},
		"gates":       {"internal/workflow/gates.go", "internal/workflow/gate_reviews.go", "internal/workflow/gate_work.go"},
		"signoff":     {"internal/workflow/signoff_hold.go", "internal/runner/signoff_change.go", "internal/workflow/signoff.go"},
		"landing":     {"internal/workflow/land_cli.go", "internal/workflow/land_rule.go", "internal/workflow/merge_queue.go", "internal/runner/rebuild.go", "internal/runner/queue_schema.go", "internal/hostclient/queueplan.go", "internal/web/merge_queue.go", "internal/runner/land.go"},
		"push":        {"internal/workflow/push.go", "internal/hostclient/worktree.go", "internal/hostclient/devbox_ops.go"},
	} {
		for _, p := range paths {
			t.Run(group+"/"+p, func(t *testing.T) {
				why := c.soloWhy([]string{p})
				if why == "" {
					t.Error("would batch", p)
				} else if group == "gates" && !strings.HasSuffix(why, "(internal/workflow/gate*.go)") {
					t.Errorf("%s matched the wrong rule: %s", p, why)
				}
			})
		}
	}
	if c.soloWhy([]string{"README.md"}) != "" {
		t.Error("unrelated change isolated")
	}
}

// Git can merge distinct migration files cleanly even when the later
// CREATE OR REPLACE VIEW silently discards the earlier view definition.
func TestPlanExcludesCompetingViewReplacements(t *testing.T) {
	t.Parallel()
	const dir = "internal/db/migrations/"
	initial := map[string]string{dir + "20260102T0000_totals.sql": "CREATE VIEW totals AS SELECT 1 AS amount;\n"}
	first := map[string]string{dir + "20260103T0000_adjust.sql": "CREATE OR REPLACE VIEW totals AS SELECT 2 AS amount;\n"}
	second := map[string]string{dir + "20260104T0000_revise.sql": "CREATE OR REPLACE VIEW totals AS SELECT 3 AS amount;\n"}
	check := func(t *testing.T, g *planRig) {
		t.Helper()
		res := g.plan(nil)
		if len(res.Trains) != 0 {
			t.Fatalf("a view replacement entered a train: %+v", res.Trains)
		}
		for i := range g.items {
			out := outcome(t, res, i+1)
			if out.State != PlanSchema || !strings.Contains(out.Why, "replaced (totals)") {
				t.Fatalf("expected schema exclusion for replacing totals: %+v", out)
			}
		}
	}
	t.Run("two waiting changes replacing the same view cannot share a train", func(t *testing.T) {
		g := newPlanRig(t, initial)
		g.signed("adjust", first)
		g.signed("revise", second)
		check(t, g)
	})
	t.Run("a change based on an older view cannot overwrite the newer view on main", func(t *testing.T) {
		g := newPlanRig(t, initial)
		change := g.signed("revise", second)
		g.moveMain("adjust", first)
		if change.Base == g.remoteMain() {
			t.Fatal("expected main to advance past the signed base")
		}
		check(t, g)
	})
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
