package runner

import (
	"errors"
	"strings"
	"unicode/utf8"
)

// Limits apply across all files of one change, including comments and
// quoted text. Never accept the portion that happened to fit.
const (
	maxSQLBlob       = 512 << 10
	maxSQLChange     = 1 << 20
	maxSQLStatements = 4096
	maxSQLTokens     = 65536
	maxSQLDiagnostic = 512
)

type sqlBudget struct {
	tokens, statements int
}

type sqlToken struct {
	kind byte // w (word), q (identifier), s (string), e (escape string), b (body), or the character itself
	text string
}

func sqlWordByte(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= 0x80
}

// PostgreSQL folds only ASCII in UTF-8 identifiers. Keywords are compared
// in upper case, names in lower case. Quoted identifiers bypass both.
func sqlFold(s string, upper bool) string {
	b := []byte(s)
	for i, c := range b {
		if upper && c >= 'a' && c <= 'z' {
			b[i] -= 'a' - 'A'
		} else if !upper && c >= 'A' && c <= 'Z' {
			b[i] += 'a' - 'A'
		}
	}
	return string(b)
}

func (budget *sqlBudget) statementsIn(src string) ([][]sqlToken, error) {
	var out [][]sqlToken
	var cur []sqlToken
	if strings.IndexByte(src, 0) >= 0 || !utf8.ValidString(src) {
		return nil, errors.New("invalid SQL text")
	}
	quoted := func(i int, q byte, escapes bool) (string, int, error) { // src[i] is the opening quote
		var b strings.Builder
		for i++; i < len(src); i++ {
			switch {
			case escapes && src[i] == '\\' && i+1 < len(src):
				i++
			case src[i] == q && i+1 < len(src) && src[i+1] == q:
				i++
			case src[i] == q:
				return b.String(), i + 1, nil
			}
			b.WriteByte(src[i])
		}
		return "", 0, errors.New("a quote that does not end")
	}
	for i := 0; i < len(src); {
		c := src[i]
		before := len(cur)
		switch {
		case strings.HasPrefix(src[i:], "--"):
			n := strings.IndexAny(src[i:], "\r\n")
			if n < 0 {
				n = len(src) - i
			}
			i += n
		case strings.HasPrefix(src[i:], "/*"):
			depth := 0
			for {
				if i+1 >= len(src) {
					return nil, errors.New("a comment that does not end")
				}
				if two := src[i : i+2]; two == "/*" {
					depth++
				} else if two == "*/" {
					depth--
				} else {
					i++
					continue
				}
				i += 2
				if depth == 0 {
					break
				}
			}
		case strings.IndexByte(" \t\r\n\f\v", c) >= 0:
			i++
		case c == ';':
			if len(cur) > 0 {
				out, cur = append(out, cur), nil
			}
			i++
		case c == '\'' || c == '"':
			// PostgreSQL continues a string across a newline, including the
			// escape mode of an earlier E prefix. Reject adjacent fragments
			// altogether, even across comments, before interpreting any quote.
			if c == '\'' && len(cur) > 0 && (cur[len(cur)-1].kind == 's' || cur[len(cur)-1].kind == 'e') {
				return nil, errors.New("continued string literal")
			}
			text, next, err := quoted(i, c, false)
			if err != nil {
				return nil, err
			}
			kind := byte('s')
			if c == '"' {
				kind = 'q'
			}
			cur, i = append(cur, sqlToken{kind, text}), next
		case c == '$':
			end := i + 1
			for end < len(src) && sqlWordByte(src[end]) {
				end++
			}
			if end >= len(src) || src[end] != '$' || end > i+1 && src[i+1] >= '0' && src[i+1] <= '9' {
				return nil, errors.New("unsupported dollar token")
			}
			tag := src[i : end+1]
			body, _, ok := strings.Cut(src[end+1:], tag)
			if !ok {
				return nil, errors.New("a body that does not end")
			}
			cur, i = append(cur, sqlToken{'b', body}), end+1+len(body)+len(tag)
		case sqlWordByte(c):
			end := i
			for end < len(src) && (sqlWordByte(src[end]) || src[end] == '$') {
				end++
			}
			word := sqlFold(src[i:end], true)
			switch rest := src[end:]; {
			case word == "U" && (strings.HasPrefix(rest, "&'") || strings.HasPrefix(rest, `&"`)):
				return nil, errors.New("a name or string written in Unicode escapes")
			case word == "E" && strings.HasPrefix(rest, "'"):
				text, next, err := quoted(end, '\'', true)
				if err != nil {
					return nil, err
				}
				cur, i = append(cur, sqlToken{'e', text}), next
			default:
				cur, i = append(cur, sqlToken{'w', word}), end
			}
		default:
			// Whitespace and comments separate operators, even when the
			// next character could otherwise complete a comparison.
			if i+1 < len(src) {
				switch op := src[i : i+2]; op {
				case ">=", "<=", "<>", "!=", "||", "::", "=>", ":=", "->", "&&", "!~":
					cur, i = append(cur, sqlToken{'o', op}), i+2
				default:
					cur, i = append(cur, sqlToken{c, string(c)}), i+1
				}
			} else {
				cur, i = append(cur, sqlToken{c, string(c)}), i+1
			}
		}
		if len(cur) > before {
			budget.tokens++
			if before == 0 {
				budget.statements++
			}
			if budget.tokens > maxSQLTokens || budget.statements > maxSQLStatements {
				return nil, errors.New("SQL token or statement limit exceeded")
			}
		}
	}
	if len(cur) > 0 {
		out = append(out, cur)
	}
	return out, nil
}

