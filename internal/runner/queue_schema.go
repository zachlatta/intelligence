package runner

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// Migrations in the merge queue. A deploy migrates the database while the version before it still
// serves, and a rollback puts that version back on the migrated schema. So a train's migrations must be
// ones the live version is sure to run on: they add, and take nothing away that it reads or writes.

// sqlToken is a word (in upper case), a quoted name, a string, a dollar-quoted body or one character.
type sqlToken struct {
	kind byte // w, q, s, b, or the character itself
	text string
}

func sqlWordByte(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= 0x80
}

// sqlStatements reads src as Postgres does: comments (which nest) are space, and strings, quoted names
// and dollar-quoted bodies are one token each. An error is for what it does not read to its end.
func sqlStatements(src string) ([][]sqlToken, error) {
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
			out, cur = append(out, cur), nil
			i++
		case c == '\'' || c == '"':
			// PostgreSQL continues a string across a newline, including the
			// escape mode of an earlier E prefix. Reject adjacent fragments
			// altogether, even across comments, before interpreting any quote.
			if c == '\'' && len(cur) > 0 && cur[len(cur)-1].kind == 's' {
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
				cur, i = append(cur, sqlToken{c, "$"}), i+1
				continue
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
			word := strings.ToUpper(src[i:end])
			switch rest := src[end:]; {
			case word == "U" && (strings.HasPrefix(rest, "&'") || strings.HasPrefix(rest, `&"`)):
				return nil, errors.New("a name or string written in Unicode escapes")
			case word == "E" && strings.HasPrefix(rest, "'"):
				text, next, err := quoted(end, '\'', true)
				if err != nil {
					return nil, err
				}
				cur, i = append(cur, sqlToken{'s', text}), next
			default:
				cur, i = append(cur, sqlToken{'w', word}), end
			}
		default:
			cur, i = append(cur, sqlToken{c, string(c)}), i+1
		}
	}
	return slices.DeleteFunc(append(out, cur), func(s []sqlToken) bool { return len(s) == 0 }), nil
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

// name takes a name, "" when none comes: as Postgres keeps it, with no schema when that is public.
func (s *sqlStatement) name() string {
	var parts []string
	for s.at < len(s.toks) {
		switch t := s.toks[s.at]; t.kind {
		case 'w':
			parts = append(parts, strings.ToLower(t.text))
		case 'q':
			parts = append(parts, t.text)
		default:
			return ""
		}
		s.at++
		if !s.skip('.') {
			break
		}
	}
	if len(parts) == 2 && parts[0] == "public" {
		parts = parts[1:]
	}
	return strings.Join(parts, "\x00.")
}

// has says a word of the statement, at any depth, is one of ws.
func (s *sqlStatement) has(ws ...string) bool {
	return slices.ContainsFunc(s.toks, func(t sqlToken) bool { return t.kind == 'w' && slices.Contains(ws, t.text) })
}

// to moves past the next of ws outside parentheses, and says whether there is one.
func (s *sqlStatement) to(ws ...string) bool {
	depth := 0
	for ; s.at < len(s.toks); s.at++ {
		switch t := s.toks[s.at]; {
		case t.kind == '(':
			depth++
		case t.kind == ')':
			depth--
		case t.kind == 'w' && depth == 0 && slices.Contains(ws, t.text):
			s.at++
			return true
		}
	}
	return false
}

// parts are what is left, split at the commas outside parentheses.
func (s *sqlStatement) parts() []sqlStatement {
	out := []sqlStatement{{}}
	depth := 0
	for _, t := range s.toks[s.at:] {
		switch t.kind {
		case '(', '[':
			depth++
		case ')', ']':
			depth--
		case ',':
			if depth == 0 {
				out = append(out, sqlStatement{})
				continue
			}
		}
		out[len(out)-1].toks = append(out[len(out)-1].toks, t)
	}
	return out
}

func (s *sqlStatement) String() string {
	var b strings.Builder
	for _, t := range s.toks[:min(len(s.toks), 6)] {
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(t.text)
	}
	return clipText(b.String(), 80)
}

func clipText(s string, n int) string {
	if r := []rune(strings.Join(strings.Fields(s), " ")); len(r) > n {
		return string(r[:n]) + "…"
	}
	return strings.Join(strings.Fields(s), " ")
}

