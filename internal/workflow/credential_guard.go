package workflow

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/attachment"
)

const (
	// DefaultCredentialSecretName is the secret slot automatically added to credential asks
	// that carry no explicit --secret, and the name used when a plain reply looks like a secret.
	DefaultCredentialSecretName = "Credential"

	// DefaultCredentialSecretPurpose explains the automatic Credential password field.
	DefaultCredentialSecretPurpose = "Paste any password, code or secret link here, not in the reply"

	// InputCredentialSecretName names the secret made of more input that looks like one; a run's next
	// ones are "Input credential 2" and so on.
	InputCredentialSecretName = "Input credential"

	// InputCredentialSecretPurpose tells such a secret from the ones attached at launch.
	InputCredentialSecretPurpose = "Sent to the run as more input"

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

	// namedValueRe is a value written with its name: id='...', --base=main.
	namedValueRe = regexp.MustCompile(`^-{0,2}([A-Za-z][A-Za-z0-9_.-]{0,39})=(.+)$`)

	// plainNameRe is the names whose plain values are guidance: an id, a git ref, a path. Any other name
	// may be a secret's (DB_PW, PIN), and secretIDRe is the ids that may be.
	plainNameRe = regexp.MustCompile(`(?i)^(?:(?:[a-z0-9_]+[._])?id|(?:base|head|target|source)?[-_]?(?:branch|ref|commit|sha)|base|head|branch-prefix|log-opts|` +
		`host|lane|slug|path|dir|file|cgroup-parent)$`)
	secretIDRe = regexp.MustCompile(`(?i)pass|pw|secret|token|key|cred|auth|cookie|sess|login|client|jwt|otp|pin|sig|nonce|csrf`)

	// settingRe is a value too small to be a secret under any name: a switch, a count of one or two digits.
	settingRe = regexp.MustCompile(`^(?i:true|false|yes|no|on|off|none|[0-9]{1,2})$`)

	// plainValueRe is words, numbers, dates and hex between dots, dashes and at most slashes: a path,
	// a branch, a version, a range of commits.
	plainValueRe = regexp.MustCompile(`^` + filePathName + `(?:/` + filePathName + `)*$`)

	// migrationNameRe is a UTC time stamp and a name of plain words after it.
	migrationNameRe = regexp.MustCompile(`^[0-9]{8}T[0-9]{4,6}Z?(?:_[a-z]{1,30}[0-9]{0,4})+(?:\.[a-z]{2,4})?$`)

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
	if migrationNameRe.MatchString(w) || isPlainNamedValue(w) {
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

// isPlainNamedValue reports whether w is a named value with nothing random in it (id='<a UUID>',
// --base=origin/main), under one of the names that are no secret's, or a mere setting.
func isPlainNamedValue(w string) bool {
	m := namedValueRe.FindStringSubmatch(w)
	if m == nil {
		return false
	}
	v := strings.Trim(m[2], "\"'`<>")
	if plainValueRe.MatchString(m[1]) && settingRe.MatchString(v) {
		return true
	}
	if !plainNameRe.MatchString(m[1]) || secretIDRe.MatchString(m[1]) {
		return false
	}
	return uuidRe.MatchString(v) || plainValueRe.MatchString(v)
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
		storedBy = secretSender(ctx, tx, r)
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
		var askEventID int64
		if err := tx.QueryRow(ctx, `SELECT coalesce(max(id), 0) FROM workflow_run_events WHERE run_id = $1 AND kind = 'ask'`, r.ID).Scan(&askEventID); err != nil {
			return "", err
		}
		row, err = e.insertStoredSecret(ctx, tx, r, askEventID, DefaultCredentialSecretName, DefaultCredentialSecretPurpose, val, storedBy, now, expires)
		if err != nil {
			return "", err
		}
	}

	return e.sealedMessage(ctx, tx, r, row, expires, "replied with a value")
}

// insertStoredSecret seals val as a new stored secret of r called name, of the ask askEventID (0 for none).
func (e *Engine) insertStoredSecret(ctx context.Context, tx pgx.Tx, r run, askEventID int64, name, purpose, val, storedBy string, now, expires time.Time) (pendingSecretRow, error) {
	row := pendingSecretRow{Name: name}
	if err := tx.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&row.ID); err != nil {
		return row, err
	}
	sealed, err := e.SecretBox.Seal([]byte(val), secretAAD(row.ID, r.ID, r.Account))
	if err != nil {
		return row, errors.New("could not seal the secret")
	}
	var ask any
	source := "launch"
	if askEventID > 0 {
		ask, source = askEventID, "ask"
	}
	_, err = tx.Exec(ctx, `INSERT INTO workflow_run_secrets
		(id, run_id, account_id, ask_event_id, source, position, name, purpose, status, ciphertext, stored_by, stored_at, expires_at, created_at)
		VALUES ($1, $2, $3, $4, $5, 0, $6, $7, 'stored', $8, $9, $10, $11, $10)`,
		row.ID, r.ID, r.Account, ask, source, name, purpose, sealed, storedBy, now, expires)
	return row, err
}

