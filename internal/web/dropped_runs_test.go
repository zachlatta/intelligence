package web

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

func (f *endedRuns) browserCancel(id string) {
	f.t.Helper()
	if rec := call(f.t, f.h, http.MethodPost, "/api/workflow-runs/"+id+"/cancel", "{}", sameOriginFetch); rec.Code != http.StatusNoContent {
		f.t.Fatalf("cancel = %d %s", rec.Code, rec.Body)
	}
}

func TestDroppedRunsMixedMorning(t *testing.T) {
	t.Parallel()
	f := newEndedRuns(t)
	key := keyOf(t, f.h, "host-1")
	b, turn, _ := setupBotWithSession(t, f.h, key, "orchard", "Orchard", f.wf, []string{"launch"}, "7d")
	cancel := func(title, body string) {
		t.Helper()
		id := f.end(title, "queued", "")
		f.exec("UPDATE workflow_runs SET owner_bot_id=$2 WHERE id=$1", id, b.ID)
		if rec := call(t, anon(f.h), http.MethodPost, "/api/bot-turns/"+turn+"/runs/"+id+"/cancel", body, hostJSON(key)); rec.Code != http.StatusOK {
			t.Fatalf("%s cancel = %d %s", title, rec.Code, rec.Body)
		}
	}
	live := f.end("Grow apples", "waiting", "")
	done := f.end("Sort apples", "succeeded", "")
	cancel("Label crates", `{"dropped_because":"Out of labels"}`)
	cancel("Wash crates", `{"text":"Merged into run `+live+`"}`)
	cancel("Pack crates", "{}")
	for i := range 17 {
		cancel(fmt.Sprintf("Seed batch %d", i), `{"replaced_by":"`+live+`"}`)
		cancel(fmt.Sprintf("Sort batch %d", i), `{"finished_in":"`+done+`"}`)
	}
	for _, title := range []string{"Buy fruit", "Bake pie"} {
		f.browserCancel(f.end(title, "queued", ""))
	}
	f.look(f.srv.wf, f.at(2, "08:00"))
	got := f.notices()
	if len(got) != 1 || got[0].title != "3 dropped runs" || got[0].kind != "workflow_failed" {
		t.Fatalf("notices %+v", got)
	}
	wantAll(t, "push", got[0].body, "Label crates", "Out of labels", "Wash crates", "Pack crates")
	for _, s := range []string{"batch", "Buy fruit", "Bake pie", "Grow apples", "Sort apples"} {
		if strings.Contains(got[0].body, s) {
			t.Errorf("notice names %q: %s", s, got[0].body)
		}
	}
	page := f.page(got[0].url)
	first, rest, ok := strings.Cut(page, "Other ended runs")
	if !ok || strings.Count(rest, "batch") != 34 {
		t.Fatal("other runs missing")
	}
	wantAll(t, "dropped", first, "Dropped runs", "Label crates", "Wash crates", "Pack crates", "send a follow-up")
	wantAll(t, "rest", rest, "Buy fruit", "Bake pie", "You canceled it", "Finished in", "Sort apples", "Replaced by", "Grow apples")
	if n := countRows(t, f.d, `SELECT count(*) FROM workflow_run_events WHERE kind='cancel' AND agent_token_id IS NOT NULL AND (replaced_by IS NOT NULL OR finished_in IS NOT NULL OR dropped_because IS NOT NULL)`); n != 35 {
		t.Errorf("structured cancels = %d", n)
	}
}

func TestBrowserCancelAllowsOlderRequestFields(t *testing.T) {
	t.Parallel()
	f := newEndedRuns(t)
	id := f.end("Pick apples", "queued", "")
	path := "/api/workflow-runs/" + id + "/cancel"
	if r := call(t, f.h, http.MethodPost, path, `{"reason":"Stop","replaced_by":"bad"}`, sameOriginFetch); r.Code != http.StatusBadRequest {
		t.Fatalf("invalid replacement = %d %s", r.Code, r.Body)
	}
	if r := call(t, f.h, http.MethodPost, path, `{"reason":"Stop"}`, sameOriginFetch); r.Code != http.StatusNoContent {
		t.Fatalf("older client cancel = %d %s", r.Code, r.Body)
	}
}

