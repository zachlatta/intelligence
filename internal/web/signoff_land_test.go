package web

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/cli"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// signoffRig is V1 runs of one repository with a sign-off and a land step, moved with the real CLI in
// their own checkouts, and the repository's main.
type signoffRig struct {
	t         *testing.T
	h         http.Handler
	d         dbtest.DB
	b         *rawHost
	wf        string
	origin    string
	seed      string
	getenv    func(agent, dir string) func(string) string
	srv       *httptest.Server
	client    *http.Client
	runsSoFar int
	handing   *atomic.Int64 // requests under way that hand a change over
}

func newSignoffRig(t *testing.T, name string) *signoffRig {
	t.Helper()
	return newSignoffRigOf(t, name, wfReport())
}

var (
	signoffTmplOnce   sync.Once
	signoffTmplRoot   string
	signoffTmplOrigin string
	signoffTmplSeed   string
	signoffTmplErr    error
)

// copySignoffTemplate copies a once-per-process bare origin + seeded checkout and rewrites the
// seed's remote URL to origin, replacing five git subprocesses per test with an in-process copy.
func copySignoffTemplate(t *testing.T, origin, seed string) {
	t.Helper()
	signoffTmplOnce.Do(func() {
		root, err := os.MkdirTemp("", "signoff-tmpl-*")
		if err != nil {
			signoffTmplErr = err
			return
		}
		signoffTmplRoot = root
		orig, sd := filepath.Join(root, "origin.git"), filepath.Join(root, "seed")
		if err := runGit(t, root, "init", "-q", "--bare", "-b", "main", orig); err != nil {
			signoffTmplErr = err
			return
		}
		if err := runGit(t, root, "clone", "-q", orig, sd); err != nil {
			signoffTmplErr = err
			return
		}
		for p, body := range map[string]string{
			runner.GatesFile:    "checks:\n  - {name: test, run: 'test ! -e BROKEN'}\n",
			runner.LandListFile: "risk engine/\nuncounted README.md\nuncounted news/\nbuilt dist/\n",
			"README.md":         "# App\n\none\n\ntwo\n\nthree\n\nfour\n\nfive\n",
			"news/entries.txt":  "one\n\ntwo\n\nthree\n\nfour\n\nfive\n",
			"dist/app.js":       "built 1\n",
			"app.txt":           "one\n\ntwo\n\nthree\n\nfour\n\nfive\n",
			"engine/core.txt":   "core\n",
		} {
			f := filepath.Join(sd, p)
			if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
				signoffTmplErr = err
				return
			}
			if err := os.WriteFile(f, []byte(body), 0o644); err != nil {
				signoffTmplErr = err
				return
			}
		}
		if err := runGit(t, sd, "add", "."); err != nil {
			signoffTmplErr = err
			return
		}
		if err := runGit(t, sd, "commit", "-q", "-m", "start"); err != nil {
			signoffTmplErr = err
			return
		}
		if err := runGit(t, sd, "push", "-q", "origin", "HEAD:main"); err != nil {
			signoffTmplErr = err
			return
		}
		signoffTmplOrigin, signoffTmplSeed = orig, sd
	})
	if signoffTmplErr != nil {
		t.Fatal(signoffTmplErr)
	}
	if err := os.CopyFS(origin, os.DirFS(signoffTmplOrigin)); err != nil {
		t.Fatal(err)
	}
	if err := os.CopyFS(seed, os.DirFS(signoffTmplSeed)); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(seed, ".git", "config")
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	updated := strings.ReplaceAll(string(raw), signoffTmplOrigin, origin)
	if err := os.WriteFile(cfgPath, []byte(updated), 0o644); err != nil {
		t.Fatal(err)
	}
}

