package workflow

import (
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

func TestCLIUsageMentionsCredentialAskField(t *testing.T) {
	t.Parallel()
	if !strings.Contains(CLIUsage, "always gets a Credential password field") {
		t.Errorf("CLIUsage does not mention that a credential ask always gets a Credential password field")
	}
}
