package web

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/grimm"
)

// grimmSQL runs `intelligence grimm sql|schema|describe` for an agent of an active Grimm session:
// one read-only query, as the host's account's read-only role (the account's own rows only), in a
// read-only transaction with /api/sql's statement timeout. It is /api/sql and the MCP query,
// schema_overview and describe_table tools, reached with the host's key: the same queries, the same
// runReadonly and the same role, so it can read nothing they cannot. Writes stay action commands.
func (a *app) grimmSQL(w http.ResponseWriter, r *http.Request, acct accounts.Account, host string, c grimm.Call) {
	ctx := r.Context()
	if _, err := a.grimm.AgentCaller(ctx, acct.ID, host, r.Header.Get(grimm.AgentHeader)); err != nil {
		grimmError(w, err)
		return
	}
	bad := func(msg string) { grimmError(w, &grimm.Error{Status: http.StatusBadRequest, Msg: msg}) }
	limit := c.Lines
	switch {
	case limit == 0 && c.Verb == "sql":
		limit = grimm.DefaultSQLLimit
	case limit == 0:
		limit = maxSQLLimit // the whole catalog, or every column of a relation
	}
	if limit < 0 || limit > maxSQLLimit {
		bad(fmt.Sprintf("--limit must be between 1 and %d", maxSQLLimit))
		return
	}
	var tool string
	args := map[string]any{"limit": limit}
	switch c.Verb {
	case "sql":
		if len(c.Text) > maxSQLBody {
			bad(fmt.Sprintf("the query is longer than %d bytes", maxSQLBody))
			return
		}
		tool, args["query"] = "query", c.Text
	case "schema":
		tool = "schema_overview"
		delete(args, "limit") // schema_overview takes no arguments; the limit is applied below
	case "describe":
		if len(c.Args) != 1 || strings.TrimSpace(c.Args[0]) == "" {
			bad("describe needs one table or view name, such as grimm_workers")
			return
		}
		tool, args["table"] = "describe_table", strings.TrimSpace(c.Args[0])
		delete(args, "limit")
	default:
		bad("unknown SQL command " + c.Verb)
		return
	}
	raw, _ := json.Marshal(args)
	query, qargs, _, err := mcpQuery(tool, raw)
	if err != nil {
		bad(err.Error())
		return
	}
	pool, err := a.store.Reader(ctx, acct)
	if err != nil {
		grimmError(w, err)
		return
	}
	res, err := runReadonly(ctx, a.cfg, pool, sqlRequest{Query: query, Limit: limit}, qargs...)
	if err != nil {
		bad(err.Error())
		return
	}
	body, err := json.Marshal(res)
	if err != nil {
		grimmError(w, err)
		return
	}
	if c.Format == "json" {
		writeJSON(w, map[string]string{"message": string(body)})
		return
	}
	// Read the rows back as JSON so each cell prints as /api/sql shows it (times as RFC 3339,
	// numbers exactly).
	var plain struct {
		Columns   []sqlColumn `json:"columns"`
		Rows      [][]any     `json:"rows"`
		Truncated bool        `json:"truncated"`
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if err := dec.Decode(&plain); err != nil {
		grimmError(w, err)
		return
	}
	cols := make([]string, len(plain.Columns))
	for i, col := range plain.Columns {
		cols[i] = col.Name
	}
	writeJSON(w, map[string]string{"message": grimm.SQLText(cols, plain.Rows, plain.Truncated, limit)})
}
