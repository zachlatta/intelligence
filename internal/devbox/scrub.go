package devbox

import (
	"bytes"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// Bounds on a kept diagnostic summary.
const (
	maxDiagnosticInput = 64 << 10 // what devbox-diagnose prints at most
	maxDiagnosticBytes = 12 << 10
	maxDiagnosticLines = 130
	maxDiagnosticLine  = 240
)

var (
	ansiEscape = regexp.MustCompile(`\x1b(?:\[[0-9;?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\)?|.)`)

	// A line that so much as names a credential is left out whole: what a program writes around one
	// has too many shapes to cut it out of the middle.
	namesCredential = regexp.MustCompile(`(?i)authori[sz]ation|bearer|cookie|passw|passphrase|passcode|\b(?:pass|pwd)\b|secret|token|credential|` +
		`oauth|jwt|luks|\bpin\b|(?:api|auth|access|private|priv|node|machine|host|client|session|signing|encryption|pre-?shared|join|ssh|wg)[-_ ]?keys?\b|session[-_ ]?id|\bkey\s*[=:]`)

	pemBegins = regexp.MustCompile(`-{3,} ?BEGIN\b`)
	pemEnds   = regexp.MustCompile(`-{3,} ?END\b`)

	// What such a line would have said that matters here, in words of our own.
	diagnosticHints = []struct {
		says *regexp.Regexp
		hint string
	}{
		{regexp.MustCompile(`(?i)invalid key|key \S* ?(?:is )?(?:not valid|expired|revoked)|unable to validate api key|auth ?key.*(?:expired|invalid|revoked|not valid)`),
			"Tailscale refused the box's join key (invalid, expired or revoked)"},
		{regexp.MustCompile(`(?i)bad or missing host key|\b401\b.*unauthorized|unauthorized.*\b401\b`),
			"Intelligence refused the box's host key"},
	}

	// Each match is replaced, in order, in the lines that are kept.
	diagnosticCuts = []struct {
		find *regexp.Regexp
		put  string
	}{
		{regexp.MustCompile(`(?i)login\.tailscale\.com/\S*`), "login.tailscale.com/" + redacted},
		{regexp.MustCompile(`(?i)\b([a-z][a-z0-9+.-]*://)[^\s/@]*@`), "${1}" + redacted + "@"},
		{regexp.MustCompile(`([?&#;][^\s=&]{1,64}=)[^\s&]*`), "${1}" + redacted},
		{regexp.MustCompile(`(?i)\bbasic\s+\S+`), "Basic " + redacted},
		{regexp.MustCompile(`(?i)\b(?:tskey|sk|pk|rk|gh[a-z]|github_[a-z]+|glpat|xox[a-z]|xapp|ibk|irt|igt|iapt|iaptc|isql|hf|npm|pypi|ya29)[-_.]\S{4,}`), redacted},
		{regexp.MustCompile(`(?:AKIA|ASIA|AIza|eyJ)\S{8,}`), redacted},
		// an environment assignment: its value can hold spaces, so the rest of the line goes too
		{regexp.MustCompile(`\b([A-Z][A-Z0-9_]{2,})=.*`), "${1}=" + redacted},
		{regexp.MustCompile(`\b[A-Z0-9]{4}-[A-Z0-9]{4}\b`), redacted}, // a host's enrollment code
	}
	longRun = regexp.MustCompile(`[A-Za-z0-9+/_-]{16,}=*`)
)

const redacted = "[redacted]"

// scrubDiagnostics makes what devbox-diagnose printed safe to keep and bounded. known are secrets
// that must not be there in any case (the box's passphrase). The box's logs are not ours to trust,
// so it errs on the side of losing a line: it drops PEM blocks and lines that name a credential,
// saying how many, then cuts known token shapes, URL logins and queries, environment values and
// every long run of characters that could be a key.
func scrubDiagnostics(raw []byte, known ...[]byte) string {
	cut := len(raw) >= maxDiagnosticInput
	if cut { // the last line may end inside a secret, too short to be recognized
		raw = raw[:maxDiagnosticInput]
		raw = raw[:bytes.LastIndexByte(raw, '\n')+1]
	}
	raw = ansiEscape.ReplaceAll(raw, nil)
	raw = bytes.Map(func(c rune) rune {
		switch {
		case c == '\t':
			return ' '
		case c == '\n', c >= ' ' && c <= '~':
			return c
		}
		return -1 // removed, not replaced: a hidden character must not split a token in two
	}, raw)
	for _, k := range known {
		if len(k) > 0 {
			raw = bytes.ReplaceAll(raw, k, []byte(redacted))
		}
	}

	var out, hints []string
	size, withheld, inPEM := 0, 0, false
	add := func(line string) {
		if len(line) > maxDiagnosticLine {
			line = line[:maxDiagnosticLine] + "..."
		}
		if len(out) >= maxDiagnosticLines || size+len(line)+1 > maxDiagnosticBytes {
			cut = true
			return
		}
		out = append(out, line)
		size += len(line) + 1
	}
	flush := func() {
		if withheld > 0 {
			add(fmt.Sprintf("(left out, as it may hold a credential: %d)", withheld))
			withheld = 0
		}
	}
	for line := range strings.Lines(string(raw)) {
		line = strings.TrimSpace(line)
		for _, h := range diagnosticHints {
			if h.says.MatchString(line) && !slices.Contains(hints, h.hint) {
				hints = append(hints, h.hint)
			}
		}
		begins, ends := pemBegins.MatchString(line), pemEnds.MatchString(line)
		if inPEM || begins || ends || namesCredential.MatchString(line) {
			inPEM = (inPEM || begins) && !ends
			withheld++
			continue
		}
		if line == "" {
			continue
		}
		flush()
		for _, c := range diagnosticCuts {
			line = c.find.ReplaceAllString(line, c.put)
		}
		add(longRun.ReplaceAllStringFunc(line, func(s string) string {
			if looksRandom(s) {
				return redacted
			}
			return s
		}))
	}
	flush()
	if cut {
		out = append(out, "(cut short)")
	}
	for i, h := range hints {
		hints[i] = "Likely: " + h
	}
	return strings.Join(append(hints, out...), "\n")
}

// looksRandom: a run of 16 or more characters that could be a key, a hash or an id: words and paths
// have no digits among their letters, or are short.
func looksRandom(s string) bool {
	var upper, lower, digit, other int
	hex := true
	for _, c := range s {
		switch {
		case c >= '0' && c <= '9':
			digit++
			continue
		case c >= 'A' && c <= 'Z':
			upper++
		case c >= 'a' && c <= 'z':
			lower++
		default:
			other++
		}
		hex = hex && (c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F')
	}
	mixed := upper > 1 && lower > 1
	return hex || digit > 0 && upper+lower > 0 && (len(s) >= 20 || mixed) || mixed && len(s) >= 32
}
