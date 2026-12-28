package web

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// landingRig is runs at their land step on one repository, and a clock.
type landingRig struct {
	t    *testing.T
	d    dbtest.DB
	h    http.Handler
	key  string
	b    *rawHost
	wf   string
	now  time.Time
	eng  *workflow.Engine
	runs map[string]string // by name
}

func newLandingRig(t *testing.T) *landingRig {
	t.Helper()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	def := workflow.Starting
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	g := &landingRig{t: t, d: d, h: h, key: keyOf(t, h, "host-1"), b: openStream(t, h, "host-1"), wf: createWorkflow(t, h, def),
		now: time.Now(), runs: map[string]string{}}
	g.eng = workflow.NewEngine(d.Owner, func() time.Time { return g.now })
	return g
}

func (g *landingRig) exec(sql string, args ...any) {
	g.t.Helper()
	if _, err := g.d.Owner.Exec(g.t.Context(), sql, args...); err != nil {
		g.t.Fatal(err)
	}
}

// atLand starts a run in the checkout /w/wt-<name> and puts it at its land step, approved.
func (g *landingRig) atLand(name string) string {
	g.t.Helper()
	run := startRun(g.t, g.h, g.wf, "Change: "+name)
	startedOrchestrator(g.t, g.b, "orch-"+name)
	step := slices.IndexFunc(workflow.Starting.Steps, func(s workflow.Step) bool { return s.ID == workflow.LandStepID })
	g.exec(`INSERT INTO workspaces (host, id, directory) VALUES ('host-1', 'w-orch-' || $1::text, '/w/wt-' || $1::text) ON CONFLICT (host, id) DO UPDATE SET directory = EXCLUDED.directory`, name)
	g.exec(`UPDATE workflow_runs SET title = $4, step = $2, activity_updated_at = $3, created_at = $3 WHERE id = $1`, run, step, g.now, "Change: "+name)
	g.exec(`WITH e AS (INSERT INTO workflow_run_events (run_id, account_id, at, kind, step, to_step) SELECT id, account_id, $3, 'signoff_approved', $2, $2 FROM workflow_runs WHERE id = $1 RETURNING id, account_id)
		INSERT INTO signoff_changes (account_id, run_id, step, created_at, approved_at, approved_event_id) SELECT account_id, $1, $2, $3, $3, id FROM e`, run, step-2, g.now)
	g.exec(`INSERT INTO workflow_run_events (run_id, account_id, at, kind, step, to_step) SELECT id, account_id, $3, 'next', $2::int - 1, $2 FROM workflow_runs WHERE id = $1`, run, step, g.now)
	g.runs[name] = run
	return run
}

func (g *landingRig) waitsOn(name, other string) {
	g.t.Helper()
	g.exec(`UPDATE workflow_runs SET activity_waiting_on = $2, activity_updated_at = $3 WHERE id = $1`, g.runs[name], g.runs[other], g.now)
}

// alive is a status report from the run.
func (g *landingRig) alive(name string) {
	g.t.Helper()
	g.exec(`UPDATE workflow_runs SET activity_updated_at = $2 WHERE id = $1`, g.runs[name], g.now)
}

// holder is the run that holds the place after a pass, by name, "" for none.
func (g *landingRig) holder() string {
	g.t.Helper()
	if err := g.eng.ReconcileLandingPlaces(g.t.Context()); err != nil {
		g.t.Fatal(err)
	}
	if n := countRows(g.t, g.d, `SELECT count(*) FROM landing_places WHERE released_at IS NULL`); n > 1 {
		g.t.Fatalf("%d runs of one repository hold the place", n)
	}
	var id string
	_ = g.d.Owner.QueryRow(g.t.Context(), `SELECT run_id::text FROM landing_places WHERE released_at IS NULL`).Scan(&id)
	for name, run := range g.runs {
		if run == id {
			return name
		}
	}
	return id
}

