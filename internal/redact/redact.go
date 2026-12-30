// Package redact is the one set of rules that find secrets in text, and what hides them: All for text
// that is only a summary (a session handoff), and Stored and JSON for what is kept as the record of
// what an agent did (its transcript), where only the precise rules apply.
package redact

import (
	"bytes"
	"encoding/json"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Marker replaces a secret.
const Marker = "[REDACTED]"

// A Rule finds one kind of secret. Its pattern stays within what Go and Postgres regular expressions
// share (TestRulesMatchTheSameInPostgres), so stored text can be counted by rule with SQL.
type Rule struct {
	Name string
	// Precise rules match a secret by its own shape, and so hardly ever ordinary code. The others go
	// by the words around a value (token = ...), which would damage a transcript of code.
	Precise bool
	Pattern string

	repl string
	any  []string // literals of which every match holds at least one; nil: the rule reads the whole text
	and  string   // a literal every match holds as well
	wide bool     // a match may go over several lines
	re   *regexp.Regexp

	// links are the kinds of link that Pattern matches (pairLinks), when a link could go on through all of a long text:
	// each is then read only up to where the next of its kind starts (replace).
	links          [][2]string
	starts, linkRe []*regexp.Regexp
}

const (
	keyChar = `[A-Za-z0-9+/=]`
	// keyGap is what may stand between the lines of a private key: line ends, also escaped ones, quotes
	// and commas of a list of strings, line numbers and the marks of a diff, and the key's own headers.
	keyGap = `(?:\\+[nrt]|[\s"',|>:0-9+→-]|(?:Proc-Type|DEK-Info|Version|Comment):[^\n\\]{0,100})*`
	// before is what may stand right before a key: not a letter or digit of a longer word, unless it is
	// the end of an escaped line end, a terminal color or a URL escape.
	before = `(^|[^A-Za-z0-9_]|\\[nrt]|\x1b\[[0-9;]*m|%[0-9A-F]{2})`
	skChar = `[A-Za-z0-9_-]`
	// tokenParam is a URL's token=, also URL-encoded or with & escaped as JSON does.
	tokenParam = `(?:[?&;]|\\+u0026|%3[Ff]|%26)token(?:=|%3[Dd])`
	keyName    = `[A-Z0-9 ]{0,40}PRIVATE KEY(?: BLOCK)?-----`

	// urlSlashes start a URL after its scheme, also as JSON escapes them, once or more.
	urlSlashes = `:(?:\\*/){2}`
	// urlUser is a URL's user name; it may be empty, as in redis://:password@host.
	urlUser  = `[^/\s:@"'\x60<>\\?#]{0,64}`
	urlEsc   = `\\+u00(?:26|3[cCdDeE])` // & < = > as JSON escapes them
	dbScheme = `(?:postgres|postgresql|mysql|mariadb|mongodb|redis|rediss|valkey|amqp|amqps|clickhouse|sqlserver|cockroachdb|nats)(?:\+[a-z0-9]+)?`

	// webEnd and dbEnd are what a password does not hold, inside a class. A database password may hold
	// ? and #, which psql takes unescaped.
	webEnd = dbEnd + `?#`
	dbEnd  = `/\s@"\x60<>\\`
	// urlAfter may stand between a URL and what follows it, inside a class.
	urlAfter = `,;|()'&\[\]`
)

// The parts of a T3 pairing link: a web page's /pair, or t3code://pair (any scheme's). Only a parameter of the link itself is
// its token, so a separator counts only where it is one: ? right after the path, the first #, and each &. The
// link ends where its text does, and what follows that, another link say, is not of it.
const (
	pairAnd   = `(?:&(?:amp;)?|\\+u0026)`
	pairEq    = `(?:=|\\+u003[Dd])`
	pairQuery = `(?:\?|\\+u003[Ff])`
	pairHash  = `(?:#|\\+u0023)`
	// pairAtom is a part of a parameter that holds what else ends a link: a slash as JSON escapes it, a letter after
	// an apostrophe, an IP address, Marker, or words in brackets.
	pairAtom = `\\+/|\\+u003[Dd]|'[A-Za-z0-9]|\[(?:[0-9A-Fa-f:.%]+|REDACTED)\]|\([^\s"\x60<>\\()&#]*\)`
	pairText = `(?:[^\s"\x60<>\\'()\[\]|,;#]|` + pairAtom + `)`
	// pairList goes on after a comma or the like up to the next &, unless a URL begins there or a query does.
	pairList = `[|,;](?:[^\s"\x60<>\\'()\[\]&#?:]|:[^\s"\x60<>\\'()\[\]&#?/|,;]|` + pairAtom + `)*?`
	pairPart = `(?:` + pairText + `|` + pairList + pairAnd + `)*?`
	pairPre  = `(?:` + pairPart + `(?:` + pairList + `)??` + pairAnd + `)??`

	// A token ends where its parameter does, and before what closes a sentence or a link around it. It never
	// starts as a placeholder does ($VAR, {var}, <var>, Marker). In an encoded link an encoded & ends it too.
	pairChar = `[A-Za-z0-9._~+/=:@!*-]`
	pairLast = `[A-Za-z0-9_~+/=-]`

	pairStart = `/pair(?:\\*/)?(?:` + pairQuery + `|` + pairHash + `)`
	pairRaw   = `/pair(?:\\*/)?(?:` + pairQuery + pairPre + `|(?:` + pairQuery + pairPart + `(?:` + pairList + `)??)?` + pairHash + pairPre + `)token` + pairEq
	// pairApp is the link within t3code://pair?pairingUrl=, which pairs whatever its path is.
	pairApp = `/pair(?:\\*/)?` + pairQuery + pairPre + `pairingUrl` + pairEq
	pairHex = `%[0-9A-Fa-f]{2}`
)

// pairLinks are the kinds of link, each by what starts one and the whole of it up to its token's end: as it is, and
// URL-encoded once and twice.
var pairLinks = [][2]string{
	{pairStart, `(` + pairRaw + `)(?:` + pairChar + `|` + pairHex + `)*(?:` + pairLast + `|` + pairHex + `)` +
		`|(` + pairApp + pairAppIn(`%`) + `)` + pairInValue(`%`) + `|(` + pairApp + pairAppIn(`%25`) + `)` + pairInValue(`%25`)},
	{pairInStart(`%`), `(` + pairIn(`%`) + `)` + pairInValue(`%`)},
	{pairInStart(`%25`), `(` + pairIn(`%25`) + `)` + pairInValue(`%25`)},
}

// pairIn is what pairRaw is, for a link URL-encoded in a parameter of another, once (pct is %) or twice (%25).
// pairInValue is its token.
func pairIn(pct string) string {
	pre := `(?:` + pairInText(pct) + pct + `26)??`
	first := `(?:` + pct + `3[Ff]` + pre + `|(?:` + pct + `3[Ff]` + pairInText(pct) + `)?` + pct + `23` + pre + `)`
	return pairInPath(pct) + first + pairInEq(pct)
}

// pairAppIn is what stands between pairApp and its token.
func pairAppIn(pct string) string {
	return pairInText(pct) + `(?:` + pct + `(?:3[Ff]|2[36]))` + pairInEq(pct)
}

func pairInStart(pct string) string { return pairInPath(pct) + pct + `(?:3[Ff]|23)` }
func pairInPath(pct string) string  { return `(?:/|` + pct + `2[Ff])pair(?:/|` + pct + `2[Ff])?` }
func pairInEq(pct string) string    { return `token(?:=|` + pct + `3[Dd])` }
func pairInText(pct string) string {
	return `(?:` + pairChar + `|` + pairInHex(pct) + `|\[REDACTED\])*?`
}

// pairInHex is an encoded character of a parameter's value: not & or #, nor a space or a quote.
func pairInHex(pct string) string {
	return pct + `(?:[013-9A-Fa-f][0-9A-Fa-f]|2[14579A-Fa-f])`
}

func pairInValue(pct string) string {
	return `(?:` + pairChar + `|` + pairInHex(pct) + `)*(?:` + pairLast + `|` + pairInHex(pct) + `)`
}

// urlPassword is a password before a URL's host: 4 characters or more, up to the last @ before the host.
// end is what it does not hold, and slash what it may hold before its first @ besides.
//
// It never starts as a placeholder does (${VAR}, $VAR, {var}, <var>, %(var)s, ***, Marker), nor is it a port
// with something after it. An @ after which a host and then a comma or the like come ends it, so that what
// follows the URL stays: another URL, or an address.
func urlPassword(end, slash string) string {
	char := `(?:[^` + end + `]|` + urlEsc + slash + `)`
	first := `(?:[^` + end + `0-9$*{%'\[]|` + urlEsc + `|%[^` + end + `(]|\$[^` + end + `A-Z_{(]|\$[A-Z_][A-Z0-9_]*[^` + end + `A-Z0-9_])`
	afterPort := `[^` + end + urlAfter + `0-9?#]`
	more := `(?:@(?:[^` + end + urlAfter + `]*|[^` + end + urlAfter + `.:]*(?:[` + urlAfter + `]|` + urlEsc + `)(?:[^` + end + `]|` + urlEsc + `)*))`
	return `(?:(?:` + first + char + `{3,}|[0-9]{4,}|[0-9]{3,64}` + afterPort + char + `*|[0-9]{2}` + afterPort + char + `+|[0-9]` + afterPort + char + `{2,})` + more + `*` +
		`|(?:` + first + char + `{0,2}|[0-9]{1,3}|[0-9]{1,2}` + afterPort + char + `?)?` + more + `+)`
}

// urlPasswordCut is the start of a database password that ends within it.
const urlPasswordCut = `(?:[^` + dbEnd + `0-9$*{%'\[]|[0-9]{1,64}[^` + dbEnd + urlAfter + `0-9:$*{?#])(?:[^` + dbEnd + `]|` + urlEsc + `){3,}`

// The database rules look only at words that hold one of these, so each name of dbScheme must hold one.
var dbNames = []string{"postgres", "mysql", "mariadb", "mongodb", "redis", "valkey", "amqp", "clickhouse", "sqlserver", "cockroachdb", "nats"}

// The order matters: a URL's password must be hidden before embed_token, whose value can run into the next URL.
var Rules = []Rule{
	{ // whole, cut off, or only its end
		Name: "private_key", Precise: true,
		Pattern: `-----BEGIN ` + keyName + keyGap + keyChar + `{20,}(?:` + keyGap + keyChar + `{16,})*` +
			`(?:` + keyGap + keyChar + `{0,80}` + keyGap + `-----END ` + keyName + `|` + keyGap + keyChar + `{0,80}\z)?` +
			`|(?:` + keyChar + `{40,}` + keyGap + `)+` + keyChar + `{0,80}` + keyGap + `-----END ` + keyName,
		repl: Marker, any: []string{"PRIVATE KEY"}, wide: true,
	},
	{
		Name:    "private_key_header",
		Pattern: `-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----[\s\S]*?(?:-----END [A-Z0-9 ]*PRIVATE KEY-----|\z)`,
		repl:    Marker,
	},
	{
		Name: "intelligence_or_pdw_key", Precise: true,
		Pattern: `pdw_[a-z0-9]{12,24}_[A-Za-z0-9_-]{30,}|(?:ibk_|ibak_|imcp_|iwfk_|isql_|iapt_|iaptc_|ihp_)[A-Za-z0-9_-]{43,}|(?:irt_|igt_)[A-Za-z0-9_-]{43,}`,
		repl:    Marker, any: []string{"pdw_", "ibk_", "ibak_", "imcp_", "iwfk_", "isql_", "iapt_", "iaptc_", "ihp_", "irt_", "igt_"},
	},
	{ // sk- also starts ordinary names, such as SSH key types
		Name: "provider_or_cloud_key", Precise: true,
		Pattern: before + `(?:sk-(?:ant|proj|or|svcacct|admin|lf)-` + skChar + `{20,}|sk-[A-Za-z0-9]{20,}|` +
			`ya29\.[A-Za-z0-9._-]{20,}|AIza[0-9A-Za-z_-]{35}\b|(?:AKIA|ASIA)[0-9A-Z]{16}\b)`,
		repl: "${1}" + Marker, any: []string{"sk-", "ya29.", "AIza", "AKIA", "ASIA"},
	},
	{
		Name:    "provider_key_any",
		Pattern: `\bsk-` + skChar + `{20,}`,
		repl:    Marker,
	},
	{
		Name: "github_or_slack_token", Precise: true,
		Pattern: before + `(?:(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9_]{20,}|github_pat_[A-Za-z0-9_]{20,}|xox[a-z]-[A-Za-z0-9-]{10,}|xapp-[A-Za-z0-9-]{20,}|hooks\.slack\.com/services/T[A-Z0-9]{6,}/B[A-Z0-9]{6,}/[A-Za-z0-9]{16,})`,
		repl:    "${1}" + Marker, any: []string{"ghp_", "gho_", "ghu_", "ghs_", "ghr_", "github_pat_", "xox", "xapp-", "hooks.slack.com"},
	},
	{
		Name: "service_key", Precise: true,
		Pattern: before + `(?:(?:sk|rk)_(?:live|test)_[A-Za-z0-9]{16,}|whsec_[A-Za-z0-9+/=]{24,}|tskey-[a-z]+-[A-Za-z0-9_-]{16,}|SG\.[A-Za-z0-9_-]{16,}\.[A-Za-z0-9_-]{16,}|` +
			`lin_api_[A-Za-z0-9]{30,}|npm_[A-Za-z0-9]{36}\b|pypi-[A-Za-z0-9_-]{50,}|hf_[A-Za-z0-9]{30,}|gsk_[A-Za-z0-9]{40,}|pplx-[A-Za-z0-9]{40,}|` +
			`dp\.(?:st|pt|ct|sa)\.[A-Za-z0-9_.-]{30,}|glpat-[A-Za-z0-9_-]{20,}|re_[A-Za-z0-9]{6,12}_[a-z]{0,20}[A-Z0-9][A-Za-z0-9]{12,}|GOCSPX-[A-Za-z0-9_-]{20,}|ops_eyJ[A-Za-z0-9_-]{40,}|AGE-SECRET-KEY-1[A-Z0-9]{40,})`,
		repl: "${1}" + Marker, any: []string{"k_live_", "k_test_", "whsec_", "tskey-", "SG.", "lin_api_", "npm_", "pypi-", "hf_", "gsk_", "pplx-",
			"dp.st.", "dp.pt.", "dp.ct.", "dp.sa.", "glpat-", "re_", "GOCSPX-", "ops_eyJ", "AGE-SECRET-KEY-1"},
	},
	{
		Name: "password_hash", Precise: true,
		Pattern: `\$argon2id?\$v=[0-9]{1,4}\$[a-z0-9=,]{1,60}\$[A-Za-z0-9+/]{8,}\$[A-Za-z0-9+/]{16,}`,
		repl:    Marker, any: []string{"$argon2i"},
	},
	{
		Name: "jwt", Precise: true,
		Pattern: before + `eyJ[A-Za-z0-9_-]{10,}\.eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}`,
		repl:    "${1}" + Marker, any: []string{".eyJ"},
	},
	{
		Name:    "json_secret_field",
		Pattern: `(?i)("[a-z0-9_.-]*(?:password|passwd|secret|token|api[_-]?key|access[_-]?key|private[_-]?key|auth[_-]?key|client[_-]?secret|credential)[a-z0-9_.-]*"\s*:\s*")([^"\r\n]{4,})(")`,
		repl:    "${1}" + Marker + "${3}",
	},
	{
		Name:    "http_secret_header",
		Pattern: `(?i)\b((?:x-api-key|x-auth-token|x-access-token|x-secret-key|x-session-token|api-key|proxy-authorization|authorization|cookie|set-cookie)\s*:\s*)(?:(?:Bearer|Basic|Token)\s+)?([^\s'"&;,\r\n<>]{4,})`,
		repl:    "${1}" + Marker,
	},
	{
		Name:    "auth_header",
		Pattern: `(?i)\b(Bearer|Basic)\s+[A-Za-z0-9._~+/=-]{16,}`,
		repl:    "$1 " + Marker,
	},
	{
		Name:    "cli_basic_auth",
		Pattern: `(?i)((?:^|[\s;|&])(?:-u|--user)(?:\s+|=)['"]?[^/\s:'"@]{1,64}:)([^\s'"&;|\r\n]{3,})`,
		repl:    "${1}" + Marker,
	},
	{
		Name:    "cli_secret_flag",
		Pattern: `(?i)(--[a-z0-9_-]*(?:password|passwd|secret|token|api-key|apikey|access-key|private-key|auth-key|client-secret)(?:\s+|=))(?:'[^'\r\n]{4,}'|"[^"\r\n]{4,}"|[^\s'"&;,<>()\[\]{}$]{4,})`,
		repl:    "${1}" + Marker,
	},
	{
		Name: "database_url", Precise: true,
		Pattern: `(` + dbScheme + urlSlashes + urlUser + `:)(` + urlPassword(dbEnd, `|/[^`+dbEnd+`]`) + `)(@)`,
		repl:    "${1}" + Marker + "${3}", any: dbNames, and: "/",
	},
	{ // cut off within the password, at the end of the text or before an ellipsis; not a port
		Name: "database_url_cut", Precise: true,
		Pattern: `(` + dbScheme + urlSlashes + urlUser + `:)(` + urlPasswordCut + `)(\z|\s{0,3}[\[(.…])`,
		repl:    "${1}" + Marker + "${3}", any: dbNames, and: "/",
	},
	{
		Name: "url_password", Precise: true,
		Pattern: `([a-zA-Z0-9+.-]+` + urlSlashes + urlUser + `:)(` + urlPassword(webEnd, ``) + `)(@)`,
		repl:    "${1}" + Marker + "${3}", any: []string{"://", `:\`}, and: "@",
	},
	{ // the link to a card's panel, and its token alone; after the URL rules, as its value may run into a next URL
		Name: "embed_token", Precise: true,
		Pattern: `(/embed\\*/[^\s"\x60<>]*?` + tokenParam + `)[A-Za-z0-9._%~+-]{8,}|(` + tokenParam + `)v1\.[0-9][A-Za-z0-9._%-]{6,}|[bm]1\.[0-9]{1,19}\.[0-9]{16}\.[0-9]{10}\.[0-9a-f-]{36}\.[A-Za-z0-9_-]{43}|v1\.[0-9]{1,19}\.[0-9]{13}\.[0-9]{10}\.[A-Za-z0-9_-]{43}`,
		repl:    "${1}${2}" + Marker, any: []string{"/embed", "v1.", "b1.", "m1."},
	},
	{ // the token of a link that pairs a device with T3 Code
		Name: pairingRule, Precise: true,
		Pattern: pairLinks[0][1] + `|` + pairLinks[1][1] + `|` + pairLinks[2][1],
		repl:    "${1}${2}${3}${4}${5}" + Marker, any: []string{"/pair", "2Fpair", "2fpair"}, and: "token", links: pairLinks,
	},
	{
		Name:    "url_credentials",
		Pattern: `([a-zA-Z][a-zA-Z0-9+.-]*://[^/\s:@]{1,64}:)([^/\s@]{4,})(@)`,
		repl:    "${1}" + Marker + "${3}",
	},
	{
		Name:    "kv_secret_assignment",
		Pattern: `(?i)\b([A-Z0-9_-]*(?:PASSWORD|PASSWD|SECRET|TOKEN|API[_-]?KEY|APIKEY|ACCESS[_-]?KEY|PRIVATE[_-]?KEY|AUTH[_-]?KEY|CLIENT[_-]?SECRET)\s*[:=]\s*)(?:'[^'\r\n]{4,}'|"[^"\r\n]{4,}"|[^\s'"&;,<>()\[\]{}$]{6,})`,
		repl:    "${1}" + Marker,
	},
}

func init() {
	for i := range Rules {
		r := &Rules[i]
		r.re = regexp.MustCompile(r.Pattern)
		for _, l := range r.links {
			r.starts, r.linkRe = append(r.starts, regexp.MustCompile(l[0])), append(r.linkRe, regexp.MustCompile(`^(?:`+l[1]+`)`))
		}
	}
}

// Postgres is r's pattern as a Postgres regular expression (text ~ pattern), to count stored text by
// rule without reading it.
func (r Rule) Postgres() string {
	return strings.NewReplacer(`\\`, `\\`, `\b`, `\y`, `\z`, `\Z`, `\x60`, "`").Replace(r.Pattern)
}

const (
	// breaks end a match of any rule that is not wide: none of them holds one of these.
	breaks = " \t\n\r\f\"\x60<>"
	// cutTail is how far past the end of its word database_url_cut looks.
	cutTail    = 6
	morePasses = 16
	// keyReach is more than a private key's text takes on either side of its BEGIN or END line.
	keyReach = 16 << 10
)

// windows are the parts of s, in order and apart, in which r could match: the words around its
// literals. A pattern is slow to run over a whole tool output, and most hold no literal at all. nil
// when there is none.
func (r *Rule) windows(s string) [][2]int {
	if r.any == nil {
		return [][2]int{{0, len(s)}}
	}
	if !strings.Contains(s, r.and) {
		return nil
	}
	var out [][2]int
	for _, lit := range r.any {
		for from := 0; ; {
			i := strings.Index(s[from:], lit)
			if i < 0 {
				break
			}
			at := from + i
			lo, hi := at-keyReach, at+len(lit)+keyReach
			if !r.wide {
				lo = strings.LastIndexAny(s[:at], breaks) + 1
				hi = len(s)
				if n := strings.IndexAny(s[at:], breaks); n >= 0 {
					hi = at + n + cutTail
				}
			}
			lo, hi = max(lo, 0), min(hi, len(s))
			for lo > 0 && !utf8.RuneStart(s[lo]) {
				lo--
			}
			for hi < len(s) && !utf8.RuneStart(s[hi]) {
				hi++
			}
			if strings.Contains(s[lo:hi], r.and) {
				out = append(out, [2]int{lo, hi})
			}
			from = max(at+len(lit), hi-cutTail)
			if r.wide {
				from = at + len(lit)
			}
		}
	}
	slices.SortFunc(out, func(a, b [2]int) int { return a[0] - b[0] })
	apart := out[:0]
	for _, w := range out {
		if n := len(apart); n > 0 && w[0] <= apart[n-1][1] {
			apart[n-1][1] = max(apart[n-1][1], w[1])
			continue
		}
		apart = append(apart, w)
	}
	return apart
}

// hide replaces what r finds in s, and reports whether it found anything. What it hid can bring the next
// secret of a word into reach, so it looks again until it finds none; morePasses only bounds the work.
func (r *Rule) hide(s string) (string, bool) {
	s, hit := r.hideOnce(s)
	for more, n := hit, 0; more && n < morePasses; n++ {
		s, more = r.hideOnce(s)
	}
	return s, hit
}

func (r *Rule) hideOnce(s string) (string, bool) {
	var b strings.Builder
	done := 0
	for _, w := range r.windows(s) {
		part := s[w[0]:w[1]]
		if !r.re.MatchString(part) {
			continue
		}
		b.WriteString(s[done:w[0]])
		b.WriteString(r.replace(part))
		done = w[1]
	}
	if done == 0 {
		return s, false
	}
	b.WriteString(s[done:])
	return b.String(), true
}

// replace hides what r finds in s, in one pass over it. Of the links of a rule that has them each is read from its
// start to the next one's of its kind: a pattern that looked on from each to the end of s would take time by the square of its
// length, which text made to do so can have. A link that holds another in brackets is found by the whole
// pattern, one a pass.
func (r *Rule) replace(s string) string {
	if r.links == nil {
		return r.re.ReplaceAllString(s, r.repl)
	}
	was := s
	for k, start := range r.starts {
		at := start.FindAllStringIndex(s, -1)
		if at == nil {
			continue
		}
		var b strings.Builder
		b.WriteString(s[:at[0][0]])
		for i := range at {
			end := len(s)
			if i+1 < len(at) {
				end = at[i+1][0]
			}
			b.WriteString(r.linkRe[k].ReplaceAllString(s[at[i][0]:end], r.repl))
		}
		s = b.String()
	}
	if s != was {
		return s
	}
	m := r.re.FindStringSubmatchIndex(s)
	if m == nil {
		return s
	}
	return s[:m[0]] + string(r.re.ExpandString(nil, r.repl, s, m)) + s[m[1]:]
}

// All hides what any rule finds in s.
func All(s string) string {
	for i := range Rules {
		s, _ = Rules[i].hide(s)
	}
	return s
}

// Stored hides what the precise rules find in s, and names the rules that hid something.
func Stored(s string) (string, []string) {
	var names []string
	for i := range Rules {
		if !Rules[i].Precise {
			continue
		}
		var hit bool
		if s, hit = Rules[i].hide(s); hit {
			names = append(names, Rules[i].Name)
		}
	}
	return s, names
}

// JSON hides what the precise rules find in each string of valid JSON value v, its object keys
// included, and names the rules that hid something, in the order of Rules. v keeps its shape, and comes
// back as it is when it holds no secret. A secret spread over several strings (the lines of a list) is
// not found.
func JSON(v json.RawMessage) (json.RawMessage, []string, error) {
	if !jsonMayHold(v) {
		return v, nil, nil
	}
	var x any
	dec := json.NewDecoder(bytes.NewReader(v))
	dec.UseNumber()
	if err := dec.Decode(&x); err != nil {
		return nil, nil, err
	}
	found := map[string]bool{}
	x = walk(x, found)
	if len(found) == 0 {
		return v, nil, nil
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(x); err != nil {
		return nil, nil, err
	}
	var hit []string
	for i := range Rules {
		if found[Rules[i].Name] {
			hit = append(hit, Rules[i].Name)
		}
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), hit, nil
}

// jsonMayHold reports whether a precise rule could match in raw JSON v, so most entries are not
// decoded. A literal may be hidden by JSON's own escapes of / and of ASCII characters.
func jsonMayHold(v []byte) bool {
	if bytes.Contains(v, []byte(`\/`)) || bytes.Contains(v, []byte(`\u00`)) {
		return true
	}
	for i := range Rules {
		if r := &Rules[i]; r.Precise && slices.ContainsFunc(r.any, func(lit string) bool { return bytes.Contains(v, []byte(lit)) }) {
			return true
		}
	}
	return false
}

func walk(v any, found map[string]bool) any {
	str := func(s string) string {
		s, hit := Stored(s)
		for _, name := range hit {
			found[name] = true
		}
		return s
	}
	switch x := v.(type) {
	case string:
		return str(x)
	case []any:
		for i := range x {
			x[i] = walk(x[i], found)
		}
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		out := make(map[string]any, len(x))
		type member struct {
			key string
			val any
		}
		var hidden []member
		for _, k := range keys {
			val := walk(x[k], found)
			if key := str(k); key != k {
				hidden = append(hidden, member{key, val})
				continue
			}
			out[k] = val
		}
		for _, m := range hidden { // two keys that hid to the same one both stay
			name := m.key
			for n := 2; ; n++ {
				if _, taken := out[name]; !taken {
					break
				}
				name = m.key + " " + strconv.Itoa(n)
			}
			out[name] = m.val
		}
		return out
	}
	return v
}

const pairingRule = "pairing_token"

// Pairing hides the token of each T3 pairing link in s, and nothing else.
func Pairing(s string) string {
	for i := range Rules {
		if Rules[i].Name == pairingRule {
			s, _ = Rules[i].hide(s)
		}
	}
	return s
}