// schemaReader follows a change's migrations, statement by statement.
type schemaReader struct {
	made      map[string]bool            // tables, views and such that the statements before made, for sure
	added     map[string]map[string]bool // table -> columns they added to it, for sure
	functions map[string]bool            // functions they made or replaced
}

// MigrationProblems reads a migration for why the live version could not be sure to run on it (breaks),
// and for what taking the code back does not undo (keeps: rows deleted). Each is "" when there is
// nothing. It knows the statements that only add, and refuses every other: one that takes away,
// changes or replaces a table, column, view or function; a rule that rows of the live version may not meet; one
// that runs code it does not see (DO, SELECT, CALL); and any it does not know. What a migration made
// itself it may change and drop.
//
// This classification is only a first screen. Release requires an isolated
// train and a passing compatibility command against the prior image.
func MigrationProblems(src string) (breaks, keeps string) {
	stmts, err := sqlStatements(src)
	if err != nil {
		return err.Error(), ""
	}
	r := schemaReader{made: map[string]bool{}, added: map[string]map[string]bool{}, functions: map[string]bool{}}
	var broke, kept []string
	add := func(to *[]string, what string) {
		if what != "" && !slices.Contains(*to, what) {
			*to = append(*to, what)
		}
	}
	for _, toks := range stmts {
		b, k := r.read(&sqlStatement{toks: toks})
		add(&broke, b)
		add(&kept, k)
	}
	return strings.Join(broke, ", "), strings.Join(kept, ", ")
}

func (r *schemaReader) read(s *sqlStatement) (breaks, keeps string) {
	unknown := "a statement it cannot judge (" + s.String() + ")"
	var closing []byte
	for _, t := range s.toks {
		switch t.kind {
		case '(':
			closing = append(closing, ')')
		case '[':
			closing = append(closing, ']')
		case ')', ']':
			if len(closing) == 0 || closing[len(closing)-1] != t.kind {
				return unknown, ""
			}
			closing = closing[:len(closing)-1]
		}
	}
	if len(closing) > 0 {
		return unknown, ""
	}
	switch {
	case s.words("COMMENT", "ON"):
		if !(s.words("TABLE") || s.words("COLUMN") || s.words("VIEW") || s.words("SEQUENCE") || s.words("INDEX")) || s.name() == "" || !s.words("IS") || !(s.skip('s') || s.words("NULL")) || s.at != len(s.toks) {
			return unknown, ""
		}
		return "", ""
	case s.words("GRANT", "SELECT", "ON"):
		s.words("TABLE")
		if s.name() == "" || !s.words("TO") || s.name() == "" || s.at != len(s.toks) {
			return unknown, ""
		}
		return "", ""
	case s.words("CREATE"):
		return r.create(s, unknown), ""
	case s.words("DROP"):
		return r.drop(s, unknown), ""
	case s.words("ALTER", "TABLE"):
		return r.alter(s, unknown), ""
	case s.words("INSERT", "INTO"):
		made := r.made[s.name()]
		upsert := false
		for i, t := range s.toks {
			if t.kind == 'w' && t.text == "UPDATE" {
				if !made || i == 0 || s.toks[i-1].text != "DO" {
					return unknown, ""
				}
				upsert = true
			}
		}
		if s.has("DELETE", "MERGE", "TRUNCATE") || upsert && !made || !s.plainCalls() {
			return unknown, ""
		}
		return "", ""
	case s.words("UPDATE"):
		if s.has("DELETE", "MERGE", "TRUNCATE") || !s.plainCalls() || !r.fillsOwn(s) {
			return "an UPDATE of rows the live version has", ""
		}
		return "", ""
	case s.words("DELETE", "FROM"), s.words("TRUNCATE"):
		verb := s.toks[0].text
		if !s.plainCalls() {
			return unknown, ""
		}
		s.words("TABLE")
		s.words("ONLY")
		if len(s.parts()) == 1 && r.made[s.name()] && !s.has("CASCADE") {
			return "", ""
		}
		return "", verb
	}
	return unknown, ""
}

