package runner

import (
	"errors"
	"regexp"
	"slices"
	"strings"
)

// Rules for a migration that runs while the version before it still serves. The merge queue's
// (MigrationProblems) are stricter, for a change it must also be able to take back; both read SQL
// through queue_sql_lexer.go.

// OverlapProblems is why a migration may not run while the version before it still serves, "" when it
// may: it breaks that version, or holds a lock that its requests wait for. before are the migrations
// that run ahead of it in the same deploy. They say what is new, which no old version uses.
//
// It passes only what it has a rule for: a statement it does not know, SQL it cannot read, SQL that is
// only known when it runs (DO, EXECUTE, CALL) and a call of a function it does not know, where Postgres
// may run it at once, are problems. What the database had before (a trigger, a view, a domain) it does
// not see.
//
// What Postgres sees to itself is no problem: CREATE OR REPLACE keeps a view's columns and a function's
// signature, or fails. A trigger runs for both versions' writes, and what its function does is for the
// author to weigh. Rows that leave out a new column are NULL there, so distinct in a UNIQUE index that
// has it, unless the column has a default. A constraint may be what an upsert of the old version names
// (ON CONFLICT), and DROP CONSTRAINT does not say what kind it drops, so none may go.
func OverlapProblems(src string, before ...string) string {
	r := newOverlapReader()
	for _, b := range before {
		if r.file(b); r.lost { // it may have changed or dropped what the ones before made
			r = newOverlapReader()
		}
	}
	r.problems = nil
	r.file(src)
	return sqlDiagnostic(strings.Join(r.problems, ", "))
}

// largeTables are the tables on which work for every row takes seconds in production, or that every
// request writes. A migration that finds another one slow is undone (db.MigrateBeside).
var largeTables = []string{"transcript_entries", "commands", "http_requests", "agent_minutes", "gateway_requests",
	"bot_file_revisions", "workspace_diffs"}

// overlapReader follows a deploy's migrations, statement by statement.
type overlapReader struct {
	made      map[string]bool            // tables, views and such that the statements before made, for sure
	added     map[string]map[string]bool // table -> columns they added to it, for sure
	filled    map[string]map[string]bool // those of added whose value, when left out, is not NULL
	functions map[string]bool            // functions they made or replaced, and views that call one it does not know
	fires     map[string]string          // table -> a function it does not know that a trigger they made runs
	problems  []string
	lost      bool // something ran that it could not follow
}

func newOverlapReader() *overlapReader {
	return &overlapReader{made: map[string]bool{}, added: map[string]map[string]bool{}, filled: map[string]map[string]bool{}, functions: map[string]bool{}, fires: map[string]string{}}
}

func (r *overlapReader) file(src string) {
	err := errors.New("too long")
	var stmts [][]sqlToken
	if len(src) <= maxSQLBlob {
		stmts, err = new(sqlBudget).statementsIn(src)
	}
	if err != nil {
		r.lost = true
		r.problem("SQL it cannot read (" + err.Error() + ")")
		return
	}
	for _, toks := range stmts {
		r.problem(r.read(&sqlStatement{toks: toks}))
	}
}

func (r *overlapReader) problem(what string) {
	if what != "" && !slices.Contains(r.problems, what) {
		r.problems = append(r.problems, what)
	}
}

func (r *overlapReader) unknown(s *sqlStatement) string {
	r.lost = true
	return "a statement it cannot judge (" + s.opening() + ")"
}

func (r *overlapReader) unseen(s *sqlStatement) string {
	r.lost = true
	return "SQL that is only known when it runs (" + s.opening() + ")"
}

func (r *overlapReader) stranger(name string) string {
	r.lost = true
	return "a function it does not know (" + sqlFold(name, false) + ")"
}

// define notes a function it does not know in what is left of a definition: a DEFAULT, a CHECK, a USING
// or an index's expression or WHERE. Postgres may run it at once, and it may do anything.
func (r *overlapReader) define(s *sqlStatement) {
	if name := s.stranger(); name != "" {
		r.problem(r.stranger(name))
	}
}

