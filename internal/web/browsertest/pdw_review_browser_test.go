package browsertest

import (
	"encoding/json"
	"fmt"
	"html"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/zachlatta/intelligence/internal/web"
	"github.com/zachlatta/intelligence/internal/web/webtest"
)

// fakePDW stands in for PDW: its sign-in page, its token and MCP addresses, its review app and the page that
// frames (docs/bots.md, PDW's review app). wrong is what goes wrong next: "lose" (the next renewal gets no
// answer), "busy" (503), "expire" (a renewal is needed) and "down" (no connection).
type fakePDW struct {
	*httptest.Server
	chat string // the origin of the one page that may ask

	mu                    sync.Mutex
	access, refresh, code string
	n                     int
	ended                 bool
	wrong                 map[string]bool
	status                map[string]string // of each request
	renewals, statuses    int
}

func newFakePDW(t *testing.T, chat string) *fakePDW {
	t.Helper()
	f := &fakePDW{chat: chat, wrong: map[string]bool{}, status: map[string]string{}}
	f.Server = httptest.NewUnstartedServer(f)
	f.Config.ErrorLog = log.New(io.Discard, "", 0) // each browser refuses its certificate once
	f.StartTLS()
	t.Cleanup(f.Close)
	return f
}

const fakeReviewApp = `<!doctype html><p id="says">Loading</p><div id="frame"></div><script>
let id = 0, request = "";
const send = (m) => parent.postMessage({ jsonrpc: "2.0", ...m }, "*");
const poll = () => send({ id: ++id, method: "tools/call", params: { name: "mutation_review_status", arguments: { request_id: request } } });
addEventListener("message", (e) => {
  const m = e.data;
  if (m === "changed") return poll();
  if (e.source !== parent) return;
  if (m.method === "ui/notifications/tool-result") { request = m.params.structuredContent.request_id; poll(); setInterval(poll, 500); }
  else if (m.result?.structuredContent) {
    const s = m.result.structuredContent;
    document.getElementById("says").textContent = s.status;
    if (s.frame_url && !document.querySelector("iframe")) {
      const f = document.createElement("iframe");
      f.src = s.frame_url;
      document.getElementById("frame").append(f);
    }
  } else if (m.error) document.getElementById("says").textContent = "failed: " + m.error.message;
  else if (m.id === "init") send({ method: "ui/notifications/initialized" });
});
send({ id: "init", method: "ui/initialize", params: {} });
new ResizeObserver(() => send({ method: "ui/notifications/size-changed", params: { height: 260 } })).observe(document.documentElement);
</script>`