// newSignoffRigOf is newSignoffRig with host-1's report and the server's configuration as given.
func newSignoffRigOf(t *testing.T, name string, rep hostclient.Report, mod ...func(*Config)) *signoffRig {
	t.Helper()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v", mod...)
	sendReport(t, h, rep)
	// These runs are about their sign-off and land steps: gate_verdicts_test.go has the gates' verdicts.
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO gate_review_settings (account_id, enforced) SELECT id, false FROM accounts`); err != nil {
		t.Fatal(err)
	}
	handing, serve := new(atomic.Int64), anon(h)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/change-bundle") {
			handing.Add(1)
			defer handing.Add(-1)
		}
		serve.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	keyFile := filepath.Join(dir, "host.key")
	if err := os.WriteFile(keyFile, []byte(keyOf(t, h, "host-1")), 0o600); err != nil {
		t.Fatal(err)
	}
	g := &signoffRig{t: t, h: h, d: d, b: openStream(t, h, "host-1"), srv: srv, handing: handing, client: srv.Client(), origin: filepath.Join(dir, name+".git"), seed: filepath.Join(dir, "seed")}
	g.getenv = func(agent, dir string) func(string) string {
		env := map[string]string{"HOST_SERVER": srv.URL, "HOST_KEY_FILE": keyFile, "PASEO_AGENT_ID": agent, "PWD": dir, "HOME": filepath.Dir(keyFile)}
		return func(k string) string { return env[k] }
	}
	copySignoffTemplate(t, g.origin, g.seed)
	def := workflow.Starting
	def.Trigger, def.Project = workflow.TriggerManual, workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	def.Steps = []workflow.Step{
		{ID: "build", Kind: workflow.KindStep, Title: "Do the work", Instructions: "Build."},
		{ID: "meets", Kind: workflow.KindGate, Title: "Meets the request", Instructions: "Check that it does what was asked."},
		{ID: "signoff", Kind: workflow.KindSignoff, Title: "Sign-off", Instructions: "Ask."},
		{ID: "land", Kind: workflow.KindStep, Title: "Land", Instructions: "Push and watch."},
	}
	g.wf = createWorkflow(t, h, def)
	return g
}

func writeIn(t *testing.T, dir, p, body string) {
	t.Helper()
	f := filepath.Join(dir, p)
	if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// main lands a commit on the repository's main, as another run would.
func (g *signoffRig) main(files map[string]string) {
	g.t.Helper()
	e2eGit(g.t, g.seed, "pull", "-q", "--rebase", "origin", "main")
	for p, body := range files {
		writeIn(g.t, g.seed, p, body)
	}
	e2eGit(g.t, g.seed, "add", ".")
	e2eGit(g.t, g.seed, "commit", "-q", "-m", "someone else's change")
	e2eGit(g.t, g.seed, "push", "-q", "origin", "HEAD:main")
}

type v1Land struct {
	g              *signoffRig
	id, orch, work string
	commits        int
}

func (g *signoffRig) start(files map[string]string) *v1Land {
	g.t.Helper()
	return g.startAs(func() string { return startRun(g.t, g.h, g.wf, "Change the app") }, files)
}

// startAs is start for a run that launch makes.
func (g *signoffRig) startAs(launch func() string, files map[string]string) *v1Land {
	g.t.Helper()
	g.runsSoFar++
	r := &v1Land{g: g, orch: fmt.Sprintf("orch-%d", g.runsSoFar), work: filepath.Join(filepath.Dir(g.seed), fmt.Sprintf("work-%d", g.runsSoFar))}
	r.id = launch()
	for ws := g.b.command(); ; ws = g.b.command() {
		if ws.Kind == hostclient.CreateWorkspaceKind { // past what earlier runs were sent
			succeed(g.t, g.b, ws, `{"workspaceId":"w-`+r.orch+`","agentId":"`+r.orch+`"}`)
			break
		}
	}
	e2eGit(g.t, filepath.Dir(g.seed), "clone", "-q", g.origin, r.work)
	// The CLI rebases with the checkout's own identity: the image build's host has none.
	e2eGit(g.t, r.work, "config", "user.name", "Run")
	e2eGit(g.t, r.work, "config", "user.email", "run@example.com")
	r.worksIn(r.work)
	r.commit(files)
	return r
}

// worksIn makes dir the run's workspace, as its host reports it.
func (r *v1Land) worksIn(dir string) {
	r.g.t.Helper()
	r.work = dir
	if _, err := r.g.d.Owner.Exec(r.g.t.Context(), `INSERT INTO workspaces (host, id, directory) VALUES ('host-1', $1, $2)
		ON CONFLICT (host, id) DO UPDATE SET directory = $2`, "w-"+r.orch, dir); err != nil {
		r.g.t.Fatal(err)
	}
}

func (r *v1Land) commit(files map[string]string) {
	r.g.t.Helper()
	for p, body := range files {
		writeIn(r.g.t, r.work, p, body)
	}
	r.commits++
	e2eGit(r.g.t, r.work, "add", ".")
	e2eGit(r.g.t, r.work, "commit", "-q", "-m", fmt.Sprintf("%s, change %d", r.orch, r.commits))
}

func (r *v1Land) cli(agent string, args ...string) (int, string) {
	r.g.t.Helper()
	var out, errb bytes.Buffer
	args = append([]string{args[0], "--run", r.id}, args[1:]...)
	code := cli.CLI(r.g.t.Context(), args, r.g.getenv(agent, r.work), strings.NewReader("Please approve."), &out, &errb, r.g.client)
	return code, out.String() + errb.String()
}

func (r *v1Land) must(agent string, args ...string) string {
	r.g.t.Helper()
	code, out := r.cli(agent, args...)
	if code != 0 {
		r.g.t.Fatalf("%v: exit %d\n%s", args, code, out)
	}
	return out
}

// toSignoff takes the run to its sign-off step and asks.
func (r *v1Land) toSignoff() *v1Land {
	r.g.t.Helper()
	r.must(r.orch, "next", "--summary", "built")
	r.must(r.orch, "next", "--summary", "passed")
	r.must(r.orch, "ask", "--note", "-")
	return r
}

// checks runs `intelligence workflow checks` in the run's worktree.
func (r *v1Land) checks(args ...string) (int, string) {
	r.g.t.Helper()
	var out, errb bytes.Buffer
	code := cli.CLI(r.g.t.Context(), append([]string{"checks"}, args...), r.g.getenv("worker", r.work), strings.NewReader(""), &out, &errb, r.g.srv.Client())
	return code, out.String() + errb.String()
}

// tested records a pass of the repository's checks, as a run does before its sign-off.
func (r *v1Land) tested() *v1Land {
	r.g.t.Helper()
	if code, out := r.checks(); code != 0 || !strings.Contains(out, "run now: ") {
		r.g.t.Fatalf("checks: exit %d\n%s", code, out)
	}
	return r
}

// answer is the owner's reply in the browser.
func (r *v1Land) answer(body map[string]any) (int, string) {
	r.g.t.Helper()
	b, _ := json.Marshal(body)
	rec := call(r.g.t, r.g.h, http.MethodPost, "/api/workflow-runs/"+r.id+"/reply", string(b), sameOriginFetch)
	return rec.Code, rec.Body.String()
}

func (r *v1Land) approve(hold string) {
	r.g.t.Helper()
	if code, out := r.answer(map[string]any{"text": "Ship it", "approve": true, "hold": hold}); code != http.StatusNoContent {
		r.g.t.Fatalf("approve %q: %d %s", hold, code, out)
	}
}

// approved takes the run, approved, to its land step.
func (r *v1Land) approved() *v1Land {
	r.g.t.Helper()
	r.toSignoff().approve("")
	r.must(r.orch, "next", "--summary", "approved")
	r.at("land")
	return r
}

func (r *v1Land) step() (status, id string) {
	r.g.t.Helper()
	if err := r.g.d.Owner.QueryRow(r.g.t.Context(), `SELECT r.status, v.definition->'steps'->r.step->>'id' FROM workflow_runs r
		JOIN workflow_versions v USING (workflow_id, version) WHERE r.id = $1`, r.id).Scan(&status, &id); err != nil {
		r.g.t.Fatal(err)
	}
	return status, id
}

func (r *v1Land) at(id string) {
	r.g.t.Helper()
	if status, at := r.step(); status != workflow.Running || at != id {
		r.g.t.Fatalf("the run is %s at %s, want running at %s", status, at, id)
	}
}

func (r *v1Land) events(kind string) int {
	r.g.t.Helper()
	return countRows(r.g.t, r.g.d, `SELECT count(*) FROM workflow_run_events WHERE run_id = $1 AND kind = $2`, r.id, kind)
}

func (r *v1Land) lastBack() string {
	r.g.t.Helper()
	var text string
	if err := r.g.d.Owner.QueryRow(r.g.t.Context(), `SELECT text FROM workflow_run_events WHERE run_id = $1 AND kind = 'back' ORDER BY id DESC LIMIT 1`, r.id).Scan(&text); err != nil {
		r.g.t.Fatal(err)
	}
	return text
}

// lands asks to land, wants to be told to push, and pushes and reports as told.
func (r *v1Land) lands() {
	r.g.t.Helper()
	out := r.must("worker", "land")
	if !strings.Contains(out, "git push origin HEAD:main") || strings.Contains(out, "review --run") {
		r.g.t.Fatalf("land does not say to push:\n%s", out)
	}
	base := strings.TrimSpace(e2eGit(r.g.t, r.work, "rev-parse", "origin/main"))
	e2eGit(r.g.t, r.work, "push", "-q", "origin", "HEAD:main") // never a force: it is on main
	r.must("worker", "landed", "--range", base+"..HEAD")
}

const appLine3 = "one\n\ntwo\n\nTHREE\n\nfour\n\nfive\n"

// (a) and the approval's record.
func TestAnApprovedRunLandsOverAnUnrelatedMainMove(t *testing.T) {
	t.Parallel()
	g := newSignoffRig(t, "app")
	r := g.start(map[string]string{"app.txt": appLine3})
	head := strings.TrimSpace(e2eGit(t, r.work, "rev-parse", "HEAD"))
	base := strings.TrimSpace(e2eGit(t, r.work, "rev-parse", "origin/main"))
	r.approved()
	var sha, onBase string
	var patch []string
	if err := g.d.Owner.QueryRow(t.Context(), `SELECT sha, base, patch FROM signoff_changes WHERE run_id = $1 AND approved_at IS NOT NULL`, r.id).Scan(&sha, &onBase, &patch); err != nil {
		t.Fatal(err)
	}
	if sha != head || onBase != base || len(patch) != 1 || !strings.HasSuffix(patch[0], " app.txt") {
		t.Fatalf("the approval kept %s on %s, patch %q; want %s on %s", sha, onBase, patch, head, base)
	}
	g.main(map[string]string{"other.txt": "other\n"})
	r.lands()
	if asks, backs := r.events("ask"), r.events("back"); asks != 1 || backs != 0 {
		t.Errorf("%d asks and %d backs, want one ask and no back", asks, backs)
	}
	if n := countRows(t, g.d, `SELECT count(*) FROM land_checks WHERE run_id = $1 AND outcome = 'land' AND review IS NULL AND (detail->>'moved')::boolean`, r.id); n != 1 {
		t.Errorf("%d land checks that land, want 1", n)
	}
	if got := e2eGit(t, g.origin, "show", "main:app.txt"); strings.TrimSpace(got) != strings.TrimSpace(appLine3) {
		t.Errorf("main has %q", got)
	}
}

// (b) and the rule's other ways back to the sign-off: a conflict, and checks that fail.
func TestALandThatIsNotTheApprovedChangeGoesBackToSignoff(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		do   func(g *signoffRig, r *v1Land)
		want string
	}{
		{"the change was edited", func(g *signoffRig, r *v1Land) {
			g.main(map[string]string{"other.txt": "other\n"})
			r.commit(map[string]string{"app.txt": appLine3 + "more\n"})
		}, "the change is not the approved one"},
		{"the rebase conflicts", func(g *signoffRig, r *v1Land) {
			g.main(map[string]string{"app.txt": "one\n\ntwo\n\n3\n\nfour\n\nfive\n"})
		}, "the rebase on the base branch conflicts"},
		{"the checks fail", func(g *signoffRig, r *v1Land) {
			g.main(map[string]string{"BROKEN": "yes\n"})
		}, "the checks failed on the rebased commit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := newSignoffRig(t, "app")
			r := g.start(map[string]string{"app.txt": appLine3}).approved()
			tc.do(g, r)
			out := r.must("worker", "land")
			if !strings.Contains(out, tc.want) || strings.Contains(out, "git push origin") {
				t.Fatalf("land says:\n%s\nwant %q", out, tc.want)
			}
			r.at("signoff")
			if why := r.lastBack(); !strings.Contains(why, tc.want) {
				t.Errorf("back's reason is %q, want %q", why, tc.want)
			}
			if st := e2eGit(t, r.work, "status", "--porcelain=v2", "--branch"); strings.Contains(st, "u ") || strings.Contains(st, "(detached)") {
				t.Errorf("the rebase was left open:\n%s", st)
			}
			// The old approval does not land the new change: the run asks again.
			if code, out := r.cli("worker", "land"); code == 0 {
				t.Errorf("land at the sign-off step: %s", out)
			}
		})
	}
}

// (c)
func TestMainChangingARunsFileRepeatsTheReviewAndKeepsTheSignoff(t *testing.T) {
	t.Parallel()
	for _, verdict := range []string{"pass", "fail"} {
		t.Run(verdict, func(t *testing.T) {
			t.Parallel()
			g := newSignoffRig(t, "app")
			r := g.start(map[string]string{"app.txt": appLine3}).approved()
			g.main(map[string]string{"app.txt": "ONE\n\ntwo\n\nthree\n\nfour\n\nfive\n"})
			out := r.must("worker", "land")
			if !strings.Contains(out, "app.txt") || !strings.Contains(out, "intelligence workflow review --run "+r.id) || strings.Contains(out, "git push origin") {
				t.Fatalf("land does not ask for a review:\n%s", out)
			}
			r.at("land")
			// The review comes from an agent that neither ran the build nor landed.
			for _, agent := range []string{r.orch, "worker", ""} {
				if code, out := r.cli(agent, "review", "pass"); code == 0 {
					t.Errorf("%q reviewed: %s", agent, out)
				}
			}
			if out := r.must("worker", "land"); strings.Contains(out, "git push origin") {
				t.Fatalf("landed before the review:\n%s", out)
			}
			if verdict == "fail" {
				r.must("reviewer", "review", "fail", "--summary", "ONE and THREE contradict each other.")
				r.at("signoff")
				if why := r.lastBack(); !strings.Contains(why, "ONE and THREE contradict each other.") {
					t.Errorf("back's reason is %q", why)
				}
				return
			}
			r.must("reviewer", "review", "pass", "--summary", "Still right.")
			g.main(map[string]string{"other.txt": "main moved again, elsewhere\n"})
			r.lands()
			if asks, backs := r.events("ask"), r.events("back"); asks != 1 || backs != 0 {
				t.Errorf("%d asks and %d backs, want the kept sign-off", asks, backs)
			}
		})
	}
}

// (d)
func TestReadmeNewsAndBuiltFilesNeedNoSecondReview(t *testing.T) {
	t.Parallel()
	g := newSignoffRig(t, "app")
	r := g.start(map[string]string{
		"app.txt": appLine3, "README.md": "# App\n\none\n\ntwo\n\nthree\n\nfour\n\nFIVE\n",
		"news/entries.txt": "one\n\ntwo\n\nthree\n\nfour\n\nFIVE\n",
	}).approved()
	g.main(map[string]string{"README.md": "# App\n\nONE\n\ntwo\n\nthree\n\nfour\n\nfive\n", "news/entries.txt": "ONE\n\ntwo\n\nthree\n\nfour\n\nfive\n",
		"dist/app.js": "built 2\n"})
	r.lands()
}

// (e)
func TestARiskListFileOnMainCountsOnlyWhenTheRunHasOneToo(t *testing.T) {
	t.Parallel()
	g := newSignoffRig(t, "app")
	plain := g.start(map[string]string{"app.txt": appLine3}).approved()
	risky := g.start(map[string]string{"engine/other.txt": "other\n"}).approved()
	g.main(map[string]string{"engine/core.txt": "CORE\n"})
	if out := risky.must("worker", "land"); !strings.Contains(out, "risk list") || !strings.Contains(out, "engine/core.txt") || strings.Contains(out, "git push origin") {
		t.Errorf("both on the risk list, and land says:\n%s", out)
	}
	plain.lands()
}

// (f)
func TestPersonalDataWarehouseAlwaysReviewsAfterARebase(t *testing.T) {
	t.Parallel()
	g := newSignoffRig(t, "personal-data-warehouse")
	r := g.start(map[string]string{"app.txt": appLine3}).approved()
	for i := range 2 {
		g.main(map[string]string{fmt.Sprintf("other-%d.txt", i): "other\n"})
		if out := r.must("worker", "land"); !strings.Contains(out, "review --run") || strings.Contains(out, "git push origin") {
			t.Fatalf("rebase %d landed with no review:\n%s", i+1, out)
		}
		r.must(fmt.Sprintf("reviewer-%d", i), "review", "pass")
	}
	r.lands()
	if asks, backs := r.events("ask"), r.events("back"); asks != 1 || backs != 0 {
		t.Errorf("%d asks and %d backs, want the kept sign-off", asks, backs)
	}
}

// An approval that recorded no commit (an older CLI, or an ask made outside the checkout) changes
// nothing: the run lands the way its step says.
func TestAnApprovalWithNoCommitLandsAsBefore(t *testing.T) {
	t.Parallel()
	g := newSignoffRig(t, "app")
	r := g.start(map[string]string{"app.txt": appLine3})
	work := r.work
	r.work = t.TempDir()
	r.approved()
	r.work = work
	g.main(map[string]string{"other.txt": "other\n"})
	if out := r.must("worker", "land"); !strings.Contains(out, "nothing to compare") {
		t.Errorf("land says:\n%s", out)
	}
	r.at("land")
}

// The approved commit on a main that has not moved lands on a recorded pass, never on the approval:
// with none, land decides nothing and says how to get one.
func TestALandOfTheApprovedCommitNeedsARecordedPass(t *testing.T) {
	t.Parallel()
	g := newSignoffRig(t, "app")
	r := g.start(map[string]string{"app.txt": appLine3}).approved()
	code, out := r.cli("worker", "land")
	if code == 0 || !strings.Contains(out, "no pass of its checks") || !strings.Contains(out, "intelligence workflow checks") || strings.Contains(out, "git push origin") {
		t.Fatalf("land with no recorded pass: exit %d\n%s", code, out)
	}
	if n := countRows(t, g.d, `SELECT count(*) FROM land_checks WHERE run_id = $1`, r.id); n != 0 {
		t.Fatalf("%d land checks with no recorded pass, want none", n)
	}
	r.at("land")
	r.tested().lands()
	if n := countRows(t, g.d, `SELECT count(*) FROM land_checks WHERE run_id = $1 AND outcome = 'land' AND (detail->>'tested')::boolean
		AND detail->>'checks' = 'a recorded pass, not run again: test ! -e BROKEN passed'`, r.id); n != 1 {
		t.Errorf("%d land checks name the recorded pass, want 1", n)
	}
}

// checks says when it recorded nothing, and exits non-zero.
func TestChecksThatFailRecordNothing(t *testing.T) {
	t.Parallel()
	r := newSignoffRig(t, "app").start(map[string]string{"BROKEN": "yes\n"})
	if code, out := r.checks(); code != 1 || !strings.Contains(out, "No pass recorded: the checks failed") {
		t.Errorf("failing checks: exit %d\n%s", code, out)
	}
	if code, out := r.checks("extra"); code != 2 {
		t.Errorf("an argument: exit %d\n%s", code, out)
	}
	if _, err := os.Stat(filepath.Join(r.work, ".git", "intelligence-land-checks")); !os.IsNotExist(err) {
		t.Errorf("a pass is recorded: %v", err)
	}
}

// A run that asked for a sign-off lands only on one that stands: anything else is refused before the
// commit is compared, and nothing is recorded as a land check.
func TestLandNeedsTheLatestSignoffApproved(t *testing.T) {
	t.Parallel()
	change := map[string]string{"app.txt": appLine3}
	toLand := func(r *v1Land) *v1Land {
		r.g.t.Helper()
		r.must(r.orch, "next", "--summary", "went on")
		r.at("land")
		return r
	}
	for name, run := range map[string]func(t *testing.T, g *signoffRig) *v1Land{ // a run at its land step
		"a plain reply": func(t *testing.T, g *signoffRig) *v1Land {
			r := g.start(change).toSignoff()
			if code, out := r.answer(map[string]any{"text": "Rename the button first."}); code != http.StatusNoContent {
				t.Fatalf("plain reply: %d %s", code, out)
			}
			return toLand(r)
		},
		"a denial": func(t *testing.T, g *signoffRig) *v1Land {
			r := g.start(change).toSignoff()
			_, token := issueAgentToken(t, g.h, keyOf(t, g.h, "host-1"), `{"scope":"all","actions":["approve","deny"],"ttl":"1h","reason":"review"}`)
			if rec := call(t, anon(g.h), http.MethodPost, "/api/agent-token/runs/"+r.id+"/deny", mustJSON(t, map[string]string{"text": "No."}), tokenJSON(token)); rec.Code != http.StatusOK {
				t.Fatalf("deny: %d %s", rec.Code, rec.Body)
			}
			return toLand(r)
		},
		"a denial after the approval": func(t *testing.T, g *signoffRig) *v1Land {
			r := g.start(change).approved().tested() // with no pass recorded, the command stops before it asks
			if _, err := g.d.Owner.Exec(t.Context(), `INSERT INTO workflow_run_events (run_id, account_id, at, kind, step, text)
				SELECT run_id, account_id, now(), 'denied', step, 'No longer.' FROM land_approvals WHERE run_id = $1`, r.id); err != nil {
				t.Fatal(err)
			}
			return r
		},
		"back and forward with no new ask": func(_ *testing.T, g *signoffRig) *v1Land {
			r := g.start(change).approved()
			r.must(r.orch, "back", "signoff", "--why", "look again")
			return toLand(r)
		},
		"a hold that a later reply withdrew": func(t *testing.T, g *signoffRig) *v1Land {
			other := g.start(map[string]string{"other.txt": "other\n"})
			r := g.start(change).toSignoff()
			r.approve("land after run " + other.id + " lands")
			if code, out := r.answer(map[string]any{"text": "Wait, not yet."}); code != http.StatusNoContent {
				t.Fatalf("reply to a held run: %d %s", code, out)
			}
			return toLand(r)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newSignoffRig(t, "app")
			r := run(t, g)
			head, base := e2eGit(t, r.work, "rev-parse", "HEAD"), e2eGit(t, r.work, "rev-parse", "origin/main")
			const want = "The latest sign-off is not approved. Do not push. Go back to the sign-off step and ask."
			for _, body := range []map[string]any{ // with no check of the commit, and with one that would land
				{"move": "land"},
				{"move": "land", "check": runner.LandCheck{Approved: head, Head: head, Base: base, From: base, Tested: true}},
			} {
				rec := call(t, anon(g.h), http.MethodPost, "/api/workflow-runs/"+r.id+"/moves", mustJSON(t, body), map[string]string{"Authorization": "Bearer " + keyOf(t, g.h, "host-1")})
				if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), want) {
					t.Errorf("land: %d %s, want 409 saying %q", rec.Code, rec.Body, want)
				}
			}
			if code, out := r.cli("worker", "land"); code == 0 || !strings.Contains(out, want) || strings.Contains(out, "git push origin") {
				t.Errorf("the land command: exit %d\n%s", code, out)
			}
			if n := countRows(t, g.d, `SELECT count(*) FROM land_checks WHERE run_id = $1`, r.id); n != 0 {
				t.Errorf("%d land checks recorded, want none", n)
			}
			r.at("land")
		})
	}
}

// A run that skipped its sign-off step and never asked has no approval to compare with.
func TestALandWithNoSignoffEverAskedHasNothingToCompare(t *testing.T) {
	t.Parallel()
	g := newSignoffRig(t, "app")
	r := g.start(map[string]string{"app.txt": appLine3})
	r.must(r.orch, "next", "--summary", "built")
	r.must(r.orch, "next", "--summary", "passed")
	r.must(r.orch, "skip", "--why", "trivial change")
	if out := r.must("worker", "land"); !strings.Contains(out, "nothing to compare") {
		t.Errorf("land says:\n%s", out)
	}
	r.at("land")
}

// undeclared is a rig whose repository declares no checks: neither gates.yaml nor make test in AGENTS.md.
func undeclared(t *testing.T, name string) *signoffRig {
	t.Helper()
	g := newSignoffRig(t, name)
	e2eGit(t, g.seed, "rm", "-q", runner.GatesFile)
	e2eGit(t, g.seed, "commit", "-q", "-m", "no declared checks")
	g.main(map[string]string{"AGENTS.md": "Run ./check before a commit.\n"})
	return g
}

// A repository that declares no checks lands only once its own test command, which the worker names,
// has passed on the rebased commit: not run, nothing is decided, and failing, the sign-off is off.
func TestALandInARepositoryWithNoChecksNeedsItsTestsRun(t *testing.T) {
	t.Parallel()
	const tests = "echo ran >> \"$(git rev-parse --git-dir)/ran\"; test ! -e BROKEN || { echo app is broken; exit 1; }"
	landChecks := func(r *v1Land) int {
		return countRows(r.g.t, r.g.d, `SELECT count(*) FROM land_checks WHERE run_id = $1`, r.id)
	}
	// notRun wants land to refuse and to say how to go on, with nothing decided.
	notRun := func(r *v1Land, args ...string) {
		r.g.t.Helper()
		before := landChecks(r)
		code, out := r.cli("worker", append([]string{"land"}, args...)...)
		if code == 0 || !strings.Contains(out, "--test") || strings.Contains(out, "git push origin") || strings.Contains(out, "review --run") {
			r.g.t.Fatalf("land with no tests run: exit %d\n%s", code, out)
		}
		if n := landChecks(r); n != before {
			r.g.t.Fatalf("land recorded %d checks with no tests run", n-before)
		}
		r.at("land")
	}
	for _, name := range []string{"app", "personal-data-warehouse"} {
		always := name == "personal-data-warehouse"
		t.Run(name+" pass", func(t *testing.T) {
			t.Parallel()
			g := undeclared(t, name)
			r := g.start(map[string]string{"app.txt": appLine3}).approved()
			g.main(map[string]string{"other.txt": "other\n"})
			notRun(r)
			notRun(r, "--test", "no-such-command-here") // it did not run, so it says nothing about the change
			out := r.must("worker", "land", "--test", tests)
			if always {
				if !strings.Contains(out, "review --run") || strings.Contains(out, "git push origin") {
					t.Fatalf("landed with no review:\n%s", out)
				}
				r.must("reviewer", "review", "pass")
			}
			r.lands() // the commit whose tests passed: not run again
			if ran, err := os.ReadFile(filepath.Join(r.work, ".git", "ran")); err != nil || string(ran) != "ran\n" {
				t.Errorf("the tests ran %q times (%v), want once", ran, err)
			}
			if n := countRows(t, g.d, `SELECT count(*) FROM land_checks WHERE run_id = $1 AND outcome = 'land' AND (detail->>'tested')::boolean AND detail->>'checks' LIKE '%BROKEN%passed'`, r.id); n == 0 {
				t.Error("no land check names the tests that passed")
			}
		})
		t.Run(name+" fail", func(t *testing.T) {
			t.Parallel()
			g := undeclared(t, name)
			r := g.start(map[string]string{"app.txt": appLine3}).approved()
			g.main(map[string]string{"BROKEN": "yes\n"})
			if out := r.must("worker", "land", "--test", tests); strings.Contains(out, "git push origin") || strings.Contains(out, "review --run") {
				t.Fatalf("land with failing tests:\n%s", out)
			}
			r.at("signoff")
			if why := r.lastBack(); !strings.Contains(why, "the checks failed on the rebased commit") || !strings.Contains(why, "app is broken") {
				t.Errorf("back's reason is %q", why)
			}
		})
	}
	t.Run("main has not moved", func(t *testing.T) {
		t.Parallel()
		r := undeclared(t, "app").start(map[string]string{"app.txt": appLine3}).approved()
		notRun(r)
		r.must("worker", "land", "--test", tests)
		r.lands()
	})
	t.Run("main moves after the tests", func(t *testing.T) {
		t.Parallel()
		g := undeclared(t, "app")
		r := g.start(map[string]string{"app.txt": appLine3}).approved()
		r.must("worker", "land", "--test", tests)
		g.main(map[string]string{"other.txt": "other\n"})
		notRun(r)
	})
}

// The server does not take a check that ran no tests for one whose tests passed.
func TestTheServerRefusesALandWithNoTestsRun(t *testing.T) {
	t.Parallel()
	g := newSignoffRig(t, "app")
	r := g.start(map[string]string{"app.txt": appLine3}).approved()
	head, base := e2eGit(t, r.work, "rev-parse", "HEAD"), e2eGit(t, r.work, "rev-parse", "origin/main")
	for _, always := range []bool{false, true} {
		body := mustJSON(t, map[string]any{"move": "land", "check": runner.LandCheck{Approved: head, Head: head, Base: base, From: base, Moved: true, Always: always}})
		rec := call(t, anon(g.h), http.MethodPost, "/api/workflow-runs/"+r.id+"/moves", body, map[string]string{"Authorization": "Bearer " + keyOf(t, g.h, "host-1")})
		if rec.Code != http.StatusBadRequest {
			t.Errorf("always %t: %d %s", always, rec.Code, rec.Body)
		}
		for _, say := range []string{"No pass", "approval does not count", "intelligence workflow checks", "--test", "after a rebase", "Do not push"} {
			if !strings.Contains(rec.Body.String(), say) {
				t.Errorf("always %t: the refusal does not say %q: %s", always, say, rec.Body)
			}
		}
	}
	if n := countRows(t, g.d, `SELECT count(*) FROM land_checks WHERE run_id = $1`, r.id); n != 0 {
		t.Errorf("%d land checks recorded, want none", n)
	}
}

func TestSignoffSkipRefusedWhenPriorSignoffNotStandingForHead(t *testing.T) {
	t.Parallel()

	postMove := func(g *signoffRig, runID string, payload map[string]any) (int, string) {
		t.Helper()
		rec := call(t, anon(g.h), http.MethodPost, "/api/workflow-runs/"+runID+"/moves",
			mustJSON(t, payload), map[string]string{"Authorization": "Bearer " + keyOf(t, g.h, "host-1")})
		return rec.Code, rec.Body.String()
	}

	t.Run("first-time skip with no prior signoff_changes succeeds", func(t *testing.T) {
		t.Parallel()
		g := newSignoffRig(t, "app")
		r := g.start(map[string]string{"app.txt": appLine3})
		r.must(r.orch, "next", "--summary", "built")
		r.must(r.orch, "next", "--summary", "passed")
		r.at("signoff")
		r.must(r.orch, "skip", "--why", "trivial change, no sign-off needed")
		r.at("land")
	})

	t.Run("skip succeeds when latest signoff is standing and matches HEAD", func(t *testing.T) {
		t.Parallel()
		g := newSignoffRig(t, "app")
		r := g.start(map[string]string{"app.txt": appLine3}).toSignoff()
		r.approve("")
		r.at("signoff")
		r.must(r.orch, "skip", "--why", "already approved on this commit")
		r.at("land")
	})

	t.Run("skip succeeds when released hold matches HEAD", func(t *testing.T) {
		t.Parallel()
		g := newSignoffRig(t, "app")
		other := g.start(map[string]string{"other.txt": "other\n"}).tested().approved()
		r := g.start(map[string]string{"app.txt": appLine3}).toSignoff()
		r.approve("land after run " + other.id + " lands")
		other.lands()
		r.at("signoff")
		r.must(r.orch, "skip", "--why", "hold released on this commit")
		r.at("land")
	})

	t.Run("skip refused when HEAD changed after approval", func(t *testing.T) {
		t.Parallel()
		g := newSignoffRig(t, "app")
		r := g.start(map[string]string{"app.txt": appLine3}).toSignoff()
		r.approve("")
		r.commit(map[string]string{"app.txt": appLine3 + "extra\n"})
		newHead := e2eGit(t, r.work, "rev-parse", "HEAD")
		code, out := postMove(g, r.id, map[string]any{
			"move":   "skip",
			"why":    "already approved",
			"change": map[string]any{"head": newHead},
		})
		if code != http.StatusConflict || !strings.Contains(out, "ask") {
			t.Fatalf("skip with changed HEAD: %d %s, want 409 telling run to ask", code, out)
		}
		if cliCode, cliOut := r.cli(r.orch, "skip", "--why", "already approved"); cliCode == 0 || !strings.Contains(cliOut, "409") {
			t.Fatalf("CLI skip with changed HEAD: exit %d %s, want 409", cliCode, cliOut)
		}
		r.at("signoff")
	})

	t.Run("skip refused when HEAD is missing or empty after approval", func(t *testing.T) {
		t.Parallel()
		g := newSignoffRig(t, "app")
		r := g.start(map[string]string{"app.txt": appLine3}).toSignoff()
		r.approve("")
		// Missing change object altogether.
		code, out := postMove(g, r.id, map[string]any{"move": "skip", "why": "already approved"})
		if code != http.StatusConflict || !strings.Contains(out, "ask") {
			t.Fatalf("skip with missing change: %d %s, want 409", code, out)
		}
		// Empty HEAD inside change object.
		code, out = postMove(g, r.id, map[string]any{"move": "skip", "why": "already approved", "change": map[string]any{"head": ""}})
		if code != http.StatusConflict || !strings.Contains(out, "ask") {
			t.Fatalf("skip with empty HEAD: %d %s, want 409", code, out)
		}
		r.at("signoff")
	})

	t.Run("skip refused when latest signoff is unapproved", func(t *testing.T) {
		t.Parallel()
		g := newSignoffRig(t, "app")
		r := g.start(map[string]string{"app.txt": appLine3}).toSignoff()
		// Plain reply without approve:true leaves signoff_changes unapproved.
		if code, out := r.answer(map[string]any{"text": "Need a small change first."}); code != http.StatusNoContent {
			t.Fatalf("plain reply: %d %s", code, out)
		}
		r.at("signoff")
		head := e2eGit(t, r.work, "rev-parse", "HEAD")
		code, out := postMove(g, r.id, map[string]any{"move": "skip", "why": "skip anyway", "change": map[string]any{"head": head}})
		if code != http.StatusConflict {
			t.Fatalf("skip on unapproved signoff: %d %s, want 409", code, out)
		}
		r.at("signoff")
	})

	t.Run("skip refused when latest signoff is denied", func(t *testing.T) {
		t.Parallel()
		g := newSignoffRig(t, "app")
		// Case 1: denied via agent token on the open ask.
		r1 := g.start(map[string]string{"app.txt": appLine3}).toSignoff()
		_, token := issueAgentToken(t, g.h, keyOf(t, g.h, "host-1"), `{"scope":"all","actions":["approve","deny"],"ttl":"1h","reason":"review"}`)
		rec := call(t, anon(g.h), http.MethodPost, "/api/agent-token/runs/"+r1.id+"/deny", mustJSON(t, map[string]string{"text": "No."}), tokenJSON(token))
		if rec.Code != http.StatusOK {
			t.Fatalf("deny: %d %s", rec.Code, rec.Body)
		}
		r1.at("signoff")
		head1 := e2eGit(t, r1.work, "rev-parse", "HEAD")
		if code, out := postMove(g, r1.id, map[string]any{"move": "skip", "why": "skip denied", "change": map[string]any{"head": head1}}); code != http.StatusConflict {
			t.Fatalf("skip after agent-token deny: %d %s, want 409", code, out)
		}
		r1.at("signoff")

		// Case 2: denied event recorded on the same step after an approval.
		r2 := g.start(map[string]string{"app.txt": appLine3}).toSignoff()
		r2.approve("")
		r2.at("signoff")
		if _, err := g.d.Owner.Exec(t.Context(), `INSERT INTO workflow_run_events (run_id, account_id, at, kind, step, text)
			SELECT id, account_id, now(), 'denied', step, 'Revoked' FROM workflow_runs WHERE id = $1`, r2.id); err != nil {
			t.Fatal(err)
		}
		head2 := e2eGit(t, r2.work, "rev-parse", "HEAD")
		if code, out := postMove(g, r2.id, map[string]any{"move": "skip", "why": "skip after post-approval denial", "change": map[string]any{"head": head2}}); code != http.StatusConflict {
			t.Fatalf("skip after post-approval denied event: %d %s, want 409", code, out)
		}
		r2.at("signoff")
	})

	t.Run("skip refused when run was sent back and re-entered signoff", func(t *testing.T) {
		t.Parallel()
		g := newSignoffRig(t, "app")
		r := g.start(map[string]string{"app.txt": appLine3}).approved()
		// Sent back from land to signoff without changing HEAD.
		r.must(r.orch, "back", "signoff", "--why", "re-check signoff")
		r.at("signoff")
		head := e2eGit(t, r.work, "rev-parse", "HEAD")
		code, out := postMove(g, r.id, map[string]any{"move": "skip", "why": "old approval still matches", "change": map[string]any{"head": head}})
		if code != http.StatusConflict {
			t.Fatalf("skip after back to signoff: %d %s, want 409", code, out)
		}
		r.at("signoff")
	})

	t.Run("skip refused when hold is waiting, broken, or withdrawn", func(t *testing.T) {
		t.Parallel()
		g := newSignoffRig(t, "app")
		other := g.start(map[string]string{"other.txt": "other\n"})

		// Withdrawn hold: plain reply during waiting hold resumes run on signoff with hold_state='withdrawn'.
		withdrawn := g.start(map[string]string{"app.txt": appLine3}).toSignoff()
		withdrawn.approve("land after run " + other.id + " lands")
		if code, out := withdrawn.answer(map[string]any{"text": "Hold off on this."}); code != http.StatusNoContent {
			t.Fatalf("reply withdrawing hold: %d %s", code, out)
		}
		withdrawn.at("signoff")
		headW := e2eGit(t, withdrawn.work, "rev-parse", "HEAD")
		if code, out := postMove(g, withdrawn.id, map[string]any{"move": "skip", "why": "skip withdrawn", "change": map[string]any{"head": headW}}); code != http.StatusConflict {
			t.Fatalf("skip on withdrawn hold: %d %s, want 409", code, out)
		}
		withdrawn.at("signoff")

		// Waiting hold: refused both while waiting and if running.
		waiting := g.start(map[string]string{"app.txt": appLine3}).toSignoff()
		waiting.approve("land after run " + other.id + " lands")
		headWait := e2eGit(t, waiting.work, "rev-parse", "HEAD")
		if code, out := postMove(g, waiting.id, map[string]any{"move": "skip", "why": "skip waiting", "change": map[string]any{"head": headWait}}); code != http.StatusConflict {
			t.Fatalf("skip while waiting on hold: %d %s, want 409", code, out)
		}
		if _, err := g.d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET status = 'running' WHERE id = $1`, waiting.id); err != nil {
			t.Fatal(err)
		}
		if code, out := postMove(g, waiting.id, map[string]any{"move": "skip", "why": "skip running waiting hold", "change": map[string]any{"head": headWait}}); code != http.StatusConflict {
			t.Fatalf("skip when running with hold_state=waiting: %d %s, want 409", code, out)
		}

		// Broken hold: refused when other run fails (and when latest row itself has hold_state='broken').
		broken := g.start(map[string]string{"app.txt": appLine3}).toSignoff()
		broken.approve("land after run " + other.id + " lands")
		other.must(other.orch, "fail", "--why", "upstream broken")
		if code, out := broken.answer(map[string]any{"text": "Noted."}); code != http.StatusNoContent {
			t.Fatalf("reply after broken hold: %d %s", code, out)
		}
		broken.at("signoff")
		headB := e2eGit(t, broken.work, "rev-parse", "HEAD")
		if code, out := postMove(g, broken.id, map[string]any{"move": "skip", "why": "skip broken hold re-ask", "change": map[string]any{"head": headB}}); code != http.StatusConflict {
			t.Fatalf("skip after broken hold re-ask: %d %s, want 409", code, out)
		}
		// Direct check when latest signoff_changes row itself has hold_state='broken'.
		if _, err := g.d.Owner.Exec(t.Context(), `DELETE FROM signoff_changes WHERE run_id = $1 AND approved_at IS NULL`, broken.id); err != nil {
			t.Fatal(err)
		}
		if code, out := postMove(g, broken.id, map[string]any{"move": "skip", "why": "skip broken hold row", "change": map[string]any{"head": headB}}); code != http.StatusConflict {
			t.Fatalf("skip when latest row has hold_state=broken: %d %s, want 409", code, out)
		}
		broken.at("signoff")
	})
}

