package webtest

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/fleet"
)

type SQLResult struct {
	Columns []struct {
		Name string `json:"name"`
		Type string `json:"type"`
	} `json:"columns"`
	Rows      [][]any `json:"rows"`
	RowCount  int     `json:"rowCount"`
	Truncated bool    `json:"truncated"`
	Error     string  `json:"error"`
	Hint      string  `json:"hint"`
}

func SQLQuery(query string) string {
	b, _ := json.Marshal(map[string]string{"query": query})
	return string(b)
}

func SQLQueryLimit(query string, limit int) string {
	b, _ := json.Marshal(map[string]any{"query": query, "limit": limit})
	return string(b)
}

func SQLPost(t *testing.T, h http.Handler, body string) (int, SQLResult) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/sql", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	SignIn(h, req)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var r SQLResult
	if err := json.Unmarshal(rec.Body.Bytes(), &r); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	return rec.Code, r
}

func OneRow(t *testing.T, h http.Handler, query string) []any {
	t.Helper()
	code, r := SQLPost(t, h, SQLQuery(query))
	if code != http.StatusOK || len(r.Rows) != 1 {
		t.Fatalf("%s: %d %+v", query, code, r)
	}
	return r.Rows[0]
}

func OneText(t *testing.T, h http.Handler, query string, args ...any) string {
	t.Helper()
	return Value[string](t, serverOf(t, h).DB, query, args...)
}

func Hosts(t *testing.T, d dbtest.DB) []fleet.Host {
	t.Helper()
	b, err := fleet.New(d.Owner).List(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func CountRows(t *testing.T, d dbtest.DB, q string, args ...any) int {
	t.Helper()
	var n int
	if err := d.Owner.QueryRow(t.Context(), q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func SQLQueryBody(t *testing.T, h http.Handler, query string) string {
	t.Helper()
	rec := Call(t, h, http.MethodPost, "/api/sql", SQLQuery(query), SameOriginFetch)
	if rec.Code != http.StatusOK {
		t.Fatalf("%s: %d %s", query, rec.Code, rec.Body)
	}
	return rec.Body.String()
}
