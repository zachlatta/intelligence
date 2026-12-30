package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/cli"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/workflow"
)

const queueRepo = "github.com/acme/app"

// queueRig is a signoffRig whose repository turned the merge queue on, with object storage and a host
// that plans trains.
type queueRig struct {
	*signoffRig
	s3   *fakeS3
	host *hostclient.Watcher
	mod  func(*Config)
}

func newQueueRig(t *testing.T) *queueRig {
	t.Helper()
	rep := wfReport()
	rep.Paseo.Projects = []hostclient.Project{{ID: "/w/app", Name: "app", Kind: "git", Directory: "/w/app", OriginURL: "https://" + queueRepo + ".git"}}
	s3 := newFakeS3(t)
	g := &queueRig{s3: s3, mod: func(c *Config) { c.RunCheckpoints = s3.store(); c.Version = rep.Version }}
	g.signoffRig = newSignoffRigOf(t, "app", rep, g.mod)
	g.client = s3.srv.Client() // it trusts the storage's certificate, and speaks plain HTTP to the server
	g.main(map[string]string{runner.QueueFile: "mode shadow\nsolo login/ # signs people in\n", "internal/db/migrations/20260101T0000_first.sql": "CREATE TABLE first (id int);\n"})
	g.host = &hostclient.Watcher{QueuePlanner: &hostclient.QueuePlanner{Dir: t.TempDir(), HTTP: g.client,
		BundleURL: hostclient.PlanBundleURL(g.client, g.srv.URL, func(context.Context) (string, error) { return keyOf(t, g.h, "host-1"), nil })}}
	return g
}

func (g *queueRig) engine() *workflow.Engine { return g.h.(*testServer).srv.wf }

func (g *queueRig) pass(e *workflow.Engine) {
	g.t.Helper()
	if err := e.ReconcileMergeQueue(g.t.Context()); err != nil {
		g.t.Fatal(err)
	}
}

func (g *queueRig) count(q string, args ...any) int { return countRows(g.t, g.d, q, args...) }

func (g *queueRig) one(q string, args ...any) (s string) {
	g.t.Helper()
	if err := g.d.Owner.QueryRow(g.t.Context(), q, args...).Scan(&s); err != nil {
		g.t.Fatalf("%s: %v", q, err)
	}
	return s
}

func (g *queueRig) exec(q string, args ...any) {
	g.t.Helper()
	if _, err := g.d.Owner.Exec(g.t.Context(), q, args...); err != nil {
		g.t.Fatalf("%s: %v", q, err)
	}
}

const assembling = `SELECT count(*) FROM repo_merge_trains WHERE state = 'assembling'`

// asked is the plan the host is asked for now. It is read from the database: what a run's start skips on
// the host's stream may be one.
func (g *queueRig) asked() hostclient.Command {
	g.t.Helper()
	c := hostclient.Command{Kind: hostclient.MergeQueuePlanKind}
	if err := g.d.Owner.QueryRow(g.t.Context(), `SELECT c.id::text, c.args FROM commands c JOIN repo_merge_trains t ON t.command_id = c.id
		WHERE t.state = 'assembling' AND c.kind = $1 AND c.host = 'host-1'`, c.Kind).Scan(&c.ID, &c.Args); err != nil {
		g.t.Fatalf("no plan is asked for: %v", err)
	}
	return c
}

// settle ends any plan under way and forgets the last, so that the next pass asks for a new one.
func (g *queueRig) settle() {
	g.t.Helper()
	g.exec(`UPDATE repo_merge_trains SET state = 'dropped', ended_at = now() WHERE state = 'assembling'`)
	g.exec(`UPDATE repo_queue_settings SET planned_at = NULL, plan_after = NULL`)
}

// make plans as the host does, with the repository's own address in place of the public one.
func (g *queueRig) make(c hostclient.Command) string {
	g.t.Helper()
	var q runner.PlanRequest
	if err := json.Unmarshal(c.Args, &q); err != nil {
		g.t.Fatal(err)
	}
	if q.Remote != "https://"+queueRepo+".git" {
		g.t.Fatalf("the plan is of %q", q.Remote)
	}
	q.Remote = g.origin
	c.Args, _ = json.Marshal(q)
	res, err := g.host.Execute(g.t.Context(), c)
	if err != nil {
		g.t.Fatalf("planning: %v", err)
	}
	b, err := json.Marshal(res)
	if err != nil {
		g.t.Fatal(err)
	}
	return string(b)
}

// plan brings the queue up to date: a pass, and the host's plan if one is asked for.
func (g *queueRig) plan() {
	g.t.Helper()
	g.pass(g.engine())
	for i := 0; g.count(assembling) > 0; i++ {
		if i > 5 {
			g.t.Fatalf("the queue plans without end: %s", g.one(`SELECT coalesce(string_agg(state || ': ' || why, '; '), '') FROM repo_merge_trains`))
		}
		c := g.asked()
		succeed(g.t, g.b, c, g.make(c))
	}
}

// signed is a run whose change is approved, still at its sign-off step.
func (g *queueRig) signed(files map[string]string) *v1Land {
	g.t.Helper()
	return g.sign(g.start(files))
}

// sign takes r to its sign-off and approves it.
func (g *queueRig) sign(r *v1Land) *v1Land {
	g.t.Helper()
	g.askSignoff(r).approve("")
	return r
}

// askSignoff is toSignoff, and waits until the change is handed over: that goes on after the ask.
func (g *queueRig) askSignoff(r *v1Land) *v1Land {
	g.t.Helper()
	r.toSignoff()
	g.handedOver(r)
	return r
}

