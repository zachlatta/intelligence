package web

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/cli"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// finishRefused checks that move is refused with a text that has every one of want, and that the run
// is where it was: running, at the same step, with no event added.
func (r *v1Land) finishRefused(args []string, want ...string) string {
	r.g.t.Helper()
	_, at := r.step()
	before := countRows(r.g.t, r.g.d, `SELECT count(*) FROM workflow_run_events WHERE run_id = $1`, r.id)
	code, out := r.cli(r.orch, args...)
	if code == 0 {
		r.g.t.Fatalf("%v finished the run:\n%s", args, out)
	}
	for _, w := range want {
		if !strings.Contains(out, w) {
			r.g.t.Fatalf("%v: the refusal lacks %q:\n%s", args, w, out)
		}
	}
	r.at(at)
	if n := countRows(r.g.t, r.g.d, `SELECT count(*) FROM workflow_run_events WHERE run_id = $1`, r.id); n != before {
		r.g.t.Fatalf("a refused %v added %d events", args, n-before)
	}
	return out
}

func (r *v1Land) finished() {
	r.g.t.Helper()
	r.must(r.orch, "done", "--summary", "finished")
	if status, _ := r.step(); status != workflow.Succeeded {
		r.g.t.Fatalf("the run is %s, want succeeded", status)
	}
}

// pushes lands the run's HEAD on main and reports it, as a V1 run does.
func (r *v1Land) pushes() {
	r.g.t.Helper()
	e2eGit(r.g.t, r.work, "pull", "-q", "--rebase", "origin", "main")
	base := e2eGit(r.g.t, r.work, "rev-parse", "origin/main")
	time.Sleep(1100 * time.Millisecond) // Git keeps whole seconds: this push is plainly after what was committed before
	e2eGit(r.g.t, r.work, "push", "-q", "origin", "HEAD:main")
	r.must(r.orch, "landed", "--range", base+"..HEAD")
}

// threeWays is what a refusal over unlanded commits must offer.
var threeWays = []string{"1 commit", "not on origin/main", "land", "--by <run id>", "--nothing '<why>'"}

func TestARunCannotFinishWhileItsCommitsAreOffMain(t *testing.T) {
	t.Parallel()
	g := newSignoffRig(t, "app")
	r := g.start(map[string]string{"app.txt": appLine3})
	r.finishRefused([]string{"done", "--summary", "all landed on main"}, threeWays...) // words are no evidence
	// The same from another directory: the run's own workspace is read, not the shell's.
	work := r.work
	r.work = g.seed
	r.finishRefused([]string{"done"}, threeWays...)
	r.work = work

	// At the last step next and skip are finishes too.
	r.approved()
	r.finishRefused([]string{"next", "--summary", "ok"}, threeWays...)
	r.finishRefused([]string{"skip", "--why", "nothing to do"}, threeWays...)

	// Nothing to land needs a reason, covers the commits it was said of, and no later one.
	if code, out := r.cli(r.orch, "landed", "--nothing", "  "); code == 0 {
		t.Fatalf("nothing to land with no reason: %s", out)
	}
	r.must(r.orch, "landed", "--nothing", "A trial of the layout; nobody wants it kept.")
	r.commit(map[string]string{"later.txt": "later\n"})
	r.finishRefused([]string{"done"}, "2 commits", "not on origin/main")
	r.must(r.orch, "landed", "--nothing", "A trial of the layout; nobody wants it kept.")
	r.finished()
	code, res := sqlPost(t, g.h, q(`SELECT kind, reason FROM workflow_run_landing_answers WHERE run_id = '`+r.id+`'`))
	if code != 200 || len(res.Rows) != 1 || res.Rows[0][0] != "nothing" || !strings.Contains(res.Rows[0][1].(string), "trial") {
		t.Fatalf("the recorded answer: %d %+v", code, res)
	}
}

func TestARunThatLandedItselfFinishesOnceItSaysHowTheLiveCheckWent(t *testing.T) {
	t.Parallel()
	g := newSignoffRig(t, "app")
	r := g.start(map[string]string{"app.txt": appLine3})
	r.pushes()
	r.finishRefused([]string{"done", "--summary", "checked live, all good"}, "live check", "live-check --run "+r.id, "--done", "--open", "--owner", "--by")
	r.must(r.orch, "live-check", "--done", "The page shows THREE in capitals.", "--link", "https://app.example.com/list")
	// A check from before a later land says nothing about it.
	r.commit(map[string]string{"second.txt": "second\n"})
	r.pushes()
	r.finishRefused([]string{"done"}, "live check")
	r.must(r.orch, "live-check", "--done", "The second file is served.")
	r.finished()
	page := get(t, g.h, "/workflow-runs/"+r.id, nil).Body.String()
	for _, want := range []string{"Live checks", "The page shows THREE in capitals.", `href="https://app.example.com/list"`} {
		if !strings.Contains(page, want) {
			t.Errorf("the run page lacks %q", want)
		}
	}
}

