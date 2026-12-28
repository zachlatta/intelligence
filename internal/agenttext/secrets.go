// Package agenttext refuses credentials before text enters an agent transcript.
package agenttext

import (
	"errors"
	"regexp"
	"strings"
)

// PDW access keys, Intelligence host keys, bot device alert keys (ibak_), MCP keys, workflow API
// keys, read-only SQL tokens (isql_), and V2 run credentials (irt_) and gateway tokens (igt_).
// The Intelligence keys contain 32 random bytes encoded as unpadded URL-safe base64 (43
// characters). irt_ and igt_ must start a word, so an identifier that merely ends in "irt" or
// "igt" (shirt_size_...) is not one.
var secret = regexp.MustCompile(`pdw_[a-z0-9]{12,24}_[A-Za-z0-9_-]{30,}|(?:ibk_|ibak_|imcp_|iwfk_|isql_)[A-Za-z0-9_-]{43,}|\b(?:irt_|igt_)[A-Za-z0-9_-]{43,}`)

// ErrCredential identifies a permanent refusal without exposing the matched text.
var ErrCredential = errors.New("refusing agent text containing a credential; pass an environment variable name or a 0600 file path instead")

// prefixes are the literals every match of secret starts with. Most text holds none, and checking
// for them is far cheaper than running secret's repetition counts over the whole text.
var prefixes = []string{"pdw_", "ibk_", "ibak_", "imcp_", "iwfk_", "isql_", "irt_", "igt_"}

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