// handedOver waits until r's commit is uploaded, and the request that said so is over: its last act is a
// pass of the queue, which may ask for a plan of the line as it was before what the test does next.
func (g *queueRig) handedOver(r *v1Land) {
	g.t.Helper()
	head := strings.TrimSpace(e2eGit(g.t, r.work, "rev-parse", "HEAD"))
	for end := time.Now().Add(time.Minute); g.count(`SELECT count(*) FROM repo_change_bundles WHERE run_id = $1 AND head = $2 AND uploaded_at IS NOT NULL`, r.id, head) == 0 || g.handing.Load() > 0; {
		if time.Now().After(end) {
			g.t.Fatalf("the change of run %s was not handed over", r.id)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// train is the runs of planned train n, in order.
func (g *queueRig) train(n int) string {
	g.t.Helper()
	return g.one(`SELECT coalesce(string_agg(run_id::text, ' ' ORDER BY place), '') FROM repo_merge_queue WHERE train = $1`, n)
}

func runIDsOf(runs ...*v1Land) string {
	var s []string
	for _, r := range runs {
		s = append(s, r.id)
	}
	return strings.Join(s, " ")
}

func (g *queueRig) state(r *v1Land) (state, why string) {
	g.t.Helper()
	if err := g.d.Owner.QueryRow(g.t.Context(), `SELECT state, why FROM repo_queue_items WHERE run_id = $1`, r.id).Scan(&state, &why); err != nil {
		g.t.Fatal(err)
	}
	return state, why
}

func (g *queueRig) wantState(r *v1Land, want, says string) {
	g.t.Helper()
	if state, why := g.state(r); state != want || !strings.Contains(why, says) {
		g.t.Fatalf("the change is %s (%s), want %s saying %q", state, why, want, says)
	}
}

func (g *queueRig) wantTrain(n int, runs ...*v1Land) {
	g.t.Helper()
	if got := g.train(n); got != runIDsOf(runs...) {
		g.t.Fatalf("train %d has %q, want %q\ntrains: %s\nchanges: %s", n, got, runIDsOf(runs...),
			g.one(`SELECT coalesce(string_agg(state || ' ' || position || ' ' || why, '; '), '') || ' error: ' || coalesce((SELECT max(plan_error || file_error) FROM repo_queue_settings), 'no settings') FROM repo_merge_trains`),
			g.one(`SELECT coalesce(string_agg(run_id || ' ' || state || ' ' || why, '; '), '') FROM repo_queue_items`))
	}
}

// A signed change goes from the ask, through its bundle, to a train on /queue; and the queue writes
// nothing of the land service's, holds no lease and pushes nothing.
func TestMergeQueueShadowPlansAndTouchesNothing(t *testing.T) {
	t.Parallel()
	g := newQueueRig(t)
	one := g.signed(map[string]string{"one.txt": "1\n"})
	two := g.signed(map[string]string{"login/x.txt": "2\n"})
	three := g.signed(map[string]string{"three.txt": "3\n"})
	was := e2eGit(t, g.origin, "for-each-ref")
	g.plan()
	g.wantTrain(1, one, three)
	g.wantTrain(2, two)
	if n := g.count(`SELECT count(*) FROM repo_merge_train_steps`); n < 4 {
		t.Errorf("%d steps are recorded", n)
	}
	page := get(t, g.h, "/queue/releases", nil).Body.String()
	for _, want := range []string{"Shadow mode", "Current train", "Next train", "signs people in (login/)", one.id, two.id, three.id, `href="/queue" aria-current="page"`} {
		if !strings.Contains(page, want) {
			t.Errorf("/queue does not say %q", want)
		}
	}
	for _, table := range []string{"repo_land_requests", "repo_land_leases"} {
		if n := g.count(`SELECT count(*) FROM ` + table); n != 0 {
			t.Errorf("the queue wrote %d rows to %s", n, table)
		}
		// Not even one that was undone.
		if n := g.count(`SELECT coalesce(sum(n_tup_ins + n_tup_upd + n_tup_del), 0)::int FROM pg_stat_xact_user_tables WHERE relname = $1`, table); n != 0 {
			t.Errorf("the queue changed %s", table)
		}
	}
	if now := e2eGit(t, g.origin, "for-each-ref"); now != was {
		t.Errorf("the repository moved:\n%s\n%s", was, now)
	}
	if n := g.count(`SELECT count(*) FROM commands WHERE kind LIKE 'run_container%' OR kind = 'devbox_push_branch'`); n != 0 {
		t.Errorf("%d commands that push or land", n)
	}
	// A run lands as it did before, by itself, and then it is in no train.
	one.must(one.orch, "next", "--summary", "approved")
	one.tested().lands()
	g.plan()
	g.wantTrain(1, two) // first in line now, and alone
	g.wantTrain(2, three)
	g.wantState(one, "left", "")
}

// Only a change that conflicts stays out, with its files; an edit after the sign-off never goes in.
func TestMergeQueueSaysWhatStaysOut(t *testing.T) {
	t.Parallel()
	g := newQueueRig(t)
	one := g.signed(map[string]string{"app.txt": appLine3})
	two := g.signed(map[string]string{"two.txt": "2\n"})
	three := g.signed(map[string]string{"app.txt": strings.Replace(appLine3, "THREE", "tres", 1), "three.txt": "3\n"})
	four := g.signed(map[string]string{"four.txt": "4\n"})
	five := g.signed(map[string]string{"five.txt": "5\n"})
	waits := g.askSignoff(g.start(map[string]string{"waits.txt": "w\n"}))
	held := g.askSignoff(g.start(map[string]string{"held.txt": "h\n"}))
	held.approve("land after run " + one.id + " lands")
	g.plan()
	g.wantTrain(1, one, two, four, five)
	g.wantState(three, "conflict", "app.txt")
	if got := g.one(`SELECT files[1] || ' ' || conflicts_with[1]::text FROM repo_queue_items WHERE run_id = $1`, three.id); got != "app.txt "+one.id {
		t.Errorf("it conflicts in %q", got)
	}
	g.wantState(waits, "unsigned", "")
	g.wantState(held, "held", one.id[:8])

	// The change is edited after its sign-off and asked again: the old commit is out, the new one not in.
	two.commit(map[string]string{"two.txt": "2 and more\n"})
	two.must(two.orch, "ask", "--note", "-")
	g.handedOver(two)
	g.plan()
	g.wantTrain(1, one, four, five)
	g.wantState(two, "unsigned", "")
	two.approve("")
	g.plan()
	g.wantTrain(1, one, four, five, two)
	if got := g.one(`SELECT sha FROM repo_merge_queue WHERE run_id = $1`, two.id); got != strings.TrimSpace(e2eGit(t, two.work, "rev-parse", "HEAD")) {
		t.Errorf("the train has %s", got)
	}

	// A denied sign-off counts for nothing, whatever was approved before.
	g.exec(`INSERT INTO workflow_run_events (run_id, account_id, at, kind, step, text) SELECT id, account_id, now(), 'denied', step, 'no' FROM workflow_runs WHERE id = $1`, four.id)
	g.plan()
	g.wantTrain(1, one, five, two)
	g.wantState(four, "unsigned", "its sign-off was denied")

	// A plain reply withdraws the held approval and resumes the run at sign-off.
	if code, out := held.answer(map[string]any{"text": "Hold off on this."}); code != http.StatusNoContent {
		t.Fatalf("withdraw approval: %d %s", code, out)
	}
	g.plan()
	g.wantTrain(1, one, five, two)
	g.wantState(held, "unsigned", "its approval was withdrawn")

	held.must(held.orch, "ask", "--note", "-")
	g.handedOver(held)
	held.approve("")
	g.plan()
	g.wantTrain(1, one, five, two, held)
}

// v2Signed is a V2 run of the same repository whose sign-off approved the commit in work, as its last
// checkpoint has it at head.
func (g *queueRig) v2Signed(files map[string]string, head string) (id, work string) {
	g.t.Helper()
	work = filepath.Join(g.t.TempDir(), "v2")
	e2eGit(g.t, filepath.Dir(work), "clone", "-q", g.origin, work)
	e2eGit(g.t, work, "config", "user.name", "Run")
	e2eGit(g.t, work, "config", "user.email", "run@example.com")
	for p, body := range files {
		writeIn(g.t, work, p, body)
	}
	e2eGit(g.t, work, "add", ".")
	e2eGit(g.t, work, "commit", "-q", "-m", "a V2 run's change")
	sha, base := strings.TrimSpace(e2eGit(g.t, work, "rev-parse", "HEAD")), strings.TrimSpace(e2eGit(g.t, work, "rev-parse", "origin/main"))
	b, err := runner.ChangeBundle(g.t.Context(), os.Environ(), work, base, sha, runner.MaxChangeBundle)
	if err != nil {
		g.t.Fatal(err)
	}
	if head == "" {
		head = sha
	}
	id = g.one(`INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, step, repo, repo_url, runtime, created_at, updated_at)
		SELECT account_id, id, version, 'host-1', 'A V2 change', 'in', 'running', 2, 'https://`+queueRepo+`', '`+queueRepo+`', 'container', now(), now() FROM workflows WHERE id = $1 RETURNING id::text`, g.wf)
	event := g.one(`INSERT INTO workflow_run_events (run_id, account_id, at, kind, step, text) SELECT id, account_id, now(), 'signoff_auto', 2, '' FROM workflow_runs WHERE id = $1 RETURNING id::text`, id)
	g.exec(`INSERT INTO signoff_changes (account_id, run_id, step, sha, created_at, approved_at, approved_event_id) SELECT account_id, id, 2, $2, now(), now(), $3::text::bigint FROM workflow_runs WHERE id = $1`, id, sha, event)
	key := "run-checkpoints/1/" + id + "/1/bundle"
	g.exec(`INSERT INTO run_artifacts (checkpoint_id, account_id, run_id, kind, reason, host, container_id, generation, head, base_commit, object_key, bytes, sha256, uploaded_at, expires_at)
		SELECT gen_random_uuid(), account_id, id, 'bundle', 'next', 'host-1', 'c1', 1, $2, $3, $4, $5, $6, now(), now() + interval '14 days' FROM workflow_runs WHERE id = $1`, id, head, base, key, len(b), sha256Hex(b))
	g.s3.mu.Lock()
	g.s3.objects["/checkpoints/"+key] = b
	g.s3.mu.Unlock()
	return id, work
}

func TestMergeQueuePutsV1AndV2RunsInOneTrain(t *testing.T) {
	t.Parallel()
	g := newQueueRig(t)
	one := g.signed(map[string]string{"one.txt": "1\n"})
	v2, _ := g.v2Signed(map[string]string{"two.txt": "2\n"}, "")
	three := g.signed(map[string]string{"three.txt": "3\n"})
	edited, _ := g.v2Signed(map[string]string{"four.txt": "4\n"}, strings.Repeat("a", 40)) // it went on after its sign-off
	g.plan()
	if got, want := g.train(1), one.id+" "+v2+" "+three.id; got != want {
		t.Fatalf("the train has %q, want %q", got, want)
	}
	g.wantState(&v1Land{id: edited}, "edited", "needs a new one")
}

// Migrations take their place after main's newest in the train, and the change stays the signed one.
func TestMergeQueueOrdersMigrationsAndMarksReviews(t *testing.T) {
	t.Parallel()
	const dir = "internal/db/migrations/"
	g := newQueueRig(t)
	one := g.signed(map[string]string{dir + "20260102T0000_plants.sql": "CREATE TABLE plants (id int);\n", "app.txt": appLine3})
	drop := g.signed(map[string]string{dir + "20260102T0001_drop.sql": "ALTER TABLE first DROP COLUMN id;\n"})
	g.main(map[string]string{dir + "20260103T0000_main.sql": "SELECT 1;\n", "app.txt": strings.Replace("one\n\ntwo\n\nthree\n\nfour\n\nfive\n", "five", "FIVE", 1)})
	g.plan()
	g.wantTrain(1, one)
	g.wantTrain(2, drop) // what the queue cannot judge has a train of its own, and says why
	if got := g.one(`SELECT alone_why FROM repo_merge_queue WHERE run_id = $1`, drop.id); !strings.Contains(got, "cannot be sure to run") || !strings.Contains(got, "DROP COLUMN") {
		t.Errorf("alone because %q", got)
	}
	if got := g.one(`SELECT (migrations->0->>'from') || needs_second_review::text || review_why FROM repo_merge_queue WHERE run_id = $1`, one.id); !strings.HasPrefix(got, "20260102T0000_plants.sqltrue") || !strings.Contains(got, "app.txt") {
		t.Errorf("the train says %q", got)
	}
	if to := g.one(`SELECT migrations->0->>'to' FROM repo_merge_queue WHERE run_id = $1`, one.id); to <= "20260103T0000_main.sql" || !strings.HasSuffix(to, "_plants.sql") {
		t.Errorf("the migration becomes %q", to)
	}
}

// Its owner puts a change alone, turns the queue off and on, and the line follows at once.
func TestMergeQueueSoloAndOffSwitch(t *testing.T) {
	t.Parallel()
	g := newQueueRig(t)
	one := g.signed(map[string]string{"one.txt": "1\n"})
	two := g.start(map[string]string{"two.txt": "2\n"})
	two.must(two.orch, "next", "--summary", "built")
	if code, out := two.cli(two.orch, "ask", "--note", "-", "--solo", "early"); code == 0 || !strings.Contains(out, "sign-off step") {
		t.Fatalf("--solo before the sign-off: %d %s", code, out)
	}
	two.must(two.orch, "next", "--summary", "passed")
	two.must(two.orch, "ask", "--note", "-", "--solo", "moves every bed")
	g.handedOver(two)
	two.approve("")
	g.plan()
	g.wantTrain(1, one)
	g.wantTrain(2, two)
	if got := g.one(`SELECT solo_why FROM repo_merge_trains WHERE state = 'planned' AND position = 2`); !strings.Contains(got, "moves every bed") {
		t.Errorf("it is alone because %q", got)
	}
	owner := func(path, body string) {
		t.Helper()
		if rec := call(t, g.h, http.MethodPost, path, body, sameOriginFetch); rec.Code != http.StatusOK {
			t.Fatalf("POST %s: %d %s", path, rec.Code, rec.Body)
		}
	}
	// Off drops the plans in the same request, one under way too: what the host still says of it is late.
	g.exec(`UPDATE repo_queue_settings SET planned_at = now() - interval '1 hour'`)
	g.main(map[string]string{"other.txt": "o\n"})
	g.pass(g.engine())
	late := g.asked()
	owner("/api/queue/settings", `{"repo":"`+queueRepo+`","mode":"off"}`)
	if n := g.count(`SELECT count(*) FROM repo_merge_trains WHERE state IN ('assembling', 'planned')`); n != 0 {
		t.Fatalf("%d plans outlive the switch", n)
	}
	succeed(t, g.b, late, `{"queuePlan":{"mode":"shadow","base":"`+strings.Repeat("a", 40)+`"}}`)
	g.pass(g.engine())
	if n := g.count(`SELECT count(*) FROM repo_merge_trains WHERE state IN ('assembling', 'planned')`); n != 0 {
		t.Fatalf("%d plans while the queue is off", n)
	}
	if page := get(t, g.h, "/queue/releases", nil).Body.String(); !strings.Contains(page, "The queue is turned off here") {
		t.Error("/queue does not say that it is off")
	}
	// Land takes the owner's password, and changes nothing without it.
	if rec := call(t, g.h, http.MethodPost, "/api/queue/settings", `{"repo":"`+queueRepo+`","mode":"land"}`, sameOriginFetch); rec.Code != http.StatusForbidden {
		t.Fatalf("land without a password: %d %s", rec.Code, rec.Body)
	}
	if got := g.one(`SELECT mode FROM repo_queue_settings`); got != "off" {
		t.Fatalf("the refusal left the mode at %s", got)
	}
	owner("/api/queue/settings", `{"repo":"`+queueRepo+`","mode":"shadow"}`)
	g.plan()
	g.wantTrain(1, one)
	if n := g.count(`SELECT count(*) FROM repo_merge_trains WHERE mode <> 'shadow'`); n != 0 {
		t.Errorf("%d trains that are no shadow", n)
	}
	// The file on main turns it off for everyone.
	g.main(map[string]string{runner.QueueFile: "mode off\n"})
	g.exec(`UPDATE repo_queue_settings SET planned_at = now() - interval '1 hour'`)
	g.plan()
	if n := g.count(`SELECT count(*) FROM repo_merge_trains WHERE state = 'planned'`); n != 0 {
		t.Errorf("%d trains with the queue off on main", n)
	}
}

// A repository without a queue file has no part in any of it.
func TestARepositoryWithoutAQueueFileIsAsBefore(t *testing.T) {
	t.Parallel()
	g := newQueueRig(t)
	e2eGit(t, g.seed, "pull", "-q", "--rebase", "origin", "main")
	e2eGit(t, g.seed, "rm", "-q", runner.QueueFile)
	e2eGit(t, g.seed, "commit", "-q", "-m", "no queue")
	e2eGit(t, g.seed, "push", "-q", "origin", "HEAD:main")
	r := g.start(map[string]string{"one.txt": "1\n"}).toSignoff()
	r.approve("")
	// The ask started the same beside it, and says nothing of it: here it is waited for.
	base, head := strings.TrimSpace(e2eGit(t, r.work, "rev-parse", "origin/main")), strings.TrimSpace(e2eGit(t, r.work, "rev-parse", "HEAD"))
	var said strings.Builder
	if code := cli.CLI(t.Context(), []string{"hand-over", r.id, base, head}, g.getenv(r.orch, r.work), strings.NewReader(""), &said, &said, g.client); code != 0 || said.String() != "" {
		t.Errorf("handing it over: exit %d, %q", code, said.String())
	}
	g.pass(g.engine())
	if n := g.count(`SELECT (SELECT count(*) FROM repo_queue_settings) + (SELECT count(*) FROM repo_change_bundles) + (SELECT count(*) FROM repo_merge_trains)`); n != 0 || g.s3.count() != 0 {
		t.Errorf("%d rows and %d objects", n, g.s3.count())
	}
	if page := get(t, g.h, "/queue/releases", nil).Body.String(); !strings.Contains(page, "No repository has a merge queue yet") {
		t.Error("/queue does not say that there is none")
	}
}

// The server is replaced at each step: the next one goes on from what Postgres has, with one plan.
func TestMergeQueueGoesOnAfterARestartAtEachStep(t *testing.T) {
	t.Parallel()
	g := newQueueRig(t)
	restart := func() *workflow.Engine {
		return newServer(t, g.d, g.d.Owner, "v2", g.mod).srv.wf
	}
	one := g.askSignoff(g.start(map[string]string{"one.txt": "1\n"}))
	g.pass(restart()) // handed over, not approved
	g.wantState(one, "unsigned", "")
	one.approve("")
	two := g.signed(map[string]string{"two.txt": "2\n"})

	g.settle()
	// Several servers at once, as while one replaces another: one plan is asked for.
	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := range errs {
		e := restart()
		wg.Go(func() { errs[i] = e.ReconcileMergeQueue(context.WithoutCancel(t.Context())) })
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		t.Fatal(err)
	}
	if n := g.count(assembling); n != 1 {
		t.Fatalf("%d plans are asked for", n)
	}
	c := g.asked()
	result := g.make(c)
	trains := g.count(`SELECT count(*) FROM repo_merge_trains`) // that one, and what settle dropped

	// The plan ends while no server hears it; the next one finds it, once, however often it looks.
	g.exec(`UPDATE commands SET status = 'succeeded', result = $2, finished_at = now() WHERE id = $1`, c.ID, result)
	for range 3 {
		g.pass(restart())
	}
	g.wantTrain(1, one, two)
	if n := g.count(`SELECT count(*) FROM repo_merge_trains`); n != trains {
		t.Fatalf("%d trains, want %d", n, trains)
	}
	if n := g.count(`SELECT count(*) FROM repo_merge_train_items`); n != 2 {
		t.Fatalf("%d changes in trains", n)
	}
	succeed(t, g.b, c, result) // the host says it again
	if n := g.count(`SELECT count(*) FROM repo_merge_trains`); n != trains {
		t.Fatalf("%d trains after a repeated answer, want %d", n, trains)
	}

	// The host is gone in the middle of a plan: it expires, and is asked for again later.
	three := g.signed(map[string]string{"three.txt": "3\n"})
	g.settle()
	g.pass(restart())
	lost := g.asked()
	g.exec(`UPDATE commands SET status = 'expired', finished_at = now() WHERE id = $1`, lost.ID)
	g.pass(restart())
	g.wantTrain(1, one, two) // the last good plan stands
	if why := g.one(`SELECT plan_error FROM repo_queue_settings`); why == "" {
		t.Error("a lost plan is not said")
	}
	if n := g.count(assembling); n != 0 {
		t.Error("it is asked for again at once")
	}
	g.exec(`UPDATE repo_queue_settings SET plan_after = now() - interval '1 second'`)
	g.plan()
	g.wantTrain(1, one, two, three)

	// The line changes while a plan is made: that plan never shows, the next one has the line as it is.
	four := g.signed(map[string]string{"four.txt": "4\n"})
	g.settle()
	g.pass(restart())
	old := g.asked()
	oldResult := g.make(old)
	if _, err := restart(), g.engine().RemoveFromQueue(t.Context(), workflow.QueueActor{Account: g.acct(), Username: "someone"}, two.id, false, "not now"); err != nil {
		t.Fatal(err)
	}
	succeed(t, g.b, old, oldResult)
	g.wantTrain(1, one, three) // two left the plan that stands, and four is in none yet
	g.plan()
	g.wantTrain(1, one, three, four)
	g.wantState(two, "taken_out", "not now")
}

// A plan goes to the machine that runs the least, and after one failed, to another.
func TestMergeQueueAsksAnotherMachineAfterAFailure(t *testing.T) {
	t.Parallel()
	g := newQueueRig(t)
	g.signed(map[string]string{"one.txt": "1\n"})
	rep := wfReport()
	rep.Name = "host-2"
	rep.Paseo.Projects = []hostclient.Project{{ID: "/w/app", Name: "app", Kind: "git", Directory: "/w/app", OriginURL: "git" + "@github.com:acme/app.git"}}
	sendReport(t, g.h, rep)
	asked := func() string {
		t.Helper()
		g.exec(`UPDATE repo_queue_settings SET planned_at = NULL, plan_after = NULL`)
		g.pass(g.engine())
		return g.one(`SELECT host FROM repo_merge_trains WHERE state = 'assembling'`)
	}
	g.settle()
	if got := asked(); got != "host-2" { // host-1 has the run
		t.Fatalf("the plan is asked of %s", got)
	}
	g.exec(`UPDATE commands SET status = 'failed', error = 'an old git', finished_at = now() WHERE id = (SELECT command_id FROM repo_merge_trains WHERE state = 'assembling')`)
	g.pass(g.engine())
	if got := g.one(`SELECT plan_error FROM repo_queue_settings`); got != "an old git" {
		t.Errorf("the page says %q", got)
	}
	if got := asked(); got != "host-1" {
		t.Errorf("after a failure the plan is asked of %s again", got)
	}
}

func (g *queueRig) acct() int64 { return g.h.(*testServer).acct.ID }

// The store is down, slow or broken: the ask is made and answered all the same, and soon.
func TestAnAskNeverWaitsForTheHandOver(t *testing.T) {
	t.Parallel()
	hang := make(chan struct{})
	t.Cleanup(func() { close(hang) })
	for name, store := range map[string]http.HandlerFunc{
		"error": func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) },
		"hangs": func(_ http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body) // or the server does not see the caller go
			select {
			case <-hang:
			case <-r.Context().Done():
			}
		},
		"unreachable": nil,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newQueueRig(t)
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { store(w, r) }))
			if store == nil {
				srv.Close()
			} else {
				t.Cleanup(srv.Close)
			}
			down := g.s3.store()
			down.Endpoint, down.HTTP = srv.URL, srv.Client()
			g.engine().Bundles = down
			g.client = srv.Client()
			r := g.start(map[string]string{"one.txt": "1\n"})
			r.must(r.orch, "next", "--summary", "built")
			r.must(r.orch, "next", "--summary", "passed")
			at := time.Now()
			out := r.must(r.orch, "ask", "--note", "-")
			if took := time.Since(at); took > 5*time.Second { // TestAnAskIsOverWhileTheStoreHangs has the strict limit
				t.Errorf("the ask took %s", took)
			}
			if !strings.Contains(out, "Asked Zach") || strings.Contains(out, "merge queue") {
				t.Errorf("the ask says %q", out)
			}
			if r.events("ask") != 1 || g.count(`SELECT count(*) FROM signoff_changes WHERE run_id = $1 AND sha <> ''`, r.id) != 1 {
				t.Error("the ask or its change is not kept")
			}
			r.approve("")
			// It was tried, beside the ask.
			for until := time.Now().Add(30 * time.Second); g.count(`SELECT count(*) FROM repo_change_bundles`) == 0; time.Sleep(20 * time.Millisecond) {
				if time.Now().After(until) {
					t.Fatal("the change was never handed over")
				}
			}
			g.pass(g.engine())
			g.wantState(r, "no_bundle", "not handed over")
		})
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// A host hands over one object, for a run of its own, of a bounded size, through a URL that lasts
// minutes; and reads none that no plan of its own names.
func TestChangeBundleRoutesAreNarrow(t *testing.T) {
	t.Parallel()
	g := newQueueRig(t)
	r := g.signed(map[string]string{"one.txt": "1\n"})
	head, base := strings.TrimSpace(e2eGit(t, r.work, "rev-parse", "HEAD")), strings.TrimSpace(e2eGit(t, r.work, "rev-parse", "origin/main"))
	post := func(host, path, body string, want int) map[string]string {
		t.Helper()
		rec := call(t, anon(g.h), http.MethodPost, path, body, map[string]string{"Authorization": "Bearer " + keyOf(t, g.h, host)})
		if rec.Code != want {
			t.Fatalf("POST %s as %s: %d %s, want %d", path, host, rec.Code, rec.Body, want)
		}
		var out map[string]string
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return out
	}
	ask := func(head string, size int64) string {
		return fmt.Sprintf(`{"head":%q,"base":%q,"bytes":%d,"sha256":%q}`, head, base, size, strings.Repeat("b", 64))
	}
	at := "/api/workflow-runs/" + r.id + "/change-bundle"
	post("host-2", at, ask(head, 10), http.StatusForbidden)
	for _, size := range []int64{0, -1, runner.MaxChangeBundle + 1} {
		post("host-1", at, ask(head, size), http.StatusBadRequest)
	}
	post("host-1", at, ask(head, runner.MaxChangeBundle), http.StatusOK)
	post("host-1", at, ask(strings.Repeat("c", 40), 10), http.StatusConflict) // not the commit it asked a sign-off for
	post("host-1", "/api/workflow-runs/00000000-0000-4000-8000-000000000000/change-bundle", ask(head, 10), http.StatusNotFound)
	if rec := call(t, g.h, http.MethodPost, at, ask(head, 10), sameOriginFetch); rec.Code != http.StatusUnauthorized {
		t.Errorf("a browser hands over a bundle: %d", rec.Code)
	}

	up := post("host-1", at, ask(head, 10), http.StatusOK)
	req, err := http.NewRequest(http.MethodPut, up["url"], nil)
	if err != nil {
		t.Fatal(err)
	}
	if q := req.URL.Query(); q.Get("X-Amz-Expires") != "300" || !strings.HasSuffix(req.URL.Path, "/change-bundles/"+fmt.Sprint(g.acct())+"/"+r.id+"/"+up["id"]) {
		t.Errorf("the upload URL is for %s, %s seconds", req.URL.Path, q.Get("X-Amz-Expires"))
	}
	done := at + "/" + up["id"] + "/complete"
	post("host-1", done, `{}`, http.StatusConflict) // nothing is there
	g.s3.mu.Lock()
	g.s3.objects[req.URL.Path] = []byte("too short")
	g.s3.mu.Unlock()
	post("host-1", done, `{}`, http.StatusConflict)
	g.s3.mu.Lock()
	g.s3.objects[req.URL.Path] = []byte("ten bytes!")
	g.s3.mu.Unlock()
	post("host-2", done, `{}`, http.StatusForbidden)
	post("host-1", done, `{}`, http.StatusOK)
	if again := post("host-1", at, ask(head, 10), http.StatusOK); again["id"] != up["id"] || again["url"] != "" {
		t.Errorf("a bundle that is there is uploaded again: %v", again)
	}

	// No route lists or reads them, but for the host of a plan that names one, while it plans.
	for _, path := range []string{at, at + "/" + up["id"], "/api/queue/plans"} {
		if rec := call(t, anon(g.h), http.MethodGet, path, "", map[string]string{"Authorization": "Bearer " + keyOf(t, g.h, "host-1")}); rec.Code != http.StatusNotFound && rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("GET %s: %d", path, rec.Code)
		}
	}
	g.pass(g.engine())
	c := g.asked()
	var q runner.PlanRequest
	if err := json.Unmarshal(c.Args, &q); err != nil || len(q.Items) != 1 {
		t.Fatalf("%+v, %v", q, err)
	}
	if strings.Contains(string(c.Args), "X-Amz") {
		t.Error("the plan command holds a URL")
	}
	read := "/api/queue/plans/" + c.ID + "/bundles/"
	other := g.one(`SELECT id::text FROM repo_change_bundles WHERE id <> $1 ORDER BY created_at LIMIT 1`, q.Items[0].Bundle)
	post("host-2", read+q.Items[0].Bundle, `{}`, http.StatusNotFound)
	post("host-1", read+other, `{}`, http.StatusNotFound)
	if url := post("host-1", read+q.Items[0].Bundle, `{}`, http.StatusOK)["url"]; !strings.Contains(url, "X-Amz-Expires=300") {
		t.Errorf("the URL to read it: %q", url)
	}
	g.exec(`UPDATE repo_merge_trains SET state = 'dropped', ended_at = now()`)
	post("host-1", read+q.Items[0].Bundle, `{}`, http.StatusNotFound)
}

