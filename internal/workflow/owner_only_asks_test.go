package workflow

import (
	"math/rand/v2"
	"strings"
	"testing"
)

// TestOwnerOnlyBlockedByLine: the reason only Zach can answer is read back from an ask's note by the
// very line askBlockedBy put there, wherever another ask or a broken hold carries it.
func TestOwnerOnlyBlockedByLine(t *testing.T) {
	t.Parallel()
	for _, by := range BlockedByReasons {
		line, err := blockedByLine(by, "the brief is unclear")
		if err != nil {
			t.Fatal(err)
		}
		want := ""
		if OwnerOnlyBlockedBy(by) {
			want = by
		}
		for name, note := range map[string]string{
			"first":        line + "\n\nMay I go on?",
			"carried":      "Which region?\n\n---\n\n**Still open, asked earlier for step 3 (Land):**\n\n" + line + "\n\nMay I go on?",
			"after a hold": brokenHold + "it failed.** Approve again." + brokenHoldEnd + line + "\n\nMay I go on?",
			"crlf":         line + "\r\n\r\nMay I go on?",
		} {
			if got := ownerOnlyReasonIn(note); got != want {
				t.Errorf("%s, %s: ownerOnlyReasonIn = %q, want %q", by, name, got, want)
			}
		}
	}
	for _, note := range []string{"", "Is this about money?", "The money (spending money) is fine.", "He said **Blocked by:** money (spending money) before."} {
		if got := ownerOnlyReasonIn(note); got != "" {
			t.Errorf("ownerOnlyReasonIn(%q) = %q, want none", note, got)
		}
	}
}

// TestRelativePathIsNoSecret: a path with one slash and a file extension is plain text.
func TestRelativePathIsNoSecret(t *testing.T) {
	t.Parallel()
	for _, path := range []string{
		".factory-scratch/step7-land-prompt.md",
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
			"Approved, if the landing follows " + path + " as written.",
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
		"random before a path":                   random + " goes with .factory-scratch/step7-land-prompt.md",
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
