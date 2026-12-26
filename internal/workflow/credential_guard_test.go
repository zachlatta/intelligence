package workflow

import (
	"math/rand/v2"
	"strings"
	"testing"
)

func TestAskNeedsCredentialSlot(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		blockedBy string
		note      string
		want      bool
	}{
		{name: "blocked-by credential", blockedBy: "credential", note: "Need access to staging.", want: true},
		{name: "blocked-by credential uppercase", blockedBy: " Credential ", note: "Blocked.", want: true},
		{name: "note asks for password", note: "Please provide the admin password for staging.", want: true},
		{name: "note asks for passphrase", note: "Waiting on the signing passphrase to continue.", want: true},
		{name: "note asks for sign-in code", note: "Please share the sign-in code from your email.", want: true},
		{name: "note asks for 2FA code", note: "Need the 2FA code to finish login.", want: true},
		{name: "note asks for API token", note: "Blocked on a fresh GitHub token with repo read access.", want: true},
		{name: "note asks for API key", note: "We need the Stripe API key to run the live check.", want: true},
		{name: "note asks for secret link", note: "Please paste a 1Password link for this account.", want: true},
		{name: "ordinary ask", note: "Should we deploy this to production today?", want: false},
		{name: "source code not credential", note: "Please review the source code before landing.", want: false},
		{name: "exit code not credential", note: "The script failed with exit code 2; should we retry?", want: false},
		{name: "primary key not credential", note: "Should we change the primary key on this table?", want: false},
		{name: "key decision not credential", note: "Need your input on this key decision before merging.", want: false},
		{name: "LLM token budget not credential", note: "Need approval to raise the token budget to 2M tokens.", want: false},
		{name: "negated password not credential", note: "This setup needs no Coolify password to deploy.", want: false},
		{name: "shared passwords vault mention", note: "The item is already in Shared Passwords; ready to land.", want: false},
		{name: "blocked-by money without credential note", blockedBy: "money", note: "Approve spending $20/mo on a new host?", want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := AskNeedsCredentialSlot(tc.blockedBy, tc.note); got != tc.want {
				t.Errorf("AskNeedsCredentialSlot(%q, %q) = %v, want %v", tc.blockedBy, tc.note, got, tc.want)
			}
		})
	}
}

func TestLooksLikeSecretReply(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		text string
		want bool
	}{
		// Secret-sharing URLs
		{name: "1password share link", text: "https://share.1password.com/s#TestShareLinkValue1234567890", want: true},
		{name: "1password share link with prose", text: "Here is the code: https://share.1password.com/s#TestShareLinkValue1234567890", want: true},
		{name: "1password eu share link", text: "https://share.1password.eu/s#TestShareLinkValue1234567890", want: true},
		{name: "onetimesecret", text: "https://onetimesecret.com/secret/abcdef123456", want: true},
		{name: "pwpush", text: "https://pwpush.com/p/abcdef123456", want: true},
		{name: "vaultwarden send link", text: "https://vault.example.com/#/send/abc123/def456", want: true},

		// Prefixed tokens and PEM keys (assembled from parts so repo hygiene / gitleaks stay clean)
		{name: "igt token", text: "igt_" + "a1b2c3d4e5f6g7h8i9j0k1l2", want: true},
		{name: "sk- token", text: "sk-" + "ant-api03-testFakeTokenValue1234567890", want: true},
		{name: "ghp_ token", text: "ghp_" + "1234567890abcdef1234567890abcdef1234", want: true},
		{name: "github_pat_ token", text: "github_pat_" + "11ABCDEF0123456789_abcdef1234567890", want: true},
		{name: "xoxb token", text: "xoxb-" + "1234567890-1234567890-AbCdEfGhIjKlMnOp", want: true},
		{name: "tskey token", text: "tskey-auth-" + "k1234567890CNTRL-AbCdEf1234567890", want: true},
		{name: "jwt token", text: "eyJ" + "hbGciOiJIUzI1NiJ9.eyJ" + "zdWIiOiIxMjM0NTY3ODkwIn0.abcDEF1234567890_-xyz", want: true},
		{name: "pem private key", text: "-----BEGIN " + "OPENSSH PRIVATE KEY-----\nabc\n-----END " + "OPENSSH PRIVATE KEY-----", want: true},

		// Long high-entropy words
		{name: "random mixed-case alphanumeric secret", text: "9fK2mP8xQ4vL7nR1wT6yB3cZ", want: true},
		{name: "random password with symbols", text: "Use this: aB3$kL9!mN2@pQ7#rS5%tV8^", want: true},

		// Ordinary replies (must NOT match)
		{name: "empty", text: "", want: false},
		{name: "ordinary prose", text: "Looks good, go ahead and deploy to staging.", want: false},
		{name: "ordinary github URL", text: "See https://github.com/zachlatta/intelligence/pull/42 for context.", want: false},
		{name: "ordinary docs URL", text: "Check https://docs.example.com/guides/getting-started?tab=linux#step-1", want: false},
		{name: "uuid", text: "Use run 11111111-2222-4333-8444-555555555555 instead.", want: false},
		{name: "git commit sha", text: "Revert back to e95c3d87a1b2c3d4e5f60718293a4b5c6d7e8f90 please.", want: false},
		{name: "kebab branch slug", text: "Merge wf-example-task-add-password-field-111122223333.", want: false},
		{name: "file path", text: "Edit /w/repo/internal/workflow/credential_guard.go instead.", want: false},
		{name: "email address", text: "Send it to ops-alerts+prod2026@example.com.", want: false},
		{name: "camelCase identifier", text: "Rename TestPlainReplyWithSecretURLIsStoredEncryptedAndRedacted.", want: false},
		{name: "tailscale ACL JSON tag", text: `{"acls": [{"src": ["tag:infra-prod-cluster-01"], "dst": ["tag:db-primary-02:5432"]}]}`, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := LooksLikeSecretReply(tc.text); got != tc.want {
				t.Errorf("LooksLikeSecretReply(%q) = %v, want %v", tc.text, got, tc.want)
			}
		})
	}
}

