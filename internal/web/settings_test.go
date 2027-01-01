package web

import (
	"encoding/json"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/devbox"
)

const (
	monthlyLimitPath = "/api/devbox/spend-limits/monthly"
	boxLimitPath     = "/api/devbox/spend-limits/box"
	maxActivePath    = "/api/devbox/max-active"
)

// settingsServer is a server with devboxes on, whose own limits are $75 a month and $5 a box.
func settingsServer(t *testing.T) (*testServer, dbtest.DB, *devbox.Reconciler) {
	t.Helper()
	d := dbtest.New(t)
	fake := devbox.NewFakeProvider(devbox.ProviderHetznerAuction)
	rec := &devbox.Reconciler{DB: d.Owner, Providers: map[string]devbox.Provider{fake.Name(): fake}, MonthlyBudgetUSD: 75, BoxSpendCapUSD: 5}
	h := newServer(t, d, d.Owner, "v", func(c *Config) {
		c.DevboxReconciler = rec
		c.DevboxDetector = &devbox.Detector{DB: d.Owner, Reconciler: rec}
	})
	return h, d, rec
}

// spendThisMonth records a finished box of the fixture's account that cost usd.
func spendThisMonth(t *testing.T, h *testServer, d dbtest.DB, host string, usd float64) {
	t.Helper()
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO devbox_instances (account_id, host_name, provider, hourly_usd, state, created_at, deleted_at, hard_expires_at, accrued_usd)
		VALUES ($1, $2, 'hetzner_auction', 0.25, 'deleted', now(), now(), now(), $3)`, h.acct.ID, host, usd); err != nil {
		t.Fatal(err)
	}
}

func limitsNow(t *testing.T, h *testServer, rec *devbox.Reconciler) devbox.SpendLimits {
	t.Helper()
	l, err := rec.SpendLimits(t.Context(), h.acct.ID)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// Settings shows each devbox limit in force, whose it is and this month's spend beside it, says
// what lowering one does, and links PDW settings. A saved limit shows on the next load.
func TestSettingsPage(t *testing.T) {
	t.Parallel()
	h, d, _ := settingsServer(t)
	spendThisMonth(t, h, d, "devbox-one", 4.5)
	page := func() string {
		t.Helper()
		rec := get(t, h, "/settings", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /settings = %d %s", rec.Code, rec.Body)
		}
		if rec.Header().Get("X-Frame-Options") != "DENY" || rec.Header().Get("Content-Security-Policy") != "frame-ancestors 'none'" {
			t.Errorf("Settings may be framed: %v", rec.Header())
		}
		return strings.Join(strings.Fields(rec.Body.String()), " ")
	}
	wants := func(body string, wants ...string) {
		t.Helper()
		for _, want := range wants {
			if !strings.Contains(body, want) {
				t.Errorf("Settings misses %q", want)
			}
		}
	}
	first := page()
	wants(first, `id="devboxes"`, `href="/settings/pdw"`, `src="/settings.js"`,
		"$4.50 spent of $75.00", "<b>$75.00</b> the server's value", "<b>$5.00</b> the server's value",
		`data-limit="monthly"`, `data-limit="box"`, "never stops a devbox that is already running", "No changes yet",
		`data-limit="active"`, "Max devboxes at once", "<b>1</b> the server's value", "Now: 0 of 1", "empty for the server's 1)")
	if strings.Contains(first, "has reached the monthly limit") {
		t.Error("Settings says the limit is reached at $4.50 of $75")
	}

	if rec := call(t, h, http.MethodPut, monthlyLimitPath, `{"usd":4}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("save $4: %d %s", rec.Code, rec.Body)
	}
	wants(page(), "$4.50 spent of $4.00", "<b>$4.00</b> your limit", `value="4.00"`, "Use the server's value ($75.00)",
		"has reached the monthly limit", "$75.00 (the server&#39;s)", "by someone")

	if rec := call(t, h, http.MethodPut, maxActivePath, `{"count":3}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("save 3 at once: %d %s", rec.Code, rec.Body)
	}
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO devbox_instances (account_id, host_name, provider, hourly_usd, state, created_at, hard_expires_at)
		VALUES ($1, 'devbox-two', 'hetzner_auction', 0.25, 'ready', now(), now() + interval '1 hour')`, h.acct.ID); err != nil {
		t.Fatal(err)
	}
	third := page()
	wants(third, "<b>3</b> your limit", `value="3"`, "Use the server's value (1)", "Now: 1 of 3",
		"<b>Max devboxes at once</b>: 1 (the server&#39;s) → 3 <span class=\"meta\">by someone", "<b>Monthly limit</b>: $75.00 (the server&#39;s) → $4.00")
	if strings.Index(third, "<b>Max devboxes at once</b>:") > strings.Index(third, "<b>Monthly limit</b>:") {
		t.Error("Changes does not list the newest first across the limits")
	}

	if rec := get(t, h, "/settings.js", nil); rec.Code != http.StatusOK || rec.Body.Len() == 0 {
		t.Errorf("GET /settings.js = %d", rec.Code)
	}
	if rec := call(t, anon(h), http.MethodGet, "/settings", "", nil); rec.Code != http.StatusSeeOther {
		t.Errorf("signed out: %d, want a redirect to sign in", rec.Code)
	}
}

