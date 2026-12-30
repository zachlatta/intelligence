package web

import (
	"html"
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
)

// The page says in plain words how work gets merged, and has every branch under the state it is in, with what was asked,
// its project and how long it has waited; and the commits that got on a branch without the queue.
func TestTheMergingPage(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v")
	page := func() string { return html.UnescapeString(get(t, h, "/queue", nil).Body.String()) }
	empty := page()
	for _, want := range []string{"Merging", "The run is over.", "one piece of work at a time", "looks whether it is live", "you are told", "Nothing is on its way."} {
		if !strings.Contains(empty, want) {
			t.Errorf("the empty page does not say %q", want)
		}
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := d.Owner.Exec(t.Context(), q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO workflows (id, account_id, name, version, created_at, updated_at) VALUES ('00000000-0000-4000-8000-0000000000e1', 1, 'task', 1, now(), now())`)
	exec(`INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at) VALUES ('00000000-0000-4000-8000-0000000000e1', 1, 1, '{"steps":[]}', now())`)
	branch := func(title, state, detail string) {
		t.Helper()
		exec(`WITH r AS (INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at, runtime)
				VALUES (1, '00000000-0000-4000-8000-0000000000e1', 1, 'host-a', $1, 'x', 'succeeded', now(), now(), 'container') RETURNING id)
			INSERT INTO merge_branches (account_id, run_id, repo, target, sha, title, state, detail, pushed_at, asked_at, updated_at, merged_at, merged_sha, live_at)
			SELECT 1, id, 'github.com/acme/app', 'main', repeat('a', 40), $1, $2, $3, now() - interval '65 minutes', now() - interval '65 minutes', now(),
				CASE WHEN $2 IN ('merged', 'live') THEN now() END, CASE WHEN $2 IN ('merged', 'live') THEN repeat('b', 40) ELSE '' END, CASE WHEN $2 = 'live' THEN now() END FROM r`, title, state, detail)
	}
	branch("Fix the header", "stuck", "It conflicts with main in header.go.")
	branch("Add a page", "merging", "")
	branch("Two at once", "agent", "")
	branch("Rename a tab", "waiting", "")
	branch("Speed it up", "merged", "")
	branch("Say hello", "live", "")
	branch("An older try", "replaced", "")
	exec(`INSERT INTO merge_strays (account_id, repo, branch, sha, title, seen_at) VALUES (1, 'github.com/acme/app', 'main', repeat('c', 40), 'A job''s own push', now())`)
	got := page()
	last := 0
	for _, want := range []string{"Fix the header", "header.go", "Add a page", "Two at once", "Rename a tab", "Speed it up", "Say hello", "Got there another way", "A job's own push"} {
		i := strings.Index(got, want)
		if i < last {
			t.Fatalf("%q is at %d, after %d", want, i, last)
		}
		last = i
	}
	for _, want := range []string{"acme/app into main", "1 h 5 min ago", "https://github.com/acme/app/commit/" + strings.Repeat("b", 40)} {
		if !strings.Contains(got, want) {
			t.Errorf("the page does not say %q", want)
		}
	}
	if strings.Contains(got, "An older try") {
		t.Error("a branch that was replaced shows")
	}
	for _, jargon := range []string{"train", "lease", "epoch", "FIFO"} {
		if body := got[strings.Index(got, "<main"):]; strings.Contains(strings.ReplaceAll(strings.ToLower(body), "releases", ""), jargon) {
			t.Errorf("the page says %q", jargon)
		}
	}
}

func TestTheOwnerSwitchesMergingAndHandlesABranch(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v")
	post := func(path, body string) (int, string) {
		rec := call(t, h, http.MethodPost, path, body, sameOriginFetch)
		return rec.Code, rec.Body.String()
	}
	for body, want := range map[string]int{`{}`: 400, `{"on":false,"why":"a bad deploy"}`: 200} {
		if code, said := post("/api/merges/switch", body); code != want {
			t.Fatalf("%s: %d %s", body, code, said)
		}
	}
	if page := get(t, h, "/queue", nil).Body.String(); !strings.Contains(page, "a bad deploy") || !strings.Contains(page, "Switch merging on") {
		t.Fatal("the page does not say that merging is off")
	}
	if code, said := post("/api/merges/switch", `{"on":true}`); code != 200 {
		t.Fatalf("%d %s", code, said)
	}
	for _, path := range []string{"/api/merges/1/retry", "/api/merges/x/retry", "/api/merges/1/remove"} {
		if code, said := post(path, `{}`); code != http.StatusNotFound {
			t.Fatalf("%s: %d %s", path, code, said)
		}
	}
	if rec := call(t, anon(h), http.MethodPost, "/api/merges/switch", `{"on":false}`, sameOriginFetch); rec.Code < 400 {
		t.Fatalf("somebody signed out: %d", rec.Code)
	}
}