func TestLandedFlagsUncheckedPushOnSignoffRuns(t *testing.T) {
	t.Parallel()

	uncheckedEvents := func(g *signoffRig, runID string) []string {
		t.Helper()
		rows, err := g.d.Owner.Query(t.Context(), `SELECT text FROM workflow_run_events WHERE run_id = $1 AND kind = 'land_unchecked' ORDER BY id`, runID)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				t.Fatal(err)
			}
			out = append(out, s)
		}
		return out
	}

	t.Run("signoff workflow without land_checks emits land_unchecked and still records landed and notifies siblings", func(t *testing.T) {
		t.Parallel()
		g := newSignoffRig(t, "app")
		sibling := g.start(map[string]string{"sib.txt": "sib\n"})
		r := g.start(map[string]string{"app.txt": appLine3}).approved()
		base := strings.TrimSpace(e2eGit(t, r.work, "rev-parse", "origin/main"))
		pushed := strings.TrimSpace(e2eGit(t, r.work, "rev-parse", "HEAD"))
		e2eGit(t, r.work, "push", "-q", "origin", "HEAD:main")

		out := r.must("worker", "landed", "--range", base+".."+pushed)
		if !strings.Contains(out, "land_unchecked") || !strings.Contains(out, "Told 1 other live run") {
			t.Fatalf("landed output = %q, want land_unchecked warning and sibling notification", out)
		}
		if got := r.events("landed"); got != 1 {
			t.Fatalf("landed events = %d, want 1", got)
		}
		evs := uncheckedEvents(g, r.id)
		if len(evs) != 1 || !strings.Contains(evs[0], pushed) {
			t.Fatalf("land_unchecked events = %q, want 1 naming %s", evs, pushed)
		}
		if n := countRows(t, g.d, `SELECT count(*) FROM commands WHERE kind = 'send_message' AND args->>'agentId' = $1`, sibling.orch); n != 1 {
			t.Fatalf("sibling notifications = %d, want 1", n)
		}
	})

	t.Run("signoff workflow with passing land_check for older SHA still emits land_unchecked for newer pushed SHA", func(t *testing.T) {
		t.Parallel()
		g := newSignoffRig(t, "app")
		r := g.start(map[string]string{"app.txt": appLine3}).tested().approved()
		// Pass land check on the approved SHA.
		out := r.must("worker", "land")
		if !strings.Contains(out, "git push origin HEAD:main") {
			t.Fatalf("land output = %q", out)
		}
		// Add a new unapproved commit after land check and push it directly.
		base := strings.TrimSpace(e2eGit(t, r.work, "rev-parse", "origin/main"))
		r.commit(map[string]string{"app.txt": appLine3 + "sneaky\n"})
		newer := strings.TrimSpace(e2eGit(t, r.work, "rev-parse", "HEAD"))
		e2eGit(t, r.work, "push", "-q", "origin", "HEAD:main")

		landedOut := r.must("worker", "landed", "--range", base+".."+newer)
		if !strings.Contains(landedOut, "land_unchecked") {
			t.Fatalf("landed output = %q, want land_unchecked warning", landedOut)
		}
		if got := r.events("landed"); got != 1 {
			t.Fatalf("landed events = %d, want 1", got)
		}
		evs := uncheckedEvents(g, r.id)
		if len(evs) != 1 || !strings.Contains(evs[0], newer) {
			t.Fatalf("land_unchecked events = %q, want 1 naming %s", evs, newer)
		}
	})

	t.Run("signoff workflow with passing land_check for exact pushed SHA does not emit land_unchecked", func(t *testing.T) {
		t.Parallel()
		g := newSignoffRig(t, "app")
		r := g.start(map[string]string{"app.txt": appLine3}).tested().approved()
		out := r.must("worker", "land")
		if !strings.Contains(out, "git push origin HEAD:main") {
			t.Fatalf("land output = %q", out)
		}
		base := strings.TrimSpace(e2eGit(t, r.work, "rev-parse", "origin/main"))
		pushed := strings.TrimSpace(e2eGit(t, r.work, "rev-parse", "HEAD"))
		e2eGit(t, r.work, "push", "-q", "origin", "HEAD:main")

		landedOut := r.must("worker", "landed", "--range", base+".."+pushed)
		if strings.Contains(landedOut, "land_unchecked") {
			t.Fatalf("landed output unexpectedly mentions land_unchecked: %q", landedOut)
		}
		if got := r.events("landed"); got != 1 {
			t.Fatalf("landed events = %d, want 1", got)
		}
		if evs := uncheckedEvents(g, r.id); len(evs) != 0 {
			t.Fatalf("land_unchecked events = %q, want none", evs)
		}
	})

	t.Run("workflow without KindSignoff step and no signoff_changes does not emit land_unchecked, but with signoff_changes row does", func(t *testing.T) {
		t.Parallel()
		g := newSignoffRig(t, "app")
		noSignoffDef := workflow.Starting
		noSignoffDef.Trigger = workflow.TriggerManual
		noSignoffDef.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
		noSignoffDef.Steps = []workflow.Step{
			{ID: "build", Kind: workflow.KindStep, Title: "Build", Instructions: "Build."},
			{ID: "land", Kind: workflow.KindStep, Title: "Land", Instructions: "Push."},
		}
		g.wf = createWorkflow(t, g.h, noSignoffDef)

		// Without any signoff_changes row: no land_unchecked.
		clean := g.start(map[string]string{"app.txt": appLine3})
		clean.must(clean.orch, "next", "--summary", "built")
		base1 := strings.TrimSpace(e2eGit(t, clean.work, "rev-parse", "origin/main"))
		pushed1 := strings.TrimSpace(e2eGit(t, clean.work, "rev-parse", "HEAD"))
		e2eGit(t, clean.work, "push", "-q", "origin", "HEAD:main")
		out1 := clean.must("worker", "landed", "--range", base1+".."+pushed1)
		if strings.Contains(out1, "land_unchecked") {
			t.Fatalf("non-signoff landed output mentions land_unchecked: %q", out1)
		}
		if evs := uncheckedEvents(g, clean.id); len(evs) != 0 {
			t.Fatalf("non-signoff land_unchecked events = %q, want none", evs)
		}

		// With a signoff_changes row (even though workflow has no KindSignoff step): emits land_unchecked.
		withRow := g.start(map[string]string{"other.txt": "other\n"})
		withRow.must(withRow.orch, "next", "--summary", "built")
		base2 := strings.TrimSpace(e2eGit(t, withRow.work, "rev-parse", "origin/main"))
		pushed2 := strings.TrimSpace(e2eGit(t, withRow.work, "rev-parse", "HEAD"))
		if _, err := g.d.Owner.Exec(t.Context(), `INSERT INTO signoff_changes (account_id, run_id, step, sha, base, created_at)
			SELECT account_id, id, 0, $2, $3, now() FROM workflow_runs WHERE id = $1`, withRow.id, pushed2, base2); err != nil {
			t.Fatal(err)
		}
		e2eGit(t, withRow.work, "push", "-q", "origin", "HEAD:main")
		out2 := withRow.must("worker", "landed", "--range", base2+".."+pushed2)
		if !strings.Contains(out2, "land_unchecked") {
			t.Fatalf("signoff_changes run landed output = %q, want land_unchecked warning", out2)
		}
		if got := withRow.events("landed"); got != 1 {
			t.Fatalf("landed events = %d, want 1", got)
		}
		if evs := uncheckedEvents(g, withRow.id); len(evs) != 1 || !strings.Contains(evs[0], pushed2) {
			t.Fatalf("land_unchecked events = %q, want 1 naming %s", evs, pushed2)
		}
	})
}

