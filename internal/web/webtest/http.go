package webtest

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// SameOriginFetch are the headers of a request the app's own pages make.
var SameOriginFetch = map[string]string{"Sec-Fetch-Site": "same-origin"}

func Get(t *testing.T, h http.Handler, path string, header map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	for k, v := range header {
		req.Header.Set(k, v)
	}
	SignIn(h, req)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Logf("GET %s: status %d: %.300s", path, rec.Code, strings.TrimSpace(rec.Body.String()))
	}
	return rec
}

// OKPage fetches path and fails immediately unless the response status is 200.
func OKPage(t *testing.T, h http.Handler, path string) string {
	t.Helper()
	rec := Get(t, h, path, nil)
	if rec.Code != http.StatusOK {
		t.FailNow()
	}
	return rec.Body.String()
}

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

func PostForm(t *testing.T, h http.Handler, path string, form url.Values, header map[string]string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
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

func ExtraAccountFor(t *testing.T, h http.Handler, username string) accounts.Account {
	t.Helper()
	return ExtraAccount(t, serverOf(t, h).DB, username)
}

func OtherAccountCookie(t *testing.T, h http.Handler, username string) *http.Cookie {
	t.Helper()
	ts := serverOf(t, h)
	return SessionFor(t, ts.Store, ExtraAccount(t, ts.DB, username))
}

func CookieOf(t *testing.T, rec *httptest.ResponseRecorder) *http.Cookie {
	t.Helper()
	for _, c := range rec.Result().Cookies() {
		if c.Name == SessionCookie {
			return c
		}
	}
	t.Fatalf("no %s cookie in response", SessionCookie)
	return nil
}

func SignInAs(t *testing.T, h http.Handler) *http.Cookie {
	t.Helper()
	rec := Call(t, Anon(h), http.MethodPost, "/api/session", `{"username":"someone","password":"`+Password+`"}`, SameOriginFetch)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("sign in: %d %s", rec.Code, rec.Body)
	}
	return CookieOf(t, rec)
}

func JSONQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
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
		t.Fatalf("%s: %v", fmt.Sprintf("%.120s", sql), err)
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
