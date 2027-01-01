package web

import (
	"encoding/json"
	"html"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// endedRuns is a server whose account lives in New York, with runs to end and a clock to move.
type endedRuns struct {
	t   *testing.T
	h   http.Handler
	srv *app
	d   dbtest.DB
	acc int64
	wf  string
}

func newEndedRuns(t *testing.T) *endedRuns {
	t.Helper()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	ts := h.(*testServer)
	f := &endedRuns{t: t, h: h, srv: ts.srv, d: d, acc: ts.acct.ID, wf: agentTokenSignoffWorkflow(t, h, "/w/app")}
	f.exec(`INSERT INTO settings (account_id, scope, key, value) VALUES ($1, 'owner', 'time_zone', '{"time_zone": "America/New_York"}')`, f.acc)
	return f
}

func (f *endedRuns) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.d.Owner.Exec(f.t.Context(), sql, args...); err != nil {
		f.t.Fatal(err)
	}
}

// end makes a run that ended so, and returns its id.
func (f *endedRuns) end(title, status, errText string) string {
	f.t.Helper()
	var id string
	if err := f.d.Owner.QueryRow(f.t.Context(), `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, error, orchestrator_id, created_at, updated_at, finished_at)
		SELECT account_id, id, version, 'host-1', $2, 'do it', $3, $4, 'orch-1', now(), now(), now() FROM workflows WHERE id = $1 RETURNING id::text`,
		f.wf, title, status, errText).Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	return id
}

// at is the time New York's clock shows clock on day of March 2027 (UTC-5 until the 14th).
func (f *endedRuns) at(day int, clock string) time.Time {
	f.t.Helper()
	c, err := time.Parse("15:04", clock)
	if err != nil {
		f.t.Fatal(err)
	}
	return time.Date(2027, 3, day, c.Hour()+5, c.Minute(), 0, 0, time.UTC)
}

func (f *endedRuns) restarted() *workflow.Engine {
	return workflow.NewEngine(dbtest.Pool(f.t, f.d), nil)
}

// look runs the minute worker's check at that time, on e.
func (f *endedRuns) look(e *workflow.Engine, at time.Time) {
	f.t.Helper()
	e.Now = func() time.Time { return at }
	if err := e.SendEndedRunDigests(f.t.Context()); err != nil {
		f.t.Fatal(err)
	}
}

type endedNotice struct{ kind, title, body, url string }

func (f *endedRuns) notices() []endedNotice {
	f.t.Helper()
	rows, err := f.d.Owner.Query(f.t.Context(), `SELECT kind, title, body, url FROM notification_events WHERE tag = 'ended-runs' ORDER BY id`)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	var out []endedNotice
	for rows.Next() {
		var n endedNotice
		if err := rows.Scan(&n.kind, &n.title, &n.body, &n.url); err != nil {
			f.t.Fatal(err)
		}
		out = append(out, n)
	}
	if err := rows.Err(); err != nil {
		f.t.Fatal(err)
	}
	return out
}

func (f *endedRuns) page(url string) string {
	f.t.Helper()
	rec := call(f.t, f.h, http.MethodGet, url, "", nil)
	if rec.Code != http.StatusOK {
		f.t.Fatalf("GET %s = %d %s", url, rec.Code, rec.Body)
	}
	return rec.Body.String()
}

