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
	check("internal/runner/train_*.go", "internal/runner/train_credentials.go", "internal/runner/train_future.go")
	for _, name := range []string{
		"internal/web/auth.go",
		"internal/fleet/train_sign.go",
		"internal/db/db.go",
		"internal/signoff/signoff.go",
		"internal/workflow/agent_tokens.go",
		"internal/workflow/signoff.go",
		"internal/workflow/land.go",
		"internal/workflow/land_rule.go",
		"internal/workflow/merge_queue_release.go",
		"internal/runner/queue_migrations.go",
	} {
		check(name, name, "")
	}
	for _, example := range []struct{ pattern, tracked, future string }{
		{"internal/accounts/", "internal/accounts/accounts.go", "internal/accounts/new_entry.go"},
		{"internal/secretbroker/", "internal/secretbroker/github.go", "internal/secretbroker/new_entry.go"},
		{"internal/secretbox/", "internal/secretbox/secretbox.go", "internal/secretbox/new_entry.go"},
		{"internal/runcreds/", "internal/runcreds/token.go", "internal/runcreds/new_entry.go"},
		{"internal/gatewayauth/", "internal/gatewayauth/routes.go", "internal/gatewayauth/new_entry.go"},
		{"internal/subbroker/", "internal/subbroker/cli.go", "internal/subbroker/new_entry.go"},
		{".intelligence/", ".intelligence/queue.txt", ".intelligence/new_entry.txt"},
	} {
		check(example.pattern, example.tracked, example.future)
	}
	for name := range rules {
		t.Errorf("missing coverage for %s", name)
	}
	for _, file := range []string{
		"internal/bot/container.go", "internal/runner/attempt.go", "internal/runner/inside.go",
		"internal/cli/botcli.go", "internal/cli/cli.go", "cmd/intelligence/main.go",
		"README.md", "internal/bot/engine.go", "internal/runner/host.go", "internal/workflow/engine.go",
		"internal/web/server.go", "internal/web/dist/bots_next.js", "internal/web/ts/api/types.gen.ts",
		"internal/web/credentials.css", "internal/bot/final_reply_test.go", "internal/bot/delegate_test.go",
		// Trimmed non-sensitive paths: additive migrations are screened by migrationPolicy,
		// and UI/tooling/non-boundary files should batch instead of forcing solo trains.
		"internal/db/migrations/20261227T1704_train_release.sql",
		"Makefile", ".github/workflows/ci.yml", "Dockerfile",
		"internal/testshard/ci_test.go", "internal/preflight/busybox.go",
		"internal/bot/tokens.go", "internal/workflow/gates.go", "internal/web/merge_queue.go",
		"internal/web/ts/proposals.ts", "internal/web/merge_queue.html",
		"android/app/src/main/java/com/zachlatta/intelligence/MainActivity.kt",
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
