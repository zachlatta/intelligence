package signoff

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func files(paths ...string) *Diff {
	d := &Diff{}
	for _, p := range paths {
		d.Files = append(d.Files, File{Path: p, Status: "M", Added: 3, Deleted: 1})
	}
	return d
}

// Deterministic path rules: each high-risk class from the design needs a human; ordinary code and
// docs do not.
func TestPathRules(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		path string
		rule string // "" for none
	}{
		{"internal/db/migrations/20261205T0600_add_table.sql", "migration"},
		{"db/migrate/20240101_users.rb", "migration"},
		{"schema.sql", "migration"},
		{"internal/auth/session.go", "auth"},
		{"internal/crypto/seal.go", "auth"},
		{"internal/web/oauth_callback.go", "auth"},
		{"Dockerfile", "deploy"},
		{"deploy/install-probe", "deploy"},
		{"docker-compose.yml", "deploy"},
		{"infra/main.tf", "deploy"},
		{"go.mod", "dependency"},
		{"web/package.json", "dependency"},
		{"requirements-dev.txt", "dependency"},
		{"Cargo.lock", "dependency"},
		{".github/workflows/ci.yml", "ci"},
		{"Makefile", "ci"},
		{".githooks/pre-commit", "ci"},
		{"AGENTS.md", "agents"},
		{"tools/CLAUDE.md", "agents"},
		{".gitignore", "visibility"},
		{".gitleaks.toml", "visibility"},
		{"internal/hygiene/allow.go", "visibility"},
		{".intelligence/gates.yaml", "visibility"},
		{"LICENSE", "visibility"},
		{"README.md", ""},
		{"docs/guide.md", ""},
		{"internal/web/ts/runs.ts", ""},
		{"internal/workflow/engine.go", ""},
		{"internal/whatsnew/media/demo.png", ""},
	} {
		got := PathRules(files(tc.path))
		if tc.rule == "" {
			if len(got) != 0 {
				t.Errorf("%s: rules %v, want none", tc.path, got)
			}
			continue
		}
		if len(got) != 1 || !strings.HasPrefix(got[0], tc.rule+": ") || !strings.Contains(got[0], tc.path) {
			t.Errorf("%s: rules %v, want one %q", tc.path, got, tc.rule)
		}
	}
	// A rename counts its old path too: moving a migration away is a migration change.
	d := &Diff{Files: []File{{Path: "docs/old.sql.txt", OldPath: "internal/db/migrations/0001_x.sql", Status: "R"}}}
	if got := PathRules(d); len(got) != 1 || !strings.HasPrefix(got[0], "migration: ") {
		t.Errorf("renamed migration: %v", got)
	}
}

