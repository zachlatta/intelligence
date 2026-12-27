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
	// Exercise each rule independently. A broader rule must not hide a
	// missing protection or an example that no longer matches its rule.
	rules := make(map[string]SoloPath)
	for _, r := range c.Solo {
		if _, exists := rules[r.Path]; exists {
			t.Fatalf("duplicate rule %s", r.Path)
		}
		rules[r.Path] = r
	}
	check := func(pattern, tracked, future string) {
		t.Helper()
		r, ok := rules[pattern]
		if !ok {
			t.Errorf("missing solo rule %s", pattern)
			return
		}
		delete(rules, pattern)
		if info, err := os.Stat("../../" + tracked); err != nil || info.IsDir() {
			t.Errorf("expected a file at %s", tracked)
		}
		one := QueueConfig{Solo: []SoloPath{r}}
		for _, name := range []string{tracked, future} {
			if name != "" && one.soloWhy([]string{name}) == "" {
				t.Errorf("%s misses %s", pattern, name)
			}
		}
	}
	check("internal/hostclient/train*.go", "internal/hostclient/train.go", "internal/hostclient/train_future.go")
	check("internal/runner/train*.go", "internal/runner/train_credentials.go", "internal/runner/train_future.go")
	check("internal/fleet/train*.go", "internal/fleet/train_sign.go", "internal/fleet/train_future.go")
	for _, name := range []string{
		"internal/web/auth.go",
		"internal/workflow/agent_tokens.go",
		"internal/workflow/agent_token_proposals.go",
		"internal/workflow/signoff.go",
		"internal/workflow/signoff_hold.go",
		"internal/workflow/land.go",
		"internal/workflow/land_rule.go",
		"internal/audit/sanitize.go",
		"internal/hostwatch/pdw.go",
		"internal/voicememo/service.go",
		"internal/devbox/detector.go",
		"internal/schedule/service.go",
		"internal/paseo/client.go",
		"internal/paseo/local.go",
		"internal/paseo/commands.go",
		"internal/sandbox/credentials.go",
		"internal/runtimeimage/store.go",
		"internal/devbox/enroll.go",
		"internal/devbox/create.go",
		"internal/devbox/sshexec.go",
		"internal/devbox/objectstore.go",
		"internal/devbox/scrub.go",
		"internal/email/google.go",
		"internal/email/service.go",
		"internal/email/continuity.go",
		"internal/email/polling.go",
		"internal/email/pixels.go",
		"internal/db/db.go",
		"internal/cli/devboximagecli.go",
		"internal/workflow/ask_ahead.go",
		"internal/workflow/run_owner.go",
		"internal/workflow/devbox_return.go",
		"internal/workflow/live_checks.go",
		"internal/workflow/v2_instructions.go",
		"internal/workflow/standing_inputs.go",
		"internal/workflow/proposals.go",
		"internal/workflow/proposals_batch.go",
		"internal/workflow/verify.go",
		"internal/workflow/preflight.go",
		"internal/cli/preflight_cli.go",
		"internal/workflow/delivery.go",
		"internal/workflow/api.go",
		"internal/workflow/container_runs.go",
		"internal/runner/repocopy.go",
		"internal/runner/setupbuild.go",
		"internal/runner/rebuild.go",
		"internal/runner/verify.go",
		"internal/runner/api.go",
		"internal/runner/agentsock.go",
		"internal/runner/environment_host.go",
		"internal/runner/environment_try.go",
		"internal/hostclient/stream.go",
		"internal/hostclient/leases.go",
		"internal/hostclient/worktree.go",
		"internal/hostclient/devbox_ops.go",
		"internal/hostclient/queueplan.go",
		"internal/hostclient/keys.go",
		"internal/hostclient/ssh_trust.go",
		"internal/hostclient/client.go",
		"internal/hostclient/headerwipe.go",
		"internal/bot/alert_keys.go",
		"cmd/intelligence/runner.go",
		"cmd/intelligence/commitcheck.go",
		"internal/web/run_containers.go",
		"internal/web/bot_containers.go",
		"internal/web/workflow_api.go",
		"internal/web/stream.go",
		"internal/web/workflow_schedules.go",
		"internal/web/run_environment_try.go",
		"internal/web/dictation.go",
		"internal/web/devbox.go",
		"internal/web/bots.go",
		"internal/web/bot_alerts.go",
		"internal/web/bot_owner_profile.go",
		"internal/web/bots_cards.go",
		"internal/web/account.go",
		"internal/web/account.html",
		"internal/web/merge_queue.html",
		"internal/web/proposals.go",
		"internal/web/ssh_access.go",
		"internal/web/hostkeys.go",
		"internal/web/host_pdw.go",
		"internal/web/pdw_settings.go",
		"internal/web/standing_inputs.go",
		"internal/web/email.go",
		"internal/web/sql.go",
		"internal/web/ts/lib/mergequeue.ts",
		"internal/web/ts/api/mergequeue.ts",
		"internal/web/ts/account.ts",
		"internal/web/ts/bots/mcp_host.ts",
		"internal/web/ts/bots_next/alert_keys.tsx",
		"internal/web/ts/workflows_list.ts",
		"internal/web/ts/hosts/devboxes.ts",
		"internal/web/ts/api/devboxes.ts",
		"internal/web/ts/proposals.ts",
		"internal/web/ts/workflows_run.ts",
		"internal/web/ts/workflows_run/access.ts",
		"internal/web/ts/mcp_embed.ts",
		"internal/web/ts/bots_next/needsyou.tsx",
		"internal/web/ts/bots_next/engine.ts",
		"android/app/src/main/java/com/zachlatta/intelligence/WebViewConfigurator.kt",
		"android/app/src/main/java/com/zachlatta/intelligence/NotificationActions.kt",
		"android/app/src/main/java/com/zachlatta/intelligence/NotificationStreamService.kt",
		"android/app/src/main/java/com/zachlatta/intelligence/MainActivity.kt",
		"Makefile",
		"Dockerfile",
		"Dockerfile.runner",
		".dockerignore",
		".golangci.yml",
		".bun-version",
		"cmd/testcapacity/main.go",
		"internal/testcapacity/command.go",
		"scripts/with-test-capacity",
		"scripts/with-test-postgres",
		"scripts/skip-unchanged",
		"scripts/gofmt-check",
		"internal/runner/checklog.go",
		"scripts/bun",
		"scripts/bun.sha256",
		"scripts/typecheck.mjs",
		"scripts/build-web.mjs",
		"scripts/preflight",
	} {
		check(name, name, "")
	}
	for _, example := range []struct{ pattern, tracked, future string }{
		{"internal/accounts/", "internal/accounts/accounts.go", "internal/accounts/new_entry.go"},
		{"internal/secretbroker/", "internal/secretbroker/github.go", "internal/secretbroker/new_entry.go"},
		{"internal/secretbox/", "internal/secretbox/secretbox.go", "internal/secretbox/new_entry.go"},
		{"internal/runcreds/", "internal/runcreds/token.go", "internal/runcreds/new_entry.go"},
		{"internal/runner/land*.go", "internal/runner/land.go", "internal/runner/land_next.go"},
		{"internal/workflow/merge_queue*.go", "internal/workflow/merge_queue.go", "internal/workflow/merge_queue_next.go"},
		{"internal/runner/queue_*.go", "internal/runner/queue_file.go", "internal/runner/queue_new.go"},
		{".intelligence/", ".intelligence/queue.txt", ".intelligence/new_entry.txt"},
		{"internal/agylease/", "internal/agylease/relay.go", "internal/agylease/new_entry.go"},
		{"internal/subbroker/", "internal/subbroker/cli.go", "internal/subbroker/new_entry.go"},
		{"internal/clientgw/", "internal/clientgw/cli.go", "internal/clientgw/new_entry.go"},
		{"internal/gateway/", "internal/gateway/hub.go", "internal/gateway/new_entry.go"},
		{"internal/gatewayauth/", "internal/gatewayauth/routes.go", "internal/gatewayauth/new_entry.go"},
		{"internal/gatewayrelay/", "internal/gatewayrelay/relay.go", "internal/gatewayrelay/new_entry.go"},
		{"internal/gitcredential/", "internal/gitcredential/gitcredential.go", "internal/gitcredential/new_entry.go"},
		{"internal/sshaccess/", "internal/sshaccess/cli.go", "internal/sshaccess/new_entry.go"},
		{"internal/pdwtokens/", "internal/pdwtokens/ingest.go", "internal/pdwtokens/new_entry.go"},
		{"internal/devboxsecrets/", "internal/devboxsecrets/ramfs_linux.go", "internal/devboxsecrets/new_entry.go"},
		{"internal/agenttext/", "internal/agenttext/secrets.go", "internal/agenttext/new_entry.go"},
		{"internal/redact/", "internal/redact/redact.go", "internal/redact/new_entry.go"},
		{"internal/usage/", "internal/usage/usage.go", "internal/usage/new_entry.go"},
		{"internal/db/accounts*", "internal/db/accounts.go", "internal/db/accounts_grants.go"},
		{"internal/db/*[pr]o[lo]*.go", "internal/db/pool.go", "internal/db/access_roles.go"},
		{"internal/db/migrations/", "internal/db/migrations/20261227T1704_train_release.sql", "internal/db/migrations/new_entry.sql"},
		{"internal/workflow/gate*.go", "internal/workflow/gates.go", "internal/workflow/gate_reviews.go"},
		{"internal/*/*token*.go", "internal/bot/tokens.go", "internal/workflow/review_token_rules.go"},
		{"internal/*/*secret*.go", "internal/workflow/secrets.go", "internal/workflow/review_secret_rules.go"},
		{"internal/*/*auth*.go", "internal/web/auth.go", "internal/workflow/review_auth_rules.go"},
		{"internal/*/*login*.go", "internal/workflow/devbox_logins.go", "internal/workflow/review_login_rules.go"},
		{"internal/*/*credential*.go", "internal/web/run_credentials.go", "internal/workflow/review_credential_rules.go"},
		{"internal/*/*session*.go", "internal/web/bot_agent_sessions.go", "internal/workflow/review_session_rules.go"},
		{"internal/*/*approv*.go", "internal/workflow/preapproval.go", "internal/workflow/review_approval_rules.go"},
		{"internal/*/*signoff*.go", "internal/runner/signoff_change.go", "internal/workflow/review_signoff_rules.go"},
		{"internal/db/*gate*.go", "internal/db/gateway_schema_test.go", "internal/db/review_gate_next.go"},
		{"internal/workflow/*gate*.go", "internal/workflow/gates.go", "internal/workflow/review_gate_next.go"},
		{"internal/runner/*gate*.go", "internal/runner/gates.go", "internal/runner/review_gate_next.go"},
		{"internal/web/*gate*.go", "internal/web/bots_gate_test.go", "internal/web/review_gate_next.go"},
		{"internal/bot/gate*.go", "internal/bot/gatetest.go", "internal/bot/gate_next.go"},
		{"internal/hostclient/*gate*.go", "internal/hostclient/gatewayrelay.go", "internal/hostclient/review_gate_next.go"},
		{"internal/*/*land*.go", "internal/cli/land_cli.go", "internal/workflow/review_land_rules.go"},
		{"internal/*/*push*.go", "internal/workflow/push.go", "internal/workflow/review_push_rules.go"},
		{"internal/*/*merge_queue*.go", "internal/web/merge_queue.go", "internal/workflow/review_merge_queue_rules.go"},
		{"internal/*/*permission*.go", "internal/fleet/permissions.go", "internal/workflow/review_permission_rules.go"},
		{"internal/*/*broker*.go", "internal/web/broker.go", "internal/workflow/review_broker_rules.go"},
		{"internal/signoff/", "internal/signoff/signoff.go", "internal/signoff/new_entry.go"},
		{"internal/runner/netfw/", "internal/runner/netfw/netfw.go", "internal/runner/netfw/new_entry.go"},
		{"internal/web/*token*.html", "internal/web/agent_tokens.html", "internal/web/review_token_next.html"},
		{"internal/web/*credential*.html", "internal/web/credentials.html", "internal/web/review_credential_next.html"},
		{"internal/web/*secret*.html", "internal/web/proxy_secrets.html", "internal/web/review_secret_next.html"},
		{"internal/web/mcp*.go", "internal/web/mcp.go", "internal/web/mcp_next.go"},
		{"internal/web/mcpapp/", "internal/web/mcpapp/embed_signoff.html", "internal/web/mcpapp/new_entry.html"},
		{"internal/web/ts/*token*.ts", "internal/web/ts/agent_tokens.ts", "internal/web/ts/review_token_next.ts"},
		{"internal/web/ts/*login*.ts", "internal/web/ts/logins.ts", "internal/web/ts/review_login_next.ts"},
		{"internal/web/ts/*secret*.ts", "internal/web/ts/proxy_secrets.ts", "internal/web/ts/review_secret_next.ts"},
		{"internal/web/ts/*credential*.ts", "internal/web/ts/credentials.ts", "internal/web/ts/review_credential_next.ts"},
		{"internal/web/ts/*merge_queue*.ts", "internal/web/ts/merge_queue.ts", "internal/web/ts/review_merge_queue_next.ts"},
		{"internal/web/ts/lib/*token*.ts", "internal/web/ts/lib/sqltokens.ts", "internal/web/ts/lib/review_token_next.ts"},
		{"internal/web/ts/lib/*secret*.ts", "internal/web/ts/lib/proxysecrets.ts", "internal/web/ts/lib/review_secret_next.ts"},
		{"internal/web/ts/lib/pdw*.ts", "internal/web/ts/lib/pdwaccess.ts", "internal/web/ts/lib/pdw_next.ts"},
		{"internal/web/ts/lib/sshtargets*.ts", "internal/web/ts/lib/sshtargets.ts", "internal/web/ts/lib/sshtargets_next.ts"},
		{".github/", ".github/workflows/ci.yml", ".github/new_entry.yml"},
		{".githooks/", ".githooks/commit-msg", ".githooks/new_entry"},
		{".gitleaks*", ".gitleaks.toml", ".gitleaks_next"},
		{"internal/hygiene/", "internal/hygiene/hygiene.go", "internal/hygiene/new_entry.go"},
		{"internal/preflight/", "internal/preflight/busybox.go", "internal/preflight/new_entry.go"},
		{"internal/testshard/", "internal/testshard/ci_test.go", "internal/testshard/new_entry.go"},
		{"cmd/testshard/", "cmd/testshard/main.go", "cmd/testshard/new_entry.go"},
		{"cmd/preflight/", "cmd/preflight/main.go", "cmd/preflight/new_entry.go"},
	} {
		check(example.pattern, example.tracked, example.future)
	}
	for name := range rules {
		t.Errorf("missing coverage for %s", name)
	}
	for _, file := range []string{"gates.go", "gate_reviews.go", "gate_work.go"} {
		if why := c.soloWhy([]string{"internal/workflow/" + file}); !strings.HasSuffix(why, "(internal/workflow/gate*.go)") {
			t.Errorf("unexpected gate rule for %s: %s", file, why)
		}
	}
	for _, file := range []string{
		"internal/bot/container.go", "internal/runner/attempt.go", "internal/runner/inside.go",
		"internal/cli/botcli.go", "internal/cli/cli.go", "cmd/intelligence/main.go",
		"README.md", "internal/bot/engine.go", "internal/runner/host.go", "internal/workflow/engine.go",
		"internal/web/server.go", "internal/web/dist/bots_next.js", "internal/web/ts/api/types.gen.ts",
		"internal/web/credentials.css", "internal/bot/final_reply_test.go", "internal/bot/delegate_test.go",
	} {
		if why := c.soloWhy([]string{file}); why != "" {
			t.Errorf("isolated %s: %s", file, why)
		}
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
