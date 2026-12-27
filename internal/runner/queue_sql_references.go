package runner

import "strings"

// Ownership requires exact qualification. Hazards go the other way:
// public.a and a might refer to the same table. Keep restrictions for
// the entire change, including statements in later migration files.
type sqlColumn struct {
	table, column string
}

type referenceSafety struct {
	unknownWrite      bool
	children, written map[string]bool
	targets, nullable map[sqlColumn]bool
}

func newReferenceSafety() referenceSafety {
	return referenceSafety{
		children: make(map[string]bool),
		written:  make(map[string]bool),
		targets:  make(map[sqlColumn]bool),
		nullable: make(map[sqlColumn]bool),
	}
}

func possibleLocalName(name string) string {
	return strings.TrimPrefix(name, publicPrefix)
}

// ON DELETE actions say nothing about updates of a referenced live key.
// Without row-level proof, refuse to seed or backfill a referencing table.
func (f *referenceSafety) write(name string, direct bool) bool {
	if !direct {
		f.unknownWrite = true
		if len(f.children) != 0 {
			return false
		}
	}
	table := possibleLocalName(name)
	f.written[table] = true
	return !f.children[table]
}

// referenced says whether a key of this change references a column of table.
func (f *referenceSafety) referenced(table string) bool {
	local := possibleLocalName(table)
	for c := range f.targets {
		if c.table == local {
			return true
		}
	}
	return false
}

func (f *referenceSafety) protected(table, col string) bool {
	return f.nullable[sqlColumn{possibleLocalName(table), col}]
}

func (f *referenceSafety) reference(s *sqlStatement, table, col string, allowCascade bool) string {
	parent := s.name()
	if parent == "" || !s.skip('(') {
		return "unsupported foreign key target"
	}
	key := s.ident()
	if key == "" || !s.skip(')') || !s.words("ON", "DELETE") {
		return "unsupported foreign key"
	}
	table = possibleLocalName(table)
	target := sqlColumn{possibleLocalName(parent), key}
	if f.unknownWrite || f.written[table] || f.nullable[target] {
		return "a foreign key could prevent a prior writer from changing a referenced key"
	}
	f.children[table] = true
	f.targets[target] = true
	if s.words("SET", "NULL") {
		child := sqlColumn{table, col}
		if f.targets[child] {
			return "a foreign key references the column that must become NULL"
		}
		f.nullable[child] = true
	} else if !allowCascade || !s.words("CASCADE") {
		return "unsupported foreign key action"
	}
	return ""
}