// lock notes that the statement keeps table locked while does.
func (r *overlapReader) lock(table, does string) {
	if !r.made[table] && slices.Contains(largeTables, table) {
		r.problem("it locks " + table + " " + does)
	}
}

func (r *overlapReader) read(s *sqlStatement) string {
	switch {
	case s.words("DO"), s.words("EXECUTE"), s.words("PREPARE"), s.words("CALL"):
		return r.unseen(s)
	case s.words("COMMENT", "ON"), s.words("GRANT"):
		return ""
	case s.words("CREATE"):
		return r.create(s)
	case s.words("DROP"):
		return r.drop(s)
	case s.words("ALTER", "TABLE"):
		return r.alter(s)
	case s.words("INSERT", "INTO"):
		table := s.table()
		if name := r.runs(s, table); name != "" {
			return r.stranger(name)
		}
		made := r.made[table]
		for i, t := range s.toks {
			if t.kind == 'w' && t.text == "UPDATE" && (!made || i == 0 || s.toks[i-1].text != "DO") {
				return r.unknown(s)
			}
		}
		if s.has("DELETE", "MERGE", "TRUNCATE") || !s.plainCalls() {
			return r.unknown(s)
		}
		return ""
	case s.words("UPDATE"):
		of := *s
		of.words("ONLY")
		table := of.table()
		r.lock(table, "while it changes its rows")
		if name := r.runs(s, table); name != "" {
			return r.stranger(name)
		}
		if s.has("DELETE", "MERGE", "TRUNCATE") || !s.plainCalls() || !r.fillsOwn(s) {
			return "an UPDATE of rows the live version has"
		}
		return ""
	case s.words("DELETE", "FROM"), s.words("TRUNCATE"):
		verb := s.toks[0].text
		if !s.plainCalls() {
			return r.unknown(s)
		}
		s.words("TABLE")
		s.words("ONLY")
		one, table := len(s.parts()) == 1, s.table()
		if name := r.runs(s, table); name != "" {
			return r.stranger(name)
		}
		if one && r.made[table] && !s.has("CASCADE") {
			return ""
		}
		return verb + " of rows the old version may still need"
	}
	return r.unknown(s)
}

// fillsOwn says an UPDATE, past its first word, sets only columns the migration added, or a table it made.
func (r *overlapReader) fillsOwn(s *sqlStatement) bool {
	s.words("ONLY")
	table := s.table()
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
		if col := p.ident(); !p.skip('=') || !r.added[table][col] {
			return false
		}
	}
	return true
}

// runsSQL finds the word in a function's body, wherever it stands: a body is not read any further.
// One in an E string may hide it behind an escape, so none is taken.
var runsSQL = regexp.MustCompile(`(?i)\bexecute\b`)