func TestDroppedRunsRejectBadLinks(t *testing.T) {
	t.Parallel()
	f := newEndedRuns(t)
	_, _, foreign := otherAccount(t, f.h, f.d)
	self := f.end("Buy fruit", "queued", "")
	live := f.end("Grow apples", "running", "")
	_, key := issueAPIKey(t, f.h, f.wf, "orchard")
	for _, field := range []string{"replaced_by", "finished_in"} {
		for _, target := range []string{self, foreign, "11111111-1111-4111-8111-111111111111", "bogus"} {
			body := fmt.Sprintf(`{"%s":"%s"}`, field, target)
			if r := callAPI(t, f.h, http.MethodPost, "/api/workflow-api/runs/"+self+"/cancel", key, body); r.Code != http.StatusBadRequest {
				t.Fatalf("%s = %d %s", body, r.Code, r.Body)
			}
		}
	}
	for _, body := range []string{
		`{"finished_in":"` + live + `","replaced_by":"` + live + `"}`,
		`{"dropped_because":"Done","replaced_by":"` + live + `"}`,
		`{"dropped_because":" "}`,
		`{"dropped_because":"Out\u0000of labels"}`,
	} {
		if r := call(t, f.h, http.MethodPost, "/api/workflow-runs/"+self+"/cancel", body, sameOriginFetch); r.Code != http.StatusBadRequest {
			t.Fatalf("%s = %d", body, r.Code)
		}
	}
	if r := callAPI(t, f.h, http.MethodPost, "/api/workflow-api/runs/"+self+"/cancel", key, `{"finished_in":"`+live+`"}`); r.Code != http.StatusOK {
		t.Fatalf("valid cancel = %d %s", r.Code, r.Body)
	}
}

func TestDroppedRunsChainsAcrossMornings(t *testing.T) {
	t.Parallel()
	f := newEndedRuns(t)
	_, key := issueAPIKey(t, f.h, f.wf, "orchard")
	link := func(id, field, to string) {
		t.Helper()
		body := fmt.Sprintf(`{"%s":"%s"}`, field, to)
		if r := callAPI(t, f.h, http.MethodPost, "/api/workflow-api/runs/"+id+"/cancel", key, body); r.Code != http.StatusOK {
			t.Fatalf("cancel = %d %s", r.Code, r.Body)
		}
	}
	old := f.end("Find boxes", "failed", "Boxes missing")
	next := f.end("New attempt", "running", "")
	link(f.end("First attempt", "queued", ""), "replaced_by", next)
	f.look(f.srv.wf, f.at(1, "08:00"))
	if got := f.notices(); len(got) != 1 || got[0].title != "1 dropped run" || !strings.Contains(got[0].body, "Find boxes") {
		t.Fatalf("first morning %+v", got)
	}

	f.exec("UPDATE workflow_runs SET status='failed',error='No truck' WHERE id=$1", next)
	middle := f.end("Middle", "queued", "")
	link(middle, "finished_in", old)
	link(f.end("Collect fruit", "queued", ""), "replaced_by", middle)
	link(f.end("Deliver fruit", "queued", ""), "finished_in", old)
	a, b := f.end("Loop start", "running", ""), f.end("Loop end", "running", "")
	link(a, "replaced_by", b)
	link(b, "finished_in", a)
	link(f.end("Loop feeder", "queued", ""), "replaced_by", a)
	f.exec("UPDATE workflow_runs SET finished_at=now()-interval '1 day' WHERE id=$1", a)
	e := f.restarted()
	f.look(e, f.at(2, "08:00"))
	f.look(f.restarted(), f.at(2, "08:00").Add(time.Minute))
	f.look(e, f.at(3, "08:00"))
	got := f.notices()
	if len(got) != 2 || got[1].title != "3 dropped runs" {
		t.Fatalf("notices %+v", got)
	}
	wantAll(t, "push", got[1].body, "Find boxes", "New attempt", "Loop end")
	first, rest, _ := strings.Cut(f.page(got[1].url), "Other ended runs")
	wantAll(t, "dropped", first, "Find boxes", "New attempt", "Loop end")
	wantAll(t, "rest", rest, "Middle", "Collect fruit", "Deliver fruit", "Loop start", "Loop feeder")
	if strings.Contains(f.page(got[0].url), "Loop end") {
		t.Fatal("old digest changed")
	}
}

