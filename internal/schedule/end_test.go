package schedule

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/runcreds"
)

// containerRun makes schedule id's newest run a live V2 run on host-1, in a container with a run
// credential, and returns who it is to EndFromRun.
func (f *fixture) containerRun(id string) RunCaller {
	f.t.Helper()
	var run string
	if err := f.pool.QueryRow(f.ctx, `SELECT run_id::text FROM workflow_schedule_firings WHERE schedule_id = $1 AND run_id IS NOT NULL ORDER BY id DESC LIMIT 1`, id).Scan(&run); err != nil {
		f.t.Fatal(err)
	}
	f.exec(`UPDATE workflow_runs SET runtime = 'container', host = 'host-1', status = 'running' WHERE id = $1`, run)
	c := RunCaller{RunID: run, Host: "host-1", ContainerID: "ir-" + run[:8] + "-g0"}
	_, cred, err := (&runcreds.Store{DB: f.pool}).Mint(f.ctx, runcreds.MintRequest{AccountID: f.account, Host: c.Host,
		Owner: runcreds.Owner{RunID: run}, ContainerID: c.ContainerID})
	if err != nil {
		f.t.Fatal(err)
	}
	c.CredentialID = cred.ID
	f.exec(`INSERT INTO run_containers (run_id, account_id, host, container_id, generation, phase) VALUES ($1, $2, $3, $4, 0, 'ready')`,
		run, f.account, c.Host, c.ContainerID)
	return c
}

func (f *fixture) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.pool.Exec(f.ctx, sql, args...); err != nil {
		f.t.Fatalf("%s: %v", sql, err)
	}
}

func (f *fixture) hour() {
	f.t.Helper()
	f.clock.Set(f.clock.Now().Add(time.Hour))
	f.tick()
}