func (r *overlapReader) create(s *sqlStatement) string {
	replace := s.words("OR", "REPLACE")
	fresh := func() bool { // takes the name of what is made, and notes it when it is sure to be new
		maybe := s.words("IF", "NOT", "EXISTS")
		name := s.table()
		if name != "" && !maybe && !replace {
			r.made[name] = true
		}
		return name != ""
	}
	onMade := func(what string) string { // ... ON <table>
		if !s.to("ON") {
			return r.unknown(s)
		}
		s.words("ONLY")
		if t := s.table(); !r.made[t] {
			return what + " on " + shownTable(t)
		}
		return ""
	}
	switch {
	case !replace && (s.words("TABLE") || s.words("UNLOGGED", "TABLE")):
		if name := r.calls(s); name != "" {
			return r.stranger(name)
		}
		if s.has("INHERITS", "PARTITION", "SELECT", "EXECUTE") || !fresh() {
			return r.unknown(s)
		}
		r.define(s)
		return r.references(s)
	case s.words("VIEW"): // it runs nothing until something reads it
		look := *s
		name := look.table()
		if !replace && !fresh() || name == "" {
			return r.unknown(s)
		}
		if r.calls(s) != "" || !s.plainCalls() {
			r.functions[name] = true
		}
		return ""
	case !replace && s.words("MATERIALIZED", "VIEW"): // it runs its query
		if name := r.calls(s); name != "" {
			return r.stranger(name)
		}
		if !fresh() || !s.plainCalls() {
			return r.unknown(s)
		}
		return ""
	case !replace && s.words("SEQUENCE"):
		if !fresh() {
			return r.unknown(s)
		}
		return ""
	case !replace && s.words("TYPE"): // a list of values or of columns: a range may name functions
		if !fresh() || !s.words("AS", "ENUM") && (!s.words("AS") || !s.skip('(')) {
			return r.unknown(s)
		}
		return ""
	case !replace && s.words("DOMAIN"):
		if name := r.calls(s); name != "" {
			return r.stranger(name)
		}
		if !fresh() {
			return r.unknown(s)
		}
		r.define(s)
		return ""
	case s.words("FUNCTION"), s.words("PROCEDURE"):
		name := s.table()
		if name == "" {
			return r.unknown(s)
		}
		r.functions[name] = true
		if slices.ContainsFunc(s.toks, func(t sqlToken) bool {
			return t.kind == 'e' || (t.kind == 'b' || t.kind == 's') && runsSQL.MatchString(t.text)
		}) {
			return r.unseen(s)
		}
		return ""
	case !replace && s.words("UNIQUE", "INDEX"):
		if on := *s; on.to("ON") {
			on.words("ONLY")
			table := on.table()
			r.lock(table, "for as long as an index on it takes to build")
			if name := r.calls(&on); name != "" {
				return r.stranger(name)
			}
			r.define(&on)
			if slices.ContainsFunc(on.columns(), func(c string) bool { return r.added[table][c] && !r.filled[table][c] }) && !on.has("NULLS") {
				return ""
			}
		}
		return onMade("a UNIQUE index")
	case !replace && s.words("INDEX"):
		if !s.to("ON") {
			return r.unknown(s)
		}
		s.words("ONLY")
		table := s.table()
		if table == "" {
			return r.unknown(s)
		}
		r.lock(table, "for as long as an index on it takes to build")
		if name := r.calls(s); name != "" {
			return r.stranger(name)
		}
		r.define(s)
		if !r.made[table] && !s.plainIndex() {
			return "an index on more than plain columns of " + shownTable(table)
		}
		return ""
	case !replace && s.words("POLICY"):
		return onMade("a policy")
	case s.words("TRIGGER"), !replace && s.words("CONSTRAINT", "TRIGGER"):
		if !s.to("ON") {
			return r.unknown(s)
		}
		table := s.table()
		if table == "" || !s.to("EXECUTE") || !s.words("FUNCTION") && !s.words("PROCEDURE") {
			return r.unknown(s)
		}
		if name := s.table(); !r.functions[name] {
			r.fires[table] = shownFunction(name)
		}
		return ""
	}
	return r.unknown(s)
}

// references says what a table's new foreign keys would keep the live version from: deleting a row of its
// own that a new row points to.
func (r *overlapReader) references(s *sqlStatement) string {
	rest := *s
	rest.at = 0
	for i, t := range rest.toks {
		if t.kind != 'w' || t.text != "REFERENCES" {
			continue
		}
		at := sqlStatement{toks: rest.toks, at: i + 1}
		table := at.table()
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
			return "a foreign key that keeps rows of " + shownTable(table) + " from being deleted"
		}
	}
	return ""
}

// calls is the function of the migrations' own that the statement names, if any: nobody read its body.
func (r *overlapReader) calls(s *sqlStatement) string {
	for _, t := range s.toks {
		if t.kind == 'w' && r.functions[sqlFold(t.text, false)] || t.kind == 'q' && r.functions[t.text] {
			return t.text
		}
	}
	return ""
}

