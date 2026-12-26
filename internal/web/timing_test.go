package web

import (
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/timing"
)

// timedServer is a test server whose requests are recorded to rec, which the test flushes.
func timedServer(t *testing.T) (*testServer, *timing.Recorder) {
	t.Helper()
	d := dbtest.New(t)
	rec := timing.New(d.Owner, 1000)
	return newServer(t, d, d.Owner, "test", func(c *Config) { c.Timing = rec }), rec
}

type requestRow struct {
	method, route string
	status        int
	ms            float64
	account       *int64
}

func requestRows(t *testing.T, h *testServer, rec *timing.Recorder) []requestRow {
	t.Helper()
	if err := rec.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	rows, err := h.d.Owner.Query(t.Context(), `SELECT method, route, status, duration_ms, account_id FROM http_requests ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []requestRow
	for rows.Next() {
		var r requestRow
		if err := rows.Scan(&r.method, &r.route, &r.status, &r.ms, &r.account); err != nil {
			t.Fatal(err)
		}
		got = append(got, r)
	}
	return got
}

// Every request is recorded with the route pattern that served it, never the path, query or any
// credential, and with the account that made it when someone was signed in.
func TestEveryRequestIsTimed(t *testing.T) {
	t.Parallel()
	h, rec := timedServer(t)
	get(t, h, "/workflow-runs/0b6c-secret-id?token=hunter2", map[string]string{"Authorization": "Bearer sekrit"})
	call(t, h, http.MethodPost, "/api/sql", `{"query":"SELECT 'hunter2'"}`, sameOriginFetch)
	get(t, anon(h), "/login?next=%2Fprivate", nil)
	get(t, anon(h), "/no/such/page", nil)
	got := requestRows(t, h, rec)
	if len(got) != 4 {
		t.Fatalf("recorded %d requests, want 4: %+v", len(got), got)
	}
	want := []struct {
		method, route string
		signedIn      bool
	}{
		{"GET", "/workflow-runs/{id}", true},
		{"POST", "/api/sql", true},
		{"GET", "/login", false},
		{"GET", "(no route)", false},
	}
	for i, w := range want {
		r := got[i]
		if r.method != w.method || r.route != w.route || r.status == 0 || r.ms < 0 || (r.account != nil) != w.signedIn {
			t.Errorf("request %d = %+v, want %s %s signed in %v", i, r, w.method, w.route, w.signedIn)
		}
		if w.signedIn && *r.account != h.acct.ID {
			t.Errorf("request %d account = %d, want %d", i, *r.account, h.acct.ID)
		}
	}
	if got[2].status != http.StatusOK || got[3].status != http.StatusNotFound {
		t.Errorf("statuses %d, %d; want 200, 404", got[2].status, got[3].status)
	}
	var leaked int
	if err := h.d.Owner.QueryRow(t.Context(), `SELECT count(*) FROM http_requests t WHERE row_to_json(t)::text ~ '(secret|hunter2|sekrit|private|next|token)'`).Scan(&leaked); err != nil || leaked != 0 {
		t.Errorf("%d rows hold request data, %v", leaked, err)
	}
}

// The account reads its own requests, and those no one was signed in for, through the SQL API;
// another account sees none of the first account's.
func TestRequestTimingIsReadableBySQL(t *testing.T) {
	t.Parallel()
	h, rec := timedServer(t)
	get(t, h, "/workflows", nil)
	get(t, anon(h), "/login", nil)
	if err := rec.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	res := call(t, h, http.MethodPost, "/api/sql", `{"query":"SELECT route, percentile_cont(0.5) WITHIN GROUP (ORDER BY duration_ms) >= 0 FROM http_requests WHERE at > now() - interval '24 hours' GROUP BY route ORDER BY route"}`, sameOriginFetch)
	if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), `"/login"`) || !strings.Contains(res.Body.String(), `"/workflows"`) {
		t.Fatalf("SQL: %d %s", res.Code, res.Body)
	}
	other := extraAccountFor(t, h, "other")
	res = call(t, h, http.MethodPost, "/api/sql", `{"query":"SELECT route FROM http_requests WHERE account_id IS NOT NULL"}`, sameOriginFetch, sessionFor(t, h.store, other))
	if res.Code != http.StatusOK || strings.Contains(res.Body.String(), "/workflows") {
		t.Errorf("another account read the first's requests: %d %s", res.Code, res.Body)
	}
}

func TestTimingClients(t *testing.T) {
	t.Parallel()
	h, _ := timedServer(t)
	for _, ua := range []string{"Example Android Browser", "Example IntelligenceAndroid/1.0 IntelligenceBotsAndroid/1.0"} {
		for path, body := range map[string]string{
			openingsPath:      `{"opened":"load","source":"saved","outcome":"ready","shownMs":32,"readyMs":90}`,
			"/api/page-loads": `{"path":"/bots","navigationType":"navigate"}`,
		} {
			headers := map[string]string{"Sec-Fetch-Site": "same-origin", "User-Agent": ua}
			if res := call(t, h, http.MethodPost, path, body, headers); res.Code != http.StatusNoContent {
				t.Fatalf("%s: %d %s", path, res.Code, res.Body)
			}
		}
	}
	// The previous server can still write both reports. No client can be inferred for those rows.
	for table, insert := range map[string]string{
		"page_loads": `INSERT INTO page_loads (at, account_id, route, navigation_type, ttfb_ms, dom_content_loaded_ms, load_ms, duration_ms)
			VALUES (now(), $1, '/bots', 'navigate', 1, 2, 3, 4)`,
		"bot_chat_openings": `INSERT INTO bot_chat_openings (at, account_id, opened, source, outcome, ended_ms)
			VALUES (now(), $1, 'load', 'stream', 'left', 1)`,
	} {
		if _, err := h.d.Owner.Exec(t.Context(), insert, h.acct.ID); err != nil {
			t.Fatal(err)
		}
		res := call(t, h, http.MethodPost, "/api/sql", `{"query":"SELECT client FROM `+table+` ORDER BY id"}`, sameOriginFetch)
		if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), `[["browser"],["app"],[null]]`) {
			t.Errorf("%s: %d %s", table, res.Code, res.Body)
		}
		if _, err := h.d.Owner.Exec(t.Context(), "UPDATE "+table+" SET client = 'Example Browser'"); err == nil {
			t.Errorf("%s accepted a raw user agent", table)
		}
	}
	res := call(t, h, http.MethodPost, "/api/sql", `{"query":"SELECT client, openings FROM bot_chat_opening_times WHERE source = 'saved' ORDER BY client"}`, sameOriginFetch)
	if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), `[["app",1],["browser",1]]`) {
		t.Errorf("view: %d %s", res.Code, res.Body)
	}
}

// A page's own load timing is stored with the route pattern of the page, not its path, and is
// readable by its account through the SQL API. Older payloads without the TTFB breakdown columns
// remain valid (stored as NULL) and ttfb_ms is unchanged.
func TestPageLoadBeacon(t *testing.T) {
	t.Parallel()
	h, _ := timedServer(t)
	body := `{"path":"/workflow-runs/abc123?x=secret","navigationType":"navigate","ttfbMs":12.5,"domContentLoadedMs":80,"loadMs":120,"durationMs":121.25}`
	if res := call(t, h, http.MethodPost, "/api/page-loads", body, sameOriginFetch); res.Code != http.StatusNoContent {
		t.Fatalf("beacon: %d %s", res.Code, res.Body)
	}
	// new payload with diagnostic breakdown fields, including values past the bound clamped
	detailed := `{"path":"/","navigationType":"reload","ttfbMs":45.5,"domContentLoadedMs":80,"loadMs":120,"durationMs":99999999,"workerStartMs":10.25,"connectMs":5.5,"serverWaitMs":99999999}`
	if res := call(t, h, http.MethodPost, "/api/page-loads", detailed, sameOriginFetch); res.Code != http.StatusNoContent {
		t.Fatalf("detailed beacon: %d %s", res.Code, res.Body)
	}
	// explicit JSON nulls (sent when requestStart is 0) store SQL NULL without changing ttfb_ms
	noReqStart := `{"path":"/hosts","navigationType":"navigate","ttfbMs":42.5,"domContentLoadedMs":90,"loadMs":130,"durationMs":131,"workerStartMs":0,"connectMs":null,"serverWaitMs":null}`
	if res := call(t, h, http.MethodPost, "/api/page-loads", noReqStart, sameOriginFetch); res.Code != http.StatusNoContent {
		t.Fatalf("null breakdown beacon: %d %s", res.Code, res.Body)
	}
	res := call(t, h, http.MethodPost, "/api/sql", `{"query":"SELECT route, navigation_type, ttfb_ms, dom_content_loaded_ms, load_ms, duration_ms, worker_start_ms, connect_ms, server_wait_ms FROM page_loads ORDER BY id"}`, sameOriginFetch)
	if res.Code != http.StatusOK {
		t.Fatalf("SQL: %d %s", res.Code, res.Body)
	}
	for _, want := range []string{
		`["/workflow-runs/{id}","navigate",12.5,80,120,121.25,null,null,null]`,
		`["/{$}","reload",45.5,80,120,600000,10.25,5.5,600000]`,
		`["/hosts","navigate",42.5,90,130,131,0,null,null]`,
	} {
		if !strings.Contains(res.Body.String(), want) {
			t.Errorf("SQL result lacks %s: %s", want, res.Body)
		}
	}
	if strings.Contains(res.Body.String(), "secret") || strings.Contains(res.Body.String(), "abc123") {
		t.Errorf("stored the raw path: %s", res.Body)
	}
	// another account reads none of them
	other := extraAccountFor(t, h, "other")
	res = call(t, h, http.MethodPost, "/api/sql", `{"query":"SELECT count(*) FROM page_loads"}`, sameOriginFetch, sessionFor(t, h.store, other))
	if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), `[[0]]`) {
		t.Errorf("another account read the first's page loads: %d %s", res.Code, res.Body)
	}
}

// The beacon is a write like any other: signed in, same origin, JSON, small and well formed.
func TestPageLoadBeaconRefuses(t *testing.T) {
	t.Parallel()
	h, _ := timedServer(t)
	good := `{"path":"/","navigationType":"navigate","ttfbMs":1,"domContentLoadedMs":2,"loadMs":3,"durationMs":3}`
	for _, tc := range []struct {
		name   string
		h      http.Handler
		body   string
		header map[string]string
		want   int
	}{
		{"signed out", anon(h), good, sameOriginFetch, http.StatusUnauthorized},
		{"cross-site", h, good, map[string]string{"Sec-Fetch-Site": "cross-site"}, http.StatusForbidden},
		{"negative", h, strings.Replace(good, `"ttfbMs":1`, `"ttfbMs":-1`, 1), sameOriginFetch, http.StatusBadRequest},
		{"negative workerStartMs", h, strings.Replace(good, `}`, `,"workerStartMs":-0.1}`, 1), sameOriginFetch, http.StatusBadRequest},
		{"negative connectMs", h, strings.Replace(good, `}`, `,"connectMs":-1}`, 1), sameOriginFetch, http.StatusBadRequest},
		{"negative serverWaitMs", h, strings.Replace(good, `}`, `,"serverWaitMs":-2}`, 1), sameOriginFetch, http.StatusBadRequest},
		{"no path", h, strings.Replace(good, `"path":"/"`, `"path":"https://elsewhere/"`, 1), sameOriginFetch, http.StatusBadRequest},
		{"bad navigation type", h, strings.Replace(good, `"navigate"`, `"teleport"`, 1), sameOriginFetch, http.StatusBadRequest},
		{"unknown field", h, strings.Replace(good, `{`, `{"userAgent":"x",`, 1), sameOriginFetch, http.StatusBadRequest},
		{"too big", h, strings.Replace(good, `"path":"/"`, `"path":"/`+strings.Repeat("a", 9000)+`"`, 1), sameOriginFetch, http.StatusBadRequest},
	} {
		if res := call(t, tc.h, http.MethodPost, "/api/page-loads", tc.body, tc.header); res.Code != tc.want {
			t.Errorf("%s: %d %s, want %d", tc.name, res.Code, res.Body, tc.want)
		}
	}
	var n int
	if err := h.d.Owner.QueryRow(t.Context(), `SELECT count(*) FROM page_loads`).Scan(&n); err != nil || n != 0 {
		t.Errorf("%d page loads stored, %v", n, err)
	}
}

// Every page loads pageload.js.
func TestLayoutLoadsPageLoadScript(t *testing.T) {
	t.Parallel()
	if !strings.Contains(layoutHTML, `<script src="/pageload.js" defer></script>`) {
		t.Error("layout.html does not load /pageload.js")
	}
	h, _ := timedServer(t)
	res := get(t, anon(h), "/pageload.js", nil)
	if res.Code != http.StatusOK || !strings.HasPrefix(res.Header().Get("Content-Type"), "text/javascript") {
		t.Errorf("GET /pageload.js: %d %s", res.Code, res.Header().Get("Content-Type"))
	}
	page := get(t, h, "/workflows", nil)
	if !strings.Contains(page.Body.String(), `/pageload.js`) {
		t.Error("the workflows page does not load /pageload.js")
	}
}

// After the page loads, pageload.js posts its navigation timing once, with its path but not its
// query; a page still loading posts nothing until its load event, and a signed-out page nothing.
func TestPageLoadScript(t *testing.T) {
	t.Parallel()
	runBunTest(t, "ts/pageload.test.ts", "")
}

// An MCP request (PDW's SQL queries among them) is timed as its token's account, so another
// account cannot read it.
func TestMCPRequestsAreTimedAsTheirAccount(t *testing.T) {
	t.Parallel()
	h, rec := timedServer(t)
	_, token := mintMCP(t, h)
	call(t, anon(h), http.MethodPost, "/mcp", `{"jsonrpc":"2.0","id":1,"method":"ping"}`, map[string]string{"Authorization": "Bearer " + token})
	var mcp *requestRow
	rows := requestRows(t, h, rec)
	for i := range rows {
		if rows[i].route == "/mcp" {
			mcp = &rows[i]
		}
	}
	if mcp == nil || mcp.account == nil || *mcp.account != h.acct.ID {
		t.Fatalf("MCP request row = %+v, want account %d (all rows %+v)", mcp, h.acct.ID, rows)
	}
}

// A page that failed to draw is one line of the server's log, whatever it sends.
func TestPageErrorReport(t *testing.T) {
	t.Parallel()
	h, _ := timedServer(t)
	good := `{"message":"TypeError: x is undefined","component":"NeedsYou < Roster","version":"v1"}`
	for _, tc := range []struct {
		name string
		h    http.Handler
		body string
		want int
	}{
		{"good", h, good, http.StatusNoContent},
		{"signed out", anon(h), good, http.StatusUnauthorized},
		{"no message", h, `{"component":"NeedsYou"}`, http.StatusBadRequest},
		{"long", h, `{"message":"` + strings.Repeat("a", 1001) + `"}`, http.StatusBadRequest},
	} {
		if res := call(t, tc.h, http.MethodPost, "/api/page-errors", tc.body, sameOriginFetch); res.Code != tc.want {
			t.Errorf("%s: %d %s, want %d", tc.name, res.Code, res.Body, tc.want)
		}
	}
	got := pageErrorLine(pageErrorReport{Message: "a\nb", Component: "NeedsYou", Version: "v1"}, 7, "v2")
	if want := `page error: account=7 message="a\nb" component="NeedsYou" page_version="v1" server_version="v2"`; got != want {
		t.Errorf("logged %s, want %s", got, want)
	}
}

// No signed-in page is kept by the browser, and the first one drops those kept before, alone.
func TestPagesAreNotKept(t *testing.T) {
	t.Parallel()
	h, _ := timedServer(t)
	for _, path := range []string{"/bots", "/workflows", "/hosts"} {
		first := get(t, h, path, nil)
		if first.Code != http.StatusOK || first.Header().Get("Cache-Control") != "no-store" || first.Header().Get("Clear-Site-Data") != `"cache"` {
			t.Errorf("%s: %d %v", path, first.Code, first.Header())
		}
		again := get(t, h, path, map[string]string{"Cookie": h.cookie.Name + "=" + h.cookie.Value + "; " + pagesDroppedCookie + "=1"})
		if again.Code != http.StatusOK || again.Header().Get("Cache-Control") != "no-store" || again.Header().Get("Clear-Site-Data") != "" {
			t.Errorf("%s again: %d %v", path, again.Code, again.Header())
		}
	}
}
