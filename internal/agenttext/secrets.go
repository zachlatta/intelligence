// Package agenttext refuses credentials before text enters an agent transcript.
package agenttext

import (
	"regexp"
	"strings"

	"github.com/zachlatta/intelligence/internal/audit"
)

// PDW access keys, Intelligence host keys, bot device alert keys (ibak_), MCP keys, workflow API
// keys, read-only SQL tokens (isql_), agent approval tokens (iapt_) and their claim secrets
// (iaptc_), host PDW keys (ihp_), V2 run credentials (irt_) and gateway tokens (igt_), and presigned
// embed tokens (v1.<account>.<issued at, ms>.<expiry, s>.<signature>; b1. and m1. tokens have the
// issue time in µs, and the session or MCP token before the signature), alone or in a link, and the
// proof that a review panel is in a signed-in browser (p1.<account>.<session>.<issued at, µs>.<expiry,
// s>.<signature>). A new kind of secret joins this pattern, prefixes and the test's list.
// The Intelligence keys contain 32 random bytes encoded as unpadded URL-safe base64 (43
// characters). irt_ and igt_ must start a word, so an identifier that merely ends in "irt" or
// "igt" (shirt_size_...) is not one.
var secret = regexp.MustCompile(`pdw_[a-z0-9]{12,24}_[A-Za-z0-9_-]{30,}|(?:ibk_|ibak_|imcp_|iwfk_|isql_|iapt_|iaptc_|ihp_)[A-Za-z0-9_-]{43,}|\b(?:irt_|igt_)[A-Za-z0-9_-]{43,}|v1\.[0-9]{1,19}\.[0-9]{13}\.[0-9]{10}\.[A-Za-z0-9_-]{43}` +
	`|[bm]1\.[0-9]{1,19}\.[0-9]{16}\.[0-9]{10}\.[0-9a-f-]{36}\.[A-Za-z0-9_-]{43}|p1\.[0-9]{1,19}\.[0-9a-f-]{36}\.[0-9]{16}\.[0-9]{10}\.[A-Za-z0-9_-]{43}`)

// ErrCredential identifies a permanent refusal without exposing the matched text.
var ErrCredential error = audit.Words("refusing agent text containing a credential; pass an environment variable name or a 0600 file path instead")

// prefixes are the literals every match of secret starts with. Most text holds none, and checking
// for them is far cheaper than running secret's repetition counts over the whole text.
var prefixes = []string{"pdw_", "ibk_", "ibak_", "imcp_", "iwfk_", "isql_", "iapt_", "iaptc_", "ihp_", "irt_", "igt_", "v1.", "b1.", "m1.", "p1."}

func Validate(text string) error {
	if !containsAny(text, prefixes) {
		return nil
	}
	if secret.MatchString(text) {
		return ErrCredential
	}
	return nil
}

// Redact is text with each credential that Validate refuses taken out.
func Redact(text string) string {
	if !containsAny(text, prefixes) {
		return text
	}
	return secret.ReplaceAllString(text, "…")
}

func Checked(text string) (string, error) {
	if err := Validate(text); err != nil {
		return "", err
	}
	return text, nil
}

func containsAny(text string, subs []string) bool {
	for _, sub := range subs {
		if strings.Contains(text, sub) {
			return true
		}
	}
	return false
}
