package runner

func (s *sqlStatement) columnType() string {
	t := s.next()
	if t.kind != 'w' {
		return ""
	}
	switch t.text {
	case "TEXT", "INT", "BIGINT", "INTEGER", "SMALLINT", "BOOLEAN", "BOOL", "TIMESTAMP", "TIMESTAMPTZ", "UUID", "JSONB", "DATE", "BYTEA":
		s.at++
		return t.text
	default:
		return ""
	}
}

func (r *schemaReader) table(s *sqlStatement, table string) string {
	if !s.skip('(') {
		return "missing table definition"
	}
	// SET NULL is supported only for an unconstrained nullable column.
	// Track all columns mentioned by checks and table keys, including
	// constraints that precede the reference in the column list.
	constrained := map[string]bool{}
	jsonColumns := map[string]bool{}
	mark := func(start int) {
		for _, t := range s.toks[start:s.at] {
			switch t.kind {
			case 'w':
				constrained[sqlFold(t.text, false)] = true
			case 'q':
				constrained[t.text] = true
			}
		}
	}
	for {
		start := s.at
		switch {
		case s.words("PRIMARY", "KEY"), s.words("UNIQUE"):
			if s.names() == 0 {
				return "unsupported table key"
			}
			mark(start)
		case s.words("CHECK"):
			if !s.check(jsonColumns) {
				return "unsupported table CHECK"
			}
			mark(start)
		default:
			col := s.ident()
			if col == "" {
				return "missing column"
			}
			if s.words("BIGSERIAL") {
				if !s.words("PRIMARY", "KEY") {
					return "unsupported serial column"
				}
			} else {
				typ := s.columnType()
				if typ == "" {
					return "an unknown column type"
				}
				if s.skip('[') {
					if (typ != "TEXT" && typ != "UUID") || !s.skip(']') {
						return "unknown array type"
					}
					typ += "[]"
				}
				if typ == "JSONB" {
					jsonColumns[col] = true
				}
				required := s.words("NOT", "NULL") || s.words("PRIMARY", "KEY")
				if s.words("DEFAULT") && !s.newDefault(typ) {
					return "unsupported DEFAULT"
				}
				if s.words("REFERENCES") {
					if why := r.refs.reference(s, table, col, true); why != "" {
						return why
					}
					if required && r.refs.protected(table, col) {
						return "foreign key cannot set a required column to NULL"
					}
				}
				if s.words("CHECK") {
					at := s.at
					if !s.check(jsonColumns) {
						return "unsupported column CHECK"
					}
					mark(at)
				}
			}
		}
		if !s.skip(',') {
			break
		}
	}
	for col := range constrained {
		if r.refs.protected(table, col) {
			return "a foreign key action could fail a constraint"
		}
	}
	if !s.skip(')') {
		return "unsupported table clause"
	}
	return ""
}

func (s *sqlStatement) check(jsonColumns map[string]bool) bool {
	start := s.at
	if !s.skip('(') || !s.predicate(0) || !s.skip(')') {
		return false
	}
	// An existing overload could run during a write. Only allow an exact
	// built-in signature with a direct, locally typed argument here.
	for i := start; i < s.at; i++ {
		if s.toks[i].kind != 'w' {
			continue
		}
		switch s.toks[i].text {
		case "BTRIM":
			return false
		case "JSONB_TYPEOF":
			arg := sqlStatement{toks: s.toks[i+1 : s.at]}
			if !arg.skip('(') || !jsonColumns[arg.ident()] || !arg.skip(')') {
				return false
			}
		}
	}
	return true
}

func (s *sqlStatement) newDefault(typ string) bool {
	if typ == "TIMESTAMPTZ" && s.words("NOW") || typ == "UUID" && s.words("GEN_RANDOM_UUID") {
		return s.skip('(') && s.skip(')')
	}
	return s.literal()
}

func (r *schemaReader) alter(s *sqlStatement) string {
	s.words("ONLY")
	table := s.name()
	if table == "" {
		return "missing table"
	}
	own := r.ownTable(table)
	if own && s.words("ENABLE", "ROW", "LEVEL", "SECURITY") {
		return ""
	}
	for {
		switch {
		case s.words("DROP", "CONSTRAINT"):
			return "DROP CONSTRAINT"
		case s.words("DROP"):
			s.words("COLUMN")
			if !own || s.ident() == "" {
				return "DROP COLUMN"
			}
		case s.words("RENAME"):
			return "RENAME"
		case s.words("ALTER"):
			s.words("COLUMN")
			s.ident()
			switch {
			case s.words("TYPE"), s.words("SET", "DATA", "TYPE"):
				return "a column's TYPE changed"
			case s.words("SET", "NOT", "NULL"):
				return "SET NOT NULL"
			case s.words("DROP", "DEFAULT"):
				return "DROP DEFAULT"
			}
			return "unsupported ALTER COLUMN"
		case s.words("ADD"):
			if s.words("CONSTRAINT") || s.words("CHECK") || s.words("FOREIGN") || s.words("UNIQUE") || s.words("PRIMARY") {
				return "a new constraint"
			}
			s.words("COLUMN")
			col := s.ident()
			if col == "" {
				return "missing column"
			}
			if why := r.addColumn(s, table, col, own); why != "" {
				return why
			}
			if !own {
				r.added[[2]string{table, col}] = true
			}
		default:
			return "unsupported ALTER TABLE action"
		}
		if !s.skip(',') {
			return ""
		}
	}
}

// An old writer omits the column. Its effective default must satisfy both
// nullability and the only supported check, a literal text membership test.
func (r *schemaReader) addColumn(s *sqlStatement, table, col string, own bool) string {
	typ := s.columnType()
	if typ == "" {
		return "an unknown column type"
	}
	if s.words("GENERATED") {
		return "a new column computed from the others"
	}
	if s.words("UNIQUE") || s.words("PRIMARY") {
		return "a new column that must be unique"
	}
	required := s.words("NOT", "NULL")
	if !required {
		s.words("NULL")
	}
	var def sqlToken
	if s.words("DEFAULT") && !s.words("NULL") {
		def = s.next()
		if !s.ordinary() && !s.number() && !s.words("TRUE") && !s.words("FALSE") {
			return "a DEFAULT it cannot judge"
		}
	}
	if !own && required && def.kind == 0 {
		return "a new column NOT NULL with no DEFAULT"
	}
	if s.words("REFERENCES") {
		if required || def.kind != 0 {
			return "a foreign key could reject an old write"
		}
		if why := r.refs.reference(s, table, col, false); why != "" {
			return why
		}
	} else if s.words("CHECK") && (typ != "TEXT" || !s.literalCheck(col, def)) {
		return "a CHECK it cannot prove for existing writers"
	}
	if !s.end() && s.next().kind != ',' {
		return "unknown column clause"
	}
	return ""
}

func (s *sqlStatement) literalCheck(col string, def sqlToken) bool {
	if !s.skip('(') || s.ident() != col || !s.words("IN") || !s.skip('(') {
		return false
	}
	found := def.kind == 0
	for {
		if !s.ordinary() {
			return false
		}
		found = found || s.toks[s.at-1] == def
		if !s.skip(',') {
			break
		}
	}
	return found && s.skip(')') && s.skip(')')
}
