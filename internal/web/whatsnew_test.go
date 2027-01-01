package web

import (
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/whatsnew"
)

var unseenQuery = regexp.MustCompile(`"(SELECT data->>'note', title FROM notices [^"]*)"`)

// unseenIDs is what the account behind cookie has not seen, read as the browser does: with
// whatsnew.js's own query, through /api/sql.
func unseenIDs(t *testing.T, h http.Handler, cookies ...*http.Cookie) []string {
	t.Helper()
	query := unseenQuery.FindSubmatch(whatsNewJS)
	if query == nil {
		t.Fatal("whatsnew.js has no query of the unseen notes")
	}
	r := call(t, h, "POST", "/api/sql", `{"query":"`+string(query[1])+`"}`, nil, cookies...)
	if r.Code != 200 {
		t.Fatalf("sql: %d %s", r.Code, r.Body)
	}
	var body struct{ Rows [][]string }
	if err := json.Unmarshal(r.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, row := range body.Rows {
		ids = append(ids, row[0])
	}
	return ids
}

func TestWhatsNew(t *testing.T) {
	t.Parallel()
	notes := []whatsnew.Entry{
		{ID: "newer", Released: "2026-11-02", Title: "A newer thing", Summary: "It does <b>more</b>.", Media: "whats-new.gif", MediaAlt: "the newer thing"},
		{ID: "older", Released: "2026-11-01", Title: "An older thing", Summary: "It did less."},
	}
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.ReleaseNotes = notes })
	if err := whatsnew.Sync(context.Background(), d.Owner, notes); err != nil {
		t.Fatal(err)
	}

	// every page's top bar links to it, and loads the script that marks it when something is unseen
	home := call(t, h, "GET", "/workflows", "", nil)
	if !strings.Contains(home.Body.String(), `href="/whats-new"`) || !strings.Contains(home.Body.String(), `/whatsnew.js`) ||
		!strings.Contains(home.Body.String(), `<span class="unseen-count" aria-hidden="true" hidden></span>`) {
		t.Fatalf("home page has no What's New link or script:\n%s", home.Body)
	}
	if r := call(t, h, "GET", "/whatsnew.js", "", nil); r.Code != 200 || !strings.Contains(r.Header().Get("Content-Type"), "javascript") ||
		!strings.Contains(r.Body.String(), "kind = 'release_note'") || !strings.Contains(r.Body.String(), "/api/whats-new/seen") {
		t.Fatalf("whatsnew.js: %d %s", r.Code, r.Header())
	}

	if got := unseenIDs(t, h); strings.Join(got, ",") != "newer,older" {
		t.Fatalf("unseen before reading: %v", got)
	}

	// the page lists them newest first, marks the unseen, escapes what it shows and shows the demo
	page := call(t, h, "GET", "/whats-new", "", nil)
	body := page.Body.String()
	if page.Code != 200 {
		t.Fatalf("page: %d %s", page.Code, body)
	}
	newer, older := strings.Index(body, "A newer thing"), strings.Index(body, "An older thing")
	if newer < 0 || older < 0 || newer > older {
		t.Fatalf("entries missing or out of order:\n%s", body)
	}
	for _, want := range []string{`It does &lt;b&gt;more&lt;/b&gt;.`, `src="/whats-new/media/whats-new.gif"`, `alt="the newer thing"`,
		`data-unseen="newer"`, `data-unseen="older"`, `aria-current="page"`} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %s", want)
		}
	}
	// reading the page writes nothing: the browser marks what it showed through the API
	if got := unseenIDs(t, h); len(got) != 2 {
		t.Fatalf("a page read marked entries seen: %v", got)
	}
	if r := call(t, anon(h), "GET", "/whats-new", "", nil); r.Code != http.StatusSeeOther {
		t.Fatalf("anonymous page: %d", r.Code)
	}

	// the demo is served as itself
	if r := call(t, anon(h), "GET", "/whats-new/media/whats-new.gif", "", nil); r.Code != 200 || r.Header().Get("Content-Type") != "image/gif" {
		t.Fatalf("media: %d %s", r.Code, r.Header().Get("Content-Type"))
	}
	for _, p := range []string{"/whats-new/media/nope.gif", "/whats-new/media/..%2fwhatsnew.go"} {
		if r := call(t, anon(h), "GET", p, "", nil); r.Code != 404 {
			t.Errorf("%s: %d", p, r.Code)
		}
	}

	// marking seen is an API write: same-origin JSON from a signed-in account, of entries that exist
	for _, tc := range []struct {
		h      http.Handler
		body   string
		header map[string]string
		code   int
	}{
		{anon(h), `{"ids":["newer"]}`, sameOriginFetch, 401},
		{h, `{"ids":["newer"]}`, map[string]string{"Origin": "https://evil.example"}, 403},
		{h, `{"ids":["nope"]}`, sameOriginFetch, 400},
		{h, `{"ids":["newer","nope"]}`, sameOriginFetch, 400},
		{h, `{"ids":[]}`, sameOriginFetch, 400},
		{h, `{`, sameOriginFetch, 400},
	} {
		if r := call(t, tc.h, "POST", "/api/whats-new/seen", tc.body, tc.header); r.Code != tc.code {
			t.Errorf("%s: %d, want %d (%s)", tc.body, r.Code, tc.code, r.Body)
		}
	}
	if got := unseenIDs(t, h); strings.Join(got, ",") != "newer,older" {
		t.Fatalf("a rejected request marked entries seen: %v", got)
	}
	for range 2 { // marking twice is fine
		if r := call(t, h, "POST", "/api/whats-new/seen", `{"ids":["newer"]}`, sameOriginFetch); r.Code != http.StatusNoContent {
			t.Fatalf("mark seen: %d %s", r.Code, r.Body)
		}
	}
	if got := unseenIDs(t, h); strings.Join(got, ",") != "older" {
		t.Fatalf("unseen after marking newer: %v", got)
	}
	if body := call(t, h, "GET", "/whats-new", "", nil).Body.String(); strings.Contains(body, `data-unseen="newer"`) || !strings.Contains(body, `data-unseen="older"`) {
		t.Fatalf("page still marks newer unseen:\n%s", body)
	}

	// what one account has seen is its own, and one made since the last deploy has every note, unseen
	signUp := call(t, anon(h), "POST", "/api/accounts", `{"username":"someone-else","password":"correct-horse-battery-staple"}`, sameOriginFetch)
	if len(signUp.Result().Cookies()) != 1 {
		t.Fatalf("sign up: %d %s", signUp.Code, signUp.Body)
	}
	otherCookie := signUp.Result().Cookies()[0]
	if got := unseenIDs(t, anon(h), otherCookie); strings.Join(got, ",") != "newer,older" {
		t.Fatalf("another account's unseen: %v", got)
	}
	r := call(t, h, "POST", "/api/sql", `{"query":"SELECT count(*) FROM notices WHERE kind = 'release_note' AND read_at IS NOT NULL"}`, nil)
	if !strings.Contains(r.Body.String(), `[["1"]]`) && !strings.Contains(r.Body.String(), `[[1]]`) {
		t.Fatalf("own seen rows: %s", r.Body)
	}
	r = call(t, anon(h), "POST", "/api/sql", `{"query":"SELECT count(*) FROM notices WHERE kind = 'release_note' AND read_at IS NOT NULL"}`, nil, otherCookie)
	if !strings.Contains(r.Body.String(), `[["0"]]`) && !strings.Contains(r.Body.String(), `[[0]]`) {
		t.Fatalf("another account reads seen rows not its own: %s", r.Body)
	}
}