// fillsOwn says an UPDATE, past its first word, sets only columns the migration added, or a table it made.
func (r *schemaReader) fillsOwn(s *sqlStatement) bool {
	s.words("ONLY")
	table := s.name()
	if slices.ContainsFunc(s.toks[s.at:], func(t sqlToken) bool { return t.kind == 'w' && t.text == "UPDATE" }) || !s.to("SET") {
		return false
	}
	if r.made[table] {
		return true
	}
	end := sqlStatement{toks: s.toks, at: s.at}
	stop := len(s.toks)
	if end.to("FROM", "WHERE", "RETURNING") {
		stop = end.at - 1
	}
	set := sqlStatement{toks: s.toks[:stop], at: s.at}
	for _, p := range set.parts() {
		if col := p.name(); !p.skip('=') || !r.added[table][col] {
			return false
		}
	}
	return true
}

func (r *schemaReader) create(s *sqlStatement, unknown string) string {
	replace := s.words("OR", "REPLACE")
	fresh := func() string { // the name of what is made, and whether it is sure to be new
		maybe := s.words("IF", "NOT", "EXISTS")
		name := s.name()
		if name != "" && !maybe && !replace {
			r.made[name] = true
		}
		return name
	}
	onMade := func(what string) string { // ... ON <table>
		if !s.to("ON") {
			return unknown
		}
		s.words("ONLY")
		if t := s.name(); !r.made[t] {
			return what + " on " + shownName(t)
		}
		return ""
	}
	switch {
	case !replace && (s.words("TABLE") || s.words("UNLOGGED", "TABLE")):
		if s.has("INHERITS", "PARTITION", "SELECT", "EXECUTE") || r.calls(s) || fresh() == "" || !s.skip('(') || s.has("LIKE") {
			return unknown
		}
		for i, t := range s.toks {
			if t.kind == 'w' && t.text == "DEFAULT" {
				if i+1 >= len(s.toks) {
					return unknown
				}
				d := s.toks[i+1]
				if d.kind != 's' && (d.kind != 'w' || !slices.Contains([]string{"NULL", "TRUE", "FALSE", "NOW", "GEN_RANDOM_UUID"}, d.text) && strings.Trim(d.text, "0123456789") != "") {
					return unknown
				}
			}
		}
		return r.references(s)
	case replace && s.words("VIEW"):
		if name := s.name(); !r.made[name] {
			return "a view that may be the live version's replaced (" + shownName(name) + ")"
		}
		return ""
	case !replace && (s.words("VIEW") || s.words("SEQUENCE") || s.words("TYPE") || s.words("DOMAIN")):
		if fresh() == "" {
			return unknown
		}
		return ""
	case s.words("FUNCTION"), s.words("PROCEDURE"):
		name := s.name()
		known := r.functions[name]
		r.functions[name] = true
		if replace && !known {
			return "a function that may be the live version's replaced (" + shownName(name) + ")"
		}
		return ""
	case !replace && s.words("UNIQUE", "INDEX"):
		return onMade("a UNIQUE index")
	case !replace && s.words("INDEX"):
		if on := *s; on.to("ON") {
			on.words("ONLY")
			if table := on.name(); !r.made[table] && (r.calls(s) || !on.plainIndex()) {
				return "an index on more than plain columns of " + shownName(table)
			}
			return ""
		}
		return unknown
	case !replace && s.words("POLICY"):
		return onMade("a policy")
	case s.words("TRIGGER"), !replace && s.words("CONSTRAINT", "TRIGGER"):
		return onMade("a trigger")
	}
	return unknown
}

// plainIndex says an index, past its table, computes nothing that a row of the live version could fail.
func (s *sqlStatement) plainIndex() bool {
	for i := s.at; i < len(s.toks); i++ {
		switch t := s.toks[i]; t.kind {
		case ':', '/', '%', '-', '+', '*', '#':
			return false
		case '(':
			prev := s.toks[i-1]
			if i > s.at && prev.kind != 'w' && prev.kind != '(' || i > s.at && prev.kind == 'w' && !slices.Contains(calmBefore, prev.text) && !indexMethod(s.toks, i) {
				return false
			}
		}
	}
	return true
}

func indexMethod(toks []sqlToken, i int) bool { return i > 1 && toks[i-2].text == "USING" }

