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