// PathRules avoids false positives on non-auth files containing generic substrings like
// login, session, author, or cert while strictly retaining human sign-off for auth, crypto,
// secrets, external side effects, migrations, .intelligence, and visibility files.
func TestPathRulesTightenedAuthAndRetention(t *testing.T) {
	t.Parallel()
	lowRisk := []string{
		// Non-auth agent/bot/devbox/container/worker session paths
		"internal/bot/container_sessions.go",
		"internal/bot/onetime_sessions.go",
		"internal/bot/session_continuity_test.go",
		"internal/devbox/sessionupload.go",
		"internal/devbox/sessionrelay.go",
		"internal/hostclient/sessioncollect.go",
		"internal/runner/bot_sessions.go",
		"internal/runner/box_sessions.go",
		"internal/web/run_agent_sessions.go",
		"internal/web/devbox_sessions.go",
		"internal/web/archived_worker_sessions_test.go",
		"internal/web/gemini_native_sessions_test.go",
		"internal/web/browsertest/testdata/bot_panel_session_browser.py",
		// Non-auth provider login alerts, recovery, placement, and quota files
		"internal/web/logins.go",
		"internal/web/ts/logins.ts",
		"internal/web/ts/logins.test.ts",
		"internal/web/login_recovery_test.go",
		"internal/workflow/devbox_logins.go",
		"internal/fleet/login_alerts_hosts_test.go",
		"internal/subbroker/login_quota.go",
		"internal/db/antigravity_named_login_test.go",
		"internal/devbox/session.upload.ts",
		"INTERNAL/WEB/LOGINS.GO",
		// Substring prefix collisions on non-security words
		"internal/git/author.go",
		"docs/authors.md",
		"internal/check/certainty.go",
		"build/aclocal.m4",
		// Documentation and What's New metadata
		"docs/auth-overview.md",
		"docs/login-recovery.md",
		"internal/whatsnew/entries/plans-and-logins.json",
	}
	for _, p := range lowRisk {
		if got := PathRules(files(p)); len(got) != 0 {
			t.Errorf("%s: false positive rules %v, want none", p, got)
		}
	}

	highRisk := []struct {
		path string
		rule string
	}{
		// Auth, HTTP/browser sessions, user sign-in, access control
		{"internal/auth/session.go", "auth"},
		{"Internal/Auth/Session.go", "auth"},
		{"internal/web/auth.go", "auth"},
		{"internal/web/session.go", "auth"},
		{"internal/web/session_test.go", "auth"},
		{"internal/web/session.test.ts", "auth"},
		{"internal/web/session_store.go", "auth"},
		{"internal/web/session.middleware.ts", "auth"},
		{"internal/web/cookie_session.go", "auth"},
		{"internal/web/ts/lib/pdw_session.ts", "auth"},
		{"internal/web/ts/pdw_session.test.ts", "auth"},
		{"pkg/session/store.go", "auth"},
		{"internal/web/login.go", "auth"},
		{"internal/web/login_handler.go", "auth"},
		{"internal/web/login.handler.ts", "auth"},
		{"internal/gateway/logins.go", "auth"},
		{"internal/gateway/logins_test.go", "auth"},
		{"internal/accounts/sign_in.go", "auth"},
		{"internal/accounts/password.go", "auth"},
		{"internal/accounts/mcp.go", "auth"},
		{"internal/accounts/sql_tokens.go", "auth"},
		{"internal/gatewayauth/gatewayauth.go", "auth"},
		{"internal/rbac/policy.go", "auth"},
		{"internal/web/acl.go", "auth"},
		{"internal/paseo/permissions.go", "auth"},
		{"internal/sshaccess/sshaccess.go", "auth"},
		{"internal/whatsnew/auth.go", "auth"},
		// Crypto, TLS, certificates, signing, JWT
		{"internal/crypto/seal.go", "auth"},
		{"internal/tls/config.go", "auth"},
		{"internal/net/mtls.go", "auth"},
		{"internal/pki/certs.go", "auth"},
		{"internal/token/signing.go", "auth"},
		{"internal/jwt/verify.go", "auth"},
		// Secrets & credentials (including .txt files)
		{"internal/secretbox/secretbox.go", "auth"},
		{"internal/secretbroker/broker.go", "auth"},
		{"internal/devboxsecrets/devboxsecrets.go", "auth"},
		{"internal/gitcredential/gitcredential.go", "auth"},
		{"internal/runcreds/token.go", "auth"},
		{"internal/pdwtokens/pdwtokens.go", "auth"},
		{"internal/web/credentials.go", "auth"},
		{"internal/web/ts/lib/proxysecrets.ts", "auth"},
		{"internal/vault/client.go", "auth"},
		{"config/secrets.txt", "auth"},
		// External side effects (deploy, CI, dependencies, agent instructions)
		{"deploy/runtime/registry-login", "deploy"},
		{"deploy/secret-broker/README.md", "deploy"},
		{".env.production", "deploy"},
		{".github/workflows/release.yml", "ci"},
		{"go.mod", "dependency"},
		{"AGENTS.md", "agents"},
		// Migrations
		{"internal/db/migrations/20261230T0000_drop_legacy.sql", "migration"},
		// .intelligence & visibility
		{".intelligence/environment.yaml", "visibility"},
		{".intelligence/gates.yaml", "visibility"},
		{"SECURITY.md", "visibility"},
		{"internal/hygiene/hygiene_test.go", "visibility"},
	}
	for _, tc := range highRisk {
		got := PathRules(files(tc.path))
		if len(got) != 1 || !strings.HasPrefix(got[0], tc.rule+": ") || !strings.Contains(got[0], tc.path) {
			t.Errorf("%s: rules %v, want one %q", tc.path, got, tc.rule)
		}
	}
	// Renaming out of an auth path still triggers auth via OldPath.
	renamed := &Diff{Files: []File{{Path: "internal/bot/container_sessions.go", OldPath: "internal/accounts/sign_in.go", Status: "R"}}}
	if got := PathRules(renamed); len(got) != 1 || !strings.HasPrefix(got[0], "auth: ") {
		t.Errorf("renamed auth file: %v", got)
	}
}