func (g *landingRig) want(name, why string) {
	g.t.Helper()
	if got := g.holder(); got != name {
		g.t.Fatalf("%s: the place is %q's, want %q's", why, got, name)
	}
}

// Several approved runs sit at the land step: one is next. It keeps the place when another becomes
// ready, until it has landed; and the account reads by SQL, as the test command does, whose
// checkout goes first.
func TestOneRunOfARepositoryHoldsTheLandingPlaceUntilItLands(t *testing.T) {
	t.Parallel()
	g := newLandingRig(t)
	g.want("", "with nobody at the land step")
	g.atLand("second")
	g.atLand("first")
	g.atLand("third")
	g.waitsOn("second", "first")
	g.waitsOn("third", "second")
	g.want("first", "the others wait on it")

	code, res := sqlPost(t, g.h, q(`SELECT run_id, title, directory FROM landing_place_directories`))
	if code != http.StatusOK || len(res.Rows) != 1 || fmt.Sprint(res.Rows[0]) != fmt.Sprintf("[%s Change: first /w/wt-first]", g.runs["first"]) {
		t.Fatalf("the command reads %d %v", code, res.Rows)
	}

	// The second stops waiting, though its approval is older; the first's suite fails and it tries again.
	g.exec(`UPDATE workflow_runs SET activity_waiting_on = '' WHERE id = $1`, g.runs["second"])
	g.now = g.now.Add(20 * time.Minute)
	g.alive("first")
	g.alive("second")
	g.want("first", "it still lands")

	if code, msg := moveAny(t, g.h, g.key, g.runs["first"], map[string]any{"move": "landed",
		"landed": map[string]any{"base": landBase, "landed": landLanded, "files": 1}}); code != http.StatusOK {
		t.Fatalf("landed: %d %s", code, msg)
	}
	g.exec(`UPDATE workflow_runs SET activity_waiting_on = $2 WHERE id = $1`, g.runs["third"], g.runs["second"])
	g.want("second", "the first landed, and still watches its deploy at the land step")
	var why string
	if err := g.d.Owner.QueryRow(t.Context(), `SELECT released_why FROM landing_places WHERE run_id = $1`, g.runs["first"]).Scan(&why); err != nil || why != "landed" {
		t.Fatalf("the first's place ended %q (%v)", why, err)
	}
}

// What gives the place up, and what never had it.
func TestWhatEndsALandingPlace(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, sql, why string
	}{
		{"it waits on another run", `UPDATE workflow_runs SET activity_waiting_on = (SELECT id::text FROM workflow_runs WHERE title = 'Change: b') WHERE id = $1`, "gave_up"},
		{"it went back to an earlier step", `UPDATE workflow_runs SET step = 0 WHERE id = $1`, "gave_up"},
		{"it asks for another sign-off", `INSERT INTO signoff_changes (account_id, run_id, step, created_at) SELECT account_id, id, step - 2, now() FROM workflow_runs WHERE id = $1`, "gave_up"},
		{"it failed", `UPDATE workflow_runs SET status = 'failed', finished_at = now() WHERE id = $1`, "ended"},
		{"it was canceled", `UPDATE workflow_runs SET status = 'canceled', finished_at = now() WHERE id = $1`, "ended"},
		{"it finished", `UPDATE workflow_runs SET status = 'succeeded', finished_at = now() WHERE id = $1`, "ended"},
		{"the watchdog found it stalled", `UPDATE workflow_runs SET status = 'stalled' WHERE id = $1`, "quiet"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := newLandingRig(t)
			g.atLand("a")
			g.want("a", "alone")
			g.now = g.now.Add(time.Second)
			g.atLand("b")
			g.want("a", "it came first")
			g.exec(tc.sql, g.runs["a"])
			g.want("b", tc.name)
			var why string
			if err := g.d.Owner.QueryRow(t.Context(), `SELECT released_why FROM landing_places WHERE run_id = $1`, g.runs["a"]).Scan(&why); err != nil || why != tc.why {
				t.Fatalf("it ended %q (%v), want %q", why, err, tc.why)
			}
		})
	}
}

