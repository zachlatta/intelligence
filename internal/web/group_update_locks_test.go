package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// tryLock runs a locking query in a transaction of its own that waits for nobody, and says whether
// every row it asked for was free.
func tryLock(t *testing.T, d dbtest.DB, query string, args ...any) bool {
	t.Helper()
	tx, err := d.Owner.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) }()
	_, err = tx.Exec(t.Context(), query, args...)
	var pg *pgconn.PgError
	if errors.As(err, &pg) && pg.Code == "55P03" { // lock_not_available
		return false
	}
	if err != nil {
		t.Fatal(err)
	}
	return true
}

func beginLocks(t *testing.T, d dbtest.DB) pgx.Tx {
	t.Helper()
	tx, err := d.Owner.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) })
	return tx
}

// approving approves group id in the background, and returns once it waits for a lock.
func (f *groupFixture) approving(id string) <-chan *httptest.ResponseRecorder {
	f.t.Helper()
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		done <- call(f.t, f.h, http.MethodPost, "/api/workflow-proposals/"+id+"/approve", `{}`, sameOriginFetch)
	}()
	waitForLockWaiters(f.t, f.d.Owner, 1)
	return done
}

// A decision about schedules has them locked while it waits for the account. Whoever holds a host's
// queue then may write a run that refers to one, for which Postgres locks it FOR KEY SHARE: that must
// not wait for the decision (workflow's lockQueue has the order).
func TestGroupUpdateScheduleLockLetsRunsReferToTheSchedule(t *testing.T) {
	t.Parallel()
	f := newGroupFixture(t, "schedule")
	id := f.proposeBoth()
	account := beginLocks(t, f.d)
	if _, err := account.Exec(t.Context(), `SELECT 1 FROM accounts WHERE id = $1 FOR NO KEY UPDATE`, f.h.acct.ID); err != nil {
		t.Fatal(err)
	}
	approved := f.approving(id)
	for i, name := range groupNames {
		if tryLock(t, f.d, `SELECT 1 FROM workflow_schedules WHERE id = $1 FOR NO KEY UPDATE NOWAIT`, f.ids[i]) {
			t.Errorf("%s is not locked: the decision could cross a firing of it", name)
		}
		if !tryLock(t, f.d, `SELECT 1 FROM workflow_schedules WHERE id = $1 FOR KEY SHARE NOWAIT`, f.ids[i]) {
			t.Errorf("a run cannot refer to %s while the decision has it locked", name)
		}
	}
	if err := account.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	if rec := <-approved; rec.Code != http.StatusOK {
		t.Fatalf("approve: %d %s", rec.Code, rec.Body)
	}
	f.want("approved", true)
}

// Saving workflows takes the queue locks of their hosts, for the runs it retries. A group takes all of
// them in name order whatever the order of its items, once it has every workflow it writes, model
// variants included.
func TestGroupUpdateTakesQueueLocksInNameOrder(t *testing.T) {
	t.Parallel()
	f := newGroupFixture(t, "workflow")
	keyOf(t, f.h, "host-2")
	needsExec(t, f.d, `UPDATE workflow_versions SET definition = jsonb_set(definition, '{host}', '"host-2"') WHERE workflow_id = $1`, f.ids[0])
	onHost2 := groupWorkflow(f.repos[0], "Do it.")
	onHost2.Host = "host-2"
	rec := call(t, f.h, http.MethodPost, "/api/workflows", variantBody(t, "Daily Digest again", onHost2, &f.ids[0]), sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create variant: %d %s", rec.Code, rec.Body)
	}
	var variant struct{ ID string }
	decodeBotBody(t, rec.Body.Bytes(), &variant)
	changed := groupWorkflow(f.repos[0], "Do it with care.")
	changed.Host = "host-2"
	first := f.item(0)
	first["workflow"] = workflow.WorkflowState{Name: groupNames[0], Definition: changed}
	id := f.propose(first, f.item(1)) // host-2's, then host-1's

	queueLock := `hashtextextended('workflow-queue/' || $1, 0)`
	queue := beginLocks(t, f.d)
	if _, err := queue.Exec(t.Context(), `SELECT pg_advisory_xact_lock(`+queueLock+`)`, "host-1"); err != nil {
		t.Fatal(err)
	}
	approved := f.approving(id)
	var free bool
	if err := queue.QueryRow(t.Context(), `SELECT pg_try_advisory_xact_lock(`+queueLock+`)`, "host-2").Scan(&free); err != nil {
		t.Fatal(err)
	}
	if !free {
		t.Error("the group has host-2's queue while it waits for host-1's: two of them, or a run's move, can deadlock")
	}
	if tryLock(t, f.d, `SELECT 1 FROM workflows WHERE id = $1 FOR NO KEY UPDATE NOWAIT`, variant.ID) {
		t.Error("the group waits for a queue without the variant it goes on to write")
	}
	if err := queue.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	if rec := <-approved; rec.Code != http.StatusOK {
		t.Fatalf("approve: %d %s", rec.Code, rec.Body)
	}
	f.want("approved", true)
}