func (f *fixture) count(sql string, args ...any) int {
	f.t.Helper()
	var n int
	if err := f.pool.QueryRow(f.ctx, sql, args...).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

func wantCode(t *testing.T, err error, code string) {
	t.Helper()
	var e *Error
	if !errors.As(err, &e) || e.Code != code {
		t.Fatalf("err = %v, want code %s", err, code)
	}
}

// The version counts what the owner approves, not what the scheduler does.
func TestRevisionCountsChangesNotFirings(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	id := f.create(browser, Spec{Every: "1h"})
	at := func(want int, what string) {
		t.Helper()
		if got := f.get(id).Revision; got != want {
			t.Fatalf("after %s: revision %d, want %d", what, got, want)
		}
	}
	f.hour()
	at(1, "a firing")
	steps := []struct {
		what string
		do   func() error
	}{
		{"an edit", func() error { return f.svc.Update(f.ctx, f.account, browser, id, Patch{Input: ptr("Else.")}) }},
		{"allowing its runs to end it", func() error { return f.svc.Update(f.ctx, f.account, browser, id, Patch{RunsMayEnd: ptr(true)}) }},
		{"a pause", func() error { return f.svc.Pause(f.ctx, f.account, browser, id) }},
		{"a resume", func() error { return f.svc.Resume(f.ctx, f.account, browser, id, nil) }},
		{"a host's edit", func() error { return f.svc.Update(f.ctx, f.account, agent, id, Patch{Name: ptr("New")}) }},
		{"an approval", func() error { return f.svc.Approve(f.ctx, f.account, browser, id) }},
		// A server from before versions writes the row without knowing the column.
		{"an older server's edit", func() error {
			_, err := f.pool.Exec(f.ctx, `UPDATE workflow_schedules SET input = 'Old server', revision = 1 WHERE id = $1`, id)
			return err
		}},
	}
	for i, s := range steps {
		if err := s.do(); err != nil {
			t.Fatalf("%s: %v", s.what, err)
		}
		at(i+2, s.what)
	}
	f.exec(`UPDATE workflow_schedules SET status = 'ended', ended_at = now(), next_fire_at = NULL WHERE id = $1`, id)
	at(len(steps)+1, "an end")
}

// Another model group is a new version; one a host key asks for is not until it is approved.
func TestRevisionCountsModelGroups(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.exec(`INSERT INTO model_groups (account_id, name, token) VALUES ($1, 'Everyday', 'everyday_model'), ($1, 'Best', 'best_model')`, f.account)
	id := f.create(browser, Spec{Every: "1h", RunsMayEnd: true})
	for _, s := range []struct {
		what string
		do   func() error
		want int
	}{
		{"the owner's change", func() error {
			return f.svc.Update(f.ctx, f.account, browser, id, Patch{ModelGroup: ptr("everyday_model")})
		}, 2},
		{"a host's request", func() error { return f.svc.Update(f.ctx, f.account, agent, id, Patch{ModelGroup: ptr("best_model")}) }, 2},
		{"its approval", func() error { return f.svc.Approve(f.ctx, f.account, browser, id) }, 3},
	} {
		if err := s.do(); err != nil {
			t.Fatalf("%s: %v", s.what, err)
		}
		if got := f.get(id); got.Revision != s.want || !got.RunsMayEnd {
			t.Fatalf("after %s: revision %d (runs may end %t), want %d", s.what, got.Revision, got.RunsMayEnd, s.want)
		}
	}
}

// A host key may ask for the permission; it takes effect only with the owner's approval.
func TestRunsMayEndWaitsForApproval(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	id := f.create(browser, Spec{Every: "1h"})
	if err := f.svc.Update(f.ctx, f.account, agent, id, Patch{RunsMayEnd: ptr(true)}); err != nil {
		t.Fatal(err)
	}
	if s := f.get(id); s.Status != StatusPendingApproval || s.ApprovedAt != nil || !s.RunsMayEnd {
		t.Fatalf("a host's change of the permission: %+v", s)
	}
	wantStatus(t, f.svc.Resume(f.ctx, f.account, agent, id, nil), 403)
	f.hour()
	if f.runs(id) != 0 {
		t.Fatal("it fired before approval")
	}
}

// Each piece of evidence, missing or wrong, refuses the end and leaves the schedule as it was.
func TestEndNeedsAllItsEvidence(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	for _, tc := range []struct{ name, code, sql string }{
		{"no firing", "no_firing", `DELETE FROM workflow_schedule_firings WHERE run_id = $1`},
		{"two firings", "no_firing", `INSERT INTO workflow_schedule_firings (schedule_id, account_id, slot, kind, outcome, run_id, schedule_revision)
			SELECT schedule_id, account_id, slot + interval '1 minute', kind, outcome, run_id, schedule_revision FROM workflow_schedule_firings WHERE run_id = $1`},
		{"a firing from before versions", "unknown_version", `UPDATE workflow_schedule_firings SET schedule_revision = NULL WHERE run_id = $1`},
		{"never approved", "schedule_changed", `UPDATE workflow_schedules SET approved_at = NULL WHERE id = (SELECT schedule_id FROM workflow_runs WHERE id = $1)`},
		{"run queued again", "run_not_live", `UPDATE workflow_runs SET status = 'queued', host = '' WHERE id = $1`},
		{"run on another host", "run_not_live", `UPDATE workflow_runs SET host = 'host-2' WHERE id = $1`},
		{"run over", "run_not_live", `UPDATE workflow_runs SET status = 'succeeded' WHERE id = $1`},
		{"credential revoked", "stale_container", `UPDATE run_credentials SET revoked_at = now(), revoke_reason = 'manual' WHERE run_id = $1`},
		{"credential suspended", "stale_container", `UPDATE run_credentials SET suspended_at = now() WHERE run_id = $1`},
		{"container gone", "stale_container", `UPDATE run_containers SET phase = 'removed' WHERE run_id = $1`},
		{"no container on record", "stale_container", `DELETE FROM run_containers WHERE run_id = $1`},
		{"a newer container", "stale_container", `UPDATE run_containers SET generation = 1 WHERE run_id = $1`},
	} {
		id := f.create(browser, Spec{Name: tc.name, Every: "1h", RunsMayEnd: true})
		f.hour()
		c := f.containerRun(id)
		f.exec(tc.sql, c.RunID)
		_, err := f.svc.EndFromRun(f.ctx, f.account, c, id, "")
		wantCode(t, err, tc.code)
		if s := f.get(id); s.Status != StatusActive || s.NextFireAt == nil {
			t.Fatalf("%s: %+v", tc.name, s)
		}
		f.exec(`UPDATE workflow_schedules SET status = 'ended' WHERE id = $1`, id)
	}
	// Another account's name for the run reaches nothing, and records nothing of this account's.
	id := f.create(browser, Spec{Every: "1h", RunsMayEnd: true})
	f.hour()
	_, err := f.svc.EndFromRun(f.ctx, f.other, f.containerRun(id), id, "")
	wantCode(t, err, "no_run")
	if s := f.get(id); s.Status != StatusActive {
		t.Fatalf("another account ended it: %+v", s)
	}
	// A why with a credential in it is refused, not stored.
	_, err = f.svc.EndFromRun(f.ctx, f.account, f.callerOf(id), id, "igt_"+strings.Repeat("a", 43))
	wantStatus(t, err, 400)
}

func (f *fixture) callerOf(id string) RunCaller {
	f.t.Helper()
	var c RunCaller
	if err := f.pool.QueryRow(f.ctx, `SELECT k.run_id::text, k.host, k.container_id, k.generation, k.id::text FROM run_credentials k
		JOIN workflow_runs r ON r.id = k.run_id WHERE r.schedule_id = $1 AND k.revoked_at IS NULL`, id).Scan(&c.RunID, &c.Host, &c.ContainerID, &c.Generation, &c.CredentialID); err != nil {
		f.t.Fatal(err)
	}
	return c
}

// Many deliveries of one request while many servers tick a due slot: whichever comes first, the
// schedule ends once, the slot starts at most one run, and none fires after.
func TestEndRacesTicksAndItself(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	for _, overlap := range []string{OverlapSkip, OverlapQueue, OverlapAllow, OverlapAllow} {
		id := f.create(browser, Spec{Every: "1h", RunsMayEnd: true, Overlap: overlap})
		f.hour()
		c := f.containerRun(id)
		f.clock.Set(f.clock.Now().Add(time.Hour)) // the next slot is due now
		start := make(chan struct{})
		var wg sync.WaitGroup
		results := make([]EndResult, 6)
		for i := range results {
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				var err error
				if results[i], err = f.svc.EndFromRun(f.ctx, f.account, c, id, "done"); err != nil {
					t.Errorf("end: %v", err)
				}
			}()
			go func() {
				defer wg.Done()
				<-start
				if err := f.svc.Tick(f.ctx); err != nil {
					t.Errorf("tick: %v", err)
				}
			}()
		}
		close(start)
		wg.Wait()
		first := 0
		for _, r := range results {
			if r.Outcome != EndOutcomeEnded {
				t.Fatalf("%s: outcome %+v", overlap, r)
			}
			if !r.Repeated {
				first++
			}
		}
		if s := f.get(id); first != 1 || s.Status != StatusEnded || s.NextFireAt != nil {
			t.Fatalf("%s: ended %d times: %+v", overlap, first, s)
		}
		if n := f.count(`SELECT attempts FROM workflow_schedule_end_requests WHERE run_id = $1 AND outcome = 'ended'`, c.RunID); n != len(results) {
			t.Fatalf("%s: %d attempts recorded", overlap, n)
		}
		firings, runs := len(f.firings(id)), f.runs(id)
		if firings > 2 || runs > firings {
			t.Fatalf("%s: %d firings, %d runs", overlap, firings, runs)
		}
		f.hour()
		f.hour()
		if len(f.firings(id)) != firings || f.runs(id) != runs {
			t.Fatalf("%s: it fired after its end", overlap)
		}
	}
}