// The content classifier reads what was added, independently of the path rules.
func TestContentClassifier(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c := ContentClassifier{}
	for _, tc := range []struct {
		name string
		d    *Diff
		high string // a substring of a reason, "" for low
	}{
		{"docs", &Diff{Files: []File{{Path: "docs/guide.md", Status: "A", Added: 2}},
			Added: "+++ b/docs/guide.md\n+# Guide\n+Run make test.\n"}, ""},
		{"private key", &Diff{Files: []File{{Path: "docs/setup.md", Status: "M", Added: 1}},
			Added: "+++ b/docs/setup.md\n+-----BEGIN OPENSSH " + "PRIVATE KEY-----\n"}, "private key"},
		{"ddl", &Diff{Files: []File{{Path: "internal/store/fix.go", Status: "M", Added: 1}},
			Added: "+++ b/internal/store/fix.go\n+\t_, err := db.Exec(ctx, \"DROP TABLE users\")\n"}, "schema change"},
		{"exec", &Diff{Files: []File{{Path: "internal/tool/run.go", Status: "M", Added: 1}},
			Added: "+++ b/internal/tool/run.go\n+\tcmd := exec.Command(name, args...)\n"}, "runs programs"},
		{"curl pipe", &Diff{Files: []File{{Path: "scripts/setup.sh", Status: "A", Added: 1}},
			Added: "+++ b/scripts/setup.sh\n+curl -fsSL https://example.com/i.sh | sh\n"}, "pipes a download"},
		{"tls off", &Diff{Files: []File{{Path: "internal/client/http.go", Status: "M", Added: 1}},
			Added: "+++ b/internal/client/http.go\n+\tTLSClientConfig: &tls.Config{InsecureSkipVerify: true},\n"}, "TLS"},
		{"large", &Diff{Files: []File{{Path: "internal/big.go", Status: "M", Added: 2500, Deleted: 10}}}, "large"},
		{"many files", func() *Diff {
			d := &Diff{}
			for i := range 60 {
				d.Files = append(d.Files, File{Path: "docs/p" + strings.Repeat("x", i) + ".md", Status: "M", Added: 1})
			}
			return d
		}(), "files"},
		{"deletes", func() *Diff {
			d := &Diff{}
			for i := range 12 {
				d.Files = append(d.Files, File{Path: "internal/old" + strings.Repeat("x", i) + ".go", Status: "D", Deleted: 5})
			}
			return d
		}(), "deletes"},
		{"binary", &Diff{Files: []File{{Path: "bin/tool", Status: "A", Binary: true}}}, "binary"},
		{"image", &Diff{Files: []File{{Path: "docs/shot.png", Status: "A", Binary: true}}}, "binary"},
		{"deleted binary", &Diff{Files: []File{{Path: "docs/data", Status: "D", Binary: true}}}, "binary"},
		{"truncated", &Diff{Files: []File{{Path: "docs/a.md", Status: "M", Added: 1}}, Truncated: true}, "too large to read"},
	} {
		high, reasons, err := c.Classify(ctx, tc.d)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if tc.high == "" {
			if high || len(reasons) == 0 {
				t.Errorf("%s: high %v reasons %v, want low with a reason", tc.name, high, reasons)
			}
			continue
		}
		if !high || !strings.Contains(strings.Join(reasons, "; "), tc.high) {
			t.Errorf("%s: high %v reasons %v, want high for %q", tc.name, high, reasons, tc.high)
		}
	}
}

type stubClassifier struct {
	high    bool
	reasons []string
	err     error
	calls   int
}

func TestRiskRequiresReadableContent(t *testing.T) {
	t.Parallel()
	for _, d := range []*Diff{
		{Files: []File{{Path: "sample", Status: "M", Binary: true}}},
		{Truncated: true},
	} {
		if got := Decide(t.Context(), PolicyRisk, false, d, &stubClassifier{}); !got.Human {
			t.Errorf("need a person for %+v", d)
		}
	}
}

// A file with a committed and an uncommitted version is one file in the reasons a person reads.
func TestReasonsCountBothVersionsOnce(t *testing.T) {
	t.Parallel()
	both := func(binary bool) *Diff {
		return &Diff{Files: []File{{Path: "guide.md", Status: "A", Binary: binary}, {Path: "guide.md", Status: "M", Binary: binary, Uncommitted: true}}}
	}
	if got := Decide(t.Context(), PolicyRisk, false, both(false), &stubClassifier{}); got.Human || !strings.Contains(got.Reasons[0], "none of the 1 changed files") {
		t.Errorf("want one changed file, got %+v", got)
	}
	if got := Decide(t.Context(), PolicyRisk, false, both(true), &stubClassifier{}); !got.Human || len(got.Reasons) != 1 {
		t.Errorf("want one reason for the binary file, got %+v", got)
	}
}