// A server without devboxes still has the page (it links PDW settings) but no limit to set.
func TestSettingsWithoutDevboxes(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	body := get(t, h, "/settings", nil).Body.String()
	if !strings.Contains(body, "This server has no devboxes") || strings.Contains(body, "data-limit=") || !strings.Contains(body, `href="/settings/pdw"`) {
		t.Errorf("Settings without devboxes: %s", body)
	}
	if rec := call(t, h, http.MethodPut, monthlyLimitPath, `{"usd":4}`, sameOriginFetch); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("saving a limit without devboxes = %d, want 503", rec.Code)
	}
}

// Saving and clearing a limit applies on the running server at once, and all of it is in SQL.
func TestDevboxSpendLimitsAPI(t *testing.T) {
	t.Parallel()
	h, d, rec := settingsServer(t)
	spendThisMonth(t, h, d, "devbox-one", 4.5)
	put := func(path, body string, want int) map[string]any {
		t.Helper()
		r := call(t, h, http.MethodPut, path, body, sameOriginFetch)
		if r.Code != want {
			t.Fatalf("PUT %s %s = %d %s, want %d", path, body, r.Code, r.Body, want)
		}
		var out map[string]any
		_ = json.Unmarshal(r.Body.Bytes(), &out)
		return out
	}
	if out := put(monthlyLimitPath, `{"usd":4}`, http.StatusOK); out["monthlyUsd"] != 4.0 || out["savedMonthlyUsd"] != 4.0 || out["serverMonthlyUsd"] != 75.0 {
		t.Errorf("saved = %v", out)
	}
	var p devboxesPayload
	if err := json.Unmarshal(call(t, h, http.MethodGet, "/api/devboxes", "", nil).Body.Bytes(), &p); err != nil || p.MonthBudgetUSD != 4 {
		t.Errorf("/hosts shows a $%v budget (%v), want the saved $4", p.MonthBudgetUSD, err)
	}
	if r := call(t, h, http.MethodPost, "/api/devbox/proposals", `{"reason":"a test"}`, sameOriginFetch); r.Code != http.StatusConflict || !strings.Contains(r.Body.String(), "$4.00") {
		t.Errorf("proposing over the limit = %d %s, want 409 naming $4.00", r.Code, r.Body)
	}

	for _, body := range []string{`{}`, `{"usd":0}`, `{"usd":-5}`, `{"usd":"12"}`, `{"usd":"NaN"}`, `{"usd":NaN}`, `{"usd":Infinity}`,
		`{"usd":1e999}`, `{"usd":true}`, `{"usd":[5]}`, `{"usd":5.001}`, `{"usd":5,"account":2}`, `not json`} {
		put(monthlyLimitPath, body, http.StatusBadRequest)
	}
	put("/api/devbox/spend-limits/weekly", `{"usd":5}`, http.StatusBadRequest)
	if l := limitsNow(t, h, rec); l.MonthlyUSD != 4 {
		t.Errorf("a refused amount changed the limit to $%v", l.MonthlyUSD)
	}

	out := put(monthlyLimitPath, `{"usd":1000}`, http.StatusConflict)
	if out["confirmNeeded"] != true || out["fromUsd"] != 4.0 || out["toUsd"] != 1000.0 || out["error"] == "" {
		t.Errorf("large raise = %v", out)
	}
	if l := limitsNow(t, h, rec); l.MonthlyUSD != 4 {
		t.Errorf("a raise no one confirmed changed the limit to $%v", l.MonthlyUSD)
	}
	put(monthlyLimitPath, `{"usd":1000,"confirm":true}`, http.StatusOK)
	put(boxLimitPath, `{"usd":2.5}`, http.StatusOK)
	put(monthlyLimitPath, `{"usd":null}`, http.StatusOK)
	if l := limitsNow(t, h, rec); l.MonthlyUSD != 75 || l.SavedMonthlyUSD != nil || l.BoxUSD != 2.5 {
		t.Errorf("after clearing = %+v, want the server's $75 and $2.50 a box", l)
	}

	code, sr := sqlPost(t, h, q(`SELECT limit_name, old_value, new_value, changed_by, changed_at IS NOT NULL FROM devbox_spend_limit_history WHERE unit = 'usd' ORDER BY changed_at`))
	b, _ := json.Marshal(sr.Rows)
	if want := `[["monthly",null,4,"someone",true],["monthly",4,1000,"someone",true],["box",null,2.5,"someone",true],["monthly",1000,null,"someone",true]]`; code != http.StatusOK || string(b) != want {
		t.Errorf("history in SQL = %d %s, want %s", code, b, want)
	}
}