func TestARunLandedInABatchNamesTheRunThatLandedIt(t *testing.T) {
	t.Parallel()
	g := newSignoffRig(t, "app")
	r, carrier := g.start(map[string]string{"app.txt": appLine3}), g.start(map[string]string{"batch.txt": "batch\n"})
	const ghost = "11111111-1111-4111-8111-111111111111"
	for _, by := range []string{ghost, carrier.id} { // unknown, and one that landed nothing
		if code, out := r.cli(r.orch, "landed", "--by", by); code == 0 || !strings.Contains(out, "no landing") && !strings.Contains(out, "no run") {
			t.Fatalf("named %s, which landed nothing: %d %s", by, code, out)
		}
	}
	r.finishRefused([]string{"done"}, threeWays...)
	// The carrier takes the change with an edit of its own, so main has no commit like the run's.
	carrier.commit(map[string]string{"app.txt": strings.Replace(appLine3, "THREE", "THREE!", 1)})
	carrier.pushes()
	r.finishRefused([]string{"done"}, threeWays...)
	r.must(r.orch, "landed", "--by", carrier.id)

	// A run on another repository did not land it.
	other := g.start(map[string]string{"x.txt": "x\n"})
	if _, err := g.d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET repo = '/w/other' WHERE id = $1`, other.id); err != nil {
		t.Fatal(err)
	}
	if code, out := other.cli(other.orch, "landed", "--by", carrier.id); code == 0 || !strings.Contains(out, "another repository") {
		t.Fatalf("named a run of another repository: %d %s", code, out)
	}

	// Its live check is open: what, who and by when, each needed.
	r.finishRefused([]string{"done"}, "live check")
	for _, args := range [][]string{
		{"--open", "Watch the first import"},
		{"--open", "Watch the first import", "--owner", "import-bot"},
		{"--open", "Watch the first import", "--by", "24h"},
		{"--open", "Watch the first import", "--owner", "import-bot", "--by", "2020-01-01T00:00:00Z"},
		{"--open", " ", "--owner", "import-bot", "--by", "24h"},
		{"--done", " "},
		{"--done", "Fine", "--link", "javascript:alert(1)"},
	} {
		if code, out := r.cli(r.orch, append([]string{"live-check"}, args...)...); code == 0 {
			t.Fatalf("live-check %q was taken: %s", args, out)
		}
	}
	r.finishRefused([]string{"done"}, "live check")
	for range 2 { // an identical retry adds nothing
		r.must(r.orch, "live-check", "--open", "Watch the first import", "--owner", "import-bot", "--by", "24h")
	}
	r.finished()
	open := func() [][]any {
		t.Helper()
		code, res := sqlPost(t, g.h, q(`SELECT id::text, what, owner, overdue FROM workflow_live_checks_open WHERE run_id = '`+r.id+`'`))
		if code != 200 {
			t.Fatalf("the open view: %d %+v", code, res)
		}
		return res.Rows
	}
	rows := open()
	if len(rows) != 1 || rows[0][1] != "Watch the first import" || rows[0][2] != "import-bot" || rows[0][3] != false {
		t.Fatalf("open checks: %+v", rows)
	}
	id := rows[0][0].(string)
	page := func() string { return get(t, g.h, "/workflow-runs/"+r.id, nil).Body.String() }
	if p := page(); !strings.Contains(p, "Watch the first import") || !strings.Contains(p, "import-bot") || !strings.Contains(p, "live-check-"+id) {
		t.Fatal("the run page does not show the open check")
	}

	// Later its owner, an agent on another host, closes it with a result to open.
	key2 := map[string]string{"Authorization": "Bearer " + keyOf(t, g.h, "host-2"), workflow.AgentHeader: "import-agent"}
	closeIt := func(header map[string]string, body string) int {
		return call(t, anon(g.h), http.MethodPost, "/api/live-checks/"+id+"/close", body, header).Code
	}
	if code := closeIt(nil, `{"result":"ok"}`); code != http.StatusUnauthorized && code != http.StatusForbidden {
		t.Fatalf("closed by no one: %d", code)
	}
	if code := closeIt(key2, `{"result":"  "}`); code != http.StatusBadRequest {
		t.Fatalf("closed with no result: %d", code)
	}
	const done = `{"result":"The first import brought 12 rows.","link":"https://app.example.com/imports/1"}`
	for range 2 { // a retry of the same close is taken
		if code := closeIt(key2, done); code != http.StatusOK {
			t.Fatalf("close: %d", code)
		}
	}
	if code := closeIt(key2, `{"result":"something else"}`); code != http.StatusConflict {
		t.Fatalf("rewrote a closed check: %d", code)
	}
	if rows := open(); len(rows) != 0 {
		t.Fatalf("still open: %+v", rows)
	}
	p := page()
	for _, want := range []string{"The first import brought 12 rows.", `href="https://app.example.com/imports/1"`, "import-agent"} {
		if !strings.Contains(p, want) {
			t.Errorf("the run page lacks %q", want)
		}
	}
	if status, _ := r.step(); status != workflow.Succeeded {
		t.Errorf("closing the check left the run %s", status)
	}
}

// The owner may be a person: they close it from the run page, through the same route.
func TestALiveCheckIsClosedFromTheBrowserAndByTheCLI(t *testing.T) {
	t.Parallel()
	g := newSignoffRig(t, "app")
	r := g.start(notesOnly)
	r.must(r.orch, "live-check", "--open", "Look at the sign", "--owner", "reviewer", "--by", "3d")
	r.must(r.orch, "live-check", "--open", "Read the first bill", "--owner", "bill-bot", "--by", "3d")
	ids := func() (out []string) {
		_, res := sqlPost(t, g.h, q(`SELECT id::text FROM workflow_live_checks_open ORDER BY id`))
		for _, row := range res.Rows {
			out = append(out, row[0].(string))
		}
		return out
	}
	open := ids()
	if len(open) != 2 {
		t.Fatalf("%d open checks, want 2", len(open))
	}
	if rec := call(t, g.h, http.MethodPost, "/api/live-checks/"+open[0]+"/close", `{"result":"It is straight."}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("browser: %d %s", rec.Code, rec.Body)
	}
	var out, errb bytes.Buffer
	args := []string{"live-check", "--close", open[1], "--result", "It is 4 dollars.", "--link", "https://bills.example.com/1"}
	if code := cli.CLI(t.Context(), args, g.getenv("bill-agent", t.TempDir()), strings.NewReader(""), &out, &errb, g.srv.Client()); code != 0 {
		t.Fatalf("CLI: %d %s", code, errb.String())
	}
	if left := ids(); len(left) != 0 {
		t.Fatalf("still open: %v", left)
	}
	if rec := call(t, g.h, http.MethodPost, "/api/live-checks/999999/close", `{"result":"x"}`, sameOriginFetch); rec.Code != http.StatusNotFound {
		t.Fatalf("no such check: %d", rec.Code)
	}
}