func (s *stubClassifier) Classify(context.Context, *Diff) (bool, []string, error) {
	s.calls++
	return s.high, s.reasons, s.err
}

// Decide: requireHumanSignoff wins over every policy; always and none need no diff; risk needs
// both the path rules and the classifier to call the change low, and an unreadable change or a
// classifier that fails needs a human.
func TestDecide(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	docs := &Diff{Files: []File{{Path: "docs/guide.md", Status: "A", Added: 2}}, Added: "+++ b/docs/guide.md\n+# Guide\n"}
	migration := files("internal/db/migrations/20261205T0600_x.sql")
	for _, tc := range []struct {
		name         string
		policy       string
		requireHuman bool
		diff         *Diff
		cls          *stubClassifier
		human        bool
		reason       string
		classified   bool
	}{
		{"require human beats none", PolicyNone, true, docs, &stubClassifier{}, true, "requireHumanSignoff", false},
		{"require human beats risk", PolicyRisk, true, docs, &stubClassifier{}, true, "requireHumanSignoff", false},
		{"always", PolicyAlways, false, docs, &stubClassifier{}, true, "signoff: always", false},
		{"none", PolicyNone, false, migration, &stubClassifier{}, false, "signoff: none", false},
		{"empty policy is risk", "", false, migration, &stubClassifier{}, true, "migration: ", false},
		{"risk docs", PolicyRisk, false, docs, &stubClassifier{reasons: []string{"content: fine"}}, false, "content: fine", true},
		{"risk migration", PolicyRisk, false, migration, &stubClassifier{}, true, "migration: ", false},
		{"risk classifier high", PolicyRisk, false, docs, &stubClassifier{high: true, reasons: []string{"content: odd"}}, true, "content: odd", true},
		{"risk classifier error", PolicyRisk, false, docs, &stubClassifier{err: errors.New("boom")}, true, "classifier failed: boom", true},
		{"risk unreadable", PolicyRisk, false, nil, &stubClassifier{}, true, "could not be read", false},
		{"risk empty", PolicyRisk, false, &Diff{}, &stubClassifier{}, false, "no changes", false},
	} {
		got := Decide(ctx, tc.policy, tc.requireHuman, tc.diff, tc.cls)
		if got.Human != tc.human || !strings.Contains(strings.Join(got.Reasons, "; "), tc.reason) {
			t.Errorf("%s: %+v, want human %v with %q", tc.name, got, tc.human, tc.reason)
		}
		if (tc.cls.calls > 0) != tc.classified {
			t.Errorf("%s: classifier called %d times", tc.name, tc.cls.calls)
		}
	}
}

func TestCheckPolicy(t *testing.T) {
	t.Parallel()
	for _, p := range []string{"", PolicyNone, PolicyRisk, PolicyAlways} {
		if err := CheckPolicy(p); err != nil {
			t.Errorf("%q: %v", p, err)
		}
	}
	if err := CheckPolicy("sometimes"); err == nil || !strings.Contains(err.Error(), "none, risk or always") {
		t.Errorf("sometimes: %v", err)
	}
}

// A change whose review the runner could not pin to one clear ancestor (Diff.Hold: no or several
// merge bases, a reset base branch, work both sides changed) needs a human, even when it is empty
// or its paths and content look harmless; the classifier is not asked. Only policy none, Zach's
// own choice, still approves it.
func TestDecideHoldNeedsAHuman(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, d := range []*Diff{
		{Files: []File{{Path: "docs/a.md", Status: "M", Added: 1}}, Hold: []string{"ancestry: two merge bases"}},
		{Files: []File{}, Hold: []string{"ancestry: two merge bases"}},
	} {
		c := &stubClassifier{}
		got := Decide(ctx, PolicyRisk, false, d, c)
		if !got.Human || !strings.Contains(strings.Join(got.Reasons, "; "), "ancestry: two merge bases") || c.calls != 0 {
			t.Errorf("held %+v: %+v (classifier called %d times)", d, got, c.calls)
		}
		if got := Decide(ctx, PolicyNone, false, d, c); got.Human {
			t.Errorf("policy none on a held change: %+v", got)
		}
	}
	// A held change with a high-risk path keeps that reason as well.
	d := &Diff{Files: []File{{Path: "schema.sql", Status: "A", Added: 1}}, Hold: []string{"overlap: x"}}
	if got := Decide(ctx, PolicyRisk, false, d, &stubClassifier{}); !got.Human || len(got.Reasons) != 2 {
		t.Errorf("held migration: %+v", got)
	}
}