func TestDroppedRunsLeaveEarlierListsAlone(t *testing.T) {
	t.Parallel()
	f := newEndedRuns(t)
	id := f.end("Repair the cart", "canceled", "")
	f.exec("INSERT INTO ended_run_digests (account_id,day,checked_at) VALUES ($1,'2027-03-01',now())", f.acc)
	f.exec("INSERT INTO ended_run_digest_runs (account_id,day,run_id) VALUES ($1,'2027-03-01',$2)", f.acc, id)
	f.look(f.srv.wf, f.at(2, "08:00"))
	page := f.page("/ended-runs/2027-03-01")
	if len(f.notices()) != 0 || strings.Contains(page, "No dropped runs") || !strings.Contains(page, "Repair the cart") {
		t.Fatal("reclassified an old list")
	}
}

func (f *endedRuns) handOff(key, from, to string) {
	f.t.Helper()
	if r := callAPI(f.t, f.h, http.MethodPost, "/api/workflow-api/runs/"+from+"/cancel", key, `{"replaced_by":"`+to+`"}`); r.Code != http.StatusOK {
		f.t.Fatalf("handoff = %d %s", r.Code, r.Body)
	}
}

// A destination's old notice or owner stop cannot cover a newer handoff.
func TestDroppedRunsHandoffAfterNoticeOrOwnerStop(t *testing.T) {
	t.Parallel()
	f := newEndedRuns(t)
	_, key := issueAPIKey(t, f.h, f.wf, "orchard")
	owner := f.end("Stopped earlier", "running", "")
	f.browserCancel(owner)
	told := f.end("Failed earlier", "failed", "No tools")
	f.exec(`INSERT INTO notification_events (account_id, kind, conversation_id, conversation_title, title, body, url, created_at)
		VALUES ($1,'workflow_failed',$2,'T','T','B','/',now()-interval '1 hour')`, f.acc, "workflow-"+told)
	alerted := f.end("Alerted earlier", "failed", "No shovel")
	f.exec(`INSERT INTO workflow_run_failure_alerts (run_id, account_id, workflow_id, alert_sent_at)
		VALUES ($1, $2, $3, now()-interval '1 hour')`, alerted, f.acc, f.wf)
	f.look(f.restarted(), f.at(1, "08:00"))
	for _, target := range []string{owner, told, alerted, told} {
		f.handOff(key, f.end("New job", "running", ""), target)
	}
	f.look(f.srv.wf, f.at(2, "08:00"))
	got := f.notices()
	if len(got) != 1 || got[0].title != "3 dropped runs" {
		t.Fatalf("notices %+v", got)
	}
	wantAll(t, "push", got[0].body, "Stopped earlier", "Failed earlier", "Alerted earlier")
}

