package runner

// Limit nesting separately from token count. Expressions have no general
// function-call, cast, subquery or operator fallback.
const sqlDepth = 16

func (s *sqlStatement) value(depth int) bool {
	if depth > sqlDepth {
		return false
	}
	if s.next().kind == '-' {
		return s.literal()
	}
	if s.literal() {
		return true
	}
	switch {
	case s.words("BTRIM"), s.words("JSONB_TYPEOF"):
		return s.skip('(') && s.value(depth+1) && s.skip(')')
	case s.words("COALESCE"), s.words("NULLIF"):
		return s.skip('(') && s.value(depth+1) && s.skip(',') && s.value(depth+1) && s.skip(')')
	case s.skip('('):
		return s.predicate(depth+1) && s.skip(')')
	}
	return s.ident() != "" && (!s.skip('.') || s.ident() != "")
}

func (s *sqlStatement) predicate(depth int) bool {
	if depth > sqlDepth {
		return false
	}
	for {
		if !s.value(depth) {
			return false
		}
		switch {
		case s.words("IS"):
			s.words("NOT")
			if !s.words("NULL") {
				return false
			}
		case s.words("IN"):
			if !s.skip('(') || !s.literal() {
				return false
			}
			for s.skip(',') {
				if !s.literal() {
					return false
				}
			}
			if !s.skip(')') {
				return false
			}
		case s.comparison():
			if !s.value(depth) {
				return false
			}
		default:
			return false
		}
		if !s.words("AND") {
			return true
		}
	}
}

func (s *sqlStatement) view() bool {
	if s.words("WITH") && !(s.skip('(') && s.words("SECURITY_INVOKER") && s.skip('=') && s.words("TRUE") && s.skip(')')) {
		return false
	}
	if !s.words("AS", "SELECT") {
		return false
	}
	for {
		if !s.value(0) || s.words("AS") && s.ident() == "" {
			return false
		}
		if !s.skip(',') {
			break
		}
	}
	if s.words("FROM") && !s.sources(0) {
		return false
	}
	return !s.words("WHERE") || s.predicate(0)
}

func (s *sqlStatement) sources(depth int) bool {
	if depth > sqlDepth || !s.source(depth) {
		return false
	}
	joined := false
	for s.words("JOIN") || s.words("LEFT", "JOIN") {
		joined = true
		if !s.source(depth) || !s.words("ON") || !s.predicate(0) {
			return false
		}
	}
	return depth == 0 || joined
}

func (s *sqlStatement) source(depth int) bool {
	if s.skip('(') {
		return s.sources(depth+1) && s.skip(')')
	}
	if s.name() == "" {
		return false
	}
	switch s.next().text {
	case "JOIN", "LEFT", "ON", "WHERE":
		return true
	}
	return s.end() || s.next().kind == ')' || s.ident() != ""
}
