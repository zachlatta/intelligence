package workflow

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	// DefaultCredentialSecretName is the secret slot automatically added to credential asks
	// that carry no explicit --secret, and the name used when a plain reply looks like a secret.
	DefaultCredentialSecretName = "Credential"

	// DefaultCredentialSecretPurpose explains the automatic Credential password field.
	DefaultCredentialSecretPurpose = "Paste any password, code or secret link here, not in the reply"

	// RedactedSecretReplyText is stored in workflow_run_events when a plain reply looks like a secret.
	RedactedSecretReplyText = "secret stored as Credential"
)

var (
	// Ask note heuristic: a request/need/missing/blocked verb followed closely on the same line
	// by a credential noun (password, credential code, credential key, credential token, or secret link).
	// Matched against lowercased note text for speed.
	askCredentialNoteRe = regexp.MustCompile(
		`\b(?:` +
			`need(?:s|ed)?|provid(?:e|ing)|shar(?:e|ing)|past(?:e|ing)|enter(?:ing)?|giv(?:e|ing)|` +
			`send(?:ing)?\s+(?:me|us|the|a|an|over)|suppl(?:y|ying)|requir(?:e|es|ing)|` +
			`missing|blocked\s+on|waiting\s+(?:on|for)|ask(?:ing)?\s+for|reply\s+with` +
			`)\s+(?:no\b)?` +
			`[^\n.!?]{0,45}\b(?:` +
			`passwords?|passphrases?|passcodes?|credentials?|` +
			`(?:sign[- ]?in|log[- ]?in|2fa|two[- ]?factor|mfa|otp|one[- ]?time|verification|verify|security|auth(?:entication)?|confirmation|recovery|backup|enroll(?:ment)?|pairing|invite|access|sms|email|totp|authenticator|6[- ]?digit|six[- ]?digit|pin)\s+codes?|` +
			`(?:2fa|mfa|otp|totp)\b|` +
			`(?:api|secret|private|ssh|gpg|pgp|signing|access|encryption|decryption|sealing|master|licen[cs]e|deploy(?:ment)?|service[- ]?account|webhook|client|auth(?:entication)?|recovery|backup|bearer|stripe|openai|anthropic|gemini|github|aws|gcp|azure|cloudflare|resend|postmark|sendgrid|twilio|sentry|linear|notion|airtable|slack|discord|tailscale|vapid|pem)\s+keys?|` +
			`(?:api|auth(?:entication)?|access|bearer|oauth|refresh|session|bot|github|gh|slack|stripe|vercel|cloudflare|tailscale|pdw|gateway|client|personal|pat|secret|signing|webhook|invite|install(?:ation)?|enroll(?:ment)?|log[- ]?in|admin|service|csrf|jwt|vault|npm|pypi|docker|registry|publish|deploy(?:ment)?|upload|scoped)\s+tokens?|` +
			`(?:client|api|app|webhook|signing|shared)[- ]?secrets?|` +
			`secret[- ]?links?|one[- ]?time[- ]?links?|1password[- ]?links?` +
			`)`,
	)

	// Negated phrases like "needs no password" or "requires no API key" are not asking for a credential.
	askNegatedCredRe = regexp.MustCompile(`\b(?:need(?:s|ed)?|requir(?:e|es|ing))\s+(?:\*{0,2}\s*)?no\b`)

	// Well-known secret/token prefixes in plain replies.
	secretTokenPrefixRe = regexp.MustCompile(
		`\b(?:` +
			`igt_[A-Za-z0-9_-]{16,}|` +
			`sk-[A-Za-z0-9_-]{16,}|` +
			`(?:sk|rk)_(?:live|test)_[A-Za-z0-9]{16,}|` +
			`whsec_[A-Za-z0-9]{16,}|` +
			`gh[pousr]_[A-Za-z0-9]{20,}|` +
			`github_pat_[A-Za-z0-9_]{20,}|` +
			`(?:AKIA|ASIA)[0-9A-Z]{16}|` +
			`xox[baprs]-[A-Za-z0-9-]{16,}|` +
			`AIza[0-9A-Za-z_-]{30,}|` +
			`tskey-[a-z]+-[A-Za-z0-9_-]{16,}|` +
			`re_[A-Za-z0-9_]{16,}|` +
			`SG\.[A-Za-z0-9_-]{16,}\.[A-Za-z0-9_-]{16,}|` +
			`lin_api_[A-Za-z0-9]{20,}|` +
			`npm_[A-Za-z0-9]{20,}|` +
			`pypi-[A-Za-z0-9_-]{20,}|` +
			`hf_[A-Za-z0-9]{20,}|` +
			`gsk_[A-Za-z0-9]{20,}|` +
			`pplx-[A-Za-z0-9]{20,}|` +
			`dp\.st\.[A-Za-z0-9_-]{20,}|` +
			`pdw_[A-Za-z0-9_-]{16,}|` +
			`eyJ[A-Za-z0-9_-]{10,}\.eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}` +
			`)\b`,
	)

	pemPrivateKeyRe = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----`)

	urlInTextRe = regexp.MustCompile(`https?://[^\s<>()"'\x60]+`)

	hexWordRe = regexp.MustCompile(`^[0-9a-fA-F]+$`)

	kebabSlugRe = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+){2,}$`)

	// relativeFilePathRe is a path of one folder and a file (docs/plan-2026.md, internal/foo_v2.go:12):
	// one slash, a common file extension, and names made only of filePathWord. A random token holds
	// letters and digits, or upper and lower case, in an order no such word has.
	relativeFilePathRe = regexp.MustCompile(`^(?:~|` + filePathName + `)?/` + filePathName +
		`\.(?:md|mdx|txt|log|go|mod|sum|sql|js|mjs|cjs|jsx|ts|tsx|css|scss|html?|json|jsonl|ya?ml|toml|ini|cfg|conf|sh|bash|py|ipynb|rb|rs|java|kt|swift|c|h|cc|cpp|hpp|cs|php|lua|` +
		`proto|graphql|csv|tsv|xml|svg|png|jpe?g|gif|webp|pdf|docx|xlsx|pptx|zip|gz|tar|diff|patch|lock|service)` +
		`(?::[0-9]{1,6}){0,2}$`)
)

const (
	// filePathWord is one word of a file's name: plain, UPPER or CamelCase letters with up to four
	// digits after them (plan, README, OrderQueue, step7, Q3), a number or date, a UTC time stamp, or
	// lowercase hex (a commit or part of a UUID, which are no secrets outside a path either).
	filePathWord = `(?:[a-z]{1,30}[0-9]{0,4}|[A-Z][0-9]{0,4}|[A-Z]{2,15}|[A-Z][a-z]{2,}(?:[A-Z][a-z]{2,})*[0-9]{0,4}|[a-z]{2,}(?:[A-Z][a-z]{2,})+[0-9]{0,4}|` +
		`[0-9]{1,8}|[0-9]{8}T[0-9]{4,6}Z?|[0-9a-f]+)`
	filePathName = `[._-]*` + filePathWord + `(?:[._-]+` + filePathWord + `)*`
)

// isRelativeFilePath reports whether w is a path of one folder and a file (relativeFilePathRe).
func isRelativeFilePath(w string) bool { return relativeFilePathRe.MatchString(w) }

// secretShareHosts are hosts whose URLs are one-time or temporary secret-sharing links.
var secretShareHosts = []string{
	"share.1password.com",
	"share.1password.eu",
	"share.1password.ca",
	"onetimesecret.com",
	"pwpush.com",
	"yopass.se",
	"privnote.com",
	"ots.fyi",
	"send.bitwarden.com",
	"share.doppler.com",
	"scrt.link",
	"secretnote.io",
}

// AskNeedsCredentialSlot reports whether an ask without explicit --secret should automatically
// get an optional "Credential" password slot.
func AskNeedsCredentialSlot(blockedBy, note string) bool {
	if strings.EqualFold(strings.TrimSpace(blockedBy), "credential") {
		return true
	}
	lower := strings.ToLower(note)
	for _, m := range askCredentialNoteRe.FindAllString(lower, -1) {
		if !askNegatedCredRe.MatchString(m) {
			return true
		}
	}
	return false
}

func defaultCredentialSlot() SecretRequest {
	return SecretRequest{
		Name:    DefaultCredentialSecretName,
		Purpose: DefaultCredentialSecretPurpose,
	}
}

// insertInferredCredentialSlot records an optional "Credential" password slot guessed only from
// the ask text heuristic (not from --secret or --blocked-by credential). Because inferred=true,
// it still offers a masked password field on the run page and is reused when a secret is pasted
// in a plain reply, without setting ask_blocked_by='credential', escalating the run to the owner,
// or blocking bot/agent approval.
func (e *Engine) insertInferredCredentialSlot(ctx context.Context, tx pgx.Tx, r run, askEventID int64) error {
	slot := defaultCredentialSlot()
	_, err := tx.Exec(ctx, `INSERT INTO workflow_run_secrets
		(run_id, account_id, ask_event_id, position, name, purpose, username, multiline, inferred, created_at)
		VALUES ($1, $2, $3, 0, $4, $5, $6, $7, true, $8)`,
		r.ID, r.Account, askEventID, slot.Name, slot.Purpose, slot.Username, slot.Multiline, e.Now())
	return err
}

// LooksLikeSecretReply reports whether a plain reply to an ask looks like it contains a secret
// (a secret-sharing URL, a prefixed token or PEM key, or a long high-entropy word).
func LooksLikeSecretReply(text string) bool {
	if strings.TrimSpace(text) == "" {
		return false
	}
	if pemPrivateKeyRe.MatchString(text) {
		return true
	}
	if secretTokenPrefixRe.MatchString(text) {
		return true
	}
	for _, rawURL := range urlInTextRe.FindAllString(text, -1) {
		if isSecretShareURL(rawURL) {
			return true
		}
	}
	for _, field := range strings.Fields(text) {
		if isHighEntropySecretWord(field) {
			return true
		}
	}
	return false
}

// sealsReply reports whether a reply's text is stored as a secret instead of being sent as text.
func (e *Engine) sealsReply(text string) bool {
	return e.SecretBox != nil && LooksLikeSecretReply(text)
}

func isSecretShareURL(raw string) bool {
	raw = strings.TrimRight(raw, ".,;:!?)>\"'`")
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	for _, h := range secretShareHosts {
		if host == h || strings.HasSuffix(host, "."+h) {
			return true
		}
	}
	// Bitwarden / Vaultwarden Send links on any self-hosted domain (/#/send/...).
	if strings.HasPrefix(strings.ToLower(u.Fragment), "/send/") {
		return true
	}
	// 1Password share links on regional domains (e.g. share.1password.*).
	if strings.HasPrefix(host, "share.1password.") {
		return true
	}
	// Doppler / Infisical share paths.
	lowerPath := strings.ToLower(u.Path)
	if (host == "doppler.com" || strings.HasSuffix(host, ".doppler.com") ||
		host == "infisical.com" || strings.HasSuffix(host, ".infisical.com")) &&
		strings.HasPrefix(lowerPath, "/share") {
		return true
	}
	return false
}