func TestDroppedRunsLiveFollowUpOverridesOldDestination(t *testing.T) {
	t.Parallel()
	f := newEndedRuns(t)
	_, key := issueAPIKey(t, f.h, f.wf, "orchard")
	old := f.end("Old failure", "failed", "Out of paper")
	f.look(f.srv.wf, f.at(1, "08:00"))
	source := f.end("Print labels", "running", "")
	f.handOff(key, source, old)
	live := f.end("New printer", "running", "")
	f.exec("UPDATE workflow_runs SET continued_run_id=$1 WHERE id=$2", source, live)
	f.look(f.srv.wf, f.at(2, "08:00"))
	if got := f.notices(); len(got) != 1 {
		t.Errorf("unexpected second notice %+v", got)
	}
	page := f.page("/ended-runs/2027-03-02")
	wantAll(t, "follow-up", page, "No dropped runs", `Replaced by <a href="/workflow-runs/`+live+`">New printer</a>`)

	// A new failure still counts on its own, even when the source has a successful retry.
	fresh := f.end("Separate failure", "failed", "No ink")
	source = f.end("Try the labels", "running", "")
	f.handOff(key, source, fresh)
	retry := f.end("Labels printed", "succeeded", "")
	f.exec("UPDATE workflow_runs SET retried_from_run_id=$1 WHERE id=$2", source, retry)
	f.look(f.srv.wf, f.at(3, "08:00"))
	if got := f.notices(); len(got) != 2 || got[1].title != "1 dropped run" || !strings.Contains(got[1].body, "Separate failure") {
		t.Fatalf("new destination %+v", got)
	}
	first, rest, _ := strings.Cut(f.page("/ended-runs/2027-03-03"), "Other ended runs")
	wantAll(t, "drop", first, "Separate failure")
	wantAll(t, "retry", rest, "Labels printed")
}

func TestDroppedRunsOwnerLoopStaysQuietUntilNewWork(t *testing.T) {
	t.Parallel()
	f := newEndedRuns(t)
	a, b := f.end("Pick apples", "running", ""), f.end("Pick pears", "running", "")
	for _, pair := range [][2]string{{a, b}, {b, a}} {
		if r := call(t, f.h, http.MethodPost, "/api/workflow-runs/"+pair[0]+"/cancel", `{"replaced_by":"`+pair[1]+`"}`, sameOriginFetch); r.Code != http.StatusNoContent {
			t.Fatalf("browser cancel = %d %s", r.Code, r.Body)
		}
	}
	f.look(f.srv.wf, f.at(1, "08:00"))
	if got := f.notices(); len(got) != 0 {
		t.Errorf("owner stops sent a notice %+v", got)
	}
	first, rest, _ := strings.Cut(f.page("/ended-runs/2027-03-01"), "Other ended runs")
	wantAll(t, "quiet morning", first, "No dropped runs")
	wantAll(t, "owner stops", rest, "Pick apples", "Pick pears")

	_, key := issueAPIKey(t, f.h, f.wf, "orchard")
	f.handOff(key, f.end("New order", "running", ""), a)
	f.look(f.restarted(), f.at(2, "08:00"))
	if got := f.notices(); len(got) != 1 || got[0].title != "1 dropped run" || !strings.Contains(got[0].body, "Pick pears") {
		t.Fatalf("later handoff %+v", got)
	}
}

func TestDroppedRunsCountLoopOnceAcrossHandoffs(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		feeders int
		want    string
	}{{0, "Alpha"}, {1, "Beta"}, {2, "Beta"}} {
		t.Run(fmt.Sprintf("feeders=%d", tc.feeders), func(t *testing.T) {
			f := newEndedRuns(t)
			_, key := issueAPIKey(t, f.h, f.wf, "orchard")
			a, b := f.end("Alpha", "running", ""), f.end("Beta", "running", "")
			f.handOff(key, a, b)
			if tc.feeders == 2 {
				f.handOff(key, f.end("Early feeder", "running", ""), b)
			}
			if r := call(t, f.h, http.MethodPost, "/api/workflow-runs/"+b+"/cancel", `{"replaced_by":"`+a+`"}`, sameOriginFetch); r.Code != http.StatusNoContent {
				t.Fatalf("browser cancel = %d %s", r.Code, r.Body)
			}
			// The owner stop covers Beta until more work enters the loop.
			if tc.feeders > 0 {
				f.handOff(key, f.end("Late feeder", "running", ""), a)
			}
			f.look(f.srv.wf, f.at(2, "08:00"))
			got := f.notices()
			if len(got) != 1 || got[0].title != "1 dropped run" || !strings.Contains(got[0].body, tc.want) {
				t.Fatalf("want only %s, got %+v", tc.want, got)
			}
		})
	}
}

