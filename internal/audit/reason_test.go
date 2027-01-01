package audit_test

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/zachlatta/intelligence/internal/audit"
)

// A reason keeps what Intelligence says, and leaves out every value that may be what a person or agent wrote.
func TestAReasonLeavesOutWhatItQuotes(t *testing.T) {
	t.Parallel()
	const theirs = "hunter2"
	const no audit.Words = "nothing was done"
	const unsaid = "the answer said why: it may quote what was asked, so it is not kept"
	for _, c := range []struct {
		got  audit.Words
		want string
	}{
		{audit.Reason("only in %s, not %q", theirs, theirs), `only in …, not "…"`},
		{audit.Reason("this run is over (%s) after %d of %.1f in %s", audit.Words("failed"), 3, 4.5, time.Minute), "this run is over (failed) after 3 of 4.5 in 1m0s"},
		{audit.Reason("%v %v %t %s.", []string{theirs}, map[string]string{theirs: theirs}, true, struct{ S string }{theirs}), "… … true …."},
		{audit.Reason("not reported on %s%s%s", theirs, theirs, ""), "not reported on …"},
		{audit.Reason("say who you are: %s", no), "say who you are: nothing was done"},
		{audit.Reason("for %s: %s", theirs, fmt.Errorf("%w: %s", no, theirs)), "for …: nothing was done"},
		{audit.Reason("for %s: %v", theirs, errors.New(theirs)), "for …: " + unsaid},
		{audit.Reason("%s", theirs), unsaid},
		{audit.Reason("%q: %s", theirs, theirs), unsaid},
		{audit.ReasonOf(fmt.Errorf("launch %s: %w", theirs, no)), "nothing was done"},
		{audit.ReasonOf(errors.New(theirs)), unsaid},
		{audit.ReasonOf(&pgconn.PgError{Code: "22P02", Message: theirs}), "the database refused it (SQLSTATE 22P02)"},
	} {
		if string(c.got) != c.want {
			t.Errorf("%q, want %q", c.got, c.want)
		}
	}
}