func (f *fakePDW) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.URL.Path == "/__test" {
		if set := r.FormValue("set"); set != "" {
			f.wrong[set] = r.FormValue("off") == ""
			if set == "expire" {
				f.access = "gone"
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"renewals": f.renewals, "statuses": f.statuses, "status": f.status, "ended": f.ended})
		return
	}
	if f.wrong["down"] {
		panic(http.ErrAbortHandler)
	}
	answer := func(status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
	if r.URL.Path == "/mcp" || r.URL.Path == "/oauth/token" {
		if r.Header.Get("Origin") != f.chat {
			answer(http.StatusForbidden, map[string]string{"error": "invalid_request"})
			return
		}
		w.Header().Set("Access-Control-Allow-Origin", f.chat)
		if r.Method == http.MethodOptions {
			w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Accept, MCP-Protocol-Version")
			w.WriteHeader(http.StatusNoContent)
			return
		}
	}
	switch {
	case r.URL.Path == "/oauth/authorize":
		_ = r.ParseForm()
		if r.Method == http.MethodPost && r.PostForm.Get("secret_token") == "example" {
			f.code = "example-code"
			http.Redirect(w, r, r.PostForm.Get("redirect_uri")+"?"+url.Values{"code": {f.code}, "state": {r.PostForm.Get("state")}}.Encode(), http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprint(w, `<!doctype html><h1>Sign in to review requests</h1><form method="post" action="/oauth/authorize">`)
		for _, name := range []string{"redirect_uri", "state"} {
			_, _ = fmt.Fprintf(w, `<input type="hidden" name="%s" value="%s">`, name, html.EscapeString(r.Form.Get(name)))
		}
		_, _ = fmt.Fprint(w, `<input name="secret_token" type="password"><button>Sign in</button></form>`)
	case r.URL.Path == "/oauth/token":
		_ = r.ParseForm()
		given, live := r.PostForm.Get("code"), f.code
		if r.PostForm.Get("grant_type") == "refresh_token" {
			given, live = r.PostForm.Get("refresh_token"), f.refresh
			f.renewals++
			if f.wrong["busy"] {
				answer(http.StatusServiceUnavailable, map[string]string{"error": "temporarily_unavailable"})
				return
			}
		} else {
			f.ended = false
		}
		if f.ended || given == "" || given != live {
			f.ended = true
			answer(http.StatusBadRequest, map[string]string{"error": "invalid_grant"})
			return
		}
		f.n++
		f.code, f.access, f.refresh = "", fmt.Sprintf("example-access-%d", f.n), fmt.Sprintf("example-refresh-%d", f.n)
		if f.wrong["lose"] && r.PostForm.Get("grant_type") == "refresh_token" {
			f.wrong["lose"] = false
			panic(http.ErrAbortHandler)
		}
		answer(http.StatusOK, map[string]any{"access_token": f.access, "refresh_token": f.refresh, "token_type": "Bearer", "scope": "review"})
	case r.URL.Path == "/mcp":
		if f.ended || r.Header.Get("Authorization") != "Bearer "+f.access {
			answer(http.StatusUnauthorized, map[string]string{"error": "invalid_token"})
			return
		}
		var m struct {
			Method string
			Params struct {
				Arguments struct {
					RequestID string `json:"request_id"`
				}
			}
		}
		_ = json.NewDecoder(r.Body).Decode(&m)
		if m.Method == "resources/read" {
			answer(http.StatusOK, map[string]any{"jsonrpc": "2.0", "id": 1, "result": map[string]any{"contents": []any{map[string]string{"text": fakeReviewApp}}}})
			return
		}
		f.statuses++
		id := m.Params.Arguments.RequestID
		s := map[string]string{"request_id": id, "status": f.status[id]}
		if s["status"] == "" {
			s["status"], s["frame_url"] = "pending_review", f.URL+"/mutation-review/frame/"+id+"?for=example-frame"
		}
		answer(http.StatusOK, map[string]any{"jsonrpc": "2.0", "id": 1, "result": map[string]any{"structuredContent": s}})
	case strings.HasPrefix(r.URL.Path, "/mutation-review/frame/") && r.URL.Query().Get("for") == "example-frame":
		id, action, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/mutation-review/frame/"), "/")
		if r.Method == http.MethodPost {
			w.Header().Set("Access-Control-Allow-Origin", "null")
			f.status[id] = action
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprintf(w, `<!doctype html><button>Approve</button> <button>Reject</button><script>
for (const b of document.querySelectorAll("button")) b.onclick = async () => {
  await fetch(location.pathname + "/" + (b.textContent === "Approve" ? "approved" : "rejected") + location.search, { method: "POST" });
  parent.postMessage("changed", "*");
};</script>`)
	default:
		http.NotFound(w, r)
	}
}

// TestPDWReviewBrowser reviews PDW's requests in a chat, in Chromium, against fakePDW: the sign-in and the way
// back, the framed app, both decisions, two windows, what goes wrong, and another account
// (testdata/pdw_review_browser.py). Nothing of PDW's answers reaches this server. Skipped without uv or Chromium.
func TestPDWReviewBrowser(t *testing.T) {
	t.Parallel()
	runner := webtest.PlaywrightRunner{Require: webtest.BrowserRequired(os.Getenv(webtest.BrowserEnv))}
	if skipped, reason, err := runner.Check(t.Context()); err != nil {
		t.Fatal(err)
	} else if skipped {
		t.Skip(reason)
	}
	said := webtest.CaptureServerLog(t)
	srv := httptest.NewUnstartedServer(nil)
	t.Cleanup(srv.Close)
	base := "http://" + srv.Listener.Addr().String()
	pdw := newFakePDW(t, base)
	aai := webtest.FakeAssemblyAI(t, "throwaway", "temp-token")
	h, d := dbServerWithPublicURL(t, base, func(c *web.Config) {
		c.PDWReviewOrigin, c.PDWAccount = pdw.URL, "someone"
		c.AssemblyAIKey, c.AssemblyAITokenURL = "throwaway", aai.URL
	})
	link := pdw.URL + "/mutation-review/requests/"
	for slug, body := range map[string]string{
		"chief":  "Please review [one](" + link + "req_one) and [two](" + link + "req_two).",
		"second": "Someone filed <" + link + "req_three>",
	} {
		if rec := webtest.Call(t, h, http.MethodPost, "/api/bots", `{"slug":"`+slug+`","name":"`+slug+`","provider":"claude","model":"claude-opus-5-5","bgProvider":"claude","bgModel":"claude-haiku-5-5"}`, webtest.SameOriginFetch); rec.Code != http.StatusCreated {
			t.Fatalf("create bot = %d %s", rec.Code, rec.Body)
		}
		webtest.Exec(t, d, `INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, body)
			SELECT t.account_id, t.bot_id, t.id, 'bot', 'bot', $2 FROM bot_threads t JOIN bots b ON b.id = t.bot_id WHERE b.slug = $1 AND t.is_default`, slug, body)
	}
	var mu sync.Mutex
	var asked []string // what this server was sent, by the browser
	app := webtest.Anon(h)
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		asked = append(asked, r.Method+" "+r.URL.RequestURI()+" from "+r.Referer())
		mu.Unlock()
		app.ServeHTTP(w, r)
	})
	srv.Start()
	skipped, out, err := runner.RunDriver(t.Context(), filepath.Join("testdata", "pdw_review_browser.py"), base, pdw.URL, h.Cookie.Name, h.Cookie.Value)
	if skipped {
		t.Skip(out)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Log(out)
	mu.Lock()
	defer mu.Unlock()
	returned := 0
	for _, a := range asked {
		if strings.HasPrefix(a, "GET /app-signin/pdw?code=") {
			returned++
			continue
		}
		for _, private := range []string{"example-code", "example-access", "example-refresh", "example-frame"} {
			if strings.Contains(a, private) {
				t.Errorf("this server was sent %s", a)
			}
		}
	}
	if returned == 0 || slices.ContainsFunc(asked, func(a string) bool { return strings.Contains(a, "mcp/tools/call") }) {
		t.Errorf("%d returns from the sign-in; asked %q", returned, asked)
	}
	for _, private := range []string{"example-code", "example-access", "example-refresh", "example-frame"} {
		if strings.Contains(said(), private) {
			t.Errorf("the log has %s", private)
		}
		for _, table := range webtest.Value[[]string](t, d, `SELECT array_agg(table_name::text) FROM information_schema.tables WHERE table_schema = 'public' AND table_type = 'BASE TABLE'`) {
			if n := webtest.Value[int](t, d, `SELECT count(*)::int FROM "`+table+`" x WHERE x::text LIKE '%' || $1 || '%'`, private); n != 0 {
				t.Errorf("%s has %s", table, private)
			}
		}
	}
}