// runs is the function a change of table's rows would run that nobody read: one that the statement or
// a trigger of the migrations' own names. A trigger the table had before runs for every version.
func (r *overlapReader) runs(s *sqlStatement, table string) string {
	if name := r.fires[table]; name != "" {
		return name
	}
	return r.calls(s)
}

func shownFunction(name string) string {
	if name == "" {
		return "one of another schema"
	}
	return name
}

func (r *overlapReader) drop(s *sqlStatement) string {
	if s.words("POLICY") || s.words("TRIGGER") {
		if s.to("ON"); r.made[s.table()] {
			return ""
		}
		return r.unknown(s)
	}
	s.words("MATERIALIZED")
	if s.at >= len(s.toks) || s.toks[s.at].kind != 'w' {
		return r.unknown(s)
	}
	kind := s.toks[s.at].text
	s.at++
	s.words("CONCURRENTLY")
	s.words("IF", "EXISTS")
	var gone []string
	for _, p := range s.parts() {
		name := p.table()
		if !slices.Contains([]string{"TABLE", "VIEW", "SEQUENCE", "TYPE"}, kind) || !r.made[name] || s.has("CASCADE") {
			return "DROP " + kind + " " + shownTable(name)
		}
		gone = append(gone, name)
	}
	for _, n := range gone {
		delete(r.made, n)
		delete(r.added, n)
	}
	return ""
}

func (r *overlapReader) alter(s *sqlStatement) string {
	s.words("IF", "EXISTS")
	s.words("ONLY")
	table := s.table()
	s.skip('*')
	if table == "" || s.has("ATTACH", "DETACH") {
		return r.unknown(s)
	}
	if name := r.calls(s); name != "" {
		return r.stranger(name)
	}
	r.define(s)
	if r.made[table] {
		if s.has("RENAME", "SCHEMA") {
			delete(r.made, table) // whatever has the name from here on
		}
		return r.references(s)
	}
	for _, a := range s.parts() {
		if why := r.alterExisting(table, &a); why != "" {
			return why + " on " + shownTable(table)
		}
	}
	return r.references(s)
}

// tableConstraint are the words that, right after ADD, begin a constraint and not a column.
var tableConstraint = []string{"CONSTRAINT", "CHECK", "UNIQUE", "PRIMARY", "FOREIGN", "EXCLUDE", "NOT"}

// alterExisting judges one action on a table the live version has: only a column added so that its
// inserts, which do not name it, still go through.
func (r *overlapReader) alterExisting(table string, a *sqlStatement) string {
	switch {
	case a.words("DROP", "CONSTRAINT"):
		return "DROP CONSTRAINT"
	case a.words("DROP"):
		return "DROP COLUMN"
	case a.words("RENAME"), a.words("SET", "SCHEMA"):
		return "RENAME"
	case a.words("ALTER"):
		a.words("COLUMN")
		a.ident()
		switch {
		case a.words("TYPE"), a.words("SET", "DATA", "TYPE"):
			return "a column's TYPE changed"
		case a.words("SET", "NOT", "NULL"):
			return "SET NOT NULL"
		}
		return "a column changed (" + a.opening() + ")"
	case !a.words("ADD"):
		return "a change it cannot judge (" + a.opening() + ")"
	}
	column := a.words("COLUMN")
	maybe := a.words("IF", "NOT", "EXISTS")
	if !column && !maybe && a.at < len(a.toks) && a.toks[a.at].kind == 'w' &&
		slices.Contains(tableConstraint, a.toks[a.at].text) {
		return "a new constraint"
	}
	col := a.ident()
	if col == "" || a.has("UNIQUE", "PRIMARY") {
		return "a new column that must be unique"
	}
	if a.readsEveryRow() {
		r.lock(table, "while it reads or writes every row")
	}
	rest := *a
	mustFill, filled, def := false, false, sqlToken{}
	if rest.to("GENERATED") {
		if !rest.to("IDENTITY") {
			return "a new column computed from the others"
		}
		filled = true
	}
	for rest = *a; rest.to("NOT"); {
		mustFill = mustFill || rest.words("NULL")
	}
	for rest = *a; rest.to("DEFAULT"); {
		if rest.at < len(rest.toks) && !rest.words("NULL") {
			filled, def = true, rest.toks[rest.at]
		}
	}
	if mustFill && !filled {
		return "a new column NOT NULL with no DEFAULT"
	}
	for rest = *a; rest.to("CHECK"); {
		if why := rest.checks(col, filled, def); why != "" {
			return why
		}
	}
	if !maybe {
		if r.added[table] == nil {
			r.added[table] = map[string]bool{}
		}
		r.added[table][col] = true
		if filled || a.has("SERIAL", "BIGSERIAL", "SMALLSERIAL", "SERIAL2", "SERIAL4", "SERIAL8") {
			if r.filled[table] == nil {
				r.filled[table] = map[string]bool{}
			}
			r.filled[table][col] = true
		}
	}
	return ""
}