func isHighEntropySecretWord(raw string) bool {
	w := strings.Trim(raw, "\"'`()[]{}<>.,;:!?")
	if len(w) < 20 {
		return false
	}
	// Skip URLs, emails, file paths, UUIDs, pure hex (commit SHAs/hashes), and kebab-case slugs.
	lower := strings.ToLower(w)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") ||
		strings.HasPrefix(lower, "mailto:") || strings.HasPrefix(lower, "ssh://") ||
		strings.HasPrefix(lower, "git@") || strings.Contains(w, "://") {
		return false
	}
	if uuidRe.MatchString(w) {
		return false
	}
	if hexWordRe.MatchString(w) {
		return false
	}
	if kebabSlugRe.MatchString(w) {
		return false
	}
	// Skip JSON/code fragments with internal structural punctuation.
	if strings.ContainsAny(w, `",[]{};()`) {
		return false
	}
	// Skip file paths like /w/app/internal/workflow/engine.go or internal/workflow/engine.go.
	if strings.Count(w, "/") >= 2 {
		return false
	}
	// Skip a shorter one, like docs/plan-2026.md, only when nothing in it looks random.
	if isRelativeFilePath(w) {
		return false
	}
	// Skip email addresses (e.g. alice@example.com).
	if at := strings.IndexByte(w, '@'); at > 0 && strings.Contains(w[at+1:], ".") && !strings.ContainsAny(w, ":/\\") {
		return false
	}

	var hasLower, hasUpper, hasDigit, hasSymbol, hasNonIdentSymbol bool
	for i := 0; i < len(w); i++ {
		c := w[i]
		switch {
		case c >= 'a' && c <= 'z':
			hasLower = true
		case c >= 'A' && c <= 'Z':
			hasUpper = true
		case c >= '0' && c <= '9':
			hasDigit = true
		case c > 0x20 && c < 0x7f:
			hasSymbol = true
			if c != '.' && c != '-' && c != '_' && c != ':' {
				hasNonIdentSymbol = true
			}
		default:
			// Non-ASCII prose or control characters are not a random ASCII secret token.
			return false
		}
	}
	classes := 0
	if hasLower {
		classes++
	}
	if hasUpper {
		classes++
	}
	if hasDigit {
		classes++
	}
	if hasSymbol {
		classes++
	}
	// Require at least 3 character classes (eliminates CamelCase, snake_case, and plain words).
	if classes < 3 {
		return false
	}
	// Without mixed case, lowercase+digits+identifier punctuation (like tag:foo-bar-123 or v1.2.3-rc1)
	// is almost always a slug, tag, or version string rather than a random secret.
	if !(hasLower && hasUpper) && !hasNonIdentSymbol {
		return false
	}
	// Without digits, upper+lower+identifier punctuation (like Foo_Bar.Baz) is an identifier.
	if !hasDigit && !hasNonIdentSymbol {
		return false
	}
	return shannonEntropy(w) >= 3.8
}

