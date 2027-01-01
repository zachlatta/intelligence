package runner

import "slices"

// SchemaChange is the first statement of a migration that makes or drops something a schema-growth line
// counts (db.SchemaGrowth), a table, a view, a column, a function or a trigger, and "" when none does. before
// are the migrations that run ahead of it: CREATE OR REPLACE makes only what they did not.
//
// It does not count, which takes a database. SQL that is only known when it runs (DO), and a new overload of a
// function by CREATE OR REPLACE, it does not see; the count does.
func SchemaChange(src string, before ...string) string {
	made := map[string]bool{}
	for _, b := range before {
		schemaChange(b, made)
	}
	return schemaChange(src, made)
}

// schemaChange is SchemaChange of one file. made has the views, functions and such that there are, by kind and name.
func schemaChange(src string, made map[string]bool) (first string) {
	stmts, err := new(sqlBudget).statementsIn(src)
	if err != nil {
		return "SQL it cannot read (" + err.Error() + ")"
	}
	temp := map[string]bool{} // the tables that are gone when the migration ends
	for _, toks := range stmts {
		if what := (&sqlStatement{toks: toks}).schemaChange(made, temp); first == "" {
			first = what
		}
	}
	return first
}

func (s *sqlStatement) schemaChange(made, temp map[string]bool) string {
	switch {
	case s.words("CREATE"):
		replace := s.words("OR", "REPLACE")
		kind, temporary := s.countedKind()
		if kind == "" {
			return ""
		}
		s.words("IF", "NOT", "EXISTS")
		name := s.table()
		if temporary {
			temp[name] = true
			return ""
		}
		there := made[kind+" "+name]
		made[kind+" "+name] = true
		if replace && there {
			return ""
		}
		return "CREATE " + kind + " " + shownTable(name)
	case s.words("DROP"):
		kind, _ := s.countedKind()
		if kind == "" {
			if s.has("CASCADE") { // a type, say, and every column of it
				return s.opening()
			}
			return ""
		}
		s.words("IF", "EXISTS")
		what := ""
		for _, p := range s.parts() {
			name := p.table()
			if temp[name] {
				continue
			}
			delete(made, kind+" "+name)
			what = "DROP " + kind + " " + shownTable(name)
		}
		return what
	case s.words("ALTER", "TABLE"):
		s.words("IF", "EXISTS")
		s.words("ONLY")
		table := s.table()
		s.skip('*')
		if temp[table] {
			return ""
		}
		for _, a := range s.parts() {
			verb := a.next().text
			if (a.words("ADD") || a.words("DROP")) && !(a.next().kind == 'w' && slices.Contains(tableConstraint, a.next().text)) {
				return verb + " COLUMN on " + shownTable(table)
			}
		}
	}
	return ""
}

// countedKind takes what a CREATE or DROP is of, "" when a schema-growth line does not count it, and says
// whether it is for the migration's own use.
func (s *sqlStatement) countedKind() (kind string, temporary bool) {
	for s.at < len(s.toks) && s.toks[s.at].kind == 'w' {
		switch word := s.toks[s.at].text; word {
		case "TEMP", "TEMPORARY":
			temporary = true
		case "GLOBAL", "LOCAL", "UNLOGGED", "RECURSIVE", "MATERIALIZED", "CONSTRAINT":
		case "TABLE", "VIEW", "FUNCTION", "PROCEDURE", "ROUTINE", "AGGREGATE", "TRIGGER":
			s.at++
			return word, temporary
		default:
			return "", false
		}
		s.at++
	}
	return "", false
}
