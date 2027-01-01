package db

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Each feature used to bring tables of its own, and no change ever said so. So a migration that changes how
// many tables, views, table columns, functions or triggers there are says by how much, on a line of its own:
//
//	-- schema-growth: tables +1, columns +9, views -2 (why nothing that exists fits)
//	-- schema-growth: none   in the end it changes none: it drops a view and makes it again
//
// It is in the migration, and not in a file with the totals, which every open branch would edit. Preflight
// refuses a migration that needs the line and has none (runner.SchemaChange), and TestSchemaGrowth adds the
// lines up and counts.

// Growth is by how much a migration changes the number of each of GrowthKinds.
type Growth [5]int

// GrowthKinds are what Growth counts, in its order. The columns are those of tables.
var GrowthKinds = [len(Growth{})]string{"tables", "views", "columns", "functions", "triggers"}

// InsteadOfATable ends what both checks say: whoever reads it has just been asked why a table is needed.
const InsteadOfATable = "Before a new table, see whether one that exists can hold the rows (for requests, notices, settings or audit events), or add a column to the table they are about."

var growthMark = regexp.MustCompile(`(?im)^[ \t]*--[ \t]*schema-growth\b(.*)$`)

// SchemaGrowth is what a migration's schema-growth line says. Without one, said is false.
func SchemaGrowth(sql string) (by Growth, said bool, err error) {
	marks := growthMark.FindAllStringSubmatch(sql, 2)
	if len(marks) == 0 {
		return Growth{}, false, nil
	}
	if len(marks) > 1 {
		return Growth{}, true, errors.New("there is more than one")
	}
	line, ok := strings.CutPrefix(strings.TrimSpace(marks[0][1]), ":")
	if !ok {
		return Growth{}, true, errors.New("it has no colon after schema-growth")
	}
	kinds, why, reasoned := strings.Cut(line, "(")
	if reasoned && !strings.HasSuffix(why, ")") {
		return Growth{}, true, errors.New("its reason must be on one line, in parentheses, with nothing after it")
	}
	if strings.EqualFold(strings.TrimSpace(kinds), "none") {
		return Growth{}, true, nil
	}
	for item := range strings.SplitSeq(kinds, ",") {
		item = strings.TrimSpace(item)
		name, number, _ := strings.Cut(item, " ")
		kind := slices.Index(GrowthKinds[:], strings.ToLower(name))
		n, bad := strconv.Atoi(strings.TrimSpace(number))
		if kind < 0 || bad != nil || n == 0 || !strings.ContainsAny(number, "+-") {
			return Growth{}, true, fmt.Errorf("%q is not a kind (%s) and by how much it changes, like tables +1", item, strings.Join(GrowthKinds[:], ", "))
		}
		if by[kind] != 0 {
			return Growth{}, true, fmt.Errorf("it has %s twice", name)
		}
		by[kind] = n
	}
	why = strings.TrimSpace(strings.TrimSuffix(why, ")"))
	if slices.Max(by[:]) > 0 && (why == "" || strings.HasPrefix(why, "<")) { // "<why ...>" is what the checks print to fill in
		return Growth{}, true, errors.New("it needs a reason, in parentheses at its end: why nothing that exists fits")
	}
	return by, true, nil
}