// A slot that fired just before the end keeps its run, and the answer and the audit name it.
func TestEndAfterTheNextSlotFired(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	id := f.create(browser, Spec{Every: "1h", RunsMayEnd: true, Overlap: OverlapQueue})
	f.hour()
	c := f.containerRun(id)
	f.hour()
	res, err := f.svc.EndFromRun(f.ctx, f.account, c, id, "")
	if err != nil {
		t.Fatal(err)
	}
	later := f.firings(id)[1].run
	if later == "" || !strings.Contains(res.Message, later) ||
		f.count(`SELECT count(*) FROM workflow_schedule_end_requests WHERE run_id = $1 AND reason LIKE '%' || $2 || '%'`, c.RunID, later) != 1 {
		t.Fatalf("the later run %q is not named: %s", later, res.Message)
	}
	if n := f.count(`SELECT count(*) FROM workflow_runs WHERE id = $1 AND status = 'waiting_dependency'`, later); n != 1 {
		t.Fatal("the later run did not stay queued")
	}
}

// When any part of the end fails, all of it is undone: the schedule goes on firing, and asking
// again works.
func TestEndRollsBackWhole(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	id := f.create(browser, Spec{Every: "1h", RunsMayEnd: true})
	f.hour()
	c := f.containerRun(id)
	f.exec(`CREATE FUNCTION fail_end() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'disk full'; END $$`)
	f.exec(`CREATE TRIGGER fail_end BEFORE INSERT ON workflow_run_events FOR EACH ROW WHEN (NEW.kind = 'schedule_ended') EXECUTE FUNCTION fail_end()`)
	if _, err := f.svc.EndFromRun(f.ctx, f.account, c, id, ""); err == nil {
		t.Fatal("the end succeeded without its event")
	}
	if s := f.get(id); s.Status != StatusActive || s.NextFireAt == nil || s.EndReason != "" {
		t.Fatalf("after a failed end: %+v", s)
	}
	if n := f.count(`SELECT count(*) FROM workflow_schedule_end_requests WHERE run_id = $1`, c.RunID); n != 0 {
		t.Fatal("the failed end left a record that it ended")
	}
	f.exec(`DROP TRIGGER fail_end ON workflow_run_events`)
	f.hour()
	if fs := f.firings(id); len(fs) != 2 || fs[1].outcome != "skipped" {
		t.Fatalf("the schedule did not go on: %+v", fs)
	}
	if res, err := f.svc.EndFromRun(f.ctx, f.account, c, id, ""); err != nil || res.Repeated {
		t.Fatalf("asking again: %+v %v", res, err)
	}
}