// event records an event of kind at the step the run is at.
func (g *landingRig) event(name, kind string) {
	g.t.Helper()
	g.exec(`INSERT INTO workflow_run_events (run_id, account_id, at, kind, step) SELECT id, account_id, $3, $2, step FROM workflow_runs WHERE id = $1`,
		g.runs[name], kind, g.now)
}

// landsAgain takes the run back to its first step and to its land step again, with its approval.
func (g *landingRig) landsAgain(name string) {
	g.t.Helper()
	g.exec(`INSERT INTO workflow_run_events (run_id, account_id, at, kind, step, to_step) SELECT id, account_id, $2, 'back', step, 0 FROM workflow_runs WHERE id = $1`,
		g.runs[name], g.now)
	g.exec(`INSERT INTO workflow_run_events (run_id, account_id, at, kind, step, to_step) SELECT id, account_id, $2, 'next', step - 1, step FROM workflow_runs WHERE id = $1`,
		g.runs[name], g.now)
}

// A change lands by the run's own push, which it reports (landed), or by an automatic release, which
// the server records (land_landed). Either ends the place, and the next waiting run gets it. One of an
// earlier visit to the land step does not: it has the time of the new visit here, so only their order tells.
func TestAPushByTheRunOrAReleaseEndsTheLandingPlace(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"landed", "land_landed"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			g := newLandingRig(t)
			g.atLand("a")
			g.want("a", "alone")
			g.now = g.now.Add(time.Second)
			g.atLand("b")
			g.want("a", "it came first")
			g.event("a", kind)
			g.want("b", "the first's change is on the base branch")
			var why string
			if err := g.d.Owner.QueryRow(t.Context(), `SELECT released_why FROM landing_places WHERE run_id = $1`, g.runs["a"]).Scan(&why); err != nil || why != "landed" {
				t.Fatalf("it ended %q (%v), want landed", why, err)
			}
		})
		t.Run(kind+" of an earlier visit", func(t *testing.T) {
			t.Parallel()
			g := newLandingRig(t)
			g.atLand("a")
			g.want("a", "alone")
			g.now = g.now.Add(time.Second)
			g.atLand("b")
			g.event("a", kind)
			g.landsAgain("a")
			g.want("a", "what landed was an earlier change")
			if n := countRows(t, g.d, `SELECT count(*) FROM landing_places`); n != 1 {
				t.Fatalf("%d places were given, want the first one kept", n)
			}
		})
		t.Run(kind+" on each visit", func(t *testing.T) {
			t.Parallel()
			g := newLandingRig(t)
			g.atLand("a")
			g.want("a", "alone")
			g.event("a", kind)
			g.want("", "its change landed")
			g.landsAgain("a")
			g.want("a", "it has another change to land")
			g.want("a", "the earlier landing does not end the new place")
			g.event("a", kind)
			g.want("", "that landed too")
			if n := countRows(t, g.d, `SELECT count(*) FROM landing_places WHERE released_why = 'landed'`); n != 2 {
				t.Fatalf("%d places ended as landed, want one for each visit", n)
			}
		})
	}
}

// A run keeps its place while nothing says that its own change landed.
func TestOtherLandEventsKeepTheLandingPlace(t *testing.T) {
	t.Parallel()
	g := newLandingRig(t)
	g.atLand("a")
	g.want("a", "alone")
	g.now = g.now.Add(time.Second)
	g.atLand("b")
	g.want("a", "neither has landed")
	for _, kind := range []string{"land_requested", "land_waiting", "land_refused", "land_failed", "landed_by"} {
		g.event("a", kind)
		g.want("a", kind+" is no push of its own")
	}
	g.event("b", "landed")
	g.event("b", "land_landed")
	g.want("a", "another run's change landed")
	if n := countRows(t, g.d, `SELECT count(*) FROM landing_places`); n != 1 {
		t.Fatalf("%d places were given, want the first one kept", n)
	}
}