// Git tidies none of the repositories that the rigs copy while they are copied: each has maintenance
// off in its own config, so nothing that commits there or pushes to it starts any.
func TestTheCopiedGitTemplatesHaveMaintenanceOff(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	origin, seed, bare := filepath.Join(dir, "origin.git"), filepath.Join(dir, "seed"), filepath.Join(dir, "app.git")
	copySignoffTemplate(t, origin, seed)
	copyV2BareTemplate(t, bare)
	for _, repo := range []string{origin, seed, bare} {
		for key, want := range map[string]string{"gc.auto": "0", "maintenance.auto": "false"} {
			if got := e2eGit(t, repo, "config", "--local", "--default", "unset", "--get", key); got != want {
				t.Errorf("%s in %s is %s, want %s", key, filepath.Base(repo), got, want)
			}
		}
	}
}

// ownRunRig is a run at its sign-off, and the agents its host reports: those of the run, one that was
// there before it, and one of another workspace.
type ownRunRig struct {
	t            *testing.T
	h            http.Handler
	d            dbtest.DB
	host         *rawHost
	key, wf, run string
}

func newOwnRunRig(t *testing.T) *ownRunRig {
	t.Helper()
	h, d := dbServer(t)
	g := &ownRunRig{t: t, h: h, d: d, host: sendReport(t, h, wfReport()), key: keyOf(t, h, "host-1")}
	g.wf = agentTokenSignoffWorkflow(t, h, "/w/app")
	return g
}

