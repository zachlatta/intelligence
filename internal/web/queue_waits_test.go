package web

import (
	"net/http"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
)

// queueWait reads run's row of workflow_run_queue_waits through the account's SQL API.
func queueWait(t *testing.T, h http.Handler, run string) (since time.Time, began bool) {
	t.Helper()
	code, r := sqlPost(t, h, q(`SELECT waiting_since, began FROM workflow_run_queue_waits WHERE run_id = '`+run+`'`))
	if code != http.StatusOK || len(r.Rows) != 1 {
		t.Fatalf("wait of %s: %d %+v", run, code, r)
	}
	since, err := time.Parse(time.RFC3339, r.Rows[0][0].(string))
	if err != nil {
		t.Fatal(err)
	}
	return since, r.Rows[0][1].(bool)
}

// A wait counts from when the run was queued, not from when it was made or asked its question, and
// from its move when it came from another host.
func TestAQueueWaitCountsFromWhenItBegan(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	clock := &fakeClock{t: time.Now().UTC().Truncate(time.Minute)}
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.Now = clock.Now; c.QueueInterval = time.Hour })
	b := sendReport(t, h, wfReport())
	wf := fixedWorkflow(t, h)
	asked := askingRun(t, h, b, wf, "orch-1")

	clock.Add(3 * time.Hour)
	rawMinute(t, d, clock.Now(), 97, 100*gib, 70*gib)
	fresh := startRun(t, h, wf, "never started")
	freshAt := clock.Now()
	if since, began := queueWait(t, h, fresh); !since.Equal(freshAt) || began {
		t.Errorf("a new run waits since %v (began %v), want %v and not begun", since, began, freshAt)
	}
	clock.Add(time.Minute)
	if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+asked+"/reply", `{"text":"Change the title."}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("reply = %d %s", rec.Code, rec.Body)
	}
	if since, began := queueWait(t, h, asked); !since.Equal(clock.Now()) || !began {
		t.Errorf("an answered run waits since %v (began %v), want its answer at %v and begun", since, began, clock.Now())
	}
	clock.Add(time.Minute)
	if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET moved_at = $2 WHERE id = $1`, fresh, clock.Now()); err != nil {
		t.Fatal(err)
	}
	if since, _ := queueWait(t, h, fresh); !since.Equal(clock.Now()) {
		t.Errorf("a moved run waits since %v, want its move at %v", since, clock.Now())
	}
}
