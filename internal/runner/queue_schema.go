package runner

import (
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// Track only objects definitely created by this change. A function's
// identity includes its full list of input types in declaration order.
type sqlObject struct {
	kind, name, signature string
}

type schemaReader struct {
	made  map[sqlObject]bool
	calls map[string]bool // every function name ever made: a DROP does not take one out
	added map[[2]string]bool
	refs  referenceSafety
}

func (r *schemaReader) ownTable(name string) bool {
	return r.made[sqlObject{kind: "TABLE", name: name}]
}

func (r *schemaReader) forgetColumns(name string) {
	for key := range r.added {
		if possibleLocalName(key[0]) == possibleLocalName(name) {
			delete(r.added, key)
		}
	}
}

func (r *schemaReader) directWrite(name string) bool {
	local := possibleLocalName(name)
	if r.made[sqlObject{kind: "VIEW", name: local}] || r.made[sqlObject{kind: "VIEW", name: publicPrefix + local}] {
		return false
	}
	return r.refs.write(name, r.ownTable(name))
}

func sqlDiagnostic(s string) string {
	if len(s) <= maxSQLDiagnostic {
		return s
	}
	n := maxSQLDiagnostic - len("…")
	for !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}

// MigrationProblems screens a single migration for incompatibilities and
// irreversible row removal. A passing screen still requires the separate
// prior-image compatibility check on an isolated release. A new function is
// refused here: only a screen that reads the live tree can show that nothing
// there calls its name.
func MigrationProblems(src string) (breaks, keeps string) {
	return migrationProblems([]string{src})
}

func migrationProblems(files []string) (breaks, keeps string) {
	breaks, keeps, functions, _ := readMigrations(files)
	if breaks == "" && len(functions) > 0 {
		breaks = "a new function the live version may call (" + displaySQLName(functions[0]) + ")"
	}
	return breaks, keeps
}

// readMigrations is migrationProblems without the function rule: it also returns every function the
// migrations make, for the caller to look for in the live version's tree. One that a later migration drops
// counts too: each file commits by itself, so the function is there in between. read is false when breaks says
// why it could not read them at all.
func readMigrations(files []string) (breaks, keeps string, functions []string, read bool) {
	var budget sqlBudget
	var statements [][]sqlToken
	remaining := maxSQLChange
	for _, src := range files {
		if len(src) > min(remaining, maxSQLBlob) {
			return errSQLBytes.Error(), "", nil, false
		}
		remaining -= len(src)
		// Each file must lex independently. Comments, strings and incomplete
		// statements cannot continue into the next migration.
		stmts, err := budget.statementsIn(src)
		if err != nil {
			return err.Error(), "", nil, false
		}
		statements = append(statements, stmts...)
	}
	r := schemaReader{made: make(map[sqlObject]bool), calls: make(map[string]bool), added: make(map[[2]string]bool), refs: newReferenceSafety()}
	add := func(to *string, reason string) {
		if reason == "" || len(*to) >= maxSQLDiagnostic {
			return
		}
		if *to != "" {
			*to += ", "
		}
		*to = sqlDiagnostic(*to + reason)
	}
	for _, tokens := range statements {
		s := sqlStatement{toks: tokens}
		b, k := r.read(&s)
		if b == "" && !s.end() {
			b = "unsupported trailing SQL"
		}
		if b != "" {
			// A refused statement may have renamed or removed anything.
			// Later diagnostics cannot rely on our previous ownership.
			clear(r.made)
			clear(r.added)
		}
		add(&breaks, b)
		add(&keeps, k)
	}
	return breaks, keeps, slices.Sorted(maps.Keys(r.calls)), true
}

// catalogName says whether a name in s may be a system catalog's. Postgres searches pg_catalog
// before public, so an unqualified pg_ name the change makes may still name the catalog.
func (s *sqlStatement) catalogName() bool {
	for _, t := range s.toks {
		if (t.kind == 'w' || t.kind == 'q') && strings.HasPrefix(sqlFold(t.text, false), "pg_") {
			return true
		}
	}
	return false
}

func (r *schemaReader) read(s *sqlStatement) (string, string) {
	unknown := "a statement it cannot judge (" + sqlDiagnostic(s.next().text) + ")"
	if s.catalogName() {
		return "a name that may be a system catalog's (pg_)", ""
	}
	switch {
	case s.words("COMMENT", "ON"):
		column := s.words("COLUMN")
		if !column && !s.words("TABLE") && !s.words("VIEW") && !s.words("SEQUENCE") && !s.words("INDEX") {
			return unknown, ""
		}
		if s.name() == "" || column && (!s.skip('.') || s.ident() == "") || !s.words("IS") || !(s.skip('s') || s.words("NULL")) {
			return unknown, ""
		}
	case s.words("GRANT", "SELECT", "ON"):
		s.words("TABLE")
		if s.name() == "" || !s.words("TO") || s.ident() == "" {
			return unknown, ""
		}
	case s.words("CREATE"):
		return r.create(s), ""
	case s.words("DROP"):
		return r.drop(s), ""
	case s.words("ALTER", "TABLE"):
		return r.alter(s), ""
	case s.words("INSERT", "INTO"):
		table := s.name()
		if table == "" || !r.directWrite(table) || !s.insert() {
			return unknown, ""
		}
	case s.words("UPDATE"):
		table := s.name()
		if table == "" || !r.directWrite(table) || !s.words("SET") {
			return unknown, ""
		}
		for {
			col := s.ident()
			if col == "" || !r.ownTable(table) && !r.added[[2]string{table, col}] || !s.skip('=') || !s.literal() {
				return "an UPDATE of rows the live version has", ""
			}
			if !s.skip(',') {
				break
			}
		}
		if s.words("WHERE") && (s.ident() == "" || !s.skip('>') || !s.number()) {
			return unknown, ""
		}
	case s.words("TRUNCATE"):
		// TRUNCATE skips ON DELETE actions and fails or cascades on every key that
		// references the table. Only a table of this change that no key references is known.
		s.words("TABLE")
		name := s.name()
		if name == "" || !r.ownTable(name) || r.refs.referenced(name) || !s.end() {
			return "a TRUNCATE of a table the live version has, or one a key references", ""
		}
	case s.words("DELETE", "FROM"):
		name := s.name()
		if name == "" || !r.directWrite(name) {
			return unknown, ""
		}
		if !r.ownTable(name) {
			return "", "DELETE"
		}
	default:
		return unknown, ""
	}
	return "", ""
}

func (s *sqlStatement) insert() bool {
	if s.words("DEFAULT", "VALUES") {
		return true
	}
	cols := 0
	if s.next().kind == '(' {
		cols = s.names()
		if cols == 0 {
			return false
		}
	}
	if !s.words("VALUES") || !s.skip('(') {
		return false
	}
	n := 0
	for {
		if s.words("NOW") {
			if !s.skip('(') || !s.skip(')') {
				return false
			}
		} else if !s.literal() {
			return false
		}
		n++
		if !s.skip(',') {
			return s.skip(')') && (cols == 0 || n == cols)
		}
	}
}

func (r *schemaReader) create(s *sqlStatement) string {
	if s.words("OR", "REPLACE") {
		if !s.skip('w') {
			return "an object may be replaced"
		}
		return "an object may be replaced (" + displaySQLName(s.name()) + ")"
	}
	kind := s.next().text
	switch {
	case s.words("INDEX"):
		return r.index(s, false)
	case s.words("UNIQUE", "INDEX"):
		return r.index(s, true)
	case s.words("POLICY"):
		if s.ident() == "" || !s.words("ON") || !r.ownTable(s.name()) || !s.words("FOR", "SELECT", "USING") ||
			!s.skip('(') || s.ident() == "" || !s.skip('=') || !s.skip('(') || !s.words("SELECT", "CURRENT_ACCOUNT_ID") ||
			!s.skip('(') || !s.skip(')') || !s.skip(')') || !s.skip(')') {
			return "unsupported policy"
		}
		return ""
	case s.words("TRIGGER"):
		return "unsupported trigger"
	case s.words("TABLE"), s.words("VIEW"), s.words("FUNCTION"):
	default:
		return "CREATE form it cannot judge"
	}
	obj := sqlObject{kind: kind, name: s.name()}
	if obj.name == "" {
		return "missing object name"
	}
	switch kind {
	case "TABLE":
		if why := r.table(s, obj.name); why != "" {
			return why
		}
	case "VIEW":
		if !s.view() {
			return "unsupported view definition"
		}
	case "FUNCTION":
		// Do not let any supported expression resolve to a new overload,
		// including when its declaration and use are in different files.
		switch possibleLocalName(obj.name) {
		case "btrim", "jsonb_typeof", "now", "gen_random_uuid", "current_account_id", "coalesce", "nullif":
			return "function may shadow a supported call"
		}
		var ok bool
		obj.signature, ok = s.signature()
		if !ok || !s.functionBody() {
			return "unsupported function definition"
		}
	}
	if !s.end() || r.made[obj] {
		return "unsupported or duplicate CREATE"
	}
	if kind == "FUNCTION" {
		r.calls[obj.name] = true
	} else {
		r.forgetColumns(obj.name)
	}
	r.made[obj] = true
	return ""
}

func (s *sqlStatement) signature() (string, bool) {
	if !s.skip('(') {
		return "", false
	}
	if s.skip(')') {
		return "", true
	}
	var types []string
	for {
		t := s.columnType()
		if t == "" {
			return "", false
		}
		types = append(types, t)
		if s.skip(')') {
			return strings.Join(types, ","), true
		}
		if !s.skip(',') {
			return "", false
		}
	}
}

// Permit only a constant SQL body with no reads, calls or writes.
var constantBody = regexp.MustCompile("^[Ss][Ee][Ll][Ee][Cc][Tt] [0-9]+;?$")

func (s *sqlStatement) functionBody() bool {
	if !s.words("RETURNS", "INT", "LANGUAGE", "SQL", "AS") || !s.skip('b') {
		return false
	}
	return constantBody.MatchString(strings.TrimSpace(s.toks[s.at-1].text))
}

func (r *schemaReader) drop(s *sqlStatement) string {
	kind := s.next().text
	if !s.words("TABLE") && !s.words("VIEW") && !s.words("FUNCTION") {
		return "DROP " + sqlDiagnostic(kind)
	}
	s.words("IF", "EXISTS")
	for {
		obj := sqlObject{kind: kind, name: s.name()}
		if kind == "FUNCTION" {
			var ok bool
			obj.signature, ok = s.signature()
			if !ok {
				return "DROP FUNCTION"
			}
		}
		if !r.made[obj] {
			return "DROP " + kind + " " + displaySQLName(obj.name)
		}
		if kind != "FUNCTION" {
			r.forgetColumns(obj.name)
		}
		delete(r.made, obj)
		if !s.skip(',') {
			return ""
		}
	}
}

func (r *schemaReader) index(s *sqlStatement, unique bool) string {
	if !s.words("ON") && (s.ident() == "" || !s.words("ON")) {
		return "unknown index"
	}
	table := s.name()
	if unique && !r.ownTable(table) {
		return "a UNIQUE index on an existing table"
	}
	if table == "" || !s.skip('(') {
		return "unknown index target"
	}
	for {
		col := s.ident()
		if col == "" {
			return "an index on more than plain columns"
		}
		if unique && r.refs.protected(table, col) {
			return "a UNIQUE index could expose a SET NULL column as a referenced key"
		}
		if !s.words("ASC") {
			s.words("DESC")
		}
		if !s.skip(',') {
			break
		}
	}
	if !s.skip(')') || s.words("INCLUDE") && s.names() == 0 {
		return "unknown index keys"
	}
	if s.words("WHERE") {
		switch {
		case unique:
			// A SET NULL action cannot make equality to a literal true.
			// Other predicates could add a row to a unique index on delete.
			if s.ident() == "" || !s.skip('=') || !s.ordinary() {
				return "unsupported UNIQUE index predicate"
			}
		case r.ownTable(table):
			if !s.predicate(0) {
				return "unsupported index predicate"
			}
		default:
			if s.ident() == "" || !s.words("IS", "NULL") {
				return "unsupported index predicate"
			}
		}
	}
	return ""
}

// MigrationMove is a migration's file name as its change has it, and in the train.
type MigrationMove struct {
	From string `json:"from"`
	To   string `json:"to"`
}

const migrationTime = "20060102T1504"

// migrationMoves gives the migrations m, in their order, the times from at on, a minute apart.
func migrationMoves(m migrationNames, at time.Time) []MigrationMove {
	var moves []MigrationMove
	for i, name := range m.names {
		to := at.Add(time.Duration(i)*time.Minute).Format(migrationTime) + "_" + m.stems[i]
		moves = append(moves, MigrationMove{From: name + ".sql", To: to + ".sql"})
	}
	return moves
}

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
	moves := migrationMoves(m, at)
	for _, v := range moves {
		if _, err := git(ctx, env, dir, slices.Concat(noHooks, []string{"mv", migrationsDir + v.From, migrationsDir + v.To})...); err != nil {
			return "", nil, err
		}
	}
	if err := renameIn(dir, files, moves); err != nil {
		return "", nil, err
	}
	if _, err := git(ctx, env, dir, slices.Concat(noHooks, []string{"add", "-A"})...); err != nil {
		return "", nil, err
	}
	if _, err := git(ctx, env, dir, slices.Concat(noHooks, []string{"commit", "-q", "--amend", "--no-edit", "--no-verify", "--cleanup=verbatim", "--allow-empty"})...); err != nil {
		return "", nil, fmt.Errorf("renaming its migrations: %w", err)
	}
	h, err := git(ctx, env, dir, "rev-parse", "HEAD")
	return h, moves, err
}