// asking asks about proposal id in the background, and returns once that is answered or waits for a lock
// beside the others already waiting.
func (f *groupFixture) asking(id string, others int) (done <-chan int, waits bool) {
	f.t.Helper()
	code := make(chan int, 1)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		code <- call(f.t, f.h, http.MethodPost, "/api/workflow-proposals/"+id+"/comments", `{"text":"Why both?"}`, sameOriginFetch).Code
	}()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-finished:
			return code, false
		case <-tick.C:
			if needsValue[int](f.t, f.d, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`) > others {
				return code, true
			}
		}
	}
}

// A replacement locks the workflows and then the proposal it replaces. A question locks the proposal, so
// it must not go on to wait for a workflow: each would wait for the other.
func TestGroupUpdateQuestionDoesNotDeadlockWithAReplacement(t *testing.T) {
	t.Parallel()
	f := newGroupFixture(t, "workflow")
	id := f.proposeBoth()
	replacement := f.request(f.item(0), f.item(1))
	replacement["replacesId"] = id
	second := beginLocks(t, f.d)
	if _, err := second.Exec(t.Context(), `SELECT 1 FROM workflows WHERE id = $1 FOR NO KEY UPDATE`, f.ids[1]); err != nil {
		t.Fatal(err)
	}
	replaced := make(chan int, 1)
	go func() { replaced <- f.post(replacement).Code }()
	waitForLockWaiters(t, f.d.Owner, 1) // it has the first workflow, and waits for the second
	asked, _ := f.asking(id, 1)
	if err := second.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	if r, q := <-replaced, <-asked; r != http.StatusCreated || q != http.StatusCreated {
		t.Errorf("replacement %d, question %d, want 201 of both", r, q)
	}
}

// So a question waits for no workflow, of a group of schedules either.
func TestGroupUpdateQuestionWaitsForNoWorkflow(t *testing.T) {
	t.Parallel()
	eachGroupKind(t, func(t *testing.T, f *groupFixture) {
		id := f.proposeBoth()
		all := beginLocks(t, f.d)
		if _, err := all.Exec(t.Context(), `SELECT 1 FROM workflows FOR NO KEY UPDATE`); err != nil {
			t.Fatal(err)
		}
		asked, waits := f.asking(id, 0)
		if waits {
			t.Error("the question waits for a lock")
		}
		if err := all.Rollback(t.Context()); err != nil {
			t.Fatal(err)
		}
		if code := <-asked; code != http.StatusCreated {
			t.Errorf("question: %d, want 201", code)
		}
	})
}

const lockWorkflowSQL = `SELECT 1 FROM workflows WHERE id = $1 FOR NO KEY UPDATE`

// descending is the fixture's two ids with the lower one first, and a request that names the higher one first.
func (f *groupFixture) descending() (low, high string, request map[string]any) {
	f.t.Helper()
	l, h := 0, 1
	if f.ids[0] > f.ids[1] {
		l, h = 1, 0
	}
	return f.ids[l], f.ids[h], f.request(f.item(h), f.item(l))
}

// filing reads what the check before a bot files request reads.
func (f *groupFixture) filing(tx pgx.Tx, request map[string]any) error {
	f.t.Helper()
	raw, err := json.Marshal(request)
	if err != nil {
		f.t.Fatal(err)
	}
	var r workflow.ProposalRequest
	if err := json.Unmarshal(raw, &r); err != nil {
		f.t.Fatal(err)
	}
	_, err = workflow.ReadFiling(f.t.Context(), tx, f.h.acct.ID, "", r, nil, time.Now())
	return err
}

// Whatever order its items are in, whoever files or decides a group waits for the lowest id with none of the others
// locked.
func TestGroupUpdateLocksItsItemsInIDOrder(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ kind, action string }{
		{"workflow", "file"}, {"workflow", "approve"}, {"workflow", "undo"}, {"workflow", "reopen"},
		{"schedule", "approve"}, {"schedule", "undo"},
	} {
		t.Run(c.kind+" "+c.action, func(t *testing.T) {
			t.Parallel()
			f := newGroupFixture(t, c.kind)
			low, high, request := f.descending()
			do := func() *httptest.ResponseRecorder { return f.post(request) }
			want := http.StatusCreated
			if c.action != "file" {
				var filed struct{ ID string }
				decodeBotBody(t, f.post(request).Body.Bytes(), &filed)
				if first := map[string]string{"undo": "approve", "reopen": "reject"}[c.action]; first != "" {
					if rec := f.decide(filed.ID, first); rec.Code != http.StatusOK {
						t.Fatalf("%s: %d %s", first, rec.Code, rec.Body)
					}
				}
				do, want = func() *httptest.ResponseRecorder { return f.decide(filed.ID, c.action) }, http.StatusOK
			}
			lock := `SELECT 1 FROM ` + map[string]string{"workflow": "workflows", "schedule": "workflow_schedules"}[c.kind] + ` WHERE id = $1 FOR NO KEY UPDATE`
			held := beginLocks(t, f.d)
			if _, err := held.Exec(t.Context(), lock, low); err != nil {
				t.Fatal(err)
			}
			done := make(chan *httptest.ResponseRecorder, 1)
			go func() { done <- do() }()
			waitForLockWaiters(t, f.d.Owner, 1)
			if !tryLock(t, f.d, lock+` NOWAIT`, high) {
				t.Error("it has the higher id while it waits for the lower one")
			}
			if err := held.Rollback(t.Context()); err != nil {
				t.Fatal(err)
			}
			if rec := <-done; rec.Code != want {
				t.Errorf("%d %s, want %d", rec.Code, rec.Body, want)
			}
		})
	}
}

// A decision has a variant that is saved with its source in the same order.
func TestGroupUpdateLocksAVariantInIDOrderWithItsSource(t *testing.T) {
	t.Parallel()
	f := newGroupFixture(t, "workflow")
	source, variant := f.ids[0], ""
	for i := 0; variant == "" || variant > source; i++ { // ids are random
		if i == 40 {
			t.Skip("no variant with an id below its source's in 40")
		}
		rec := call(t, f.h, http.MethodPost, "/api/workflows", variantBody(t, fmt.Sprintf("Variant %d", i), groupWorkflow(f.repos[0], "Do it."), &source), sameOriginFetch)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create variant: %d %s", rec.Code, rec.Body)
		}
		var made struct{ ID string }
		decodeBotBody(t, rec.Body.Bytes(), &made)
		variant = made.ID
	}
	// The check before a bot files a change of the variant has the variant locked, and waits for no source: whoever
	// saves that has it locked and waits for its variants.
	saving, check := beginLocks(t, f.d), beginLocks(t, f.d)
	for tx, query := range map[pgx.Tx]string{saving: `SELECT 1 FROM workflows WHERE id = '` + source + `' FOR NO KEY UPDATE`, check: `SET LOCAL lock_timeout = '2s'`} {
		if _, err := tx.Exec(t.Context(), query); err != nil {
			t.Fatal(err)
		}
	}
	renamed := map[string]any{"workflowId": variant, "baseVersion": 1, "workflow": json.RawMessage(wfBody(t, "Renamed", groupWorkflow(f.repos[0], "Do it.")))}
	if err := f.filing(check, f.request(renamed)); err != nil {
		t.Errorf("the check of a variant whose source is being saved: %v", err)
	}
	for _, tx := range []pgx.Tx{saving, check} {
		if err := tx.Rollback(t.Context()); err != nil {
			t.Fatal(err)
		}
	}

	id := f.propose(f.item(0))
	held := beginLocks(t, f.d)
	if _, err := held.Exec(t.Context(), lockWorkflowSQL, variant); err != nil {
		t.Fatal(err)
	}
	approved := f.approving(id)
	if !tryLock(t, f.d, lockWorkflowSQL+` NOWAIT`, source) {
		t.Error("the decision has the source while it waits for a variant with a lower id")
	}
	if err := held.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	if rec := <-approved; rec.Code != http.StatusOK {
		t.Fatalf("approve: %d %s", rec.Code, rec.Body)
	}
}

// The check before a bot files reads without the account's lock, beside a decision.
func TestGroupUpdateFilingCheckDoesNotDeadlockWithADecision(t *testing.T) {
	t.Parallel()
	f := newGroupFixture(t, "workflow")
	low, _, request := f.descending()
	var filed struct{ ID string }
	decodeBotBody(t, f.post(request).Body.Bytes(), &filed)
	check := beginLocks(t, f.d)
	if _, err := check.Exec(t.Context(), lockWorkflowSQL, low); err != nil {
		t.Fatal(err)
	}
	approved := f.approving(filed.ID)
	if err := f.filing(check, request); err != nil {
		t.Errorf("the check: %v", err)
	}
	if err := check.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	if rec := <-approved; rec.Code != http.StatusOK {
		t.Errorf("approve: %d %s", rec.Code, rec.Body)
	}
}

// Without the account's lock it can also meet a save of one workflow, which has its variants in the order they were
// made: so it waits for each workflow with no other locked.
func TestGroupUpdateFilingCheckHoldsOneWorkflowAtATime(t *testing.T) {
	t.Parallel()
	f := newGroupFixture(t, "workflow")
	_, _, request := f.descending()
	for i, waitsFor := range f.ids {
		held, check := beginLocks(t, f.d), beginLocks(t, f.d)
		if _, err := held.Exec(t.Context(), lockWorkflowSQL, waitsFor); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- f.filing(check, request) }()
		waitForLockWaiters(t, f.d.Owner, 1)
		if !tryLock(t, f.d, lockWorkflowSQL+` NOWAIT`, f.ids[1-i]) {
			t.Error("the check has one workflow while it waits for another")
		}
		if err := held.Rollback(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Error(err)
		}
		if err := check.Rollback(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
}

// A check that waited for a save sees what was saved.
func TestGroupUpdateFilingCheckSeesTheSaveItWaitedFor(t *testing.T) {
	t.Parallel()
	f := newGroupFixture(t, "workflow")
	low, _, request := f.descending()
	save, check := beginLocks(t, f.d), beginLocks(t, f.d)
	for _, query := range []string{
		`UPDATE workflows SET version = 2 WHERE id = $1`,
		`INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at)
			SELECT workflow_id, 2, account_id, definition, created_at FROM workflow_versions WHERE workflow_id = $1 AND version = 1`,
	} {
		if _, err := save.Exec(t.Context(), query, low); err != nil {
			t.Fatal(err)
		}
	}
	done := make(chan error, 1)
	go func() { done <- f.filing(check, request) }()
	waitForLockWaiters(t, f.d.Owner, 1)
	if err := save.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err == nil || !strings.Contains(err.Error(), "workflow changed") {
		t.Errorf("the check = %v, want that the workflow changed", err)
	}
}
