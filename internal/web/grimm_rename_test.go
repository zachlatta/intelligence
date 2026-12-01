package web

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// Renaming a started session goes through PUT /api/grimm/sessions/{id} {"title"}: the stream
// pushes the new title to the open page, a reload's page shows it in the header and the session
// picker, and a blank title is refused with a message the page can show.
func TestGrimmRenameStartedSession(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	id, _ := readySession(t, h)
	events, cancel := openSSE(t, h, "/api/grimm/sessions/"+id+"/stream")
	defer cancel()
	waitFor := func(what string, ok func(ev, data string) bool) {
		t.Helper()
		timeout := time.After(20 * time.Second)
		for {
			select {
			case e, open := <-events:
				if !open {
					t.Fatalf("stream ended waiting for %s", what)
				}
				if ok(e[0], e[1]) {
					return
				}
			case <-timeout:
				t.Fatalf("no %s", what)
			}
		}
	}
	waitFor("the first state", func(ev, data string) bool { return ev == "state" && strings.Contains(data, `"title":"app"`) })

	for _, bad := range []string{`""`, `"   "`} {
		rec := call(t, h, "PUT", "/api/grimm/sessions/"+id, `{"title":`+bad+`}`, sameOriginFetch)
		var body struct{ Error string }
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		if rec.Code != 400 || !strings.Contains(body.Error, "1 to 200") {
			t.Errorf("title %s: %d %s, want 400 naming the length", bad, rec.Code, rec.Body)
		}
	}
	if rec := call(t, h, "PUT", "/api/grimm/sessions/"+id, `{"title":"  Launch plan  "}`, sameOriginFetch); rec.Code != 204 {
		t.Fatalf("rename: %d %s", rec.Code, rec.Body)
	}
	waitFor("the new title, pushed", func(ev, data string) bool { return ev == "state" && strings.Contains(data, `"title":"Launch plan"`) })

	// A reload renders the new name in the picker and the page title's source.
	rec := call(t, h, "GET", "/grimm/"+id, "", nil)
	if rec.Code != 200 {
		t.Fatalf("page: %d", rec.Code)
	}
	page := rec.Body.String()
	if !strings.Contains(page, `id="g-picker-label">Launch plan<`) || !strings.Contains(page, `<span class="g-picker-name">Launch plan`) {
		t.Errorf("the reloaded page does not show the new name in the header and picker")
	}
	// The start page's Active sessions list shows the new name, with a Rename button on the row.
	if rec := call(t, h, "GET", "/?new=1", "", nil); rec.Code != 200 {
		t.Fatalf("start page: %d", rec.Code)
	} else if start := rec.Body.String(); !strings.Contains(start, `<li class="g-sl-row" data-session="`+id+`"><span class="g-sl-main"><a class="g-sl-link" href="/grimm/`+id+`">Launch plan</a>`) ||
		!strings.Contains(start, `class="btn sm ghost g-sl-rename" aria-label="Rename Launch plan"`) {
		t.Errorf("the start page's Active sessions row has no new name or no Rename button")
	}
	// The rename control is on the page for an active session.
	if !strings.Contains(page, `id="g-rename-input"`) || !strings.Contains(page, `id="g-more-rename"`) {
		t.Errorf("the session page has no rename control")
	}
}