// agents has the host report these agents, {id, parent, workspace}, "before" ones as older than the run.
func (g *ownRunRig) agents(list ...[3]string) {
	g.t.Helper()
	rep := wfReport()
	rep.Paseo.Workspaces = append(rep.Paseo.Workspaces, hostclient.Workspace{ID: "w-orch-1", Name: "Run", Kind: "worktree", Directory: "/w/run"},
		hostclient.Workspace{ID: "w-else", Name: "Else", Kind: "worktree", Directory: "/w/else"})
	for _, a := range list {
		made := time.Now().Add(time.Minute)
		if strings.HasPrefix(a[0], "before-") {
			made = time.Now().Add(-time.Hour)
		}
		rep.Paseo.Agents = append(rep.Paseo.Agents, hostclient.Agent{ID: a[0], ParentID: a[1], WorkspaceID: a[2], Status: "running", CreatedAt: made})
	}
	if ack := g.host.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
		g.t.Fatal(ack.Error)
	}
}

// token is an approval token that agent asked for.
func (g *ownRunRig) token(agent string) string {
	g.t.Helper()
	as := hostJSON(g.key)
	as[workflow.AgentHeader] = agent
	rec := call(g.t, anon(g.h), http.MethodPost, "/api/agent-tokens", `{"scope":"workflow","scopeValue":"`+g.wf+`","actions":["approve","deny","input","launch"],"ttl":"1h"}`, as)
	var req agentTokenRequested
	decodeBotBody(g.t, rec.Body.Bytes(), &req)
	if rec := approveToken(g.t, g.h, req.ID, `{}`); rec.Code != http.StatusOK {
		g.t.Fatalf("approve token = %d %s", rec.Code, rec.Body)
	}
	return claimed(g.t, g.h, g.key, req)
}