// notesOnly is a harmless change for runs whose change does not matter.
var notesOnly = map[string]string{"notes.txt": "notes\n"}

// gitAt is git in dir with its commits dated at.
func gitAt(t *testing.T, dir string, at time.Time, args ...string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	date := at.Format(time.RFC3339)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@example.com", "GIT_COMMITTER_NAME=a",
		"GIT_COMMITTER_EMAIL=a@example.com", "GIT_AUTHOR_DATE="+date, "GIT_COMMITTER_DATE="+date)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func TestARunWithNoCodeNoticesNothing(t *testing.T) {
	t.Parallel()
	g := newSignoffRig(t, "app")
	clean := func() *v1Land {
		r := g.start(notesOnly)
		e2eGit(t, r.work, "reset", "-q", "--hard", "origin/main")
		return r
	}
	clean().finished()

	// Scratch files are not commits.
	scratch := clean()
	writeIn(t, scratch.work, "scratch.txt", "scratch\n")
	scratch.finished()

	// It read branches others are working on, one of them right now: those commits are not its own.
	reader := clean()
	theirs := g.start(map[string]string{"theirs.txt": "theirs\n"})
	e2eGit(t, theirs.work, "push", "-q", "origin", "HEAD:refs/heads/theirs")
	e2eGit(t, reader.work, "fetch", "-q", "origin")
	e2eGit(t, reader.work, "checkout", "-q", "theirs")
	reader.finished()
	// Reading then catching up with what others landed is no landing of its own.
	caught := clean()
	g.main(map[string]string{"news.txt": "news\n"})
	e2eGit(t, caught.work, "pull", "-q", "--rebase", "origin", "main")
	caught.finished()

	// It works in a directory that is no repository.
	plain := clean()
	if _, err := g.d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET repo = $2 WHERE id = $1`, plain.id, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	plain.worksIn(t.TempDir())
	plain.finished()

	// Handing its request over needs no words about code either.
	into := g.start(notesOnly)
	steered := clean()
	steered.must(steered.orch, "steer", "--into", into.id, "--note", "-")
	if status, _ := steered.step(); status != workflow.Succeeded {
		t.Fatalf("the steered run is %s", status)
	}
	if n := countRows(t, g.d, `SELECT count(*) FROM workflow_run_events WHERE kind IN ('landed_by', 'nothing_to_land', 'live_check')`); n != 0 {
		t.Errorf("%d answers recorded for runs with no code", n)
	}
}

func TestARepositoryWithNoRemoteIsHeldToItsOwnBaseBranch(t *testing.T) {
	t.Parallel()
	g := newSignoffRig(t, "app")
	for _, base := range []string{"main", "trunk"} {
		r := g.start(notesOnly)
		r.worksIn(filepath.Join(t.TempDir(), "local"))
		e2eGit(t, filepath.Dir(r.work), "init", "-q", "-b", base, r.work)
		writeIn(t, r.work, "a.txt", "a\n")
		e2eGit(t, r.work, "add", ".")
		gitAt(t, r.work, time.Now().Add(-48*time.Hour), "commit", "-q", "-m", "before")
		e2eGit(t, r.work, "branch", "other")
		e2eGit(t, r.work, "checkout", "-q", "-b", "work")
		r.commit(map[string]string{"b.txt": "b\n"})
		r.finishRefused([]string{"done"}, "1 commit", "not on "+base, "--by <run id>", "--nothing '<why>'")
		// Leaving the branch does not leave the work behind.
		e2eGit(t, r.work, "checkout", "-q", base)
		r.finishRefused([]string{"done"}, "1 commit", "not on "+base)
		e2eGit(t, r.work, "merge", "-q", "--ff-only", "work")
		r.finishRefused([]string{"done"}, "live check")
		r.must(r.orch, "live-check", "--done", "The list opens.")
		r.finished()
	}

	// Commits made straight on its only branch are on its base branch.
	direct := g.start(notesOnly)
	direct.worksIn(filepath.Join(t.TempDir(), "direct"))
	e2eGit(t, filepath.Dir(direct.work), "init", "-q", "-b", "trunk", direct.work)
	writeIn(t, direct.work, "a.txt", "a\n")
	e2eGit(t, direct.work, "add", ".")
	e2eGit(t, direct.work, "commit", "-q", "-m", "first")
	direct.finishRefused([]string{"done"}, "live check")
	direct.must(direct.orch, "live-check", "--done", "The list opens.")
	direct.finished()
}

// Main has the work in other commits: squashed into one, or rebased by whoever pushed it.
func TestASquashedOrRebasedLandingCounts(t *testing.T) {
	t.Parallel()
	g := newSignoffRig(t, "app")
	rebased := g.start(map[string]string{"app.txt": appLine3})
	g.main(map[string]string{"other.txt": "other\n"})
	e2eGit(t, g.seed, "fetch", "-q", rebased.work, "HEAD")
	e2eGit(t, g.seed, "cherry-pick", "FETCH_HEAD")
	e2eGit(t, g.seed, "push", "-q", "origin", "HEAD:main")

	squashed := g.start(map[string]string{"one.txt": "one\n"})
	squashed.commit(map[string]string{"two.txt": "two\n"})
	e2eGit(t, g.seed, "fetch", "-q", squashed.work, "HEAD")
	e2eGit(t, g.seed, "merge", "-q", "--squash", "FETCH_HEAD")
	e2eGit(t, g.seed, "commit", "-q", "-m", "squashed")
	e2eGit(t, g.seed, "push", "-q", "origin", "HEAD:main")
	// Main moved on over the same lines since: the squash is still found.
	g.main(map[string]string{"two.txt": "two, edited later\n"})

	for name, r := range map[string]*v1Land{"rebased": rebased, "squashed": squashed} {
		out := r.finishRefused([]string{"done"}, "live check") // landed, so only its live check is asked
		if strings.Contains(out, "not on origin/main") {
			t.Fatalf("%s: a landed change reads as unlanded:\n%s", name, out)
		}
		r.must(r.orch, "live-check", "--done", "Seen on the page.")
		r.finished()
	}
	// Landed with a conflict resolved: main has another change, so the run names who landed it.
	resolved := g.start(map[string]string{"app.txt": strings.Replace(appLine3, "four", "FOUR", 1)})
	carrier := g.start(notesOnly)
	e2eGit(t, carrier.work, "fetch", "-q", resolved.work, "HEAD")
	e2eGit(t, carrier.work, "cherry-pick", "FETCH_HEAD")
	writeIn(t, carrier.work, "app.txt", strings.Replace(appLine3, "four", "FOUR, resolved", 1))
	e2eGit(t, carrier.work, "add", ".")
	e2eGit(t, carrier.work, "commit", "-q", "--amend", "--no-edit")
	carrier.pushes()
	resolved.finishRefused([]string{"done"}, threeWays...)
	resolved.must(resolved.orch, "landed", "--by", carrier.id)
	resolved.must(resolved.orch, "live-check", "--done", "Seen on the page.")
	resolved.finished()
	// Amended after it landed, in the same second: the newer version is not on main.
	amended := g.start(map[string]string{"amended.txt": "one\n"})
	amended.pushes()
	at := e2eGit(t, amended.work, "log", "-1", "--format=%cI")
	when, err := time.Parse(time.RFC3339, at)
	if err != nil {
		t.Fatal(err)
	}
	writeIn(t, amended.work, "amended.txt", "two\n")
	e2eGit(t, amended.work, "add", ".")
	gitAt(t, amended.work, when, "commit", "-q", "--amend", "--no-edit")
	amended.finishRefused([]string{"done"}, threeWays...)
	// One more commit after the squash is not landed.
	late := g.start(map[string]string{"late.txt": "late\n"})
	late.pushes()
	late.commit(map[string]string{"later.txt": "later\n"})
	late.finishRefused([]string{"done"}, threeWays...)
}

// sockPost posts body to a route of run through its agent socket.
func (g *v2Rig) sockPost(run, route, body string) (int, string) {
	g.t.Helper()
	sock := filepath.Join(g.state, strings.ReplaceAll(run, "-", "")[:12], "io", runner.AgentSockName)
	c := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", sock)
	}}}
	defer c.CloseIdleConnections()
	req, err := http.NewRequestWithContext(g.t.Context(), http.MethodPost, "http://agent/api/workflow-runs/"+run+route, strings.NewReader(body))
	if err != nil {
		g.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.Do(req)
	if err != nil {
		g.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var b bytes.Buffer
	_, _ = b.ReadFrom(resp.Body)
	return resp.StatusCode, b.String()
}

// seenLive records run's live check through its socket, as a run whose code landed does before it ends.
func (g *v2Rig) seenLive(run string) {
	g.t.Helper()
	if code, msg := g.sockPost(run, "/live-checks", `{"done":"It works."}`); code != http.StatusOK {
		g.t.Fatalf("live check: %d %s", code, msg)
	}
}

// keepsItsWork says of run's commits that nothing was to land, as one with no land step does.
func (g *v2Rig) keepsItsWork(run string) {
	g.t.Helper()
	if code, msg := g.sockMove(run, "", `{"move":"landed","nothing":"The work stays in the run."}`); code != http.StatusOK {
		g.t.Fatalf("nothing to land: %d %s", code, msg)
	}
}

func TestV2RunsKeepTheSameFinishRule(t *testing.T) {
	t.Parallel()
	g, runs := landRig(t, 6)
	lands, batched, dropped, unchanged, steers, direct := runs[0], runs[1], runs[2], runs[3], runs[4], runs[5]
	const done = `{"move":"done","summary":"done"}` // the host brings the evidence, whatever the caller sends
	ways := []string{"not delivered", "landed --run", "--by <run id>", "--nothing '<why>'"}

	g.accepted(unchanged.id, unchanged.orch, done)

	batched.commit(t, "batched", map[string]string{"batched.md": "batched\n"})
	g.refused(batched.id, batched.orch, done, 0, ways...)
	dropped.commit(t, "dropped", map[string]string{"dropped.md": "dropped\n"})
	if msg := g.refused(dropped.id, dropped.orch, done, 0, ways...); strings.Contains(msg, "workflow fail") {
		t.Fatalf("the refusal says to fail the run too:\n%s", msg)
	}
	g.accepted(dropped.id, dropped.orch, `{"move":"landed","nothing":"The report is in the answer."}`)
	dropped.commit(t, "more", map[string]string{"more.md": "more\n"}) // not what it was said of
	g.refused(dropped.id, dropped.orch, done, 0, ways...)
	g.accepted(dropped.id, dropped.orch, `{"move":"landed","nothing":"The report is in the answer."}`)
	g.accepted(dropped.id, dropped.orch, done)

	lands.commit(t, "lands", map[string]string{"lands.md": "lands\n"})
	g.accepted(lands.id, lands.orch, `{"move":"next","summary":"built"}`)
	g.deliver()
	if code, msg := g.sockMove(batched.id, batched.orch, `{"move":"landed","by":"`+lands.id+`"}`); code == http.StatusOK {
		t.Fatalf("named a run that has not landed: %s", msg)
	}
	time.Sleep(1100 * time.Millisecond) // this land is plainly after the batched run's commit
	g.accepted(lands.id, lands.orch, `{"move":"land"}`)
	g.deliverUntil("it landed", func() bool { return g.landStatuses()["landed"] == 1 })
	g.refused(lands.id, lands.orch, done, 1, "live check", "live-check --run "+lands.id)
	if code, msg := g.sockPost(lands.id, "/live-checks", `{"done":"The page is up."}`); code != http.StatusOK {
		t.Fatalf("live check through the socket: %d %s", code, msg)
	}
	g.accepted(lands.id, lands.orch, done)

	g.accepted(batched.id, batched.orch, `{"move":"landed","by":"`+lands.id+`"}`)
	g.refused(batched.id, batched.orch, done, 0, "live check")
	if code, msg := g.sockPost(batched.id, "/live-checks", `{"open":"Watch a day of traffic","owner":"traffic-bot","by":"24h"}`); code != http.StatusOK {
		t.Fatalf("open check through the socket: %d %s", code, msg)
	}
	g.accepted(batched.id, batched.orch, done)
	if n := g.count(`SELECT count(*) FROM workflow_live_checks_open WHERE run_id = $1`, batched.id); n != 1 {
		t.Fatalf("%d open checks, want 1", n)
	}

	// A steer ends a run too.
	steer := `{"move":"steer","into":"` + direct.id + `","note":"Same page."}`
	steers.commit(t, "steers", map[string]string{"steers.md": "steers\n"})
	g.refused(steers.id, steers.orch, steer, 0, append([]string{direct.id}, ways[1:]...)...)
	// The carrier's landing is older than this commit.
	edited := time.Now().Add(time.Minute)
	gitAt(t, steers.work, edited, "commit", "-q", "--amend", "--no-edit")
	if code, msg := g.sockMove(steers.id, steers.orch, `{"move":"landed","by":"`+lands.id+`"}`); code == http.StatusOK {
		t.Fatalf("an earlier landing covers a later edit: %s", msg)
	}
	g.accepted(steers.id, steers.orch, `{"move":"landed","nothing":"The other run takes it over."}`)
	g.accepted(steers.id, steers.orch, steer)

	// Its commit reached main unchanged without the land service: it is checked like any landing.
	direct.commit(t, "direct", map[string]string{"direct.md": "direct\n"})
	e2eGit(t, direct.work, "pull", "-q", "--rebase", "origin", "main")
	e2eGit(t, direct.work, "push", "-q", "origin", "HEAD:main")
	g.refused(direct.id, direct.orch, done, 0, "live check")
	if code, msg := g.sockPost(direct.id, "/live-checks", `{"done":"The page is up."}`); code != http.StatusOK {
		t.Fatalf("live check through the socket: %d %s", code, msg)
	}
	g.accepted(direct.id, direct.orch, done)
}

// raw makes a move as an API caller would, with no CLI to read the run's commits.
func (r *v1Land) raw(body string) (int, string) {
	r.g.t.Helper()
	rec := call(r.g.t, anon(r.g.h), http.MethodPost, "/api/workflow-runs/"+r.id+"/moves", body, map[string]string{"Authorization": "Bearer " + keyOf(r.g.t, r.g.h, "host-1")})
	return rec.Code, rec.Body.String()
}

// A finish that brings no evidence is refused, whatever sent it; a run from before the rule is not.
func TestAFinishWithNoEvidenceIsRefused(t *testing.T) {
	t.Parallel()
	g := newSignoffRig(t, "app")
	r := g.start(map[string]string{"app.txt": appLine3})
	for _, body := range []string{
		`{"move":"done","summary":"all done"}`,
		`{"move":"done","finish":{}}`,
		`{"move":"done","finish":{"count":1}}`,
		`{"move":"done","finish":{"noCode":true,"count":1}}`,
		`{"move":"landed","nothing":"trust me"}`,
	} {
		if code, out := r.raw(body); code != http.StatusConflict {
			t.Fatalf("%s: %d %s", body, code, out)
		}
		r.at("build")
	}
	old := g.start(map[string]string{"app.txt": appLine3})
	if _, err := g.d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET finish_rule = false WHERE id = $1`, old.id); err != nil {
		t.Fatal(err)
	}
	if code, out := old.raw(`{"move":"done","summary":"done"}`); code != http.StatusOK {
		t.Fatalf("a run from before the rule: %d %s", code, out)
	}
	r.must(r.orch, "landed", "--nothing", "A trial.")
	r.finished()
}