// Ended some other way there is nothing to do; resumed by the owner, the run that ended it may not
// end it again.
func TestEndOfAnEndedAndAResumedSchedule(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	last := f.create(browser, Spec{Every: "1h", RunsMayEnd: true, MaxRuns: ptr(1)})
	id := f.create(browser, Spec{Every: "1h", RunsMayEnd: true})
	f.hour()
	res, err := f.svc.EndFromRun(f.ctx, f.account, f.containerRun(last), last, "")
	if err != nil || res.Outcome != EndOutcomeAlready || !strings.Contains(f.get(last).EndReason, "maxRuns") {
		t.Fatalf("the last run of a bounded schedule: %+v %v", res, err)
	}
	c := f.containerRun(id)
	if _, err := f.svc.EndFromRun(f.ctx, f.account, c, id, ""); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.Resume(f.ctx, f.account, browser, id, nil); err != nil {
		t.Fatal(err)
	}
	_, err = f.svc.EndFromRun(f.ctx, f.account, c, id, "")
	wantCode(t, err, "schedule_changed")
	if s := f.get(id); s.Status != StatusActive {
		t.Fatalf("a replay ended a resumed schedule: %+v", s)
	}
}

// A queued start waits for the account before it takes the workflow, the order a workflow's edit
// takes them in, so the two cannot deadlock.
func TestQueuedStartLocksTheAccountFirst(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	id := f.create(browser, Spec{Every: "1h", Overlap: OverlapQueue})
	f.hour()
	f.clock.Set(f.clock.Now().Add(time.Hour)) // the next slot is due, behind the first run

	edit, err := f.pool.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = edit.Rollback(f.ctx) }()
	if _, err := edit.Exec(f.ctx, `SELECT id FROM accounts WHERE id = $1 FOR NO KEY UPDATE`, f.account); err != nil {
		t.Fatal(err)
	}
	ticked := make(chan error, 1)
	go func() { ticked <- f.svc.Tick(f.ctx) }()
	deadline := time.Now().Add(20 * time.Second)
	for f.count(`SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the start never waited for the account")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := edit.Exec(f.ctx, `SELECT id FROM workflows WHERE id = $1 FOR UPDATE NOWAIT`, f.workflow); err != nil {
		t.Fatalf("the start holds the workflow while it waits for the account: %v", err)
	}
	if err := edit.Rollback(f.ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-ticked; err != nil {
		t.Fatal(err)
	}
	if n := f.runs(id); n != 2 {
		t.Fatalf("%d runs, want the queued one too", n)
	}
}