// signoff takes the run to its sign-off's question.
func (g *ownRunRig) signoff() {
	g.t.Helper()
	for _, m := range []workflow.Move{{Move: "next", Summary: "Built."}, {Move: "ask", Note: "Approve the change?"}} {
		if code, msg := moveAny(g.t, g.h, g.key, g.run, m); code != http.StatusOK {
			g.t.Fatalf("%s = %d %s", m.Move, code, msg)
		}
	}
}

// act uses token on the run; the agent it says it is, agent-helper, is never the one that asked for it.
func (g *ownRunRig) act(token, action string) (int, string) {
	g.t.Helper()
	rec := call(g.t, anon(g.h), http.MethodPost, "/api/agent-token/runs/"+g.run+"/"+action, `{"text":"Looks right."}`, tokenJSON(token))
	return rec.Code, rec.Body.String()
}

// TestAgentTokenDoesNotApproveItsOwnAgentsRun: a run's sign-off is not approved with the token of an agent
// that works in it, whoever the request says it is from: its orchestrator, a worker, one of theirs, one
// that is gone since, or one started on its own in the run's workspace.
func TestAgentTokenDoesNotApproveItsOwnAgentsRun(t *testing.T) {
	t.Parallel()
	g := newOwnRunRig(t)
	g.run = launchedRun(t, g.h, g.host, g.wf, "Fix the docs", "orch-1")
	all := [][3]string{{"orch-1", "", "w-orch-1"}, {"worker-1", "orch-1", "w-orch-1"}, {"sub-1", "worker-1", "w-else"},
		{"gone-1", "orch-1", "w-orch-1"}, {"under-gone", "gone-1", "w-else"}, {"alone-1", "", "w-orch-1"}, {"other-1", "", "w-else"}}
	g.agents(all...)
	g.agents(append(all[:3:3], all[4:]...)...) // gone-1 is archived
	g.signoff()
	own := []string{"orch-1", "ORCH-1", "worker-1", "sub-1", "gone-1", "under-gone", "alone-1"}
	for _, agent := range own {
		if code, msg := g.act(g.token(agent), "approve"); code != http.StatusForbidden || !strings.Contains(msg, "works in") {
			t.Errorf("approve with the token of %s = %d %s, want 403", agent, code, msg)
		}
	}
	if n := countRows(t, g.d, `SELECT count(*) FROM audit WHERE action = 'grant.use' AND run_id = $1 AND permission = 'approve' AND result = 'refused' AND data->>'refusal' LIKE '%works in%'`, g.run); n != len(own) {
		t.Errorf("%d refusals recorded, want %d", n, len(own))
	}
	if n := countRows(t, g.d, `SELECT count(*) FROM workflow_run_events WHERE run_id = $1 AND kind IN ('reply', 'signoff_approved')`, g.run); n != 0 || runStatus(t, g.h, g.run) != workflow.Waiting {
		t.Errorf("a refused approval left %d answers and the run %s", n, runStatus(t, g.h, g.run))
	}
	// An agent of no run of these approves it.
	if code, msg := g.act(g.token("other-1"), "approve"); code != http.StatusOK {
		t.Errorf("approve with another agent's token = %d %s", code, msg)
	}
}

