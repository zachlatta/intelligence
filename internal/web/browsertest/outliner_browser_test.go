package browsertest

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// fakeOutliner stands in for the Outliner in browser tests: its two card pages, which only the chat
// may frame, on an address of their own. A card keeps its own sign-in in a cookie, says its height
// as the Outliner's does, and has a box to type in; signed out it asks for a password a second after
// it has loaded, and takes the focus for it. down cuts every connection to it.
type fakeOutliner struct {
	*httptest.Server
	chat string
	down atomic.Bool
}

func newFakeOutliner(t *testing.T, chat string) *fakeOutliner {
	t.Helper()
	f := &fakeOutliner{chat: chat}
	f.Server = httptest.NewServer(f)
	t.Cleanup(f.Close)
	return f
}

func (f *fakeOutliner) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if f.down.Load() {
		panic(http.ErrAbortHandler)
	}
	if r.Method == http.MethodPost && r.URL.Path == "/sign-in" {
		http.SetCookie(w, &http.Cookie{Name: "example_outliner", Value: "in", Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode}) //nolint:gosec // a test's, over plain HTTP
		return
	}
	signed := "Signed out"
	if c, err := r.Cookie("example_outliner"); err == nil && c.Value == "in" {
		signed = "Signed in"
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "frame-ancestors "+f.chat)
	_, _ = fmt.Fprintf(w, `<!doctype html><meta name="viewport" content="width=device-width"><style>:root{color-scheme:light dark}body{margin:0;padding:12px;font:16px sans-serif}textarea{display:block;width:100%%;box-sizing:border-box;font-size:16px}button{min-height:44px}</style>
<h1 style="font-size:16px">Example proposal</h1><p id="signed">%s</p><label>New wording<textarea rows="4">The example gate closes at dusk</textarea></label>
<label id="ask" hidden>Password<input type="password"></label><button id="in">Sign in</button> <button id="open">Open review page</button> <button id="approve">Approve</button>
<script>
const tell = (method, params) => parent.postMessage({ jsonrpc: "2.0", method, params }, %q);
document.getElementById("in").onclick = async () => { await fetch("/sign-in", { method: "POST" }); location.reload(); };
document.getElementById("open").onclick = () => tell("ui/open-link", { url: location.href.replace(/\/card$/, "") });
document.getElementById("approve").onclick = () => tell("outliner/proposal-changed", { id: location.pathname.split("/")[2], status: "approved" });
if (document.getElementById("signed").textContent === "Signed out") setTimeout(() => {
  const ask = document.getElementById("ask");
  ask.hidden = false;
  ask.firstElementChild.focus();
}, 1000);
window.heard = 0;
addEventListener("message", () => heard++);
new ResizeObserver(() => tell("ui/notifications/size-changed", { height: document.documentElement.getBoundingClientRect().height })).observe(document.documentElement);
</script>`, signed, f.chat)
}