// A workspace that is gone or broken says nothing of the commits it had.
func TestAWorkspaceThatCannotBeReadIsNotOneWithNoCode(t *testing.T) {
	t.Parallel()
	g := newSignoffRig(t, "app")
	r := g.start(map[string]string{"app.txt": appLine3})
	repo := r.work
	if _, err := g.d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET repo = $2 WHERE id = $1`, r.id, g.seed); err != nil {
		t.Fatal(err)
	}
	r.must(r.orch, "landed", "--nothing", "A trial.") // given while it could be read
	r.commit(map[string]string{"later.txt": "later\n"})
	broken := filepath.Join(t.TempDir(), "broken")
	e2eGit(t, t.TempDir(), "clone", "-q", g.origin, broken)
	writeIn(t, broken, ".git/HEAD", "ref: \n")
	for _, dir := range []string{filepath.Join(t.TempDir(), "gone"), t.TempDir(), broken} {
		r.worksIn(dir)
		r.work = repo
		r.finishRefused([]string{"done"}, "could not read", "--nothing '<why>'")
	}
	r.must(r.orch, "landed", "--nothing", "A trial, and its directory was removed.")
	r.worksIn(repo) // back again: what was said without it does not hold
	r.finishRefused([]string{"done"}, "2 commits")
	r.worksIn(t.TempDir())
	r.finished()
}

// A steer ends the run too: its commits do not go with the request.
func TestASteerDoesNotLeaveCommitsBehind(t *testing.T) {
	t.Parallel()
	g := newSignoffRig(t, "app")
	r, into := g.start(map[string]string{"app.txt": appLine3}), g.start(notesOnly)
	steer := []string{"steer", "--into", into.id, "--note", "-"}
	r.finishRefused(steer, append([]string{into.id}, threeWays...)...)
	r.must(r.orch, "landed", "--nothing", "The other run takes the change over.")
	r.must(r.orch, steer...)
	if status, _ := r.step(); status != workflow.Succeeded {
		t.Fatalf("the steered run is %s", status)
	}
	landed := g.start(map[string]string{"landed.txt": "landed\n"})
	landed.pushes()
	landed.finishRefused(steer, "live check")
}

// The run named must be another one, with a push since the last of the commits it is named for.
func TestOnlyALaterPushByAnotherRunCarriesCommits(t *testing.T) {
	t.Parallel()
	g := newSignoffRig(t, "app")
	r, carrier := g.start(map[string]string{"app.txt": appLine3}), g.start(map[string]string{"batch.txt": "batch\n"})
	refuses := func(by, want string) {
		t.Helper()
		if code, out := r.cli(r.orch, "landed", "--by", by); code == 0 || !strings.Contains(out, want) {
			t.Fatalf("named %s: %d %s", by, code, out)
		}
		r.finishRefused([]string{"done"}, "not on origin/main")
	}
	r.pushes()
	r.must(r.orch, "live-check", "--done", "Seen.")
	r.commit(map[string]string{"more.txt": "more\n"})
	refuses(r.id, "cannot name itself")
	refuses(strings.ToUpper(r.id), "cannot name itself")
	carrier.pushes()
	var at time.Time
	if err := g.d.Owner.QueryRow(t.Context(), `SELECT max(at) FROM workflow_run_events WHERE run_id = $1 AND kind = 'landed'`, carrier.id).Scan(&at); err != nil {
		t.Fatal(err)
	}
	// Edited in the very second of that push.
	writeIn(t, r.work, "more.txt", "more, edited after the carrier landed\n")
	e2eGit(t, r.work, "add", ".")
	gitAt(t, r.work, at, "commit", "-q", "--amend", "--no-edit")
	refuses(carrier.id, "no landing recorded since")
	// A V2 land that pushed nothing is no landing.
	if _, err := g.d.Owner.Exec(t.Context(), `INSERT INTO repo_land_requests (account_id, run_id, repo, step, sha, landed_sha, status, kind, pushed, finished_at)
		SELECT account_id, id, 'git.example.com/a/app', 0, repeat('a', 40), repeat('a', 40), 'landed', 'land', false, $2 FROM workflow_runs WHERE id = $1`,
		carrier.id, at.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	refuses(carrier.id, "no landing recorded since")
}

// A live check is of what had landed as it was recorded, however it landed.
func TestALaterDeliveryNeedsItsOwnLiveCheck(t *testing.T) {
	t.Parallel()
	g := newSignoffRig(t, "app")
	// Pushed straight to main and never reported.
	direct := g.start(map[string]string{"direct.txt": "direct\n"})
	direct.must(direct.orch, "live-check", "--done", "Seen before it landed.")
	e2eGit(t, direct.work, "push", "-q", "origin", "HEAD:main")
	direct.finishRefused([]string{"done"}, "live check")
	direct.must(direct.orch, "live-check", "--done", "Seen.")
	direct.commit(map[string]string{"again.txt": "again\n"})
	e2eGit(t, direct.work, "push", "-q", "origin", "HEAD:main")
	direct.finishRefused([]string{"done"}, "live check")
	direct.must(direct.orch, "live-check", "--open", "Look again", "--owner", "reviewer", "--by", "1h")
	direct.finished()

	// Landed by another run, after the check.
	r, carrier := g.start(map[string]string{"app.txt": appLine3}), g.start(notesOnly)
	r.must(r.orch, "live-check", "--done", "Seen before it landed.")
	carrier.commit(map[string]string{"app.txt": strings.Replace(appLine3, "THREE", "THREE!", 1)})
	carrier.pushes()
	r.must(r.orch, "landed", "--by", carrier.id)
	r.finishRefused([]string{"done"}, "live check")
	// Saying of a later commit that it stays off main does not undo what landed.
	r.commit(map[string]string{"trial.txt": "trial\n"})
	r.must(r.orch, "landed", "--nothing", "Only a trial on top.")
	r.finishRefused([]string{"done"}, "live check")
	r.must(r.orch, "live-check", "--done", "Seen.")
	r.finished()
}

// The deploy the land service verified is a live check of the last land only.
func TestAVerifiedDeployIsALiveCheckOfItsOwnLand(t *testing.T) {
	t.Parallel()
	g := newSignoffRig(t, "app")
	r := g.start(notesOnly)
	e2eGit(t, r.work, "reset", "-q", "--hard", "origin/main")
	now := time.Now()
	land := func(sha string, at time.Time) (id int64) {
		t.Helper()
		if err := g.d.Owner.QueryRow(t.Context(), `INSERT INTO repo_land_requests (account_id, run_id, repo, step, sha, landed_sha, status, kind, finished_at)
			SELECT account_id, id, 'git.example.com/a/app', 0, $2, $2, 'landed', 'land', $3 FROM workflow_runs WHERE id = $1 RETURNING id`,
			r.id, strings.Repeat(sha, 40), at).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	verified := func(request int64, at time.Time) {
		t.Helper()
		if _, err := g.d.Owner.Exec(t.Context(), `INSERT INTO repo_deploy_verifications (account_id, run_id, land_request_id, repo, step, sha, version_url,
			timeout_seconds, status, finished_at) SELECT account_id, run_id, id, repo, 0, sha, 'https://app.example.com/version', 60, 'verified', $2
			FROM repo_land_requests WHERE id = $1`, request, at); err != nil {
			t.Fatal(err)
		}
	}
	first, second := land("a", now.Add(-time.Hour)), land("b", now.Add(-time.Minute))
	verified(first, now) // finished after the second land, and says nothing of it
	r.finishRefused([]string{"done"}, "live check")
	verified(second, now)
	r.finished()
}

// verifiedDeploy records that the deploy of run's last land was verified, as its host would.
func (g *v2Rig) verifiedDeploy(run string) {
	g.t.Helper()
	if _, err := g.d.Owner.Exec(g.t.Context(), `INSERT INTO repo_deploy_verifications (account_id, run_id, land_request_id, repo, step, sha, version_url,
		timeout_seconds, status, finished_at) SELECT account_id, run_id, id, repo, step, landed_sha, 'https://app.example.com/version', 60, 'verified', clock_timestamp()
		FROM repo_land_requests WHERE run_id = $1 AND status = 'landed' ORDER BY id DESC LIMIT 1`, run); err != nil {
		g.t.Fatal(err)
	}
}

// A V2 run's check, its own or the land service's, is of the land it followed: a commit of the run
// that another run then takes to main unchanged needs one of its own.
func TestV2ALaterCommitOnMainNeedsItsOwnLiveCheck(t *testing.T) {
	t.Parallel()
	for name, check := range map[string]func(*v2Rig, string){"live check": (*v2Rig).seenLive, "verified deploy": (*v2Rig).verifiedDeploy} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g, runs := landRig(t, 3)
			still, r, other := runs[0], runs[1], runs[2]
			const done = `{"move":"done","summary":"done"}`
			for i, run := range []landRun{still, r} {
				e2eGit(t, run.work, "pull", "-q", "--rebase", "origin", "main")
				run.commit(t, "first", map[string]string{fmt.Sprintf("first-%d.md", i): "first\n"})
				g.accepted(run.id, run.orch, `{"move":"next","summary":"built"}`)
				g.deliver()
				g.accepted(run.id, run.orch, `{"move":"land"}`)
				g.deliverUntil("it landed", func() bool { return g.landStatuses()["landed"] == i+1 })
				check(g, run.id)
				e2eGit(t, run.work, "fetch", "-q", "origin") // now the checkout has the land's commit on main
			}
			g.accepted(still.id, still.orch, done)

			later := r.commit(t, "later", map[string]string{"later.md": "later\n"})
			e2eGit(t, other.work, "fetch", "-q", r.work, "HEAD")
			e2eGit(t, other.work, "push", "-q", "origin", "FETCH_HEAD:main")
			e2eGit(t, r.work, "fetch", "-q", "origin")
			if got := strings.TrimSpace(g.remoteGit("rev-parse", "main")); got != later {
				t.Fatalf("main is at %s, want the later commit %s as it is", got, later)
			}
			g.refused(r.id, r.orch, done, 1, "live check", "live-check --run "+r.id)
			g.verifiedDeploy(r.id) // of the first land still, however late it finished
			g.refused(r.id, r.orch, done, 1, "live check")
			g.seenLive(r.id)
			g.accepted(r.id, r.orch, done)
		})
	}
}

// A check of what a named carrier landed holds once the checkout sees that commit on main; a verified
// deploy of the run's own earlier land says nothing of it.
func TestV2ACarriersLandIsCheckedOnce(t *testing.T) {
	t.Parallel()
	g, runs := landRig(t, 2)
	r, carrier := runs[0], runs[1]
	const done = `{"move":"done","summary":"done"}`
	r.commit(t, "own", map[string]string{"own.md": "own\n"})
	g.accepted(r.id, r.orch, `{"move":"next","summary":"built"}`)
	g.deliver()
	g.accepted(r.id, r.orch, `{"move":"land"}`)
	g.deliverUntil("its own land", func() bool { return g.landStatuses()["landed"] == 1 })

	r.commit(t, "carried", map[string]string{"carried.md": "carried\n"})
	e2eGit(t, carrier.work, "fetch", "-q", r.work, "HEAD")
	e2eGit(t, carrier.work, "reset", "-q", "--hard", "FETCH_HEAD")
	carrier.commit(t, "batch", map[string]string{"batch.md": "batch\n"})
	g.accepted(carrier.id, carrier.orch, `{"move":"next","summary":"built"}`)
	g.deliver()
	time.Sleep(1100 * time.Millisecond) // the carrier's land is plainly after the run's commit
	g.accepted(carrier.id, carrier.orch, `{"move":"land"}`)
	g.deliverUntil("the carrier landed", func() bool { return g.landStatuses()["landed"] == 2 })
	g.accepted(r.id, r.orch, `{"move":"landed","by":"`+carrier.id+`"}`)
	g.verifiedDeploy(r.id)
	g.refused(r.id, r.orch, done, 1, "live check")
	g.seenLive(r.id)
	e2eGit(t, r.work, "fetch", "-q", "origin")
	g.accepted(r.id, r.orch, done)
}

// noLandSteps are those of a workflow that keeps its notes or its state in the repository and lands nothing.
var noLandSteps = []workflow.Step{
	{ID: "build", Kind: workflow.KindStep, Title: "Do the work", Instructions: "Do {{input}}."},
	{ID: "tell", Kind: workflow.KindStep, Title: "Say what was done", Instructions: "Say it."},
}

// approvedChange records that run's sign-off approved a change.
func approvedChange(t *testing.T, d dbtest.DB, run string) {
	t.Helper()
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO signoff_changes (account_id, run_id, step, sha, patch, created_at, approved_at)
		SELECT account_id, id, 0, repeat('a', 40), ARRAY['p'], now(), now() FROM workflow_runs WHERE id = $1`, run); err != nil {
		t.Fatal(err)
	}
}