// TestAgentTokenOfItsOwnRunStillDeniesAndReplies: only the approval needs another agent.
func TestAgentTokenOfItsOwnRunStillDeniesAndReplies(t *testing.T) {
	t.Parallel()
	for _, action := range []string{"deny", "reply"} {
		t.Run(action, func(t *testing.T) {
			t.Parallel()
			g := newOwnRunRig(t)
			g.run = launchedRun(t, g.h, g.host, g.wf, "Fix the docs", "orch-1")
			g.agents([3]string{"orch-1", "", "w-orch-1"}, [3]string{"worker-1", "orch-1", "w-orch-1"})
			g.signoff()
			if code, msg := g.act(g.token("worker-1"), action); code != http.StatusOK {
				t.Errorf("%s = %d %s", action, code, msg)
			}
		})
	}
}

// TestLauncherAndOwnerBotStillApproveTheirRun: the agent that started a run approves it as before, also from
// the workspace the run works in, and so does the bot that owns one.
func TestLauncherAndOwnerBotStillApproveTheirRun(t *testing.T) {
	t.Parallel()
	t.Run("launcher", func(t *testing.T) {
		t.Parallel()
		g := newOwnRunRig(t)
		token := g.token("before-1")
		rec := call(t, anon(g.h), http.MethodPost, "/api/agent-token/workflows/"+g.wf+"/runs", `{"input":"Fix the docs"}`, keyed(tokenJSON(token), "own-1"))
		var out struct {
			RunID string `json:"runId"`
		}
		decodeBotBody(t, rec.Body.Bytes(), &out)
		g.run = out.RunID
		succeed(t, g.host, g.host.command(), `{"workspaceId":"w-orch-1","agentId":"orch-1"}`)
		g.agents([3]string{"before-1", "", "w-orch-1"}, [3]string{"orch-1", "", "w-orch-1"})
		g.signoff()
		if code, msg := g.act(token, "approve"); code != http.StatusOK {
			t.Errorf("the launcher's approve = %d %s", code, msg)
		}
	})
	t.Run("owner bot", func(t *testing.T) {
		t.Parallel()
		g := newOwnRunRig(t)
		_, turn, _ := setupBotWithSession(t, g.h, g.key, "own-bot", "Own Bot", g.wf, []string{"approve", "launch"}, "7d")
		g.run = launchBotRun(t, g.h, g.key, turn, g.wf, "Fix the docs", "own-2")
		succeed(t, g.host, g.host.command(), `{"workspaceId":"w-orch-1","agentId":"orch-1"}`)
		g.agents([3]string{"orch-1", "", "w-orch-1"})
		g.signoff()
		if rec := call(t, anon(g.h), http.MethodPost, "/api/bot-turns/"+turn+"/runs/"+g.run+"/approve", `{"text":"Looks right."}`, hostJSON(g.key)); rec.Code != http.StatusOK {
			t.Errorf("the owner bot's approve = %d %s", rec.Code, rec.Body)
		}
	})
}

