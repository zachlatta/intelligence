package grimm

import (
	"strings"
	"testing"
)

// Zach: a session can be renamed after it has started. The new title is trimmed, stored on
// grimm_sessions (so /api/sql, the page and the picker read it) and logged as an event.
func TestRenamingAStartedSession(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	id := r.ready() // worktree made, manager running

	name := "  CSV tool, take two  "
	if err := r.s.UpdateSession(ctx, r.acct, id, SessionUpdate{Title: &name}); err != nil {
		t.Fatal(err)
	}
	if got := r.one(`SELECT title FROM grimm_sessions WHERE id = $1`, id); got != "CSV tool, take two" {
		t.Errorf("title = %q", got)
	}
	if got := r.one(`SELECT text FROM grimm_events WHERE session_id = $1 AND event = 'rename' ORDER BY id DESC LIMIT 1`, id); got != `Renamed the session to "CSV tool, take two"` {
		t.Errorf("rename event = %q", got)
	}

	// Renaming to the same title changes nothing and logs nothing more.
	same := "CSV tool, take two"
	if err := r.s.UpdateSession(ctx, r.acct, id, SessionUpdate{Title: &same}); err != nil {
		t.Fatal(err)
	}
	if got := r.one(`SELECT count(*) FROM grimm_events WHERE session_id = $1 AND event = 'rename'`, id); got != int64(1) {
		t.Errorf("rename events after a no-op = %v", got)
	}

	for _, bad := range []string{"", "   ", strings.Repeat("x", 201)} {
		err := r.s.UpdateSession(ctx, r.acct, id, SessionUpdate{Title: &bad})
		if err == nil || !strings.Contains(err.Error(), "1 to 200") {
			t.Errorf("title %q: err = %v, want one naming 1 to 200", bad, err)
		}
	}
	if got := r.one(`SELECT title FROM grimm_sessions WHERE id = $1`, id); got != "CSV tool, take two" {
		t.Errorf("title after refused renames = %q", got)
	}

	// Another account cannot rename it.
	other := "hijacked"
	if err := r.s.UpdateSession(ctx, r.acct+1000, id, SessionUpdate{Title: &other}); err == nil {
		t.Error("another account renamed the session")
	}
}

// Renaming a session whose worktree exists renames its Paseo workspace too ("Grimm: <title>", as
// it was created), in the same transaction; an unchanged title or a session with no workspace yet
// queues nothing.
func TestRenamingASessionRenamesItsWorkspace(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	id := r.ready() // workspace ws-1
	countRenames := func() int {
		n := 0
		for _, c := range r.commands() {
			if c.Kind == "rename_workspace" {
				n++
			}
		}
		return n
	}

	name := "Launch plan"
	if err := r.s.UpdateSession(ctx, r.acct, id, SessionUpdate{Title: &name}); err != nil {
		t.Fatal(err)
	}
	c := r.take("rename_workspace")
	if c.Args["workspaceId"] != "ws-1" || c.Args["title"] != "Grimm: Launch plan" {
		t.Errorf("rename_workspace args = %+v", c.Args)
	}
	if got := r.one(`SELECT host FROM commands WHERE id = $1::uuid`, c.ID); got != "host-1" {
		t.Errorf("rename_workspace host = %v", got)
	}

	r.succeed(c, `{}`)
	if err := r.s.UpdateSession(ctx, r.acct, id, SessionUpdate{Title: &name}); err != nil {
		t.Fatal(err)
	}
	if n := countRenames(); n != 0 {
		t.Errorf("an unchanged title queued %d rename_workspace", n)
	}

	long := strings.Repeat("y", 200)
	if err := r.s.UpdateSession(ctx, r.acct, id, SessionUpdate{Title: &long}); err != nil {
		t.Fatal(err)
	}
	// Shortened as at creation: the first 120 bytes and an ellipsis.
	if c := r.take("rename_workspace"); c.Args["title"] != cut("Grimm: "+long, 120) {
		t.Errorf("long workspace title = %q", c.Args["title"])
	}

	// A session whose worktree is not made yet has no workspace to rename.
	fresh, err := r.s.CreateSession(ctx, r.acct, NewSession{Host: "host-1", Repo: "/w/other"})
	if err != nil {
		t.Fatal(err)
	}
	before := countRenames()
	other := "Not yet"
	if err := r.s.UpdateSession(ctx, r.acct, fresh, SessionUpdate{Title: &other}); err != nil {
		t.Fatal(err)
	}
	if n := countRenames(); n != before {
		t.Errorf("a session without a workspace queued rename_workspace")
	}
}