// calmBefore are the words that may stand before a parenthesis with nothing run but what is plain.
var calmBefore = []string{"VALUES", "IN", "EXISTS", "CONFLICT", "SELECT", "AS", "AND", "OR", "NOT", "WHERE", "ON", "FROM", "JOIN", "LATERAL", "BY", "SET",
	"WHEN", "THEN", "ELSE", "CASE", "DISTINCT", "UNION", "ALL", "ANY", "ARRAY", "USING", "INCLUDE", "FILTER", "OVER", "LIMIT", "HAVING", "INTERVAL",
	"NOW", "COALESCE", "NULLIF", "LOWER", "UPPER", "TRIM", "LENGTH", "CARDINALITY", "COUNT", "MIN", "MAX", "SUM", "ROW_NUMBER", "ARRAY_AGG", "STRING_AGG",
	"GREATEST", "LEAST", "GEN_RANDOM_UUID", "JSONB_BUILD_OBJECT", "JSONB_BUILD_ARRAY", "TO_JSONB", "UNNEST", "MD5", "CONCAT", "REPLACE", "BOOL_OR", "BOOL_AND"}

// plainCalls says the statement calls nothing but known functions that change nothing. The columns an
// INSERT lists after its table are no call.
func (s *sqlStatement) plainCalls() bool {
	first := s.toks[0].text == "INSERT"
	for i := 2; i < len(s.toks); i++ {
		prev := s.toks[i-1]
		if prev.kind == 'w' && (prev.text == "SELECT" || prev.text == "VALUES") {
			first = false
		}
		if s.toks[i].kind != '(' || prev.kind != 'w' && prev.kind != 'q' {
			continue
		}
		if !first && (prev.kind == 'q' || s.toks[i-2].kind == '.' || !slices.Contains(calmBefore, prev.text)) {
			return false
		}
		first = false
	}
	return true
}

// references says what a table's new foreign keys would keep the live version from: deleting a row of its
// own that a new row points to.
func (r *schemaReader) references(s *sqlStatement) string {
	rest := *s
	rest.at = 0
	for i, t := range rest.toks {
		if t.kind != 'w' || t.text != "REFERENCES" {
			continue
		}
		at := sqlStatement{toks: rest.toks, at: i + 1}
		table := at.name()
		if r.made[table] {
			continue
		}
		free := false
		for depth := 0; at.at < len(at.toks) && depth >= 0; at.at++ {
			switch at.toks[at.at].kind {
			case '(':
				depth++
			case ')':
				depth--
			case ',':
				if depth == 0 {
					depth = -1
				}
			case 'w':
				look := at
				free = free || look.words("ON", "DELETE", "CASCADE") || look.words("ON", "DELETE", "SET", "NULL")
			}
		}
		if !free {
			return "a foreign key that keeps rows of " + shownName(table) + " from being deleted"
		}
	}
	return ""
}

// calls says the statement names a function of the migration's own, whose body nobody read.
func (r *schemaReader) calls(s *sqlStatement) bool {
	return slices.ContainsFunc(s.toks, func(t sqlToken) bool {
		return t.kind == 'w' && r.functions[strings.ToLower(t.text)] || t.kind == 'q' && r.functions[t.text]
	})
}

func shownName(n string) string {
	if n == "" {
		return "a table"
	}
	return clipText(strings.ReplaceAll(n, "\x00", ""), 70)
}

func (r *schemaReader) drop(s *sqlStatement, unknown string) string {
	if s.words("POLICY") || s.words("TRIGGER") {
		if s.to("ON"); r.made[s.name()] {
			return ""
		}
		return unknown
	}
	s.words("MATERIALIZED")
	if s.at >= len(s.toks) || s.toks[s.at].kind != 'w' {
		return unknown
	}
	kind := s.toks[s.at].text
	s.at++
	s.words("CONCURRENTLY")
	s.words("IF", "EXISTS")
	var gone []string
	for _, p := range s.parts() {
		name := p.name()
		if !slices.Contains([]string{"TABLE", "VIEW", "SEQUENCE", "TYPE"}, kind) || !r.made[name] {
			return "DROP " + clipText(kind, 30) + " " + shownName(name)
		}
		gone = append(gone, name)
	}
	for _, n := range gone {
		delete(r.made, n)
		delete(r.added, n)
	}
	return ""
}