func TestEndedRunsAreListedOnceADayInTheMorning(t *testing.T) {
	t.Parallel()
	f := newEndedRuns(t)
	failed := f.end("Water the plants", "failed", "the hose was missing")
	canceled := f.end("Paint the fence", "canceled", "")
	told := f.end("Sweep the porch", "failed", "no broom")
	f.exec(`INSERT INTO notification_events (account_id, kind, conversation_id, conversation_title, title, body, url)
		VALUES ($1, 'workflow_failed', $2, 'T', 'T', 'B', '/')`, f.acc, "workflow-"+told)
	f.end("Bake the bread", "succeeded", "")
	e := f.srv.wf

	// 11 PM to 8 AM where the owner is, and any time that is not morning, are quiet.
	for _, clock := range []string{"23:00", "02:00", "07:59", "12:00", "22:59"} {
		f.look(e, f.at(1, clock))
	}
	if got := f.notices(); len(got) != 0 {
		t.Fatalf("a digest outside the morning: %+v", got)
	}

	f.look(e, f.at(2, "08:00"))
	f.look(e, f.at(2, "08:01"))
	got := f.notices()
	if len(got) != 1 {
		t.Fatalf("want one digest, got %+v", got)
	}
	n := got[0]
	t.Logf("%s | %s", n.title, n.body)
	// The bots-only phone app drops a notice whose kind it does not know (NotificationFilter).
	if n.kind != "workflow_failed" || n.url != "/ended-runs/2027-03-02" || n.title != "2 dropped runs" {
		t.Errorf("notice %+v", n)
	}
	for _, want := range []string{"Water the plants: The hose was missing.", "Paint the fence: Canceled"} {
		if !strings.Contains(n.body, want) {
			t.Errorf("body %q lacks %q", n.body, want)
		}
	}
	page := f.page(n.url)
	for _, want := range []string{`href="/workflow-runs/` + failed + `"`, `href="/workflow-runs/` + canceled + `"`, "Water the plants", "Paint the fence", "The hose was missing.", "Retry"} {
		if !strings.Contains(page, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	for _, not := range []string{told, "Sweep the porch", "Bake the bread"} {
		if strings.Contains(page+n.body, not) {
			t.Errorf("the digest names %q", not)
		}
	}

	// One that ends later that morning waits for the next; nothing is listed twice.
	f.end("Mow the lawn", "canceled", "")
	f.look(e, f.at(2, "11:59"))
	if got := f.notices(); len(got) != 1 {
		t.Fatalf("a second digest the same day: %+v", got)
	}
	f.look(e, f.at(3, "09:30"))
	got = f.notices()
	if len(got) != 2 || got[1].title != "1 dropped run" || !strings.Contains(got[1].body, "Mow the lawn") || strings.Contains(got[1].body, "Paint") {
		t.Fatalf("the next day's digest: %+v", got)
	}

	// Nothing to list: no notice.
	f.look(e, f.at(4, "08:30"))
	if got := f.notices(); len(got) != 2 {
		t.Fatalf("a digest of nothing: %+v", got)
	}
	if err := db.CheckContract(t.Context(), f.d.Owner, f.d.Readonly); err != nil {
		t.Fatal(err)
	}
}

func TestEndedRunDigestFollowsTheOwnersZone(t *testing.T) {
	t.Parallel()
	f := newEndedRuns(t)
	f.end("Paint the fence", "canceled", "")
	f.exec(`UPDATE settings SET value = '{"time_zone": "America/Los_Angeles"}' WHERE scope = 'owner'`)
	f.look(f.srv.wf, f.at(2, "10:59")) // 7:59 AM in Los Angeles
	if got := f.notices(); len(got) != 0 {
		t.Fatalf("a digest before 8 AM where the owner is: %+v", got)
	}
	f.look(f.srv.wf, f.at(2, "11:00"))
	if got := f.notices(); len(got) != 1 {
		t.Fatalf("no digest at 8 AM where the owner is: %+v", got)
	}

	// With no zone known, the server's own zone for notices counts.
	g := newEndedRuns(t)
	g.end("Paint the fence", "canceled", "")
	g.exec(`DELETE FROM settings WHERE scope = 'owner'`)
	g.srv.wf.HomeZone = time.FixedZone("Home", 2*3600)
	g.look(g.srv.wf, time.Date(2027, 3, 2, 5, 59, 0, 0, time.UTC))
	if got := g.notices(); len(got) != 0 {
		t.Fatalf("a digest before 8 AM at home: %+v", got)
	}
	g.look(g.srv.wf, time.Date(2027, 3, 2, 6, 0, 0, 0, time.UTC))
	if got := g.notices(); len(got) != 1 {
		t.Fatalf("no digest at 8 AM at home: %+v", got)
	}
}

func TestTwoServersAndARestartSendOneEndedRunDigest(t *testing.T) {
	t.Parallel()
	f := newEndedRuns(t)
	f.end("Paint the fence", "canceled", "")
	at := f.at(2, "08:00")
	push := &digestSpy{}
	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := range errs {
		e := workflow.NewEngine(dbtest.Pool(t, f.d), func() time.Time { return at })
		e.Push = push
		wg.Go(func() { errs[i] = e.SendEndedRunDigests(t.Context()) })
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	// a server that starts later has only Postgres to go by
	f.look(f.restarted(), at.Add(time.Minute))
	f.look(f.restarted(), at.Add(24*time.Hour))
	if got := f.notices(); len(got) != 1 {
		t.Fatalf("want one digest, got %+v", got)
	}
	if msgs := push.Messages(); len(msgs) != 1 {
		t.Fatalf("want one push, got %+v", msgs)
	}
}

func TestTheEndedRunsPageSaysWhatReplacedARun(t *testing.T) {
	t.Parallel()
	f := newEndedRuns(t)
	old := f.end("Water the plants", "failed", "the hose was missing")
	next := f.end("Water the plants again", "succeeded", "")
	f.exec(`UPDATE workflow_runs SET retried_from_run_id = $1 WHERE id = $2`, old, next)
	f.look(f.srv.wf, f.at(2, "08:00"))
	page := f.page("/ended-runs/2027-03-02")
	if !strings.Contains(page, "Replaced by") || !strings.Contains(page, `href="/workflow-runs/`+next+`"`) || strings.Contains(page, "tap Retry") {
		t.Fatalf("page does not name the run that replaced it: %s", page)
	}
	if rec := call(t, f.h, http.MethodGet, "/ended-runs/yesterday", "", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("a day that is not one = %d", rec.Code)
	}
}

// A cancel reason that names another run links that run by its title, and no run's id is shown.
func TestTheDigestNamesTheRunACancelReasonNames(t *testing.T) {
	t.Parallel()
	const stray = "00000000-0000-4000-8000-00000000000a"
	f, other := newEndedRuns(t), newEndedRuns(t)
	next := f.end("Paint the whole garden", "running", "")
	theirs := other.end("Another account's secret", "running", "")
	for _, c := range []struct {
		reason, why string
		replaced    bool
	}{
		{"Merged into run " + next + ", which has this whole brief.", "Merged into another run, which has this whole brief.", true},
		{"Merged into " + next + " to combine them.", "Merged into another run to combine them.", true},
		{"Continued by run `" + next[:8] + "` on a bigger host.", "Continued by another run on a bigger host.", true},
		{"Superseded by " + strings.ToUpper(next[:8]) + " + 0a1b2c3d.", "Superseded by another run + another run.", true},
		{"The same is being done as the first part of run " + next[:13] + ".", "The same is being done as the first part of another run.", true},
		{"Merged into https://example.com/workflow-runs/" + next + ".", "Merged into another run.", true},
		{"Merged into [the big one](https://example.com/workflow-runs/" + next + ").", "Merged into the big one.", true},
		{"Superseded by live retry chains " + next[:8] + " and 0a1b2c3d.", "Superseded by another run and another run.", true},
		{"Superseded by live retry chains 0a1b2c3d and " + next[:8] + ".", "Superseded by another run and another run.", true},
		{"Superseded by live retry chains " + next[:8] + " and " + theirs[:8] + ".", "Superseded by another run and another run.", true},
		{"Merged into run ID: " + next + ".", "Merged into another run.", true},
		{"Merged into run ID: " + next[:8] + ", run ID: 0a1b2c3d.", "Merged into another run, another run.", true},
		{"Merged into run #" + next + ".", "Merged into another run.", true},
		{"Merged into run #" + next[:8] + " and #" + theirs[:8] + ".", "Merged into another run and another run.", true},
		// named, but not as what took over
		{"Makes room for run " + next + ".", "Makes room for “Paint the whole garden”.", false},
		{"Not a duplicate of run " + next + ", but too late.", "Not a duplicate of “Paint the whole garden”, but too late.", false},
		// no run of this account
		{"Merged into run " + stray + ".", "Merged into another run.", false},
		{"Continued by run 0a1b2c3d.", "Continued by another run.", false},
		{"Merged into run " + theirs + ".", "Merged into another run.", false},
		{"Superseded by live retry chains 0a1b2c3d and " + stray + ".", "Superseded by another run and another run.", false},
		{"Superseded by live retry chains " + theirs[:8] + " and " + theirs + ".", "Superseded by another run and another run.", false},
		{"Merged into run ID: 0a1b2c3d.", "Merged into another run.", false},
		{"Merged into run ID: " + stray + ".", "Merged into another run.", false},
		{"Merged into run ID: " + theirs[:8] + ".", "Merged into another run.", false},
		{"Merged into run ID: " + theirs + ".", "Merged into another run.", false},
		{"Merged into run #0a1b2c3d.", "Merged into another run.", false},
		{"Merged into run #" + stray + ".", "Merged into another run.", false},
		{"Merged into run #" + theirs[:8] + ".", "Merged into another run.", false},
		{"Merged into run #" + theirs + ".", "Merged into another run.", false},
		// first digits that are letters only, or read as a day
		{"Merged into run #ddcedbdd.", "Merged into another run.", false},
		{"Superseded by live retry chains " + next[:8] + " and ddcedbdd.", "Superseded by another run and another run.", true},
		{"Superseded by live retry chains 20261225 and 0a1b2c3d.", "Superseded by another run and another run.", false},
		{"Merged into run ID: 20261225.", "Merged into another run.", false},
		{"Merged into the facade work.", "Merged into the facade work.", false},
		// a code in no known wording, which may be a run's
		{"Its work went elsewhere (0a1b2c3d).", "Its work went elsewhere (…).", false},
		{"Merged into main for run " + next + ".", "Merged into main for “Paint the whole garden”.", false},
		// not a run's id
		{"Merged into main at commit 0a1b2c3d on 20261225.", "Merged into main at commit 0a1b2c3d on 20261225.", false},
	} {
		run := f.end("Paint the fence", "queued", "")
		if err := f.srv.wf.CancelWithReason(t.Context(), f.acc, run, c.reason); err != nil {
			t.Fatal(err)
		}
		// each has a day of its own
		f.exec(`DELETE FROM ended_run_digests`)
		f.look(f.srv.wf, f.at(2, "08:00"))
		all := f.notices()
		body, page := all[len(all)-1].body, html.UnescapeString(f.page("/ended-runs/2027-03-02"))
		f.exec(`UPDATE ended_run_digest_runs SET day = NULL`)
		if !strings.Contains(body, c.why) || !strings.Contains(page, c.why) {
			t.Errorf("%q: notice %q and its page lack %q", c.reason, body, c.why)
		}
		link := `Mentioned <a href="/workflow-runs/` + next + `">Paint the whole garden</a>`
		if strings.Contains(page, link) != c.replaced || strings.Contains(body, "Replaced by Paint the whole garden.") || !strings.Contains(page, "send a follow-up") {
			t.Errorf("%q: replaced %v, notice %q, page %s", c.reason, c.replaced, body, page[strings.Index(page, "ended-runs\">"):])
		}
		shown := body + strings.ReplaceAll(strings.ReplaceAll(page, "/workflow-runs/"+next, ""), "/workflow-runs/"+run, "")
		for _, id := range []string{next[:8], strings.ToUpper(next[:8]), stray, theirs[:8], "secret"} {
			if strings.Contains(shown, id) {
				t.Errorf("%q: shows %q", c.reason, id)
			}
		}
	}
}

// A failed run's error and a run's title are shown without ids too.
func TestTheDigestShowsNoRunIDInAnErrorOrTitle(t *testing.T) {
	t.Parallel()
	f := newEndedRuns(t)
	const stray = "00000000-0000-4000-8000-00000000000a"
	f.end("Go on with run "+stray, "failed", "run "+stray+" has the hose")
	f.look(f.srv.wf, f.at(2, "08:00"))
	shown := f.notices()[0].body + f.page("/ended-runs/2027-03-02")
	if strings.Contains(shown, stray) || strings.Count(shown, "Go on with another run") != 2 || strings.Count(shown, "Another run has the hose.") != 2 {
		t.Errorf("shown: %s", shown)
	}
}

// A run canceled before it started has no agent to resume: its follow-up starts fresh, and only that
// run's events say which run it follows.
func TestAFollowUpToARunThatNeverStartedReplacesIt(t *testing.T) {
	t.Parallel()
	f := newEndedRuns(t)
	run := f.end("Paint the fence", "queued", "")
	f.exec(`UPDATE workflow_runs SET orchestrator_id = '' WHERE id = $1`, run)
	if err := f.srv.wf.CancelWithReason(t.Context(), f.acc, run, "It rains."); err != nil {
		t.Fatal(err)
	}
	rec := call(t, f.h, http.MethodPost, "/api/workflow-runs/"+run+"/follow-up", `{"text":"Paint it in the shed"}`, sameOriginFetch)
	var next struct{ ID string }
	if err := json.Unmarshal(rec.Body.Bytes(), &next); err != nil || next.ID == "" {
		t.Fatalf("follow-up = %d %s", rec.Code, rec.Body)
	}
	if n := countRows(t, f.d, `SELECT count(*) FROM workflow_runs WHERE id = $1 AND continued_run_id IS NULL`, next.ID); n != 1 {
		t.Fatal("the follow-up's own row names the earlier run: this tests nothing")
	}
	f.look(f.srv.wf, f.at(2, "08:00"))
	page := f.page("/ended-runs/2027-03-02")
	if !strings.Contains(page, `Replaced by <a href="/workflow-runs/`+next.ID+`"`) || strings.Contains(page, "send a follow-up") {
		t.Errorf("page does not name the follow-up: %s", page)
	}
	if got := f.notices(); len(got) != 0 {
		t.Errorf("notice for a follow-up: %+v", got)
	}
}

// The first notice tells of the day before digests came, too: the migration marks as told only runs that
// had ended for longer.
func TestTheFirstDigestListsTheDayBeforeIt(t *testing.T) {
	t.Parallel()
	f := newEndedRuns(t)
	for _, r := range []struct{ title, ended string }{
		{"Paint the fence", "now() - interval '23 hours'"},
		{"Mow the lawn", "now() - interval '25 hours'"},
		{"Water the plants", "NULL"}, // when it ended is not known: when it last changed counts
		{"Sweep the porch", "NULL"},
	} {
		id := f.end(r.title, "canceled", "")
		f.exec(`UPDATE workflow_runs SET finished_at = `+r.ended+`, updated_at = now() WHERE id = $1`, id)
	}
	f.exec(`UPDATE workflow_runs SET updated_at = now() - interval '25 hours' WHERE title = 'Sweep the porch'`)
	files, err := filepath.Glob("../db/migrations/*_ended_run_digests.sql")
	if err != nil || len(files) != 1 {
		t.Fatalf("the migration: %v, %v", files, err)
	}
	src, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`DROP TABLE ended_run_digests, ended_run_digest_runs`)
	f.exec(`DROP INDEX workflow_run_events_continued`)
	f.exec(string(src))
	f.exec("ALTER TABLE ended_run_digests ADD COLUMN dropped_run_ids uuid[]")
	if n := countRows(t, f.d, `SELECT count(*) FROM ended_run_digest_runs d JOIN workflow_runs r ON r.id = d.run_id WHERE d.day IS NULL AND r.title IN ('Mow the lawn', 'Sweep the porch')`); n != 2 {
		t.Errorf("%d of the 2 runs that ended over a day before are marked as told", n)
	}
	f.look(f.srv.wf, f.at(2, "08:00"))
	got := f.notices()
	if len(got) != 1 || got[0].title != "2 dropped runs" || !strings.Contains(got[0].body, "Paint the fence") || !strings.Contains(got[0].body, "Water the plants") {
		t.Fatalf("the first digest: %+v", got)
	}
	if err := db.CheckContract(t.Context(), f.d.Owner, f.d.Readonly); err != nil {
		t.Fatal(err)
	}
}

// Every way to cancel a run leaves who did it on its cancel event.
func TestACancelRecordsWhoDidIt(t *testing.T) {
	t.Parallel()
	f := newEndedRuns(t)
	caller := func(run string) (kind, id, session string) {
		t.Helper()
		if err := f.d.Owner.QueryRow(t.Context(), `SELECT coalesce(caller->>'kind', ''), coalesce(caller->>'id', ''), coalesce(caller->>'session_id', '')
			FROM workflow_run_events WHERE run_id = $1 AND kind = 'cancel'`, run).Scan(&kind, &id, &session); err != nil {
			t.Fatal(err)
		}
		return kind, id, session
	}
	browser := f.end("Paint the fence", "queued", "")
	if rec := call(t, f.h, http.MethodPost, "/api/workflow-runs/"+browser+"/cancel", `{}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("cancel = %d %s", rec.Code, rec.Body)
	}
	if kind, id, session := caller(browser); kind != "browser" || id == "" || session == "" {
		t.Errorf("a browser's cancel names %q %q, session %q", kind, id, session)
	}
	// what the server cancels by itself says so, rather than nothing
	server := f.end("Mow the lawn", "queued", "")
	if err := f.srv.wf.CancelWithReason(t.Context(), f.acc, server, "Its host is gone."); err != nil {
		t.Fatal(err)
	}
	if kind, _, _ := caller(server); kind != "server" {
		t.Errorf("the server's cancel names %q", kind)
	}
	f.look(f.srv.wf, f.at(2, "08:00"))
	page := f.page("/ended-runs/2027-03-02")
	for _, want := range []string{"You canceled it in a browser.", "Intelligence canceled it: Its host is gone."} {
		if !strings.Contains(page, want) {
			t.Errorf("page lacks %q", want)
		}
	}
}

// What the server really does as a bot's run fails, and as a bot and an API key cancel: none has a
// notice of its own, and the digest lists each with who and why.
func TestTheDigestListsWhatBotsAndKeysEnded(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	host := sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	ts := h.(*testServer)
	f := &endedRuns{t: t, h: h, srv: ts.srv, d: d, acc: ts.acct.ID, wf: agentTokenSignoffWorkflow(t, h, "/w/app")}
	f.srv.wf.HomeZone = time.FixedZone("Home", -5*3600)
	_, turn, _ := setupBotWithSession(t, h, key, "gardener", "Gardener", f.wf, []string{"input", "launch"}, "7d")

	failed := launchBotRun(t, h, key, turn, f.wf, "Water the plants", "idem-1")
	succeed(t, host, host.command(), `{"workspaceId":"w-1","agentId":"orch-1"}`)
	if code, msg := move(t, h, key, failed, map[string]string{"move": "fail", "why": "The hose was missing"}); code != http.StatusOK {
		t.Fatalf("fail = %d %s", code, msg)
	}
	takeStop(t, host)
	canceled := launchBotRun(t, h, key, turn, f.wf, "Paint the fence", "idem-2")
	if rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+turn+"/runs/"+canceled+"/cancel", `{"text":"It rains"}`, hostJSON(key)); rec.Code != http.StatusOK {
		t.Fatalf("bot cancel = %d %s", rec.Code, rec.Body)
	}
	_, apiKey := issueAPIKey(t, h, f.wf, "garden-ci")
	byKey := f.end("Mow the lawn", "queued", "")
	if r := callAPI(t, h, http.MethodPost, "/api/workflow-api/runs/"+byKey+"/cancel", apiKey, `{}`); r.Code != http.StatusOK {
		t.Fatalf("API cancel = %d %s", r.Code, r.Body)
	}

	f.look(f.srv.wf, f.at(2, "08:00"))
	if got := f.notices(); len(got) != 1 || got[0].title != "3 dropped runs" {
		t.Fatalf("digest %+v", got)
	}
	page := f.page("/ended-runs/2027-03-02")
	for _, want := range []string{failed, canceled, byKey, "The hose was missing.", "The bot Gardener canceled it: It rains", "Canceled with the API key garden-ci."} {
		if strings.Count(page, want) != 1 {
			t.Errorf("page has %q %d times, want once", want, strings.Count(page, want))
		}
	}
}

// An agent with a token and a run's own orchestrator cancel too, and each is named. An owner's failed
// run has had its notice as it failed, so the digest leaves it out.
func TestTheDigestSaysWhichAgentCanceled(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	host := sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	ts := h.(*testServer)
	f := &endedRuns{t: t, h: h, srv: ts.srv, d: d, acc: ts.acct.ID, wf: agentTokenSignoffWorkflow(t, h, "/w/app")}
	f.srv.wf.HomeZone = time.FixedZone("Home", -5*3600)
	event := func(run string) (caller, token, agent string, step bool) {
		t.Helper()
		if err := d.Owner.QueryRow(t.Context(), `SELECT coalesce(caller->>'kind', ''), coalesce(agent_token_id::text, ''), coalesce(actor_agent_id, ''), step IS NOT NULL
			FROM workflow_run_events WHERE run_id = $1 AND kind = 'cancel'`, run).Scan(&caller, &token, &agent, &step); err != nil {
			t.Fatal(err)
		}
		return caller, token, agent, step
	}

	told := startRun(t, h, f.wf, "Sweep the porch")
	succeed(t, host, host.command(), `{"workspaceId":"w-1","agentId":"orch-1"}`)
	if code, msg := move(t, h, key, told, map[string]string{"move": "fail", "why": "No broom"}); code != http.StatusOK {
		t.Fatalf("fail = %d %s", code, msg)
	}
	takeStop(t, host)

	own := startRun(t, h, f.wf, "Water the plants")
	succeed(t, host, host.command(), `{"workspaceId":"w-2","agentId":"orch-2"}`)
	if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+own+"/input", `{"text":"Cancel this, it rained."}`, sameOriginFetch); rec.Code/100 != 2 {
		t.Fatalf("input = %d %s", rec.Code, rec.Body)
	}
	if code, msg := move(t, h, key, own, map[string]string{"move": "cancel", "dropped_because": "It rained"}); code != http.StatusOK {
		t.Fatalf("cancel = %d %s", code, msg)
	}
	if caller, token, _, step := event(own); caller != "host_key" || token != "" || !step {
		t.Errorf("the orchestrator's cancel: caller %q, token %q, at a step %v", caller, token, step)
	}

	rec := call(t, anon(h), http.MethodPost, "/api/agent-tokens",
		`{"scope":"workflow","scopeValue":"`+f.wf+`","actions":["launch"],"ttl":"1h","reason":"garden work"}`, hostJSON(key))
	var asked struct{ ID, ClaimSecret string }
	if err := json.Unmarshal(rec.Body.Bytes(), &asked); err != nil || asked.ID == "" {
		t.Fatalf("ask for a token = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, h, http.MethodPost, "/api/agent-tokens/"+asked.ID+"/approve", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("approve = %d %s", rec.Code, rec.Body)
	}
	rec = call(t, anon(h), http.MethodPost, "/api/agent-tokens/"+asked.ID+"/claim", `{"claimSecret":"`+asked.ClaimSecret+`"}`, hostJSON(key))
	var claimed struct{ Token string }
	if err := json.Unmarshal(rec.Body.Bytes(), &claimed); err != nil || claimed.Token == "" {
		t.Fatalf("claim = %d", rec.Code)
	}
	hdr := map[string]string{"Authorization": "Bearer " + claimed.Token, "Content-Type": "application/json", "X-Paseo-Agent-Id": "agent-1", "Idempotency-Key": "idem-1"}
	rec = call(t, anon(h), http.MethodPost, "/api/agent-token/workflows/"+f.wf+"/runs", `{"input":"Paint the fence"}`, hdr)
	var launched struct{ RunID string }
	if err := json.Unmarshal(rec.Body.Bytes(), &launched); err != nil || launched.RunID == "" {
		t.Fatalf("launch = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, anon(h), http.MethodPost, "/api/agent-token/runs/"+launched.RunID+"/cancel", `{"dropped_because":"No paint left"}`, hdr); rec.Code != http.StatusOK {
		t.Fatalf("token cancel = %d %s", rec.Code, rec.Body)
	}
	if caller, token, agent, _ := event(launched.RunID); caller != "agent_token" || token != asked.ID || agent != "agent-1" {
		t.Errorf("the agent's cancel: caller %q, token %q, agent %q", caller, token, agent)
	}

	f.look(f.srv.wf, f.at(2, "08:00"))
	if got := f.notices(); len(got) != 1 || got[0].title != "2 dropped runs" || strings.Contains(got[0].body, "No broom") {
		t.Fatalf("digest %+v", got)
	}
	page := f.page("/ended-runs/2027-03-02")
	for want, times := range map[string]int{own: 1, launched.RunID: 1, told: 0, "Its own agent canceled it: It rained": 1, "Paseo agent agent-1 canceled it: No paint left": 1} {
		if n := strings.Count(page, want); n != times {
			t.Errorf("page has %q %d times, want %d", want, n, times)
		}
	}
	// Who used the token is said as on the Agent tokens page: a session, an agent by its title, or that no name is on record.
	f.exec(`UPDATE agent_approval_tokens SET requested_host = 'host-1' WHERE id = $1`, asked.ID)
	for name, who := range map[string]string{"claude-session:00000000-0000-4000-8000-0000000000c1": "Claude Code session 00000000-000",
		"codex-session:00000000-0000-4000-8000-0000000000c1": "Codex session 00000000-000", knownFiler: "Write notes", "": "An agent whose name was not recorded"} {
		f.exec(`UPDATE workflow_run_events SET actor_agent_id = nullif($2, '') WHERE run_id = $1 AND kind = 'cancel'`, launched.RunID, name)
		if page := f.page("/ended-runs/2027-03-02"); !strings.Contains(page, who+" canceled it: No paint left") {
			t.Errorf("a cancel by %q is not said to be by %q", name, who)
		}
	}
	if n := countRows(t, d, `SELECT count(*) FROM notification_events WHERE conversation_id = ANY($1)`, []string{"workflow-" + own, "workflow-" + launched.RunID}); n != 0 {
		t.Errorf("%d notices of their own for canceled runs", n)
	}
}

// 8 AM is 8 AM on the owner's clock on the days it changes, and the day has one digest.
func TestEndedRunDigestOnDaysTheClockChanges(t *testing.T) {
	t.Parallel()
	for name, eight := range map[string]time.Time{
		"spring": time.Date(2027, 3, 14, 12, 0, 0, 0, time.UTC),
		"fall":   time.Date(2027, 11, 7, 13, 0, 0, 0, time.UTC),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newEndedRuns(t)
			f.end("Paint the fence", "canceled", "")
			for at := eight.Add(-9 * time.Hour); at.Before(eight); at = at.Add(30 * time.Minute) {
				f.look(f.srv.wf, at)
			}
			f.look(f.srv.wf, eight.Add(-time.Second))
			if got := f.notices(); len(got) != 0 {
				t.Fatalf("a digest at night: %+v", got)
			}
			for m := range 16 {
				f.look(f.srv.wf, eight.Add(time.Duration(m)*time.Hour))
			}
			if got := f.notices(); len(got) != 1 || got[0].url != "/ended-runs/"+eight.Format(time.DateOnly) {
				t.Fatalf("want one digest, got %+v", got)
			}
		})
	}
}
