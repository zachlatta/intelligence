package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/zachlatta/intelligence/internal/boxwire"
)

// SQL API limits.
const (
	defaultSQLLimit = 1000
	maxSQLLimit     = 10000
	maxSQLBody      = 64 << 10
)

type sqlRequest struct {
	Query string `json:"query"`
	Limit int    `json:"limit,omitempty"` // rows to return; default 1000, at most 10000
}

type sqlColumn struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

type sqlResponse struct {
	Columns   []sqlColumn `json:"columns"`
	Rows      [][]any     `json:"rows"`
	RowCount  int         `json:"rowCount"`
	Truncated bool        `json:"truncated"` // more rows matched than the limit
}

// sqlHandler runs one read-only query through p, the account's own role, which reads only the
// account's rows: POST {"query", "limit"} or GET ?q=&limit=.
func sqlHandler(cfg Config, p *pgxpool.Pool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req sqlRequest
		if r.Method == http.MethodGet {
			req.Query = r.URL.Query().Get("q")
			req.Limit, _ = strconv.Atoi(r.URL.Query().Get("limit"))
		} else if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxSQLBody)).Decode(&req); err != nil {
			sqlError(w, http.StatusBadRequest, "bad request: want JSON {\"query\": \"...\", \"limit\": n}: "+err.Error())
			return
		}
		if r.Header.Get(boxwire.ReadHeader) != "" && req.Query != boxwire.ListQuery {
			sqlError(w, http.StatusForbidden, "expected the box list query")
			return
		}
		if strings.TrimSpace(req.Query) == "" {
			sqlError(w, http.StatusBadRequest, "empty query")
			return
		}
		if req.Limit <= 0 {
			req.Limit = defaultSQLLimit
		}
		req.Limit = min(req.Limit, maxSQLLimit)
		res, err := runReadonly(r.Context(), cfg, p, req)
		if err != nil {
			sqlFailed(w, err)
			return
		}
		writeJSON(w, res)
	}
}

// runReadonly runs req's query. A query that names a column or table that is not there fails with a
// *hintedError.
func runReadonly(ctx context.Context, cfg Config, p *pgxpool.Pool, req sqlRequest, args ...any) (sqlResponse, error) {
	res, err := queryReadonly(ctx, cfg, p, req, args...) // gives its connection back before the hint takes one
	if err != nil {
		if hint := sqlHint(ctx, p, req.Query, err); hint != "" {
			err = &hintedError{err, hint}
		}
	}
	return res, err
}

func queryReadonly(ctx context.Context, cfg Config, p *pgxpool.Pool, req sqlRequest, args ...any) (sqlResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, cfg.SQLTimeout+2e9)
	defer cancel()
	tx, err := p.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return sqlResponse{}, err
	}
	defer tx.Rollback(context.Background()) //nolint:errcheck
	if _, err := tx.Exec(ctx, fmt.Sprintf("SET LOCAL statement_timeout = %d", cfg.SQLTimeout.Milliseconds())); err != nil {
		return sqlResponse{}, err
	}
	rows, err := tx.Query(ctx, req.Query, args...)
	if err != nil {
		return sqlResponse{}, friendly(err)
	}
	defer rows.Close()
	res := sqlResponse{Columns: []sqlColumn{}, Rows: [][]any{}}
	tm := tx.Conn().TypeMap()
	for _, f := range rows.FieldDescriptions() {
		typ := strconv.Itoa(int(f.DataTypeOID))
		if t, ok := tm.TypeForOID(f.DataTypeOID); ok {
			typ = t.Name
		}
		res.Columns = append(res.Columns, sqlColumn{Name: f.Name, Type: typ})
	}
	for rows.Next() {
		if len(res.Rows) == req.Limit {
			res.Truncated = true
			// Closing the rows reads the rest of them, up to the statement timeout: stop the query first.
			// Postgres has passed the cancel on when this returns, so it meets no later query. If it
			// fails, the rest is read as before.
			_ = tx.Conn().PgConn().CancelRequest(ctx)
			break
		}
		vals, err := rows.Values()
		if err != nil {
			return sqlResponse{}, err
		}
		for i, v := range vals {
			vals[i] = jsonValue(v)
		}
		res.Rows = append(res.Rows, vals)
	}
	if err := rows.Err(); err != nil {
		return sqlResponse{}, friendly(err)
	}
	res.RowCount = len(res.Rows)
	return res, nil
}

// jsonValue makes database values read well as JSON: UUIDs as strings, JSON columns as JSON.
func jsonValue(v any) any {
	switch x := v.(type) {
	case [16]byte:
		return pgtype.UUID{Bytes: x, Valid: true}.String()
	case pgtype.Numeric:
		if f, err := x.Float64Value(); err == nil && f.Valid {
			return f.Float64
		}
	}
	return v
}