// The page and the unseen list go by when each note was published here, also within a day, and the
// page shows that time's day, in the reader's zone, not the day an author typed.
func TestWhatsNewGoesByWhenPublished(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	ctx := context.Background()
	day := func(offset string) (s string) {
		t.Helper()
		if err := d.Owner.QueryRow(ctx, "SELECT ((now() AT TIME ZONE 'utc')::date + $1::int)::text", offset).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	apple := whatsnew.Entry{ID: "apple", Released: day("0"), Title: "Apple", Summary: "It is first."}
	pear := whatsnew.Entry{ID: "pear", Released: day("0"), Title: "Pear", Summary: "It is later the same day."}
	quince := whatsnew.Entry{ID: "quince", Released: day("-40"), Title: "Quince", Summary: "Its author typed an old day."}
	// each deploy carries every note so far; the ones before it have been out for a second more
	for _, deploy := range [][]whatsnew.Entry{{apple}, {apple, pear}, {apple, pear, quince}} {
		if _, err := d.Owner.Exec(ctx, "UPDATE notices SET created_at = created_at - interval '1 second'"); err != nil {
			t.Fatal(err)
		}
		if err := whatsnew.Sync(ctx, d.Owner, deploy); err != nil {
			t.Fatal(err)
		}
	}
	if got := strings.Join(unseenIDs(t, h), " "); got != "quince pear apple" {
		t.Errorf("unseen: %s", got)
	}
	body := call(t, h, "GET", "/whats-new", "", nil).Body.String()
	var shown []string
	for _, m := range regexp.MustCompile(`<article [^>]*id="([^"]*)"`).FindAllStringSubmatch(body, -1) {
		shown = append(shown, m[1])
	}
	if got := strings.Join(shown, " "); got != "quince pear apple" {
		t.Errorf("page: %s", got)
	}
	var at time.Time
	if err := d.Owner.QueryRow(ctx, "SELECT created_at FROM notices WHERE dedupe_key = 'release_note:quince'").Scan(&at); err != nil {
		t.Fatal(err)
	}
	if want := string(localTime(at, "date")); !strings.Contains(body, want) || !strings.Contains(want, `data-format="date"`) {
		t.Errorf("the page lacks %s:\n%s", want, body)
	}
}

// Not parallel: testing.AllocsPerRun requires no concurrent tests.
func TestWhatsNewMediaHandlerDoesNotReloadEmbeddedFilesPerServer(t *testing.T) {
	// Constructing a server handler must not re-read embedded What's New media on every call.
	allocs := testing.AllocsPerRun(5, func() {
		_ = whatsNewMedia()
	})
	if allocs > 2 {
		t.Fatalf("whatsNewMedia() allocated %.0f objects per call, want <= 2 (cached once)", allocs)
	}
}