func shannonEntropy(s string) float64 {
	if len(s) == 0 {
		return 0
	}
	var counts [256]int
	for i := 0; i < len(s); i++ {
		counts[s[i]]++
	}
	n := float64(len(s))
	var h float64
	for _, c := range counts {
		if c == 0 {
			continue
		}
		p := float64(c) / n
		h -= p * math.Log2(p)
	}
	return h
}

// storePlainReplyAsSecret seals a secret-looking plain reply as the run's "Credential" secret
// (reusing a pending "Credential" slot on the current ask if present, otherwise inserting a new
// stored row) and returns the orchestrator message telling it how to fetch the secret.
func (e *Engine) storePlainReplyAsSecret(ctx context.Context, tx pgx.Tx, r run, actor APIActor, val string) (string, error) {
	if len(val) > maxSecretValue {
		return "", bad("a secret value can be at most %d KiB", maxSecretValue>>10)
	}
	storedBy := actor.KeyName
	if storedBy == "" {
		_ = tx.QueryRow(ctx, `SELECT username FROM accounts WHERE id = $1`, r.Account).Scan(&storedBy)
	}
	now := e.Now()
	expires := now.Add(SecretTTL)

	pending, err := loadPendingSecrets(ctx, tx, r.ID)
	if err != nil {
		return "", err
	}
	var target *pendingSecretRow
	for i := range pending {
		if strings.EqualFold(pending[i].Name, DefaultCredentialSecretName) {
			target = &pending[i]
			break
		}
	}

	var row pendingSecretRow
	if target != nil {
		sealed, err := e.SecretBox.Seal([]byte(val), secretAAD(target.ID, r.ID, r.Account))
		if err != nil {
			return "", errors.New("could not seal the secret")
		}
		if _, err := tx.Exec(ctx, `UPDATE workflow_run_secrets
			SET status = 'stored', ciphertext = $2, stored_by = $3, stored_at = $4, expires_at = $5
			WHERE id = $1 AND run_id = $6 AND status = 'pending'`,
			target.ID, sealed, storedBy, now, expires, r.ID); err != nil {
			return "", err
		}
		row = *target
	} else {
		var secID string
		if err := tx.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&secID); err != nil {
			return "", err
		}
		sealed, err := e.SecretBox.Seal([]byte(val), secretAAD(secID, r.ID, r.Account))
		if err != nil {
			return "", errors.New("could not seal the secret")
		}
		var askEventID int64
		if err := tx.QueryRow(ctx, `SELECT coalesce(max(id), 0) FROM workflow_run_events WHERE run_id = $1 AND kind = 'ask'`, r.ID).Scan(&askEventID); err != nil {
			return "", err
		}
		var askIDArg any
		source := "launch"
		if askEventID > 0 {
			askIDArg = askEventID
			source = "ask"
		}
		if _, err := tx.Exec(ctx, `INSERT INTO workflow_run_secrets
			(id, run_id, account_id, ask_event_id, source, position, name, purpose, status, ciphertext, stored_by, stored_at, expires_at, created_at)
			VALUES ($1, $2, $3, $4, $5, 0, $6, $7, 'stored', $8, $9, $10, $11, $10)`,
			secID, r.ID, r.Account, askIDArg, source, DefaultCredentialSecretName, DefaultCredentialSecretPurpose, sealed, storedBy, now, expires); err != nil {
			return "", err
		}
		row = pendingSecretRow{ID: secID, Name: DefaultCredentialSecretName}
	}

	if err := e.event(ctx, tx, r, "secret_stored", ptr(r.Step), nil,
		fmt.Sprintf("Stored secret %q (encrypted; expires %s or when the run ends)", row.Name, expires.UTC().Format(time.RFC3339))); err != nil {
		return "", err
	}

	fetchLine := secretFetchLine(r.ID, r.Runtime == RuntimeContainer, row)
	msg := fmt.Sprintf("Zach replied with a value that looked like a secret, so Intelligence stored it encrypted as %q instead of recording it in plain text. "+
		"It is fetchable only with the host key of %s (by any agent of this run there), and wiped at %s or when the run ends, whichever is first.\n\n%s\n\n%s",
		row.Name, r.Host, expires.UTC().Format(time.RFC3339), fetchLine, secretFetchRules(r.Runtime == RuntimeContainer))
	return msg, nil
}
