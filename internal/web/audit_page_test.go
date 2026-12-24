package web

import (
	"fmt"
	"html"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
)

var (
	auditSayRe = regexp.MustCompile(`(?s)<div class="audit-say">(.*?)</div>`)
	tagRe      = regexp.MustCompile(`<[^>]*>`)
)

// auditSays are the sentences of the audit log page at path, first to last.
func auditSays(t *testing.T, h http.Handler, path string) []string {
	t.Helper()
	rec := call(t, h, http.MethodGet, path, "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s: %d %s", path, rec.Code, rec.Body)
	}
	says := []string{}
	for _, m := range auditSayRe.FindAllStringSubmatch(rec.Body.String(), -1) {
		says = append(says, strings.Join(strings.Fields(html.UnescapeString(tagRe.ReplaceAllString(m[1], ""))), " "))
	}
	return says
}

func addAudit(t *testing.T, d dbtest.DB, account int64, minutesAgo int, actorKind, actorID, action, objectType, objectID, result, summary, deleted, device string) {
	t.Helper()
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO audit_events
		(account_id, created_at, actor_kind, actor_id, action, object_type, object_id, result, summary, deleted_counts, device)
		VALUES ($1, now() - $2 * interval '1 minute', $3, $4, $5, $6, $7, $8, $9::text::jsonb, $10::text::jsonb, $11)`,
		account, minutesAgo, actorKind, actorID, action, objectType, objectID, result, summary, deleted, device); err != nil {
		t.Fatal(err)
	}
}

func TestAuditPageSaysWhatHappenedNewestFirst(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	ts := h.(*testServer)
	me, mine := ts.acct.Username, ts.acct.ID
	bob := extraAccountFor(t, h, "bob")
	addAudit(t, d, mine, 1, "browser", me, "host.remove", "host", "host-old", "done", `{"saved_chats":1250}`, `{"transcripts":1250,"agents":1,"host_keys":1}`, "Chrome on Mac")
	addAudit(t, d, mine, 2, "host_key", "host-1", "host.archive", "host", "host-old", "refused", `{"reason":"active_runs"}`, `{}`, "")
	addAudit(t, d, mine, 3, "anonymous", me, "session.sign_in", "session", "", "refused", `{"reason":"bad_credentials"}`, `{}`, "Safari on iPhone")
	addAudit(t, d, mine, 4, "browser", me, "bot.update", "bot", "00000000-0000-4000-8000-000000000001", "done", `{"name":"<b>Helper</b>","changed_fields":["model","role"]}`, `{}`, "Safari on iPhone")
	addAudit(t, d, mine, 5, "server", "", "server_cleanup.remove_chats", "host", "host-1", "done", `{}`, `{"transcripts":1}`, "")
	addAudit(t, d, mine, 6, "browser", me, "thing.new_action", "thing", "x-1", "done", `{}`, `{}`, "")
	addAudit(t, d, bob.ID, 0, "browser", "bob", "host.remove", "host", "bobs-host", "done", `{}`, `{}`, "")

	want := []string{
		"You removed host host-old from Chrome on Mac",
		"Host host-1 tried to archive host host-old active runs",
		"Someone tried to sign in as " + me + " from Safari on iPhone wrong password",
		"You changed bot <b>Helper</b> from Safari on iPhone",
		"Intelligence deleted saved chats of agents archived on host host-1",
		"You did “thing: new action” on x-1",
	}
	// the fixture's own rows (its account and sign-in) are left out
	got := auditSays(t, h, "/audit")
	got = slices.DeleteFunc(got, func(s string) bool { return s == "You signed in" || s == "You created the account" })
	if !slices.Equal(got, want) {
		t.Fatalf("the page says\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	body := call(t, h, http.MethodGet, "/audit", "", nil).Body.String()
	for _, want := range []string{"Deleted with it: 1,250 saved agent chats, 1 agent", "Changed: model, role"} {
		if !strings.Contains(body, want) {
			t.Errorf("the page lacks %q", want)
		}
	}

	for path, want := range map[string][]string{
		"/audit?object=host-old":                 want[:2],
		"/audit?object=helper":                   want[3:4],
		"/audit?actor=host_key":                  want[1:2],
		"/audit?actor=host_key%3Ahost-1":         want[1:2],
		"/audit?actor=server&object=host-1":      want[4:5],
		"/audit?object=bobs-host":                {},
		"/audit?object=" + url.QueryEscape("%"):  {},
		"/audit?actor=browser%3Abob":             {},
		"/audit?object=host-old&actor=anonymous": {},
	} {
		if got := auditSays(t, h, path); !slices.Equal(got, want) {
			t.Errorf("%s says %q, want %q", path, got, want)
		}
	}
	if rec := call(t, anon(h), http.MethodGet, "/audit", "", nil); rec.Code != http.StatusSeeOther {
		t.Errorf("signed out, /audit = %d, want a redirect to sign in", rec.Code)
	}
	if body := call(t, h, http.MethodGet, "/account", "", nil).Body.String(); !strings.Contains(body, `href="/audit"`) {
		t.Error("the account page does not link the audit log")
	}
}

func TestAuditPagePagesAndLeavesOutRunSteps(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	ts := h.(*testServer)
	sendReport(t, h, sampleReport)
	for i := range auditPageSize + 5 {
		addAudit(t, d, ts.acct.ID, 10+i/2, "host_key", "host-1", "host.update", "host", fmt.Sprintf("n%03d", i), "done", `{}`, `{}`, "")
	}
	first := call(t, h, http.MethodGet, "/audit?object=n", "", nil).Body.String()
	m := regexp.MustCompile(`href="(/audit\?[^"]*before=[^"]*)"`).FindStringSubmatch(first)
	if m == nil {
		t.Fatal("no link to older rows")
	}
	seen := append(auditSays(t, h, "/audit?object=n"), auditSays(t, h, html.UnescapeString(m[1]))...)
	unique := slices.Compact(slices.Sorted(slices.Values(seen)))
	if len(seen) != auditPageSize+5 || len(unique) != len(seen) {
		t.Fatalf("two pages show %d rows, %d different, want each of %d once", len(seen), len(unique), auditPageSize+5)
	}

	var wf, run string
	if err := d.Owner.QueryRow(t.Context(), `INSERT INTO workflows (account_id, name, description, version, created_at, updated_at)
		VALUES ($1, 'Ship', '', 1, now(), now()) RETURNING id::text`, ts.acct.ID).Scan(&wf); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at) VALUES ($1, 1, $2, '{}', now())`, wf, ts.acct.ID); err != nil {
		t.Fatal(err)
	}
	if err := d.Owner.QueryRow(t.Context(), `INSERT INTO workflow_runs (workflow_id, version, account_id, host, title, input, status, created_at, updated_at)
		VALUES ($1, 1, $2, 'host-1', 'Ship it', 'x', 'canceled', now(), now()) RETURNING id::text`, wf, ts.acct.ID).Scan(&run); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO workflow_run_events (run_id, account_id, at, kind, text, caller) VALUES
		($1, $2, now(), 'next', '', '{"kind":"host_key","id":"host-1"}'),
		($1, $2, now(), 'cancel', '', jsonb_build_object('kind', 'browser', 'id', $3::text, 'device', 'Chrome on Mac'))`, run, ts.acct.ID, ts.acct.Username); err != nil {
		t.Fatal(err)
	}
	canceled, step := "You canceled run "+run[:8]+" (Ship) from Chrome on Mac", "Host host-1 did “workflow run: next” on "+run[:8]+" (Ship)"
	for path, wantStep := range map[string]bool{"/audit": false, "/audit?steps=1": true, "/audit?object=" + run: true} {
		says := auditSays(t, h, path)
		if !slices.Contains(says, canceled) || slices.Contains(says, step) != wantStep {
			t.Errorf("%s: says %q; want %q, and the run's own step: %v", path, says[:min(3, len(says))], canceled, wantStep)
		}
	}
}

func TestAccountPageSaysHowManyChatsAHostHolds(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, sampleReport)
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO transcripts (host, agent_id, epoch, synced_at)
		SELECT 'host-1', 'agent-' || n, 'e1', now() FROM generate_series(1, 3) n`); err != nil {
		t.Fatal(err)
	}
	body := call(t, h, http.MethodGet, "/account", "", nil).Body.String()
	for _, want := range []string{`data-host="host-1" data-chats="3" data-archived="false"`, `<dialog id="remove-host"`, "Archive instead"} {
		if !strings.Contains(body, want) {
			t.Errorf("the account page lacks %s", want)
		}
	}
}

