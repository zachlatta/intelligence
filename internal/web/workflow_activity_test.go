package web

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

func TestRunActivityAPIAndDisplay(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.QueueInterval = time.Hour })
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	run := startRun(t, h, createWorkflow(t, h, workflow.Starting), "Test activity")
	unchangedQuery := q("SELECT (to_jsonb(r)-'current_activity'-'activity_updated_at'-'activity_eta'-'activity_eta_estimated'-'activity_waiting_on'-'updated_at')::text FROM workflow_runs r WHERE id='" + run + "'")
	_, before := sqlPost(t, h, unchangedQuery)
	const line = "Holding in the airline chat queue."
	for _, body := range []map[string]string{
		{"move": "status"}, {"move": "status", "now": "two\nlines"},
		{"move": "status", "now": strings.Repeat("x", 281)},
		{"move": "status", "now": line, "eta": "tomorrow"},
	} {
		if code, msg := move(t, h, key, run, body); code != 400 {
			t.Fatalf("invalid: %d %s", code, msg)
		}
	}
	body := map[string]string{"move": "status", "now": line, "eta": "2026-12-01T22:00:00Z"}
	if code, _ := move(t, h, "", run, body); code != http.StatusUnauthorized {
		t.Fatal(code)
	}
	if code, _ := move(t, h, keyOf(t, h, "host-2"), run, body); code != 404 {
		t.Fatal(code)
	}
	if code, msg := move(t, h, key, run, body); code != 200 {
		t.Fatalf("status: %d %s", code, msg)
	}
	_, after := sqlPost(t, h, unchangedQuery)
	if len(before.Rows) != 1 || len(after.Rows) != 1 || before.Rows[0][0] != after.Rows[0][0] {
		t.Fatal("status changed run lifecycle")
	}
	code, result := sqlPost(t, h, q("SELECT current_activity, activity_updated_at IS NOT NULL, activity_eta IS NOT NULL FROM workflow_runs WHERE id='"+run+"'"))
	if code != 200 || len(result.Rows) != 1 || result.Rows[0][0] != line || result.Rows[0][1] != true || result.Rows[0][2] != true {
		t.Fatalf("SQL: %+v", result)
	}
	_, events := sqlPost(t, h, q("SELECT text FROM workflow_run_events WHERE run_id='"+run+"' AND kind='status'"))
	if len(events.Rows) != 1 || !strings.Contains(events.Rows[0][0].(string), line) || !strings.Contains(events.Rows[0][0].(string), "2026-12-01") {
		t.Fatalf("events: %+v", events)
	}
	for _, path := range []string{"/workflows", "/workflow-runs/" + run} {
		page := get(t, h, path, nil).Body.String()
		if !strings.Contains(page, line) || !strings.Contains(page, "ETA") || !strings.Contains(page, "Updated") || strings.Contains(page, "Stale · Updated") {
			t.Fatalf("missing fresh activity on %s", path)
		}
		// the ETA shows in the viewer's zone, not the server's
		if !strings.Contains(page, `ETA <time datetime="2026-12-01T22:00:00Z" data-format="minute"`) || !strings.Contains(page, `/localtime.js`) || strings.Contains(page, "const localTimes") {
			t.Fatalf("ETA not localized on %s", path)
		}
		if path == "/workflows" && (!strings.Contains(page, `class="table runs-table"`) || strings.Contains(page, ".runs-table tr:first-child")) {
			t.Fatal("paged runs must retain activity on the first row on phones")
		}
	}

	if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET current_activity='Legacy progress since 23:00 EST' WHERE id=$1`, run); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/workflows", "/workflow-runs/" + run} {
		page := get(t, h, path, nil).Body.String()
		if !strings.Contains(page, ">Legacy progress</div>") {
			t.Fatal("legacy time not stripped", path)
		}
	}
	if _, err := d.Owner.Exec(t.Context(), "UPDATE workflow_runs SET activity_updated_at=now()-interval '31 minutes',status='waiting' WHERE id=$1", run); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/workflows", "/workflow-runs/" + run} {
		if !strings.Contains(get(t, h, path, nil).Body.String(), "Stale · Updated") {
			t.Fatal("missing stale activity", path)
		}
	}
	delete(body, "eta")
	if code, msg := move(t, h, key, run, body); code != 200 {
		t.Fatalf("waiting update: %d %s", code, msg)
	}
	_, result = sqlPost(t, h, q("SELECT activity_eta FROM workflow_runs WHERE id='"+run+"'"))
	if result.Rows[0][0] != nil {
		t.Fatal("omitting ETA must clear previous estimate")
	}
	call(t, h, http.MethodPost, "/api/workflow-runs/"+run+"/cancel", `{}`, sameOriginFetch)
	if code, _ := move(t, h, key, run, body); code != 409 {
		t.Fatal("ended run accepted status", code)
	}
}

func TestActivityStaleBoundary(t *testing.T) {
	t.Parallel()
	now := time.Now()
	for _, age := range []time.Duration{0, 30 * time.Minute, 30*time.Minute + time.Second} {
		at := now.Add(-age)
		if got := (runRow{ActivityUpdatedAt: &at}).ActivityStale(now); got != (age > 30*time.Minute) {
			t.Fatalf("age %v stale %v", age, got)
		}
	}
	if (runRow{}).ActivityStale(now) {
		t.Fatal("absent activity is not stale")
	}
}

func TestActivityHistoryEstimates(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.QueueInterval = time.Hour })
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	def := workflow.Starting
	def.Steps = append([]workflow.Step(nil), def.Steps...)
	def.Steps[5].ID = "step-1"
	wid := createWorkflow(t, h, def)
	history := startRun(t, h, wid, "History")
	run := startRun(t, h, wid, "Estimate")
	// Only successful, recent completed step visits are useful training data.
	for i := 0; i <= len(def.Steps); i++ {
		kind := "next"
		if i == 0 {
			kind = "workspace"
		}
		if i == len(def.Steps) {
			kind = "done"
		}
		var to any
		if i < len(def.Steps) {
			to = i
		}
		_, err := d.Owner.Exec(t.Context(), `INSERT INTO workflow_run_events(run_id,account_id,kind,to_step,at) SELECT id,account_id,$2,$3,now()-interval '2 hours'+$4*interval '10 minutes' FROM workflow_runs WHERE id=$1`, history, kind, to, i)
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET status='succeeded',finished_at=now() WHERE id=$1`, history); err != nil {
		t.Fatal(err)
	}
	for i, step := range def.Steps {
		if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET step=$2 WHERE id=$1`, run, i); err != nil {
			t.Fatal(err)
		}
		if code, msg := move(t, h, key, run, map[string]string{"move": "status", "now": "Checking tests since 23:00 EST."}); code != 200 {
			t.Fatalf("%d %s", code, msg)
		}
		_, r := sqlPost(t, h, q("SELECT current_activity,activity_eta_estimated,activity_waiting_on,extract(epoch from (activity_eta-activity_updated_at)) FROM workflow_runs WHERE id='"+run+"'"))
		if len(r.Rows) != 1 {
			t.Fatalf("missing SQL row: %+v", r)
		}
		row := r.Rows[0]
		if row[0] != "Checking tests" {
			t.Fatal(row)
		}
		if step.Kind == workflow.KindSignoff {
			if row[1] != false || row[2] != "Zach" || row[3] != nil {
				t.Fatal(step.ID, row)
			}
		} else {
			remaining := len(def.Steps) - i
			if i < 4 {
				remaining--
			} // Human sign-off has no predictable duration.
			if row[1] != true || row[2] != "" || (row[3].(float64) < float64(remaining*600)-1 || row[3].(float64) > float64(remaining*600)+1) {
				t.Fatal(step.ID, row)
			}
			page := get(t, h, "/workflow-runs/"+run, nil).Body.String()
			if !strings.Contains(page, "(estimate)") || !strings.Contains(page, "about ") {
				t.Fatal("estimate not displayed")
			}
		}
	}

	other := startRun(t, h, wid, "Other history")
	_, err := d.Owner.Exec(t.Context(), `INSERT INTO workflow_run_events(run_id,account_id,kind,to_step,at)
 SELECT $2,account_id,kind,to_step,now()-interval '1 day'+(at-(SELECT min(at) FROM workflow_run_events WHERE run_id=$1))*3
 FROM workflow_run_events WHERE run_id=$1 ORDER BY id`, history, other)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET status='succeeded',finished_at=now(),repo='/srv/other' WHERE id=$1`, other); err != nil {
		t.Fatal(err)
	}
	if _, err = d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET repo='/srv/primary' WHERE id=$1`, history); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		repo    string
		seconds float64
	}{{"/srv/primary", 600}, {"/srv/other", 1800}, {"/srv/new", 1200}} {
		if _, err = d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET repo=$2 WHERE id=$1`, run, c.repo); err != nil {
			t.Fatal(err)
		}
		if code, msg := move(t, h, key, run, map[string]string{"move": "status", "now": "Landing"}); code != 200 {
			t.Fatalf("%d %s", code, msg)
		}
		_, r := sqlPost(t, h, q("SELECT extract(epoch from activity_eta-activity_updated_at) FROM workflow_runs WHERE id='"+run+"'"))
		got := r.Rows[0][0].(float64)
		if got < c.seconds-1 || got > c.seconds+1 {
			t.Fatalf("repo %s: %v", c.repo, got)
		}
	}

	if _, err = d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET repo='/srv/primary' WHERE id=$1`, run); err != nil {
		t.Fatal(err)
	}
	if _, err = d.Owner.Exec(t.Context(), `INSERT INTO workflow_run_events(run_id,account_id,kind,to_step,at) SELECT id,account_id,'next',6,now()-interval '5 minutes' FROM workflow_runs WHERE id=$1`, run); err != nil {
		t.Fatal(err)
	}
	if code, msg := move(t, h, key, run, map[string]string{"move": "status", "now": "Landing"}); code != 200 {
		t.Fatalf("%d %s", code, msg)
	}
	_, elapsed := sqlPost(t, h, q("SELECT extract(epoch from activity_eta-activity_updated_at) FROM workflow_runs WHERE id='"+run+"'"))
	seconds := elapsed.Rows[0][0].(float64)
	if seconds < 298 || seconds > 301 {
		t.Fatalf("current elapsed time not deducted: %v", seconds)
	}
	if _, err = d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET finished_at=now()-interval '31 days' WHERE id IN ($1,$2)`, history, other); err != nil {
		t.Fatal(err)
	}
	if code, msg := move(t, h, key, run, map[string]string{"move": "status", "now": "Landing"}); code != 200 {
		t.Fatalf("%d %s", code, msg)
	}
	_, expired := sqlPost(t, h, q("SELECT activity_eta,activity_eta_estimated FROM workflow_runs WHERE id='"+run+"'"))
	if expired.Rows[0][0] != nil || expired.Rows[0][1] != false {
		t.Fatal("used old history", expired)
	}
	if code, msg := move(t, h, key, run, map[string]string{"move": "status", "now": "Waiting for review", "waitingOn": "reviewer"}); code != 200 {
		t.Fatalf("%d %s", code, msg)
	}
	page := get(t, h, "/workflow-runs/"+run, nil).Body.String()
	if !strings.Contains(page, "waiting on reviewer") {
		t.Fatal("external wait missing")
	}
	fresh := startRun(t, h, createWorkflow(t, h, def), "No history")
	if code, msg := move(t, h, key, fresh, map[string]string{"move": "status", "now": "Building"}); code != 200 {
		t.Fatalf("%d %s", code, msg)
	}
	_, r := sqlPost(t, h, q("SELECT activity_eta,activity_eta_estimated FROM workflow_runs WHERE id='"+fresh+"'"))
	if r.Rows[0][0] != nil || r.Rows[0][1] != false {
		t.Fatal(r)
	}
}