func TestChangeBundlesAreDeleted(t *testing.T) {
	t.Parallel()
	g := newQueueRig(t)
	sweep := func() {
		t.Helper()
		if err := g.engine().SweepChangeBundles(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	why := func(r *v1Land) string {
		return g.one(`SELECT coalesce(string_agg(CASE WHEN deleted_at IS NULL THEN 'kept' ELSE deleted_why END, ' ' ORDER BY created_at), '') FROM repo_change_bundles WHERE run_id = $1`, r.id)
	}
	kept, old, over, twice := g.signed(map[string]string{"1.txt": "1\n"}), g.signed(map[string]string{"2.txt": "2\n"}), g.signed(map[string]string{"3.txt": "3\n"}), g.signed(map[string]string{"4.txt": "4\n"})
	twice.commit(map[string]string{"4.txt": "44\n"})
	twice.must(twice.orch, "ask", "--note", "-")
	g.handedOver(twice)
	if n := g.s3.count(); n != 5 {
		t.Fatalf("%d objects", n)
	}
	g.exec(`UPDATE workflow_runs SET status = 'canceled', finished_at = now() WHERE id = $1`, over.id)
	g.exec(`UPDATE repo_change_bundles SET expires_at = now() - interval '1 second' WHERE run_id = $1`, old.id)
	sweep() // each upload URL still works: nothing goes before it is over
	if n := g.s3.count(); n != 5 {
		t.Fatalf("%d objects while they can still be written", n)
	}
	g.exec(`UPDATE repo_change_bundles SET upload_expires_at = now() - interval '1 second'`)
	g.engine().Bundles = brokenStore{g.s3.store()}
	if err := g.engine().SweepChangeBundles(t.Context()); err == nil {
		t.Error("a delete that failed is not said")
	}
	if n := g.count(`SELECT count(*) FROM repo_change_bundles WHERE deleted_at IS NOT NULL`); n != 0 {
		t.Errorf("%d are taken for deleted", n)
	}
	g.engine().Bundles = g.s3.store()
	sweep()
	for r, want := range map[*v1Land]string{kept: "kept", old: "expired", over: "run_ended", twice: "superseded kept"} {
		if got := why(r); got != want {
			t.Errorf("%q, want %q", got, want)
		}
	}
	if n := g.s3.count(); n != 2 {
		t.Errorf("%d objects are left, want 2", n)
	}
	g.exec(`UPDATE repo_change_bundles SET uploaded_at = NULL, created_at = now() - interval '2 hours' WHERE run_id = $1`, kept.id)
	sweep()
	if got := why(kept); got != "not_uploaded" {
		t.Errorf("an upload that never ended: %q", got)
	}
}

type brokenStore struct{ workflow.BundleStore }

func (brokenStore) Delete(context.Context, string) error { return errors.New("down") }

// Stopping and reordering are apart, both lists start empty, and only the owner fills them.
func TestWhoMayActOnTheMergeQueue(t *testing.T) {
	t.Parallel()
	g := newQueueRig(t)
	one, two := g.signed(map[string]string{"one.txt": "1\n"}), g.signed(map[string]string{"two.txt": "2\n"})
	g.plan()
	g.wantTrain(1, one, two)
	if got := g.one(`SELECT mode || stopped::text || cardinality(stop_bot_slugs) || cardinality(reorder_bot_slugs) FROM repo_queue_settings`); got != "shadowfalse00" {
		t.Fatalf("the settings start as %q", got)
	}
	repo := `{"repo":"` + queueRepo + `"}`
	first, out := "items/"+two.id+"/prioritize", "items/"+one.id+"/remove"

	// These routes are the owner's, in a browser: no token and no host's key opens them.
	key := keyOf(t, g.h, "host-1")
	_, token := issueAgentToken(t, g.h, key, `{"scope":"all","actions":["input"],"ttl":"1h","reason":"tests"}`)
	for path, body := range map[string]string{"stop": repo, "start": repo, first: `{}`, out: `{}`, "settings": `{"repo":"` + queueRepo + `","mode":"off"}`} {
		for who, hdr := range map[string]map[string]string{"an agent token": {"Authorization": "Bearer " + token}, "a host": {"Authorization": "Bearer " + key}, "no one": sameOriginFetch} {
			if rec := call(t, anon(g.h), http.MethodPost, "/api/queue/"+path, body, hdr); rec.Code != http.StatusUnauthorized && rec.Code != http.StatusForbidden {
				t.Errorf("%s posts %s: %d %s", who, path, rec.Code, rec.Body)
			}
		}
	}
	as := func(path, body string, want int) {
		t.Helper()
		if rec := call(t, g.h, http.MethodPost, "/api/queue/"+path, body, sameOriginFetch); rec.Code != want {
			t.Errorf("POST %s: %d %s, want %d", path, rec.Code, rec.Body, want)
		}
	}
	for _, slug := range []string{"gardener", "stopper", "sorter"} {
		g.exec(`INSERT INTO bots (account_id, slug, name, provider, model, bg_provider, bg_model) VALUES ($1, $2, $2, 'example', 'example', 'example', 'example')`, g.acct(), slug)
	}
	as("settings", `{"repo":"`+queueRepo+`","stopBotSlugs":["nobody"]}`, http.StatusBadRequest)
	as("settings", `{"repo":"`+queueRepo+`","stopBotSlugs":["stopper","gardener"]}`, http.StatusOK)
	as("settings", `{"repo":"`+queueRepo+`","reorderBotSlugs":["sorter"]}`, http.StatusOK)
	if got := g.one(`SELECT array_to_string(stop_bot_slugs, ',') || ' ' || array_to_string(reorder_bot_slugs, ',') FROM repo_queue_settings`); got != "gardener,stopper sorter" {
		t.Errorf("the lists are %q", got)
	}
	as("stop", `{"repo":"`+queueRepo+`","why":"a rollback"}`, http.StatusOK)
	if got := g.one(`SELECT stopped_reason FROM repo_queue_settings WHERE stopped AND stopped_by LIKE 'account:%'`); got != "a rollback" {
		t.Errorf("stopped for %q", got)
	}
	three := g.signed(map[string]string{"three.txt": "3\n"})
	g.pass(g.engine())
	if n := g.count(assembling); n != 0 {
		t.Error("a stopped queue plans")
	}
	as("start", repo, http.StatusOK)
	as(first, `{}`, http.StatusOK)
	g.plan()
	g.wantTrain(1, two, one, three)
	as(out, `{"why":"not yet"}`, http.StatusOK)
	g.plan()
	g.wantTrain(1, two, three)
	g.wantState(one, "taken_out", ": not yet")
	as(out, `{"undo":true}`, http.StatusOK)
	as("items/"+one.id+"/prioritize", `{}`, http.StatusOK)
	g.plan()
	g.wantTrain(1, one, two, three)

	as("items/00000000-0000-4000-8000-000000000000/remove", `{}`, http.StatusNotFound)
	as("stop", `{"repo":"github.com/acme/other"}`, http.StatusNotFound)
	if n := g.count(`SELECT count(*) FROM audit_events WHERE object_type = 'merge_queue' AND result = 'done'`); n != 8 {
		t.Errorf("%d audit records, want 8", n)
	}
	var kinds []string
	if err := g.d.Owner.QueryRow(t.Context(), `SELECT array_agg(DISTINCT kind) FROM repo_queue_events`).Scan(&kinds); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"settings", "stopped", "started", "taken_out", "put_back", "put_first", "planned"} {
		if !slices.Contains(kinds, k) {
			t.Errorf("no %s event: %v", k, kinds)
		}
	}
}