// Saving and clearing how many devboxes may be active at once applies on the running server at once.
func TestDevboxMaxActiveAPI(t *testing.T) {
	t.Parallel()
	h, d, rec := settingsServer(t)
	put := func(body string, want int) map[string]any {
		t.Helper()
		r := call(t, h, http.MethodPut, maxActivePath, body, sameOriginFetch)
		if r.Code != want {
			t.Fatalf("PUT %s %s = %d %s, want %d", maxActivePath, body, r.Code, r.Body, want)
		}
		var out map[string]any
		_ = json.Unmarshal(r.Body.Bytes(), &out)
		return out
	}
	propose := func(want int) {
		t.Helper()
		if r := call(t, h, http.MethodPost, "/api/devbox/proposals", `{"reason":"a test"}`, sameOriginFetch); r.Code != want {
			t.Fatalf("proposing = %d %s, want %d", r.Code, r.Body, want)
		}
	}
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO devbox_instances (account_id, host_name, provider, hourly_usd, state, created_at, hard_expires_at)
		VALUES ($1, 'devbox-one', 'hetzner_auction', 0.25, 'ready', now(), now() + interval '1 hour')`, h.acct.ID); err != nil {
		t.Fatal(err)
	}
	propose(http.StatusConflict)
	if out := put(`{"count":2}`, http.StatusOK); out["maxActive"] != 2.0 || out["savedMaxActive"] != 2.0 || out["serverMaxActive"] != 1.0 || out["monthlyUsd"] != 75.0 {
		t.Errorf("saved = %v", out)
	}

	for _, body := range []string{`{}`, `{"count":0}`, `{"count":-2}`, `{"count":1.5}`, `{"count":"3"}`, `{"count":51}`, `{"count":1000000}`, `{"count":1e999}`,
		`{"count":99999999999999999999}`, `{"count":true}`, `{"count":[3]}`, `{"count":NaN}`, `{"count":3,"account":2}`, `{"usd":3}`, `not json`} {
		put(body, http.StatusBadRequest)
	}
	out := put(`{"count":10}`, http.StatusConflict)
	if out["confirmNeeded"] != true || out["from"] != 2.0 || out["to"] != 10.0 || out["error"] == "" {
		t.Errorf("large raise = %v", out)
	}
	if l := limitsNow(t, h, rec); l.MaxActive != 2 {
		t.Errorf("a refused count changed it to %d", l.MaxActive)
	}
	propose(http.StatusOK)
	put(`{"count":10,"confirm":true}`, http.StatusOK)
	put(`{"count":null}`, http.StatusOK)
	if l := limitsNow(t, h, rec); l.MaxActive != 1 || l.SavedMaxActive != nil {
		t.Errorf("after clearing = %+v, want the server's 1", l)
	}
	code, sr := sqlPost(t, h, q(`SELECT limit_name, unit, old_value, new_value, server_value, changed_by FROM devbox_spend_limit_history ORDER BY changed_at`))
	b, _ := json.Marshal(sr.Rows)
	if want := `[["active","count",null,2,1,"someone"],["active","count",2,10,1,"someone"],["active","count",10,null,1,"someone"]]`; code != http.StatusOK || string(b) != want {
		t.Errorf("history in SQL = %d %s, want %s", code, b, want)
	}

	none, _ := dbServer(t)
	if r := call(t, none, http.MethodPut, maxActivePath, `{"count":2}`, sameOriginFetch); r.Code != http.StatusServiceUnavailable {
		t.Errorf("saving a count without devboxes = %d, want 503", r.Code)
	}
}

// Only a person at a browser signed in here can change a devbox limit. A bot, an agent token, a host
// key, an MCP client and a SQL token cannot, alone or beside a session cookie, and neither can
// another site through the signed-in browser. They can all read the limits their credential reads.
func TestOnlyTheOwnersBrowserChangesSpendLimits(t *testing.T) {
	t.Parallel()
	h, d, rec := settingsServer(t)
	if err := rec.Reconcile(t.Context()); err != nil { // publishes the server's limits to SQL
		t.Fatal(err)
	}
	key := keyOf(t, h, "host-1")
	_, mcp := mintMCP(t, h)
	sqlTok, err := h.store.CreateSQLReadToken(t.Context(), h.acct, "reader", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	_, agent := issueAgentToken(t, h, key, `{"scope":"all","actions":["approve","input"],"ttl":"1h"}`)
	unchanged := func(who string) {
		t.Helper()
		var n int
		if err := d.Owner.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM settings WHERE scope = 'devbox' AND key = 'limits') + (SELECT count(*) FROM devbox_spend_limit_history)`).Scan(&n); err != nil || n != 0 {
			t.Fatalf("%s changed a spend limit: %d rows, %v", who, n, err)
		}
	}
	const body, countBody = `{"usd":60,"confirm":true}`, `{"count":3,"confirm":true}`
	refused := func(who string, on http.Handler, header map[string]string) {
		t.Helper()
		for path, body := range map[string]string{monthlyLimitPath: body, boxLimitPath: body, maxActivePath: countBody} {
			for _, method := range []string{http.MethodPut, http.MethodPost, http.MethodPatch, http.MethodDelete} {
				r := call(t, on, method, path, body, header)
				if method == http.MethodPut && r.Code != http.StatusUnauthorized && r.Code != http.StatusForbidden && r.Code != http.StatusUnsupportedMediaType {
					t.Errorf("%s: %s %s = %d %s, want 401, 403 or 415", who, method, path, r.Code, r.Body)
				}
				if r.Code < 400 {
					t.Errorf("%s: %s %s = %d", who, method, path, r.Code)
				}
			}
		}
		unchanged(who)
	}

	bearers := map[string]string{
		"host key":          key,
		"agent token":       agent,
		"bot's agent token": botToken(t, h, h.acct.ID, "approve", "deny", "input", "launch", "create", "proposal-approve", "proposal-edit"),
		"MCP token":         mcp,
		"SQL token":         sqlTok.Token,
	}
	for who, tok := range bearers {
		header := maps.Clone(sameOriginFetch)
		header["Authorization"] = "Bearer " + tok
		refused(who, anon(h), header)
		refused(who+" beside a session cookie", h, header)
	}
	refused("no one signed in", anon(h), sameOriginFetch)

	for who, header := range map[string]map[string]string{
		"cross-site fetch":                 {"Sec-Fetch-Site": "cross-site", "Origin": "https://evil.example"},
		"cross-site naming this origin":    {"Sec-Fetch-Site": "cross-site", "Origin": "http://example.com"},
		"sibling site":                     {"Sec-Fetch-Site": "same-site"},
		"typed address or bookmark":        {"Sec-Fetch-Site": "none"},
		"another Origin in an old browser": {"Origin": "https://evil.example"},
		"sandboxed frame":                  {"Origin": "null"},
		"cookie with no browser headers":   {},
		"form post":                        {"Origin": "https://evil.example", "Content-Type": "application/x-www-form-urlencoded"},
		"text/plain from here":             {"Sec-Fetch-Site": "same-origin", "Content-Type": "text/plain"},
	} {
		refused(who, h, header)
	}

	// SQL, the way MCP, bots and hosts read everything, reads the limits and writes nothing.
	const read = `SELECT s.value->'monthly_usd', s.value->'box_usd', l.value->'monthly_usd', s.value->'max_active', l.value->'max_active'
		FROM settings s LEFT JOIN settings l ON l.scope = 'devbox' AND l.key = 'limits' WHERE s.scope = 'devbox' AND s.key = 'server_limits'`
	writes := []string{
		`UPDATE settings SET value = value || '{"monthly_usd": 500}' WHERE scope = 'devbox'`,
		`UPDATE settings SET value = value || '{"max_active": 9}' WHERE key = 'server_limits'`,
		`DELETE FROM settings`,
		`INSERT INTO settings (account_id, scope, key, value) SELECT id, 'devbox', 'limits', '{"monthly_usd": 500}' FROM accounts`,
		`WITH w AS (INSERT INTO settings (account_id, scope, key, value) SELECT id, 'devbox', 'limits', '{"monthly_usd": 500}' FROM accounts RETURNING 1) SELECT * FROM w`,
	}
	for _, who := range []string{"host key", "SQL token"} {
		header := map[string]string{"Authorization": "Bearer " + bearers[who]}
		if r := call(t, anon(h), http.MethodPost, "/api/sql", q(read), header); r.Code != http.StatusOK || !strings.Contains(r.Body.String(), "[75,5,null,1,null]") {
			t.Errorf("%s reads the limits: %d %s", who, r.Code, r.Body)
		}
		for _, w := range writes {
			if r := call(t, anon(h), http.MethodPost, "/api/sql", q(w), header); r.Code < 400 {
				t.Errorf("%s ran %q: %d %s", who, w, r.Code, r.Body)
			}
		}
		unchanged(who + " through SQL")
	}
	if got := mcpOK(t, h, mcp, "query", map[string]any{"query": read}); !strings.Contains(got, "75") {
		t.Errorf("MCP reads the limits: %s", got)
	}
	for _, w := range writes {
		if failed, text := mcpCall(t, h, mcp, "query", map[string]any{"query": w}); !failed {
			t.Errorf("MCP ran %q: %s", w, text)
		}
	}
	for _, tool := range mcpTools() {
		if s := strings.ToLower(tool.Name); strings.Contains(s, "spend") || strings.Contains(s, "limit") || strings.Contains(s, "setting") || strings.Contains(s, "active") {
			t.Errorf("MCP tool %s: no MCP tool may change a spend limit", tool.Name)
		}
	}
	unchanged("MCP")

	// Another account's browser changes only its own.
	bob := extraAccountFor(t, h, "bob")
	if r := call(t, anon(h), http.MethodPut, monthlyLimitPath, body, sameOriginFetch, sessionFor(t, h.store, bob)); r.Code != http.StatusOK {
		t.Fatalf("bob saves a limit: %d %s", r.Code, r.Body)
	}
	if r := call(t, anon(h), http.MethodPut, maxActivePath, countBody, sameOriginFetch, sessionFor(t, h.store, bob)); r.Code != http.StatusOK {
		t.Fatalf("bob saves a count: %d %s", r.Code, r.Body)
	}
	if l := limitsNow(t, h, rec); l.SavedMonthlyUSD != nil || l.SavedMaxActive != nil {
		t.Errorf("bob's limit reached this account: %+v", l)
	}
	if code, sr := sqlPost(t, h, q(`SELECT account_id FROM settings WHERE scope = 'devbox' AND key = 'limits' UNION ALL SELECT account_id FROM devbox_spend_limit_history`)); code != http.StatusOK || sr.RowCount != 0 {
		t.Errorf("this account reads bob's limits: %d %+v", code, sr.Rows)
	}

	// The owner's own browser can, also an old one that sends Origin alone.
	for _, header := range []map[string]string{sameOriginFetch, {"Origin": "http://example.com"}} {
		if r := call(t, h, http.MethodPut, monthlyLimitPath, body, header); r.Code != http.StatusOK {
			t.Errorf("the owner's browser with %v: %d %s", header, r.Code, r.Body)
		}
		if r := call(t, h, http.MethodPut, maxActivePath, countBody, header); r.Code != http.StatusOK {
			t.Errorf("the owner's browser saves a count with %v: %d %s", header, r.Code, r.Body)
		}
	}
	if l := limitsNow(t, h, rec); l.MonthlyUSD != 60 || l.MaxActive != 3 {
		t.Errorf("the owner's limits = %+v, want $60 and 3 at once", l)
	}
}

// settings.ts saves a limit, asks once more for a large raise and never takes a mistyped amount for
// an empty one.
func TestSettingsScript(t *testing.T) {
	t.Parallel()
	runBunTest(t, "ts/settings.test.ts", "")
}