// TestALauncherRecordedAtABuildStepStillApproves: a V1 run records the agents of its workspace at each build
// step, to know who may review it. That includes one from before the run, such as its launcher, which still
// approves its sign-off; an agent made for the run, or one of those, does not.
func TestALauncherRecordedAtABuildStepStillApproves(t *testing.T) {
	t.Parallel()
	g := newOwnRunRig(t)
	g.run = launchedRun(t, g.h, g.host, g.wf, "Fix the docs", "orch-1")
	g.agents([3]string{"before-1", "", "w-orch-1"}, [3]string{"orch-1", "", "w-orch-1"}, [3]string{"worker-1", "orch-1", "w-orch-1"},
		[3]string{"sub-1", "worker-1", "w-else"}, [3]string{"launchers-own", "before-1", "w-orch-1"})
	g.signoff()
	if n := countRows(t, g.d, `SELECT count(*) FROM workflow_run_step_agents WHERE run_id = $1 AND step = 0 AND brief IS NULL
		AND agent_id IN ('before-1', 'orch-1', 'worker-1', 'launchers-own')`, g.run); n != 4 {
		t.Fatalf("%d of the workspace's agents are recorded at the build step, want 4", n)
	}
	refused := func(why string, agents ...string) {
		t.Helper()
		for _, agent := range agents {
			if code, msg := g.act(g.token(agent), "approve"); code != http.StatusForbidden || !strings.Contains(msg, "works in") {
				t.Errorf("%s: approve with the token of %s = %d %s, want 403", why, agent, code, msg)
			}
		}
	}
	refused("made for the run", "orch-1", "worker-1", "sub-1", "launchers-own")

	// When it was made is what clears it: with that unknown, its record at the step decides.
	made := func(to string) {
		t.Helper()
		if _, err := g.d.Owner.Exec(t.Context(), `UPDATE workflow_run_agents SET agent = jsonb_set(agent, '{created_at}', $2::jsonb) WHERE run_id = $1 AND agent_id = 'before-1'`, g.run, to); err != nil {
			t.Fatal(err)
		}
	}
	made(`null`)
	refused("made at an unknown time", "before-1")
	made(`"2026-01-01T00:00:00Z"`)
	if code, msg := g.act(g.token("before-1"), "approve"); code != http.StatusOK {
		t.Errorf("approve with the launcher's token = %d %s", code, msg)
	}
}