type sqlStatement struct {
	toks []sqlToken
	at   int
}

// words takes the words given, if they come next.
func (s *sqlStatement) words(ws ...string) bool {
	if s.at+len(ws) > len(s.toks) {
		return false
	}
	for i, w := range ws {
		if t := s.toks[s.at+i]; t.kind != 'w' || t.text != w {
			return false
		}
	}
	s.at += len(ws)
	return true
}

func (s *sqlStatement) skip(kind byte) bool {
	if s.at < len(s.toks) && s.toks[s.at].kind == kind {
		s.at++
		return true
	}
	return false
}

func (s *sqlStatement) comparison() bool {
	t := s.next()
	if t.kind == 'o' {
		switch t.text {
		case ">=", "<=", "<>", "!=":
			s.at++
			return true
		}
	}
	return s.skip('=') || s.skip('~') || s.skip('<') || s.skip('>')
}

func (s *sqlStatement) end() bool { return s.at == len(s.toks) }

func (s *sqlStatement) next() sqlToken {
	if s.end() {
		return sqlToken{}
	}
	return s.toks[s.at]
}

func (s *sqlStatement) ident() string {
	t := s.next()
	if len(t.text) == 0 || len(t.text) > 63 {
		return ""
	}
	if s.skip('q') {
		return t.text
	}
	if t.kind != 'w' || t.text[0] >= '0' && t.text[0] <= '9' {
		return ""
	}
	// SQL value functions and reserved words can never prove a column
	// reference. Quoted identifiers were consumed before reaching here.
	switch t.text {
	case "CURRENT_USER", "CURRENT_ROLE", "SESSION_USER", "USER", "CURRENT_DATE",
		"CURRENT_TIME", "CURRENT_TIMESTAMP", "LOCALTIME", "LOCALTIMESTAMP",
		"CURRENT_CATALOG", "CURRENT_SCHEMA", "SYSTEM_USER",
		"ALL", "ANALYSE", "ANALYZE", "AND", "ANY", "ARRAY", "AS", "ASC", "ASYMMETRIC",
		"AUTHORIZATION", "BINARY", "BOTH", "BY", "CASE", "CAST", "CHECK", "COLLATE",
		"COLLATION", "COLUMN", "CONCURRENTLY", "CONSTRAINT", "CREATE", "CROSS",
		"DEFAULT", "DEFERRABLE", "DESC", "DISTINCT", "DO", "ELSE", "END", "EXCEPT",
		"FALSE", "FETCH", "FOR", "FOREIGN", "FREEZE", "FROM", "FULL", "GRANT",
		"GROUP", "HAVING", "ILIKE", "IN", "INITIALLY", "INNER", "INTERSECT", "INTO",
		"IS", "ISNULL", "JOIN", "LATERAL", "LEADING", "LEFT", "LIKE", "LIMIT",
		"NATURAL", "NOT", "NOTNULL", "NULL", "OFFSET", "ON", "ONLY", "OR", "ORDER",
		"OUTER", "OVERLAPS", "PLACING", "PRIMARY", "REFERENCES", "RETURNING", "RIGHT",
		"SELECT", "SIMILAR", "SOME", "SYMMETRIC", "TABLE", "TABLESAMPLE", "THEN", "TO",
		"TRAILING", "TRUE", "UNION", "UNIQUE", "USING", "VARIADIC", "VERBOSE", "WHEN",
		"WHERE", "WINDOW", "WITH":
		return ""
	}
	s.at++
	return sqlFold(t.text, false)
}

// NUL is forbidden in SQL input. It keeps public.a distinct from both a
// and "public.a" even when the migration search path is unknown.
const publicPrefix = "public\x00"

func displaySQLName(name string) string {
	return strings.Replace(name, publicPrefix, "public.", 1)
}

func (s *sqlStatement) name() string {
	n := s.ident()
	if n == "public" && s.skip('.') {
		if local := s.ident(); local != "" {
			return publicPrefix + local
		}
		return ""
	}
	return n
}

func (s *sqlStatement) number() bool {
	t := s.next()
	if t.kind != 'w' || strings.Trim(t.text, "0123456789") != "" {
		return false
	}
	s.at++
	return true
}

func (s *sqlStatement) ordinary() bool {
	return s.next().kind == 's' && !strings.Contains(s.next().text, "\\") && s.skip('s')
}

func (s *sqlStatement) literal() bool {
	if s.skip('-') {
		return s.number()
	}
	return s.ordinary() || s.number() || s.words("NULL") || s.words("TRUE") || s.words("FALSE")
}

func (s *sqlStatement) names() int {
	if !s.skip('(') {
		return 0
	}
	n := 0
	for {
		if s.ident() == "" {
			return 0
		}
		n++
		if s.skip(')') {
			return n
		}
		if !s.skip(',') {
			return 0
		}
	}
}
