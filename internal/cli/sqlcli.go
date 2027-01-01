package cli

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// SQLCLIUsage is the help of `intelligence sql`, `intelligence schema` and `intelligence describe`.
const SQLCLIUsage = `usage: intelligence sql [--limit <n>] [--json|--table] <query>|@<file>|-
       intelligence schema [<name filter>] [--json|--table]
       intelligence describe <table or view> [--json|--table]
       intelligence readme

Read everything Intelligence knows with read-only SQL: runs, their events and steps, agents,
proposals, hosts, usage. It is /api/sql (and the MCP query tool) on the command line, as this
host's account: the account's read-only Postgres role, which reads only the account's rows and
cannot write. One statement; 5-second statement timeout.

  sql       runs one query. The query is the arguments (joined with spaces), @<file>, or - for
            standard input; quote it in single quotes so the shell leaves $ and * alone.
            Prints CSV with a header row (NULL is an empty field, JSON values are JSON) by default,
            --table for aligned columns, --json for the server's answer
            ({"columns", "rows", "rowCount", "truncated"}). --limit: rows to return, default 1000,
            at most 10000; a truncated answer says so on standard error: page with a key cursor.
  schema    lists the public tables and views with their descriptions; a filter keeps names
            containing it (intelligence schema run_events).
  describe  lists one relation's columns: type, nullable, default and description. Describe a
            relation before you query it; never guess a column.
  readme    prints the SQL guide: where things live and example queries.

Examples:
  intelligence sql 'SELECT id, status, step, title FROM workflow_runs ORDER BY created_at DESC LIMIT 10'
  intelligence sql --table 'SELECT at, kind, left(text, 80) FROM workflow_run_events WHERE run_id = ''<run id>'' ORDER BY id'
  intelligence sql @query.sql

On an enrolled host it uses the host's key. In a V2 bot turn, or a V2 bot's routine gate, it uses
that container's agent socket.
Workflow run containers cannot query SQL.`

// SQL limits, as /api/sql has them.
const (
	defaultCLISQLLimit = 1000
	maxCLISQLLimit     = 10000
	maxCLIQueryBytes   = 64 << 10
)

var (
	schemaFilterRe = regexp.MustCompile(`^[A-Za-z0-9_]+$`)
	relationNameRe = regexp.MustCompile(`^(?:public\.)?([A-Za-z_][A-Za-z0-9_]*)$`)
)

// sqlAnswer is /api/sql's answer.
type sqlAnswer struct {
	Columns []struct {
		Name string `json:"name"`
		Type string `json:"type"`
	} `json:"columns"`
	Rows      [][]any `json:"rows"`
	RowCount  int     `json:"rowCount"`
	Truncated bool    `json:"truncated"`
}

// sqlPath selects the host, bot turn or routine gate route. A socket never falls back to host SQL.
func sqlPath(getenv func(string) string) string {
	if agentSock(getenv) == "" {
		return "/api/sql"
	}
	for _, of := range [][2]string{{runner.EnvBotTurnID, "bot-turns"}, {runner.EnvBotGateID, "bot-gates"}} {
		if id := strings.ToLower(strings.TrimSpace(getenv(of[0]))); id != "" {
			if !uuidRe.MatchString(id) {
				return ""
			}
			return "/v2/" + of[1] + "/" + id + "/sql"
		}
	}
	return ""
}

