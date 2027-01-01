package audit

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// Words are Intelligence's own: a sentence, a state, an action. They hold nothing that a person or agent wrote, as
// nobody can take it out of audit again. As an error they are one that says no more than they do.
type Words string

func (w Words) Error() string { return string(w) }

func (w Words) AuditReason() Words { return w }

// leftOut is in the place of a value that may be what a person or agent wrote.
const leftOut Words = "…"

// noReason is the reason of an error that has none for audit.
const noReason Words = "the answer said why: it may quote what was asked, so it is not kept"

// Reason is what format, a constant, and args say, as audit may keep it: with its Words, numbers, times and the ReasonOf
// its errors, and … for every other value.
func Reason(format string, args ...any) Words {
	kept := make([]any, len(args))
	for i, arg := range args {
		kept[i] = leftOut
		switch arg := arg.(type) {
		case Words, time.Time:
			kept[i] = arg
		case error:
			kept[i] = ReasonOf(arg)
		case string:
			if arg == "" {
				kept[i] = arg
			}
		default:
			if k := reflect.ValueOf(arg).Kind(); k >= reflect.Bool && k <= reflect.Float64 {
				kept[i] = arg
			}
		}
	}
	s := strings.ReplaceAll(fmt.Sprintf(format, kept...), string(leftOut+leftOut), string(leftOut))
	if strings.Trim(s, string(leftOut)+" \"'().,:;") == "" {
		return noReason
	}
	return Words(s)
}

// ReasonOf is why err refused something, as audit may keep it: what its AuditReason says, or the code of a database
// error. Of any other error only that the answer said why.
func ReasonOf(err error) Words {
	var own interface {
		error
		AuditReason() Words
	}
	if errors.As(err, &own) {
		if r := own.AuditReason(); r != "" {
			return r
		}
	}
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		return Words("the database refused it (SQLSTATE " + pg.Code + ")")
	}
	return noReason
}