// Pushing straight to main and recording no landing asks nothing more of a workflow without a land
// step. Whatever the steps are, commits off main are refused, and the run is asked about a landing it
// recorded, one its carrier did, and an approved change.
func TestADirectPushNeedsALiveCheckOnlyWithALandStep(t *testing.T) {
	t.Parallel()
	g := newSignoffRig(t, "app")
	withLand := g.wf
	def := workflow.Starting
	def.Trigger, def.Project = workflow.TriggerManual, workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	landSteps := []workflow.Step{noLandSteps[0], {ID: workflow.LandStepID, Kind: workflow.KindStep, Title: "Land", Instructions: "Push it."}}
	def.Steps = noLandSteps
	noLand := createWorkflow(t, g.h, def)
	n := 0
	start := func(wf string) *v1Land {
		n++
		g.wf = wf
		return g.start(map[string]string{fmt.Sprintf("change-%d.txt", n): "one\n"})
	}
	push := func(r *v1Land) { e2eGit(t, r.work, "push", "-q", "origin", "HEAD:main") }
	checked := func(r *v1Land) {
		t.Helper()
		r.finishRefused([]string{"done"}, "live check")
		r.must(r.orch, "live-check", "--done", "Seen.")
		r.finished()
	}

	direct := start(noLand)
	push(direct)
	direct.finished()

	off := start(noLand)
	off.finishRefused([]string{"done"}, threeWays...)
	push(off)
	off.commit(map[string]string{"left.txt": "left\n"})
	off.finishRefused([]string{"done"}, threeWays...)

	recorded := start(noLand)
	recorded.pushes()
	checked(recorded)

	carrier := start(withLand)
	carried := start(noLand)
	carrier.pushes()
	carried.must(carried.orch, "landed", "--by", carrier.id)
	checked(carried)

	approved := start(noLand)
	push(approved)
	approvedChange(t, g.d, approved.id)
	checked(approved)

	landing := start(withLand)
	push(landing)
	checked(landing)

	// The steps are those the run started with, whatever its workflow's became since.
	edit := func(wf string, steps []workflow.Step) {
		t.Helper()
		d := def
		d.Steps = steps
		if rec := call(t, g.h, http.MethodPut, "/api/workflows/"+wf, wfBody(t, "Edited "+steps[1].ID, d), sameOriginFetch); rec.Code != http.StatusOK {
			t.Fatalf("edit: %d %s", rec.Code, rec.Body)
		}
	}
	had, hadNot := start(withLand), start(noLand)
	edit(withLand, noLandSteps)
	edit(noLand, landSteps)
	push(had)
	checked(had)
	e2eGit(t, hadNot.work, "pull", "-q", "--rebase", "origin", "main")
	push(hadNot)
	hadNot.finished()
}