// SQLCLI runs a read-only query for sql, schema or describe and returns the exit code.
func SQLCLI(ctx context.Context, cmd string, args []string, getenv func(string) string, stdin io.Reader, stdout, stderr io.Writer, client *http.Client) int {
	usage := func(err error) int {
		fmt.Fprintf(stderr, "%v\n\n%s\n", err, SQLCLIUsage)
		return 2
	}
	fs := flag.NewFlagSet("intelligence "+cmd, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	limit := fs.Int("limit", defaultCLISQLLimit, "rows to return")
	asJSON := fs.Bool("json", false, "print the server's JSON answer")
	asTable := fs.Bool("table", false, "print aligned columns")
	var pos []string
	for rest := args; ; {
		if err := fs.Parse(rest); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				fmt.Fprintln(stdout, SQLCLIUsage)
				return 0
			}
			return usage(err)
		}
		if fs.NArg() == 0 {
			break
		}
		pos = append(pos, fs.Arg(0))
		rest = fs.Args()[1:]
	}
	if *asJSON && *asTable {
		return usage(errors.New("--json and --table: pick one"))
	}
	if *limit < 1 || *limit > maxCLISQLLimit {
		return usage(fmt.Errorf("--limit is 1 to %d, not %d", maxCLISQLLimit, *limit))
	}
	var query, relation string
	switch cmd {
	case "sql":
		q, err := cliQuery(pos, stdin)
		if err != nil {
			return usage(err)
		}
		query = q
	case "schema":
		if len(pos) > 1 || (len(pos) == 1 && !schemaFilterRe.MatchString(pos[0])) {
			return usage(errors.New("schema takes at most one filter: letters, digits and _"))
		}
		query = schemaSQL("")
		if len(pos) == 1 {
			query = schemaSQL(pos[0])
		}
		*limit = maxCLISQLLimit
	case "describe":
		var m []string
		if len(pos) == 1 {
			m = relationNameRe.FindStringSubmatch(pos[0])
		}
		if m == nil {
			return usage(errors.New("describe needs one table or view: its name, such as workflow_runs"))
		}
		relation = strings.ToLower(m[1])
		query = describeSQL(relation)
		*limit = maxCLISQLLimit
	default:
		return usage(fmt.Errorf("unknown command %q", cmd))
	}

	path := sqlPath(getenv)
	if path == "" {
		fmt.Fprintf(stderr, "intelligence %s does not work inside a run's container: its agent socket serves only the run's own moves\n", cmd)
		return 1
	}
	server, key, err := hostConfig(getenv)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	body, _ := json.Marshal(map[string]any{"query": query, "limit": *limit})
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(server, "/")+path, bytes.NewReader(body))
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	req.Header.Set("Content-Type", "application/json")
	setHostKey(req, key)
	if agent := strings.TrimSpace(getenv("PASEO_AGENT_ID")); agent != "" {
		req.Header.Set(workflow.AgentHeader, agent)
	}
	resp, err := HostClient(getenv, client).Do(req)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 256<<20))
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if resp.StatusCode/100 != 2 {
		fmt.Fprintf(stderr, "%s (%s)\n", serverError(raw), resp.Status)
		var more struct{ Hint string } // the columns or tables there are, when the query named one that is not
		if json.Unmarshal(raw, &more) == nil && more.Hint != "" {
			fmt.Fprintln(stderr, more.Hint)
		}
		return 1
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber() // big integers stay exact
	var res sqlAnswer
	if err := dec.Decode(&res); err != nil {
		fmt.Fprintf(stderr, "the server's answer is not SQL results: %v\n", err)
		return 1
	}
	if cmd == "describe" && len(res.Rows) == 0 {
		fmt.Fprintf(stderr, "no public table or view named %s: find it with intelligence schema %s\n", relation, relation)
		return 1
	}
	switch {
	case *asJSON:
		fmt.Fprintln(stdout, strings.TrimSpace(string(raw)))
	case *asTable:
		writeSQLTable(stdout, res)
	default:
		if err := writeSQLCSV(stdout, res); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
	}
	if res.Truncated {
		fmt.Fprintf(stderr, "truncated: more rows matched than the limit of %d; raise --limit (at most %d) or page with a key cursor\n", *limit, maxCLISQLLimit)
	}
	return 0
}

// cliQuery is the query pos names: its words joined with spaces, or one @<file> or -.
func cliQuery(pos []string, stdin io.Reader) (string, error) {
	if len(pos) == 0 {
		return "", errors.New("sql needs a query, @<file> or - for standard input")
	}
	for _, p := range pos {
		if (p == "-" || strings.HasPrefix(p, "@")) && len(pos) > 1 {
			return "", fmt.Errorf("%s is the whole query: pass nothing else with it", p)
		}
	}
	q := strings.Join(pos, " ")
	if q == "-" || strings.HasPrefix(q, "@") {
		var err error
		if q, err = readTextFlag("the query", q, stdin, nil); err != nil {
			return "", err
		}
	}
	if strings.TrimSpace(q) == "" {
		return "", errors.New("the query is empty")
	}
	if len(q) > maxCLIQueryBytes {
		return "", fmt.Errorf("the query is longer than %d bytes", maxCLIQueryBytes)
	}
	return q, nil
}

