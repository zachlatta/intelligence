package webtest

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// SameOriginFetch are the headers of a request the app's own pages make.
var SameOriginFetch = map[string]string{"Sec-Fetch-Site": "same-origin"}

// Call makes one request with a JSON body (if any), extra headers and cookies; on a test server,
// signed in unless it has a cookie.
func Call(t *testing.T, h http.Handler, method, path, body string, header map[string]string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	for _, c := range cookies {
		req.AddCookie(c)
	}
	SignIn(h, req)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// HostJSON is the headers of a JSON request an agent makes with its host's key.
func HostJSON(key string) map[string]string {
	return map[string]string{"Authorization": "Bearer " + key, "Content-Type": "application/json", workflow.AgentHeader: "agent-helper"}
}

// Decode reads body, JSON, into v.
func Decode(t *testing.T, body []byte, v any) {
	t.Helper()
	if err := json.Unmarshal(body, v); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
}

// Exec runs sql as d's owner.
func Exec(t *testing.T, d dbtest.DB, sql string, args ...any) {
	t.Helper()
	if _, err := d.Owner.Exec(t.Context(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

// Value is the one value sql reads as d's owner.
func Value[T any](t *testing.T, d dbtest.DB, sql string, args ...any) T {
	t.Helper()
	var v T
	if err := d.Owner.QueryRow(t.Context(), sql, args...).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}