// checks says why the CHECK of a new column, in the parentheses that come next, might refuse a row that
// does not name the column: it reads another column (anything but a function, a type after :: and the
// words of a plain condition is taken for one), or the column's DEFAULT may not meet it.
func (s *sqlStatement) checks(col string, filled bool, def sqlToken) string {
	plain := []string{"IN", "IS", "NOT", "NULL", "AND", "OR", "BETWEEN", "LIKE", "TRUE", "FALSE", "ANY", "ALL", "ARRAY"}
	var strs []string
	depth, escaped := 0, def.kind == 'e' // the lexer does not say what an escape stands for
	for i := s.at; i < len(s.toks); i++ {
		t := s.toks[i]
		switch t.kind {
		case '(':
			depth++
		case ')':
			if depth--; depth == 0 {
				if filled && (escaped || def.kind == 's' && len(strs) > 0 && !slices.Contains(strs, def.text)) {
					return "a new column whose DEFAULT its CHECK may refuse"
				}
				return ""
			}
		case 's':
			strs = append(strs, t.text)
		case 'e':
			escaped = true
		case 'w', 'q':
			name := t.text
			if t.kind == 'w' {
				name = sqlFold(name, false)
			}
			number := t.kind == 'w' && t.text[0] >= '0' && t.text[0] <= '9'
			call := i+1 < len(s.toks) && s.toks[i+1].kind == '('
			cast := i > 0 && s.toks[i-1].kind == 'o' && s.toks[i-1].text == "::"
			if name != col && !number && !call && !cast && (t.kind == 'q' || !slices.Contains(plain, t.text)) {
				return "a CHECK that may be on more than the new column"
			}
			if !filled && t.kind == 'w' && (t.text == "NOT" || t.text == "COALESCE") {
				return "a new column with no DEFAULT whose CHECK may refuse that"
			}
		}
	}
	return "a CHECK it cannot read"
}

// readsEveryRow says that adding this column makes Postgres go through the whole table: to check it, or
// to write a value that is not the same in every row.
func (s *sqlStatement) readsEveryRow() bool {
	if s.has("CHECK", "REFERENCES", "GENERATED", "SERIAL", "BIGSERIAL", "SMALLSERIAL", "SERIAL2", "SERIAL4", "SERIAL8") {
		return true
	}
	for rest := *s; rest.to("DEFAULT"); {
		for i := rest.at; i+1 < len(rest.toks); i++ {
			if rest.toks[i].kind == 'w' && rest.toks[i+1].kind == '(' && rest.toks[i].text != "NOW" {
				return true
			}
		}
	}
	return false
}

// table takes the name of a table, view or such in the public schema, written with the schema or not
// (the contract allows no other, and SET is a statement it cannot judge). "" is any other name.
func (s *sqlStatement) table() string {
	name := s.name()
	if s.next().kind == '.' {
		return ""
	}
	return possibleLocalName(name)
}

