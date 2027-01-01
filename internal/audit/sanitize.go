package audit

import (
	"strings"
	"unicode/utf8"
)

// safeKeys are metadata keys whose names contain words like "token", "key", "secret", or
// "content" but hold only identifiers, counts, prefixes, booleans, or lengths.
var safeKeys = map[string]bool{
	"token_id":         true,
	"token_prefix":     true,
	"key_id":           true,
	"key_prefix":       true,
	"cap_tokens":       true,
	"used_tokens":      true,
	"ttl_seconds":      true,
	"ttl_days":         true,
	"content_bytes":    true,
	"size_bytes":       true,
	"file_count":       true,
	"changed_fields":   true,
	"has_password":     true,
	"has_secret":       true,
	"secret_name":      true,
	"secret_count":     true,
	"host_key_revoked": true,
	"session_count":    true,
	"auth_source":      true,
	"endpoint_host":    true,
	"approval":         true,
	"sensitivity":      true,
	"header_name":      true,
	"header_scheme":    true,
	"field":            true,
	"vault_item_id":    true,
	"fingerprint":      true,
	"fingerprints":     true,
	"host_keys":        true,
	"mcp_tokens":       true,

	"run_credential_id":     true,
	"derived_credential_id": true,
	"request_hash":          true,
}

// sensitiveSubstrings are field-name substrings that must never carry raw values in audit.
var sensitiveSubstrings = []string{
	"password",
	"secret",
	"token",
	"cookie",
	"hash",
	"authorization",
	"credential",
	"private_key",
	"ciphertext",
	"p256dh",
	"content",
	"body",
	"message",
	"transcript",
	"raw_file",
	"file_data",
	"oauth_code",
}

// sensitiveExactKeys are exact lowercased keys that might hold raw text, secrets, or endpoints.
var sensitiveExactKeys = map[string]bool{
	"key":        true,
	"auth":       true,
	"file":       true,
	"text":       true,
	"input":      true,
	"code":       true,
	"state":      true,
	"endpoint":   true,
	"value":      true,
	"grant":      true,
	"ticket":     true,
	"prompt":     true,
	"definition": true,
}

// secretPrefixes are known credential prefixes that must never appear in audit values.
var secretPrefixes = []string{
	"ibk_",
	"imcp_",
	"iwfk_",
	"isql_",
	"iapt_",
	"irt_",
	"igt_",
	"Bearer ",
	"bearer ",
	"$argon2id$",
	"-----BEGIN ",
	"sk-ant-",
	"sk-proj-",
	"ghp_",
	"ghs_",
	"gho_",
}

// SanitizeSummary returns a deep copy of in with any sensitive keys omitted and any
// secret-shaped string values redacted.
func SanitizeSummary(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		if isSensitiveKey(k) {
			continue
		}
		lk := strings.ToLower(strings.TrimSpace(k))
		if (lk == "token_prefix" || lk == "key_prefix") && isShortPrefix(v) {
			out[k] = v
			continue
		}
		out[k] = sanitizeValue(v)
	}
	return out
}

func isShortPrefix(v any) bool {
	s, ok := v.(string)
	return ok && len(s) <= 16
}

func isSensitiveKey(key string) bool {
	lk := strings.ToLower(strings.TrimSpace(key))
	if safeKeys[lk] {
		return false
	}
	if sensitiveExactKeys[lk] {
		return true
	}
	for _, sub := range sensitiveSubstrings {
		if strings.Contains(lk, sub) {
			return true
		}
	}
	return false
}

func sanitizeValue(v any) any {
	switch val := v.(type) {
	case string:
		return sanitizeString(val)
	case map[string]any:
		return SanitizeSummary(val)
	case []any:
		out := make([]any, len(val))
		for i, item := range val {
			out[i] = sanitizeValue(item)
		}
		return out
	case []string:
		out := make([]string, len(val))
		for i, item := range val {
			out[i] = sanitizeString(item)
		}
		return out
	default:
		return v
	}
}

// maxText is the most bytes of a text that are kept.
const maxText = 512

func sanitizeString(s string) string {
	s = strings.ReplaceAll(strings.ToValidUTF8(s, ""), "\x00", "")
	for _, p := range secretPrefixes {
		if strings.Contains(s, p) {
			return "[redacted]"
		}
	}
	if len(s) > maxText {
		cut := maxText
		for !utf8.RuneStart(s[cut]) { // never through a character: Postgres refuses half of one
			cut--
		}
		return s[:cut] + "…"
	}
	return s
}