// A landing run that dies does not block the line: its place runs out 45 minutes after its last
// sign of life, in the view at once and for the next run at the next pass.
func TestAQuietLandingPlaceRunsOut(t *testing.T) {
	t.Parallel()
	g := newLandingRig(t)
	g.now = g.now.Add(-46 * time.Minute) // the view reads the database's clock
	g.atLand("a")
	g.now = g.now.Add(time.Second)
	g.atLand("b")
	g.want("a", "it came first")
	if n := countRows(t, g.d, `SELECT count(*) FROM landing_place_directories`); n != 0 {
		t.Fatalf("a place that ran out still puts %d checkouts first", n)
	}
	g.now = g.now.Add(44 * time.Minute)
	g.alive("b")
	g.want("a", "within its time")
	g.now = g.now.Add(2 * time.Minute)
	g.want("b", "it went quiet")
	g.alive("a")
	g.want("b", "it is back, but the place is another's")
}

// A run held by its approval, one whose sign-off nobody answered, one that never had a sign-off, one
// whose approval no longer stands, one that waits for a person, and
// one on another repository are not next, whatever they say.
func TestWhoNeverHoldsTheLandingPlace(t *testing.T) {
	t.Parallel()
	g := newLandingRig(t)
	g.atLand("held")
	g.exec(`UPDATE signoff_changes SET hold_kind = 'lands', hold_state = 'waiting' WHERE run_id = $1`, g.runs["held"])
	g.atLand("unapproved")
	g.exec(`UPDATE signoff_changes SET approved_at = NULL, approved_event_id = NULL WHERE run_id = $1`, g.runs["unapproved"])
	g.atLand("never asked") // it reached the land step with no sign-off, skipped or not in its workflow
	g.exec(`DELETE FROM signoff_changes WHERE run_id = $1`, g.runs["never asked"])
	g.atLand("sent back") // its approval is of before it came back to its sign-off step
	g.exec(`INSERT INTO workflow_run_events (run_id, account_id, at, kind, step, to_step)
		SELECT r.id, r.account_id, $2, 'back', r.step, s.step FROM workflow_runs r JOIN signoff_changes s ON s.run_id = r.id WHERE r.id = $1`, g.runs["sent back"], g.now)
	g.atLand("waits for a row")
	g.exec(`UPDATE workflow_runs SET activity_waiting_on = 'the landing order' WHERE id = $1`, g.runs["waits for a row"])
	g.atLand("building")
	g.exec(`UPDATE workflow_runs SET step = 0 WHERE id = $1`, g.runs["building"])
	if code, _ := moveAny(t, g.h, g.key, g.runs["building"], map[string]any{"move": "claim", "deliverable": "app deploy"}); code != http.StatusOK {
		t.Fatalf("claim: %d", code)
	}
	g.want("", "none of them is next")

	g.atLand("ready")
	g.want("ready", "the only one")
	g.atLand("elsewhere")
	g.exec(`UPDATE workflow_runs SET repo = '/w/other' WHERE id = $1`, g.runs["elsewhere"])
	if err := g.eng.ReconcileLandingPlaces(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, g.d, `SELECT count(*) FROM landing_places WHERE released_at IS NULL`); n != 2 {
		t.Fatalf("%d places held, want one for each repository", n)
	}
}

// The land step says how a run gives the place up and that nobody wraps the test command.
func TestTheLandStepSaysHowTheLandingPlaceWorks(t *testing.T) {
	t.Parallel()
	g := newLandingRig(t)
	run := g.atLand("a")
	g.exec(`UPDATE workflow_runs SET step = step - 1 WHERE id = $1`, run)
	_, msg := moveAny(t, g.h, g.key, run, map[string]any{"move": "next", "summary": "checked"})
	for _, want := range []string{"landing place", "--waiting-on", "Do not wrap"} {
		if !strings.Contains(msg, want) {
			t.Errorf("the land step lacks %q:\n%s", want, msg)
		}
	}
}