func (r *schemaReader) alter(s *sqlStatement, unknown string) string {
	s.words("IF", "EXISTS")
	s.words("ONLY")
	table := s.name()
	s.skip('*')
	if table == "" || s.has("ATTACH", "DETACH", "INHERIT", "INHERITS") || r.calls(s) {
		return unknown
	}
	if r.made[table] {
		if s.has("TRIGGER", "RULE", "OWNER", "INHERIT", "INHERITS") {
			return unknown
		}
		if s.has("RENAME", "SCHEMA") {
			delete(r.made, table) // whatever has the name from here on
		}
		return r.references(s)
	}
	for _, a := range s.parts() {
		if why := r.alterExisting(table, &a); why != "" {
			return why + " on " + shownName(table)
		}
	}
	return r.references(s)
}

// alterExisting judges one action on a table the live version has: only a column added so that its
// inserts, which do not name it, still go through.
func (r *schemaReader) alterExisting(table string, a *sqlStatement) string {
	switch {
	case a.words("DROP", "CONSTRAINT"):
		return "DROP CONSTRAINT"
	case a.words("DROP"):
		return "DROP COLUMN"
	case a.words("RENAME"), a.words("SET", "SCHEMA"):
		return "RENAME"
	case a.words("ALTER"):
		a.words("COLUMN")
		a.name()
		switch {
		case a.words("TYPE"), a.words("SET", "DATA", "TYPE"):
			return "a column's TYPE changed"
		case a.words("SET", "NOT", "NULL"):
			return "SET NOT NULL"
		}
		return "a column changed (" + a.String() + ")"
	case !a.words("ADD"):
		return "a change it cannot judge (" + a.String() + ")"
	}
	column := a.words("COLUMN")
	maybe := a.words("IF", "NOT", "EXISTS")
	if !column && !maybe && a.at < len(a.toks) && a.toks[a.at].kind == 'w' &&
		slices.Contains([]string{"CONSTRAINT", "CHECK", "UNIQUE", "PRIMARY", "FOREIGN", "EXCLUDE", "NOT"}, a.toks[a.at].text) {
		return "a new constraint"
	}
	col := a.name()
	if col == "" || a.has("UNIQUE", "PRIMARY") {
		return "a new column that must be unique"
	}
	if a.has("GENERATED") {
		return "a new column computed from the others"
	}
	if a.at >= len(a.toks) || a.toks[a.at].kind != 'w' || !slices.Contains([]string{"TEXT", "INT", "BIGINT", "INTEGER", "SMALLINT", "BOOLEAN", "BOOL", "TIMESTAMP", "TIMESTAMPTZ", "UUID", "JSONB", "DATE", "BYTEA"}, a.toks[a.at].text) {
		return "an unknown column type"
	}
	a.at++
	var def sqlToken
	mustFill := false
	for a.at < len(a.toks) {
		switch {
		case a.words("NOT", "NULL"):
			mustFill = true
		case a.words("NULL"):
		case a.words("DEFAULT"):
			if a.words("NULL") {
				continue
			}
			if a.at == len(a.toks) {
				return "missing DEFAULT"
			}
			def = a.toks[a.at]
			if def.kind != 's' && (def.kind != 'w' || !slices.Contains([]string{"TRUE", "FALSE"}, def.text) && strings.Trim(def.text, "0123456789") != "") {
				return "a DEFAULT it cannot judge"
			}
			a.at++
		case a.words("REFERENCES"):
			if a.name() == "" || !a.skip('(') || a.name() == "" || !a.skip(')') || !a.words("ON", "DELETE", "SET", "NULL") {
				return "a foreign key it cannot judge"
			}
		case a.words("CHECK"):
			if !a.literalCheck(col, def) || a.at != len(a.toks) {
				return "a CHECK it cannot prove for existing writers"
			}
		default:
			return "an unknown column clause"
		}
	}
	if mustFill && def.kind == 0 {
		return "a new column NOT NULL with no DEFAULT"
	}
	if mustFill && a.has("REFERENCES") {
		return "a foreign key cannot set a required column to NULL"
	}
	if !maybe {
		if r.added[table] == nil {
			r.added[table] = map[string]bool{}
		}
		r.added[table][col] = true
	}
	return ""
}