// The same for V2 runs, whose host reads the checkout.
func TestV2ADirectPushNeedsALiveCheckOnlyWithALandStep(t *testing.T) {
	t.Parallel()
	const done, gates = `{"move":"done","summary":"done"}`, "checks:\n  - {name: readme, run: test -f README.md}\n"
	push := func(t *testing.T, r landRun, name string) string {
		t.Helper()
		e2eGit(t, r.work, "pull", "-q", "--rebase", "origin", "main")
		sha := r.commit(t, name, map[string]string{name + ".md": name + "\n"})
		e2eGit(t, r.work, "push", "-q", "origin", "HEAD:main")
		return sha
	}
	checked := func(g *v2Rig, r landRun) {
		g.t.Helper()
		g.refused(r.id, r.orch, done, 0, "live check", "live-check --run "+r.id)
		g.seenLive(r.id)
		g.accepted(r.id, r.orch, done)
	}
	t.Run("no land step", func(t *testing.T) {
		t.Parallel()
		g, runs := landRigOn(t, 6, gates, noLandSteps[1])
		direct, off, recorded, carrier, carried, approved := runs[0], runs[1], runs[2], runs[3], runs[4], runs[5]
		landed := func(run, sha string) {
			t.Helper()
			if _, err := g.d.Owner.Exec(t.Context(), `INSERT INTO repo_land_requests (account_id, run_id, repo, step, sha, landed_sha, status, kind, finished_at)
				SELECT account_id, id, 'git.example.com/a/app', 0, $2, $2, 'landed', 'land', clock_timestamp() FROM workflow_runs WHERE id = $1`, run, sha); err != nil {
				t.Fatal(err)
			}
		}
		push(t, direct, "direct")
		g.accepted(direct.id, direct.orch, done)

		off.commit(t, "off", map[string]string{"off.md": "off\n"})
		g.refused(off.id, off.orch, done, 0, "1 commit", "no land step", "--by <run id>", "--nothing '<why>'")

		landed(recorded.id, push(t, recorded, "recorded"))
		checked(g, recorded)

		carried.commit(t, "carried", map[string]string{"carried.md": "carried\n"})
		time.Sleep(1100 * time.Millisecond) // Git keeps whole seconds: the carrier's land is plainly later
		landed(carrier.id, push(t, carrier, "carrier"))
		g.accepted(carried.id, carried.orch, `{"move":"landed","by":"`+carrier.id+`"}`)
		checked(g, carried)

		push(t, approved, "approved")
		approvedChange(t, g.d, approved.id)
		checked(g, approved)
	})
	t.Run("land step", func(t *testing.T) {
		t.Parallel()
		g, runs := landRigWith(t, 1, gates)
		push(t, runs[0], "direct")
		checked(g, runs[0])
	})
}