func schemaSQL(filter string) string {
	where := ""
	if filter != "" {
		where = " AND c.relname ILIKE '%" + filter + "%'" // filter is schemaFilterRe's: no quote
	}
	return `SELECT c.relname AS name, CASE c.relkind WHEN 'v' THEN 'view' WHEN 'm' THEN 'materialized view' ELSE 'table' END AS kind, ` +
		`obj_description(c.oid, 'pg_class') AS description FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace ` +
		`WHERE n.nspname = 'public' AND c.relkind IN ('r', 'v', 'm', 'p')` + where + ` ORDER BY c.relname`
}

// describeSQL lists name's columns that a query can read; name is relationNameRe's: no quote.
func describeSQL(name string) string {
	return `SELECT a.attname AS column, format_type(a.atttypid, a.atttypmod) AS type, NOT a.attnotnull AS nullable, ` +
		`pg_get_expr(d.adbin, d.adrelid) AS default, col_description(a.attrelid, a.attnum) AS description ` +
		`FROM pg_attribute a JOIN pg_class c ON c.oid = a.attrelid JOIN pg_namespace n ON n.oid = c.relnamespace ` +
		`LEFT JOIN pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum ` +
		`WHERE n.nspname = 'public' AND c.relname = '` + name + `' AND a.attnum > 0 AND NOT a.attisdropped AND has_column_privilege(c.oid, a.attnum, 'SELECT') ORDER BY a.attnum`
}

// serverError is the message in an error answer: {"error"} from /api/sql, {"message"} from the
// host-key check, else its text.
func serverError(raw []byte) string {
	var e struct{ Error, Message string }
	if json.Unmarshal(raw, &e) == nil {
		if e.Error != "" {
			return e.Error
		}
		if e.Message != "" {
			return e.Message
		}
	}
	return strings.TrimSpace(string(raw))
}

// sqlCell is how a value reads in CSV and tables: NULL as nothing, text as itself, anything else
// as JSON.
func sqlCell(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case json.Number:
		return x.String()
	case bool:
		return strconv.FormatBool(x)
	}
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	return string(b)
}

func writeSQLCSV(w io.Writer, res sqlAnswer) error {
	cw := csv.NewWriter(w)
	header := make([]string, len(res.Columns))
	for i, c := range res.Columns {
		header[i] = c.Name
	}
	if err := cw.Write(header); err != nil {
		return err
	}
	for _, row := range res.Rows {
		rec := make([]string, len(row))
		for i, v := range row {
			rec[i] = sqlCell(v)
		}
		if err := cw.Write(rec); err != nil {
			return err
		}
	}
	cw.Flush()
	return cw.Error()
}

var tableEscaper = strings.NewReplacer("\n", `\n`, "\r", `\r`, "\t", `\t`)

// writeSQLTable prints res as psql does: aligned columns, a rule under the header, a row count.
func writeSQLTable(w io.Writer, res sqlAnswer) {
	cells := make([][]string, 0, len(res.Rows)+1)
	header := make([]string, len(res.Columns))
	for i, c := range res.Columns {
		header[i] = c.Name
	}
	cells = append(cells, header)
	for _, row := range res.Rows {
		line := make([]string, len(row))
		for i, v := range row {
			line[i] = tableEscaper.Replace(sqlCell(v))
		}
		cells = append(cells, line)
	}
	widths := make([]int, len(header))
	for _, line := range cells {
		for i, c := range line {
			if i < len(widths) {
				widths[i] = max(widths[i], utf8.RuneCountInString(c))
			}
		}
	}
	pad := func(line []string) string {
		parts := make([]string, len(line))
		for i, c := range line {
			parts[i] = c
			if i < len(widths) {
				parts[i] += strings.Repeat(" ", widths[i]-utf8.RuneCountInString(c))
			}
		}
		return strings.TrimRight(strings.Join(parts, " | "), " ")
	}
	fmt.Fprintln(w, pad(header))
	rules := make([]string, len(widths))
	for i, n := range widths {
		rules[i] = strings.Repeat("-", n)
	}
	fmt.Fprintln(w, strings.Join(rules, "-+-"))
	for _, line := range cells[1:] {
		fmt.Fprintln(w, pad(line))
	}
	if n := len(res.Rows); n == 1 {
		fmt.Fprintln(w, "(1 row)")
	} else {
		fmt.Fprintf(w, "(%d rows)\n", n)
	}
}
