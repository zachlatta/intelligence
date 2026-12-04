package grimm

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
)

// DefaultSQLLimit is how many rows `intelligence grimm sql` prints unless --limit says otherwise:
// enough for an ad-hoc look, small enough to keep an agent's context. The web layer caps --limit at
// /api/sql's maximum.
const DefaultSQLLimit = 100

// IsSQLVerb reports whether verb is one of the read-only SQL commands (sql, schema, describe),
// which the web layer runs as the account's read-only role rather than through AgentCall.
func IsSQLVerb(verb string) bool { return sqlVerbs[verb] }

// AgentCaller checks that agent is part of an active Grimm session of account on host, the same
// check every other agent command makes, and says who it is.
func (s *Service) AgentCaller(ctx context.Context, account int64, host, agent string) (Caller, error) {
	var who Caller
	err := pgx.BeginTxFunc(ctx, s.DB, pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		var err error
		who, err = whoIs(ctx, tx, account, host, agent)
		return err
	})
	return who, err
}

// SQLText renders a query's result as `intelligence grimm sql` prints it: a header of column
// names, one tab-separated line per row (strings as they are, with tabs, newlines and backslashes
// escaped; NULL for null; anything else as JSON), and a count, saying when the rows stopped at the
// limit.
func SQLText(columns []string, rows [][]any, truncated bool, limit int) string {
	var b strings.Builder
	b.WriteString(strings.Join(escapeAll(columns), "\t"))
	b.WriteByte('\n')
	for _, row := range rows {
		cells := make([]string, len(row))
		for i, v := range row {
			cells[i] = sqlCell(v)
		}
		b.WriteString(strings.Join(cells, "\t"))
		b.WriteByte('\n')
	}
	noun := "rows"
	if len(rows) == 1 {
		noun = "row"
	}
	if truncated {
		fmt.Fprintf(&b, "(%d %s; truncated at --limit %d: narrow the query, aggregate, or pass a larger --limit)", len(rows), noun, limit)
	} else {
		fmt.Fprintf(&b, "(%d %s)", len(rows), noun)
	}
	return b.String()
}

var cellEscaper = strings.NewReplacer(`\`, `\\`, "\t", `\t`, "\n", `\n`, "\r", `\r`)

func escapeAll(ss []string) []string {
	out := make([]string, len(ss))
	for i, s := range ss {
		out[i] = cellEscaper.Replace(s)
	}
	return out
}

func sqlCell(v any) string {
	switch x := v.(type) {
	case nil:
		return "NULL"
	case string:
		return cellEscaper.Replace(x)
	case json.Number:
		return x.String()
	case bool:
		return strconv.FormatBool(x)
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	}
	b, err := json.Marshal(v)
	if err != nil {
		return cellEscaper.Replace(fmt.Sprint(v))
	}
	return cellEscaper.Replace(string(b))
}