// TestRelativePathIsNoSecret: a path with one slash and a file extension is plain text.
func TestRelativePathIsNoSecret(t *testing.T) {
	t.Parallel()
	for _, path := range []string{
		".pantry-notes/kettle3-descaling-steps.md",
		"docs/plan-2026.md",
		"internal/foo_v2.go",
		"./release-checklist-v2.md",
		"../release-checklist-v2.md",
		"~/release-checklist-v2.md",
		"docs/Release-Plan-2026-Q3.md",
		"migrations/20260102T0304_add_orders_table.sql",
		"internal/order_queue_v2_test.go:221",
		"internal/order_queue_v2_test.go:221:14",
		"reports/11111111-2222-4333-8444-555555555555.json",
		"web/OrderQueueView2.test.tsx",
		"backups/orders-2026-01-02.tar.gz",
	} {
		for _, text := range []string{
			path,
			"Rinse the teapot twice; " + path + " has the steps.",
			"See `" + path + "`, then (" + path + ").",
		} {
			if LooksLikeSecretReply(text) {
				t.Errorf("LooksLikeSecretReply(%q) = true, want false", text)
			}
		}
	}
}

// TestSecretsShapedLikePathsAreStillCaught: the path rule lets nothing random through.
func TestSecretsShapedLikePathsAreStillCaught(t *testing.T) {
	t.Parallel()
	random := "9fK2mP8xQ4vL7n" + "R1wT6yB3cZ"
	for name, text := range map[string]string{
		"random with one slash and an extension": "9fK2mP8xQ4vL/7nR1wT6yB3cZ.md",
		"random folder":                          random + "/notes.md",
		"random file name":                       "docs/" + random + ".md",
		"random word in a file name":             "docs/plan-" + random + ".md",
		"lowercase random file name":             "docs/k3j9x2m7q4w8z5t1v6b0.md",
		"base64 with one slash":                  "q83vEjRWeJCrze/8SNFZ4mvLp2T=",
		"base64 with one slash and no padding":   "q83vEjRWeJCrze/8SNFZ4mvLp2Tx",
		"unknown extension":                      "docs/plan-2026-final.k9Qz",
		"no extension":                           "Kf82mQpz/Lw93xTnB5vRy",
		"password with a path-like tail":         "aB3$kL9!mN2@pQ7#/notes.md",
		"password with a plain symbol":           "Tr0ub4dor&Zebra99+x/notes.md",
		"token with a path-like tail":            "ghp_" + "1234567890abcdef1234567890abcdef1234/notes.md",
		"known prefix within a path":             "secrets/sk-" + "ant-api03-testFakeTokenValue1234567890.txt",
		"license key as a path":                  "AB12-CD34-EF56-GH78/JK90-LM12.txt",
		"share link beside a path":               "docs/plan-2026.md https://share.1password.com/s#TestShareLinkValue1234567890",
		"random beside a path":                   "Use docs/plan-2026.md with " + random,
		"random before a path":                   random + " goes with .pantry-notes/kettle3-descaling-steps.md",
		"token beside a path":                    "docs/plan-2026.md: xoxb-" + "1234567890-1234567890-AbCdEfGhIjKlMnOp",
		"path assigned to a random key":          random + "=docs/plan-2026.md",
	} {
		if !LooksLikeSecretReply(text) {
			t.Errorf("%s: LooksLikeSecretReply(%q) = false, want true", name, text)
		}
	}
}