func shownTable(name string) string {
	if name == "" {
		return "a table"
	}
	return name
}

// opening is how the statement begins, for a message.
func (s *sqlStatement) opening() string {
	var words []string
	for _, t := range s.toks[:min(len(s.toks), 6)] {
		words = append(words, strings.Fields(t.text)...)
	}
	text := []rune(strings.Join(words, " "))
	if len(text) > 80 {
		return string(text[:80]) + "…"
	}
	return string(text)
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

// columns are the plain columns in the parentheses that come next.
func (s *sqlStatement) columns() []string {
	var out []string
	if !s.skip('(') {
		return nil
	}
	in, depth := sqlStatement{}, 0
	for ; s.at < len(s.toks); s.at++ {
		t := s.toks[s.at]
		if t.kind == '(' {
			depth++
		} else if t.kind == ')' {
			if depth--; depth < 0 {
				break
			}
		}
		in.toks = append(in.toks, t)
	}
	for _, p := range in.parts() {
		if name := p.ident(); name != "" && p.at == len(p.toks) {
			out = append(out, name)
		}
	}
	return out
}

// plainIndex says an index, past its table, computes nothing that a row of the live version could fail.
func (s *sqlStatement) plainIndex() bool {
	for i := s.at; i < len(s.toks); i++ {
		switch t := s.toks[i]; t.kind {
		case ':', '/', '%', '-', '+', '*', '#':
			return false
		case 'o':
			if t.text == "::" || t.text == "->" || t.text == ":=" {
				return false
			}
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

// calmInDefinition are the words that, besides calmBefore, may stand before a parenthesis in a definition:
// its own grammar, types, and functions of Postgres that change nothing.
var calmInDefinition = []string{"DEFAULT", "CHECK", "UNIQUE", "WITH", "NULL", "CAST",
	"VARCHAR", "CHAR", "CHARACTER", "VARYING", "NUMERIC", "DECIMAL", "BIT", "FLOAT", "TIME", "TIMESTAMP", "TIMESTAMPTZ",
	"ABS", "BTRIM", "CHAR_LENGTH", "OCTET_LENGTH", "LEFT", "RIGHT", "DATE_TRUNC", "JSONB_TYPEOF", "JSONB_ARRAY_LENGTH",
	"NUM_NULLS", "NUM_NONNULLS", "ARRAY_TO_STRING", "STRPOS", "STARTS_WITH", "SUBSTR", "TO_TSVECTOR"}

// stranger is the first function called in what is left of a definition that is not known to change
// nothing, "" when there is none. The parenthesis that may come first is the definition's own.
func (s *sqlStatement) stranger() string {
	for i := s.at + 1; i < len(s.toks); i++ {
		prev := s.toks[i-1]
		if s.toks[i].kind != '(' || prev.kind != 'w' && prev.kind != 'q' {
			continue
		}
		before := s.toks[i-2]
		if before.kind == '.' && i > 3 {
			if t := s.toks[i-4]; t.kind == 'w' && t.text == "REFERENCES" {
				continue
			}
			return prev.text
		}
		after := func(w string) bool { return before.kind == 'w' && before.text == w }
		switch {
		case after("REFERENCES"):
		case prev.kind == 'w' && (slices.Contains(calmBefore, prev.text) || slices.Contains(calmInDefinition, prev.text)):
		case prev.kind == 'w' && prev.text == "KEY" && (after("PRIMARY") || after("FOREIGN")):
		case prev.kind == 'w' && prev.text == "IDENTITY" && after("AS"):
		case prev.kind == 'w' && after("USING") && slices.Contains([]string{"BTREE", "HASH", "GIN", "GIST", "SPGIST", "BRIN"}, prev.text) &&
			(s.toks[0].text == "CREATE" || i > 2 && s.toks[i-3].text == "EXCLUDE"):
		default:
			return prev.text
		}
	}
	return ""
}