// secretSender names who gave a secret in words of theirs: the sender ctx carries, or Zach's username.
func secretSender(ctx context.Context, tx pgx.Tx, r run) string {
	name := inputSender(inputSourceFrom(ctx))
	if name == "" {
		_ = tx.QueryRow(ctx, `SELECT username FROM accounts WHERE id = $1`, r.Account).Scan(&name)
	}
	return name
}

// sealedMessage records that row holds what the sender sent, and returns what the orchestrator gets in its
// place: who sent it (did is what they did) and how to fetch it.
func (e *Engine) sealedMessage(ctx context.Context, tx pgx.Tx, r run, row pendingSecretRow, expires time.Time, did string) (string, error) {
	if err := e.event(ctx, tx, r, "secret_stored", ptr(r.Step), nil,
		fmt.Sprintf("Stored secret %q (encrypted; expires %s or when the run ends)", row.Name, expires.UTC().Format(time.RFC3339))); err != nil {
		return "", err
	}
	sender := inputSender(inputSourceFrom(ctx))
	if sender == "" {
		sender = "Zach"
	}
	container := r.Runtime == RuntimeContainer
	return fmt.Sprintf("%s %s that looked like a secret, so Intelligence stored it encrypted as %q instead of recording it in plain text. "+
		"It is fetchable only with the host key of %s (by any agent of this run there), and wiped at %s or when the run ends, whichever is first.\n\n%s\n\n%s",
		sender, did, row.Name, r.Host, expires.UTC().Format(time.RFC3339), secretFetchLine(r.ID, container, row), secretFetchRules(container)), nil
}

// sealInput is what goes to r for more input text: text itself or, when it looks like a secret, a message
// that says who sent it and how to fetch it, with all of text sealed under a name of its own (never in a
// secret an ask waits for: input answers no question). The files attached to it stay named. Input that
// cannot be sealed is refused. The caller holds r's row.
func (e *Engine) sealInput(ctx context.Context, tx pgx.Tx, r run, text string) (_ string, sealed bool, _ error) {
	if !LooksLikeSecretReply(text) {
		return text, false, nil
	}
	const hint = "this input looks like a secret, and %s: give a secret in a secret field instead (one on the run's launch form, or one the run asks for with `intelligence workflow ask --secret`)"
	if e.SecretBox == nil {
		return "", false, bad(hint, "secret storage is not configured on this server")
	}
	if len(text) > maxSecretValue {
		return "", false, bad(hint, fmt.Sprintf("a secret can be at most %d KiB", maxSecretValue>>10))
	}
	names, err := tx.Query(ctx, `SELECT lower(name) FROM workflow_run_secrets WHERE run_id = $1`, r.ID)
	if err != nil {
		return "", false, err
	}
	taken, err := pgx.CollectRows(names, pgx.RowTo[string])
	if err != nil {
		return "", false, err
	}
	name := InputCredentialSecretName
	for n := 2; slices.Contains(taken, strings.ToLower(name)); n++ {
		name = fmt.Sprintf("%s %d", InputCredentialSecretName, n)
	}
	now := e.Now()
	expires := now.Add(SecretTTL)
	row, err := e.insertStoredSecret(ctx, tx, r, 0, name, InputCredentialSecretPurpose, text, secretSender(ctx, tx, r), now, expires)
	if err != nil {
		return "", false, err
	}
	msg, err := e.sealedMessage(ctx, tx, r, row, expires, "sent more input")
	if err != nil {
		return "", false, err
	}
	if files := attachment.Reference.FindAllString(text, -1); len(files) > 0 {
		msg += "\n\nAttached to it:\n" + strings.Join(files, "\n")
	}
	return msg, true, nil
}