// TestRandomTokensAreNoRelativePath: of many random tokens written as folder/file.md, the path rule
// takes none.
func TestRandomTokensAreNoRelativePath(t *testing.T) {
	t.Parallel()
	const base62 = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	rng := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // a fixed seed, so the test repeats
	for i := range 5_000 {
		var b strings.Builder
		n := 24 + rng.IntN(20)
		slash := 1 + rng.IntN(n-1)
		for j := range n {
			if j == slash {
				b.WriteByte('/')
			}
			b.WriteByte(base62[rng.IntN(len(base62))])
		}
		b.WriteString(".md")
		if isRelativeFilePath(b.String()) {
			t.Fatalf("token %d, %q, reads as a path", i, b.String())
		}
	}
}

// TestPlainNamedValuesAreNoSecret: an id, a branch or a migration's name written as people and agents write
// them in guidance goes as text; the same forms with a random value, or under a secret's name, do not.
func TestPlainNamedValuesAreNoSecret(t *testing.T) {
	t.Parallel()
	for _, text := range []string{
		"Read it with SELECT text FROM events WHERE id='4f0c1d2e-3a4b-4c5d-8e6f-7a8b9c0d1e2f' first",
		"run --branch-prefix=feature/order-queue again",
		"Set GARDEN_ORDER_QUEUE_RETRIES=4 and --order-queue-dry-run=true",
		"SELECT status FROM runs WHERE run_id='4f0c1d2e-3a4b-4c5d-8e6f-7a8b9c0d1e2f'",
		"diff with --log-opts=a1b2c3d4e5f6..0f9e8d7c6b5a",
		"The migration is 20300102T0304_order_queue_index, keep it.",
		"Rename `20300102T0304_order_queue_index2.sql` to match",
	} {
		if LooksLikeSecretReply(text) {
			t.Errorf("LooksLikeSecretReply(%q) = true, want false", text)
		}
	}
	const plain, id, hex = "Summer-Garden-2024", "4f0c1d2e-3a4b-4c5d-8e6f-7a8b9c0d1e2f", "0f1e2d3c4b5a69788796a5b4c3d2e1f0"
	for _, text := range []string{
		"id='aB3$kL9!mN2@pQ7#rS5%'",
		"--base=" + "xK9mP2vL8qR4wT6yB3nZ",
		"DB_PASSWORD=" + "Summer-Garden-2024",
		"api_key" + "='4f0c1d2e-3a4b-4c5d-8e6f-7a8b9c0D1e2f'",
		"20300102T0304_xK9mP2vL8qR4wT6yB3nZ",
		"xK9mP2vL8qR4wT6yB3nZ" + "=docs/plan-2026.md",
		"DB_PW=" + plain, "SMTP_PW=" + plain, "WIFI_PSK=" + plain, "BEARER=" + plain,
		"PIN=" + plain + "-Hill", "OTP=" + plain + "-Hill",
		"JWT=" + id, "bearer=" + id, "session_id=" + id, "access_key_id=" + id, "Fernet=" + id,
		"BEARER=" + hex, "Webhook_Signature=" + hex, "SMTP_DSN=" + plain, "salt_value=" + hex, "GARDEN_ACCOUNT_LOGIN_PIN=" + "4821", "wallet_seed=" + plain,
	} {
		if !LooksLikeSecretReply(text) {
			t.Errorf("LooksLikeSecretReply(%q) = false, want true", text)
		}
	}
}