func TestDroppedRunsBranchOutOfLoop(t *testing.T) {
	t.Parallel()
	f := newEndedRuns(t)
	_, key := issueAPIKey(t, f.h, f.wf, "orchard")
	old := f.end("Old failure", "failed", "No water")
	f.look(f.srv.wf, f.at(1, "08:00"))
	a, b := f.end("First", "running", ""), f.end("Second", "running", "")
	f.handOff(key, a, b)
	f.handOff(key, b, a)
	// Two branches meet at a live run. A newer failed branch must not hide it.
	left, right := f.end("Left", "canceled", ""), f.end("Right", "canceled", "")
	f.exec("UPDATE workflow_runs SET continued_run_id=$1 WHERE id=ANY($2::text[]::uuid[])", b, []string{left, right})
	live := f.end("Working", "waiting", "")
	f.exec("UPDATE workflow_runs SET continued_run_id=$1, retried_from_run_id=$2 WHERE id=$3", left, right, live)
	f.exec("UPDATE workflow_runs SET continued_run_id=$1, created_at=now()+interval '1 hour' WHERE id=$2", b, old)
	f.look(f.srv.wf, f.at(2, "08:00"))
	if got := f.notices(); len(got) != 1 {
		t.Fatalf("carried work %+v", got)
	}
	page := f.page("/ended-runs/2027-03-02")
	wantAll(t, "branch", page, "No dropped runs", "Working")
	if strings.Contains(page, old) {
		t.Error("linked the failed branch")
	}
}

func TestDroppedRunsQuietMorning(t *testing.T) {
	t.Parallel()
	f := newEndedRuns(t)
	owner := f.end("Owner stop", "running", "")
	told := f.end("Already told", "running", "")
	alerted := f.end("Phone alert", "running", "")
	_, key := issueAPIKey(t, f.h, f.wf, "orchard")
	for _, target := range []string{owner, told, alerted} {
		f.handOff(key, f.end("Handed off", "running", ""), target)
	}
	f.browserCancel(owner)
	f.exec("UPDATE workflow_runs SET status='failed', finished_at=now() WHERE id IN ($1,$2)", told, alerted)
	f.exec(`INSERT INTO notification_events (account_id, kind, conversation_id, conversation_title, title, body, url)
  VALUES ($1,'workflow_failed',$2,'T','T','B','/')`, f.acc, "workflow-"+told)
	f.exec(`INSERT INTO workflow_run_failure_alerts (run_id, account_id, workflow_id, alert_sent_at)
		VALUES ($1, $2, $3, now())`, alerted, f.acc, f.wf)
	retry := f.end("Try again", "failed", "Out of time")
	f.exec("UPDATE workflow_runs SET retried_from_run_id=$1 WHERE id=$2", retry, f.end("Retry", "succeeded", ""))
	f.look(f.srv.wf, f.at(2, "08:00"))
	if got := f.notices(); len(got) != 0 {
		t.Fatalf("unexpected push %+v", got)
	}
	page := f.page("/ended-runs/2027-03-02")
	if strings.Contains(page, "send a follow-up") {
		t.Fatal("prompted after owner cancel")
	}
	wantAll(t, "quiet page", page, "No dropped runs", "Other ended runs", "Owner stop", "Handed off", "Try again")
	// A later follow-up to the owner's stop passes through an alerted failure to a dropped cancel.
	f.exec("UPDATE workflow_runs SET continued_run_id = $1 WHERE id = $2", owner, told)
	f.exec("UPDATE workflow_runs SET retried_from_run_id=$1 WHERE id=$2", told, f.end("Last try", "canceled", ""))
	f.look(f.srv.wf, f.at(3, "08:00"))
	if got := f.notices(); len(got) != 1 || got[0].title != "1 dropped run" || !strings.Contains(got[0].body, "Last try") {
		t.Fatalf("follow-up %+v", got)
	}
}