// etaQueries counts the statements a pool sends that estimate a run's ETA from its workflow's
// history, and those that read workflow_run_step_times, which aggregates every run's step visits
// whatever the query filters on.
type etaQueries struct{ history, views atomic.Int64 }

func (c *etaQueries) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	if strings.Contains(d.SQL, "percentile_cont") {
		c.history.Add(1)
	}
	if strings.Contains(d.SQL, "workflow_run_step_times") {
		c.views.Add(1)
	}
	return ctx
}

func (c *etaQueries) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// A status move answers in one history query, however many steps remain, and never aggregates
// every run's step visits (workflow_run_step_times), which took about 0.7 s per remaining step in
// production. Its estimate is still the one those views give.
func TestActivityHistoryEstimateIsOneQuery(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	cfg, err := pgxpool.ParseConfig(d.OwnerURL)
	if err != nil {
		t.Fatal(err)
	}
	counts := &etaQueries{}
	cfg.ConnConfig.Tracer = counts
	cfg.MaxConns = 4
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	h := newServer(t, d, pool, "v", func(c *Config) { c.QueueInterval = time.Hour })
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	def := workflow.Starting
	wid := createWorkflow(t, h, def)
	run := startRun(t, h, wid, "Estimate")
	// history: each run's events as (kind, to_step, minutes after its start); repo; status
	type history struct {
		repo, status string
		events       [][3]any
	}
	last := len(def.Steps) - 1
	walk := func(minutes int) [][3]any {
		var ev [][3]any
		ev = append(ev, [3]any{"workspace", nil, 0})
		for i := 1; i <= last; i++ {
			ev = append(ev, [3]any{"next", i, i * minutes})
		}
		return append(ev, [3]any{"done", nil, (last + 1) * minutes})
	}
	backAndForth := append(walk(7)[:3:3], [3]any{"back", 1, 30}, [3]any{"next", 2, 45}, [3]any{"done", nil, 70})
	unfinished := walk(11)[:4] // its last visit never ended
	for _, c := range []history{
		{"/srv/a", "succeeded", walk(10)},
		{"/srv/a", "succeeded", backAndForth},
		{"/srv/a", "succeeded", unfinished},
		{"/srv/b", "succeeded", walk(20)},
		{"/srv/b", "succeeded", walk(26)},
		{"/srv/a", "failed", walk(90)},
	} {
		id := startRun(t, h, wid, "History")
		for _, e := range c.events {
			if _, err := d.Owner.Exec(t.Context(), `INSERT INTO workflow_run_events(run_id,account_id,kind,to_step,at)
				SELECT id,account_id,$2,$3,now()-interval '3 days'+$4*interval '1 minute' FROM workflow_runs WHERE id=$1`, id, e[0], e[1], e[2]); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET status=$2,repo=$3,finished_at=now()-interval '1 day' WHERE id=$1`, id, c.status, c.repo); err != nil {
			t.Fatal(err)
		}
	}
	// what the step views say: per remaining machine step, the median of this repo's completed
	// samples, or of all repos' when this repo has none for that step
	viewETA := func(repo string) float64 {
		t.Helper()
		var total float64
		for i := 0; i < len(def.Steps); i++ {
			if def.Steps[i].Kind == workflow.KindSignoff {
				continue
			}
			var seconds *float64
			if err := d.Owner.QueryRow(t.Context(), `WITH samples AS (
				SELECT extract(epoch from t.time_spent)::double precision AS seconds, h.repo=$3 AS same_repo
				FROM workflow_run_step_times t JOIN workflow_runs h ON h.id=t.run_id
				WHERE h.workflow_id=$1 AND h.id<>$4 AND h.status='succeeded' AND t.step_id=$2 AND NOT t.current
			), chosen AS (SELECT * FROM samples WHERE same_repo OR NOT EXISTS(SELECT 1 FROM samples WHERE same_repo))
			SELECT percentile_cont(0.5) WITHIN GROUP (ORDER BY seconds) FROM chosen`, wid, def.Steps[i].ID, repo, run).Scan(&seconds); err != nil {
				t.Fatal(err)
			}
			if seconds == nil {
				t.Fatalf("no samples for %s", def.Steps[i].ID)
			}
			total += *seconds
		}
		return total
	}
	for _, repo := range []string{"/srv/a", "/srv/b", "/srv/new"} {
		if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET repo=$2 WHERE id=$1`, run, repo); err != nil {
			t.Fatal(err)
		}
		history, views := counts.history.Load(), counts.views.Load()
		if code, msg := move(t, h, key, run, map[string]string{"move": "status", "now": "Building"}); code != 200 {
			t.Fatalf("%d %s", code, msg)
		}
		if n := counts.history.Load() - history; n != 1 {
			t.Fatalf("repo %s: %d history queries for one status move, want 1", repo, n)
		}
		if n := counts.views.Load() - views; n != 0 {
			t.Fatalf("repo %s: a status move read workflow_run_step_times %d times", repo, n)
		}
		var got float64
		var estimated bool
		if err := d.Owner.QueryRow(t.Context(), `SELECT extract(epoch from activity_eta-activity_updated_at)::double precision, activity_eta_estimated
			FROM workflow_runs WHERE id=$1`, run).Scan(&got, &estimated); err != nil {
			t.Fatal(err)
		}
		want := viewETA(repo)
		if !estimated || got < want-1 || got > want+1 {
			t.Fatalf("repo %s: ETA %v s (estimated %v), the step views say %v s", repo, got, estimated, want)
		}
	}
}

func TestLegacyActivityEvent(t *testing.T) {
	t.Parallel()
	got := (runEvent{Kind: "status", Text: "Building since 23:00 EST · ETA unknown"}).Line()
	if got != "Activity: Building · ETA unknown" {
		t.Fatal(got)
	}
}