// A nullable column omitted by the previous writer satisfies IN through
// SQL's unknown result. For a literal default require explicit membership.
// Do not infer compatibility from a string appearing somewhere in a CHECK.
func (s *sqlStatement) literalCheck(col string, def sqlToken) bool {
	if !s.skip('(') || s.name() != col || !s.words("IN") || !s.skip('(') {
		return false
	}
	found := def.kind == 0
	for {
		if !s.skip('s') {
			return false
		}
		found = found || s.toks[s.at-1] == def
		if !s.skip(',') {
			break
		}
	}
	return found && s.skip(')') && s.skip(')')
}

// changeMigrations reads the migrations head changes since base: why the live version could not run on
// them, and why the change cannot be taken back with others.
func changeMigrations(ctx context.Context, env []string, repo, base, head string) (breaks, keeps string, err error) {
	old, err := gitPaths(ctx, env, repo, "diff", "-z", "--name-only", "--no-renames", "--diff-filter=a", base, head, "--", migrationsDir)
	if err != nil {
		return "", "", err
	}
	if len(old) > 0 {
		return "it changes " + listed(old, 5) + ", which main has and the live database already ran", "", nil
	}
	m, err := addedMigrations(ctx, env, repo, base, head)
	if err != nil {
		return "", "", err
	}
	var all strings.Builder // together: one may change what another of the change made
	for _, n := range m.names {
		b, err := gitBytes(ctx, env, repo, "show", head+":"+migrationsDir+n+".sql")
		if err != nil {
			return "", "", err
		}
		all.Write(b)
		all.WriteString("\n;\n")
	}
	breaks, keeps = MigrationProblems(all.String())
	if breaks != "" {
		breaks = "main's live version cannot be sure to run on its migration: " + breaks
	}
	if keeps != "" {
		keeps = "taking its code back does not bring back the rows its migration removes (" + keeps + ")"
	}
	return breaks, keeps, nil
}

// MigrationMove is a migration's file name as its change has it, and in the train.
type MigrationMove struct {
	From string `json:"from"`
	To   string `json:"to"`
}

const migrationTime = "20060102T1504"

// orderMigrations renames the migrations head, checked out in dir, adds on onto when one of them does
// not run after every one onto has: all of them, in their own order, from now or the minute after
// onto's newest. The names they are called by in the change's files move too, in its last commit.
func orderMigrations(ctx context.Context, env []string, dir, onto, head string, now time.Time) (string, []MigrationMove, error) {
	stale, err := StaleMigrations(ctx, env, dir, head, onto)
	if err != nil || len(stale) == 0 {
		return head, nil, err
	}
	m, err := addedMigrations(ctx, env, dir, onto, head)
	if err != nil {
		return "", nil, err
	}
	have, err := gitPaths(ctx, env, dir, "ls-tree", "-z", "--name-only", onto, "--", migrationsDir)
	if err != nil {
		return "", nil, err
	}
	at := now.UTC().Truncate(time.Minute)
	for _, p := range have {
		if f := migrationFile.FindStringSubmatch(p); f != nil {
			if t, err := time.Parse(migrationTime, f[1][:len(migrationTime)]); err == nil && !t.Before(at) {
				at = t.Add(time.Minute)
			}
		}
	}
	files, err := changedPaths(ctx, env, dir, onto, head)
	if err != nil {
		return "", nil, err
	}
	var moves []MigrationMove
	for i, name := range m.names {
		to := at.Add(time.Duration(i)*time.Minute).Format(migrationTime) + "_" + m.stems[i]
		if _, err := git(ctx, env, dir, "mv", migrationsDir+name+".sql", migrationsDir+to+".sql"); err != nil {
			return "", nil, err
		}
		moves = append(moves, MigrationMove{From: name + ".sql", To: to + ".sql"})
	}
	if err := renameIn(dir, files, moves); err != nil {
		return "", nil, err
	}
	if _, err := git(ctx, env, dir, "add", "-A"); err != nil {
		return "", nil, err
	}
	if _, err := git(ctx, env, dir, "commit", "-q", "--amend", "--no-edit", "--no-verify", "--allow-empty"); err != nil {
		return "", nil, fmt.Errorf("renaming its migrations: %w", err)
	}
	h, err := git(ctx, env, dir, "rev-parse", "HEAD")
	return h, moves, err
}