// pgFriendly is a Postgres error in our words.
type pgFriendly struct {
	text string
	pg   *pgconn.PgError
}

func (e *pgFriendly) Error() string { return e.text }
func (e *pgFriendly) Unwrap() error { return e.pg }

// friendly is a Postgres error with its code, and a plain word for a timeout.
func friendly(err error) error {
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		if pg.Code == "57014" {
			return &pgFriendly{fmt.Sprintf("query cancelled by statement timeout: %s", pg.Message), pg}
		}
		return &pgFriendly{fmt.Sprintf("%s (SQLSTATE %s)", pg.Message, pg.Code), pg}
	}
	return err
}

// hintedError is a query's error with what would have been right, for the caller's next query.
type hintedError struct {
	error
	hint string
}

func (e *hintedError) Unwrap() error { return e.error }

// sqlErrorText is a query's error with its hint, for an answer that is one text.
func sqlErrorText(err error) string {
	var h *hintedError
	if errors.As(err, &h) {
		return h.Error() + "\n" + h.hint
	}
	return err.Error()
}

const (
	maxHintRelations = 4 // tables and views whose columns a hint lists
	hintTimeout      = time.Second
)

var (
	// sqlNotNames is what of a query names nothing: comments and strings.
	sqlNotNames     = regexp.MustCompile(`(?s)--[^\n]*|/\*.*?\*/|'(?:[^']|'')*'`)
	sqlNames        = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]*`)
	missingRelation = regexp.MustCompile(`^relation "(?:public\.)?([^".]+)" does not exist$`)
)

// sqlHint is what a query that named a missing column or table, or a column that no query may read, could
// have named: the columns of the public tables and views it reads, where the table's rows went, or the names most like the table's.
// "" for any other error, or when nothing fits. Without it a caller asks for the columns, and then again.
func sqlHint(ctx context.Context, p *pgxpool.Pool, query string, err error) string {
	var pg *pgconn.PgError
	if !errors.As(err, &pg) {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, hintTimeout)
	defer cancel()
	lines := func(head, sql string, args ...any) string {
		rows, err := p.Query(ctx, sql, args...)
		if err != nil {
			return ""
		}
		found, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil || len(found) == 0 {
			return ""
		}
		return head + strings.Join(found, "\n")
	}
	switch pg.Code {
	case "42703", "42501": // undefined_column, insufficient_privilege
		var names []string
		for _, n := range sqlNames.FindAllString(sqlNotNames.ReplaceAllString(query, " "), -1) {
			names = append(names, strings.ToLower(n))
		}
		return lines("The tables and views it reads have these columns:\n", `SELECT c.relname || ': ' || string_agg(a.attname, ', ' ORDER BY a.attnum)
			FROM pg_class c JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped AND has_column_privilege(c.oid, a.attnum, 'SELECT')
			WHERE c.relnamespace = 'public'::regnamespace AND c.relkind IN ('r', 'v', 'm', 'p') AND c.relname = ANY ($1)
			GROUP BY c.relname ORDER BY array_position($1, c.relname::text) LIMIT $2`, names, maxHintRelations)
	case "42P01": // undefined_table
		m := missingRelation.FindStringSubmatch(pg.Message)
		if m == nil {
			return ""
		}
		// A table whose rows moved stays for a release as old_<name>, and its comment says where they are. The copy
		// itself is never the answer: it grows old.
		if went := lines("", `SELECT obj_description(c.oid, 'pg_class') FROM pg_class c
			WHERE c.relnamespace = 'public'::regnamespace AND c.relkind = 'r' AND c.relname = 'old_' || $1`, m[1]); went != "" {
			return went
		}
		return lines("Tables and views with names like it:\n", `SELECT c.relname::text FROM pg_class c
			CROSS JOIN LATERAL (SELECT greatest(similarity(c.relname, $1), word_similarity($1, c.relname)) AS like_it) s
			WHERE c.relnamespace = 'public'::regnamespace AND c.relkind IN ('r', 'v', 'm', 'p') AND s.like_it >= 0.4 AND c.relname NOT LIKE 'old\_%'
			ORDER BY s.like_it DESC, c.relname LIMIT 6`, m[1])
	}
	return ""
}

// sqlFailed answers a query's error: {"error"}, and {"hint"} when there is one.
func sqlFailed(w http.ResponseWriter, err error) {
	answer := map[string]string{"error": err.Error()}
	var h *hintedError
	if errors.As(err, &h) {
		answer["hint"] = h.hint
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	_ = json.NewEncoder(w).Encode(answer)
}

func sqlError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}