// TestAuditWordsHaveTheirObject: words name the object at most once in each form, so no sentence
// shows a stray placeholder.
func TestAuditWordsHaveTheirObject(t *testing.T) {
	t.Parallel()
	for action, words := range auditWords {
		for _, w := range words {
			if w == "" || strings.Count(w, "%") != strings.Count(w, "%s") || strings.Count(w, "%s") > 1 {
				t.Errorf("%s: %q", action, w)
			}
		}
	}
}

// TestAuditPageTakesAnyFilter: text Postgres refuses (half a character, a NUL) finds nothing rather
// than failing the page, and a long filter is never cut through a character.
func TestAuditPageTakesAnyFilter(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	ts := h.(*testServer)
	name := strings.Repeat("a", 199)
	addAudit(t, d, ts.acct.ID, 1, "browser", ts.acct.Username, "bot.delete", "bot", "bot-1", "done", `{"name":"`+name+`é"}`, `{}`, "")
	if got := auditSays(t, h, "/audit?object="+url.QueryEscape(name+"é")); len(got) != 1 {
		t.Errorf("a name whose 200th byte is inside a character found %d rows, want 1", len(got))
	}
	for _, query := range []string{"object=%ff", "object=%00", "actor=browser%3A%ff", "actor=%00", "before=%ff", "before=%00"} {
		auditSays(t, h, "/audit?"+query)
	}
}
