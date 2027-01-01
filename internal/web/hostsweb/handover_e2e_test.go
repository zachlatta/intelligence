package hostsweb

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/cli"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/devbox"
	"github.com/zachlatta/intelligence/internal/gittest"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/paseo/paseotest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

const (
	moveBox    = "box-1"
	moveHome   = "home-1"
	moveBranch = "wf-work"
)

// moveRig is a server and two real host clients, a burst devbox and a run's home host, each on a
// fake Paseo daemon with its own real clone of one origin, which refuses and records every push.
// The run works on the box: one commit and uncommitted changes on its branch.
type moveRig struct {
	t       *testing.T
	h       *testServer
	d       dbtest.DB
	url     string
	rec     *devbox.Reconciler
	run     string
	box     *paseotest.Daemon
	home    *paseotest.Daemon
	origin  string
	boxTree string // the run's worktree on the box
	repo    string // the home host's clone
	pushes  string // what origin's hook records
	// intercept answers a request in the server's place when it returns true.
	intercept atomic.Pointer[func(w http.ResponseWriter, r *http.Request) bool]
	offset    atomic.Int64 // how far ahead of the real time the server's clock is
}

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=Test", "-c", "user.email=test@example.com", "-c", "commit.gpgSign=false"}, args...)...)
	cmd.Dir, cmd.Env = dir, append(os.Environ(), "GIT_TEMPLATE_DIR="+gittest.Template(t))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func newMoveRig(t *testing.T) *moveRig {
	t.Helper()
	root := t.TempDir()
	r := &moveRig{t: t, d: dbtest.New(t), origin: filepath.Join(root, "origin.git"), boxTree: filepath.Join(root, "box-tree"),
		repo: filepath.Join(root, "home"), pushes: filepath.Join(root, "pushes")}
	boxRepo := filepath.Join(root, "box")
	gitIn(t, root, "init", "-q", "--bare", "--initial-branch=main", r.origin)
	gitIn(t, root, "clone", "-q", r.origin, boxRepo)
	gitIn(t, boxRepo, "switch", "-q", "-C", "main")
	writeFile(t, filepath.Join(boxRepo, "README.md"), "start\n")
	gitIn(t, boxRepo, "add", "-A")
	gitIn(t, boxRepo, "commit", "-q", "-m", "start")
	gitIn(t, boxRepo, "push", "-q", "origin", "main")
	gitIn(t, root, "clone", "-q", r.origin, r.repo)
	hook := "#!/bin/sh\ncat >> '" + r.pushes + "'\necho 'no pushes here' >&2\nexit 1\n"
	if err := os.WriteFile(filepath.Join(r.origin, "hooks", "pre-receive"), []byte(hook), 0o755); err != nil {
		t.Fatal(err)
	}
	gitIn(t, boxRepo, "worktree", "add", "-q", "-b", moveBranch, r.boxTree, "origin/main")
	writeFile(t, filepath.Join(r.boxTree, "done.txt"), "committed work\n")
	gitIn(t, r.boxTree, "add", "-A")
	gitIn(t, r.boxTree, "commit", "-q", "-m", "committed work")
	writeFile(t, filepath.Join(r.boxTree, "README.md"), "start\nuncommitted change\n")
	writeFile(t, filepath.Join(r.boxTree, "new.txt"), "untracked work\n")

	now := func() time.Time { return time.Now().Add(time.Duration(r.offset.Load())).UTC() }
	r.h = newServer(t, r.d, r.d.Owner, "v", func(c *Config) { c.SecretBox, c.Now = testSecretBox(t), now })
	ensureChanges(r.h)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if f := r.intercept.Load(); f != nil && (*f)(w, req) {
			return
		}
		r.h.ServeHTTP(w, req)
	}))
	t.Cleanup(srv.Close)
	r.url = srv.URL
	ws := paseotest.Workspace("ws-box", "worktree", "done")
	ws["workspaceDirectory"] = r.boxTree
	r.box, r.home = r.host(moveBox, boxRepo, ws), r.host(moveHome, r.repo)
	r.home.GitWorktrees()
	r.wait("both hosts", func() bool {
		return r.str(`SELECT count(*) FROM hosts WHERE name IN ($1, $2) AND connected AND stream_id IS NOT NULL`, moveBox, moveHome) == "2" &&
			r.str(`SELECT directory FROM workspaces WHERE host = $1 AND id = 'ws-box'`, moveBox) == r.boxTree &&
			r.str(`SELECT count(*) FROM host_repositories WHERE host = $1 AND directory = $2`, moveHome, r.repo) == "1"
	})

	r.onBox(now())
	r.rec = &devbox.Reconciler{DB: r.d.Owner, Providers: map[string]devbox.Provider{"hetzner_auction": devbox.NewFakeProvider("hetzner_auction")},
		Runs: r.h.App.Workflows(), WipeTimeout: 2 * time.Minute, Now: now}
	return r
}

// onBox puts a run of a new workflow at its second step on the box, moved there from its home host.
func (r *moveRig) onBox(now time.Time) {
	r.t.Helper()
	def := workflow.Definition{Trigger: workflow.TriggerTask, Host: moveHome, Project: workflow.Project{Mode: workflow.ProjectFixed, Directory: r.repo},
		Orchestrator: workflow.Orchestrator{Provider: "claude", Model: "claude-opus-5-5", Instructions: "Run the steps: {{input}}"},
		Steps: []workflow.Step{{ID: "build", Kind: workflow.KindStep, Title: "Build", Instructions: "build it"},
			{ID: "land", Kind: workflow.KindStep, Title: "Land", Instructions: "land it"}}}
	wf := createWorkflow(r.t, r.h, def)
	r.exec(`UPDATE hosts SET ephemeral = true WHERE name = $1`, moveBox)
	r.run = r.str(`WITH r AS (INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, step, repo, project_selected,
			branch, workspace_id, orchestrator_id, launched_at, created_at, updated_at)
		SELECT w.account_id, w.id, w.version, $2, 'Move me', 'Move me', 'running', 1, $3, true, $4, 'ws-box', 'orch-box', now(), now(), now()
		FROM workflows w WHERE w.id = $1 RETURNING id) SELECT id FROM r`, wf, moveBox, r.repo, moveBranch)
	r.exec(`INSERT INTO workflow_run_host_moves (run_id, account_id, at, from_host, to_host, kind, reason)
		SELECT id, account_id, now(), $2, $3, 'burst', 'ready box' FROM workflow_runs WHERE id = $1`, r.run, moveHome, moveBox)
	r.exec(`INSERT INTO devbox_instances (account_id, host_name, provider, provider_instance_id, state, hourly_usd, created_at, ready_at, hard_expires_at)
		SELECT account_id, $2, 'hetzner_auction', 'srv-1', 'ready', 0.18, $3, $3, $4 FROM workflow_runs WHERE id = $1`,
		r.run, moveBox, now, now.Add(8*time.Hour))
}

// host is a real host client for name on a fake daemon of its own, which has the clone repo and workspaces.
func (r *moveRig) host(name, repo string, workspaces ...map[string]any) *paseotest.Daemon {
	r.t.Helper()
	daemon := paseotest.New(r.t, "tok")
	daemon.SetWorkspaces(workspaces...)
	daemon.SetProjects(map[string]any{"projectId": "p-" + name, "projectDisplayName": "app", "projectKind": "git", "projectRootPath": repo})
	key := keyOf(r.t, r.h, name)
	client := &hostclient.Client{Name: name, Version: "v", Settle: 10 * time.Millisecond, StatusEvery: 100 * time.Millisecond, Logf: r.t.Logf,
		Watcher: &hostclient.Watcher{RetryEvery: 20 * time.Millisecond, Dial: func(ctx context.Context) (*paseo.Client, error) {
			return paseo.Dial(ctx, paseo.Target{URL: daemon.URL(), Token: "tok", ClientID: name})
		}},
		Link: &hostclient.Link{Server: r.url, Token: key, Host: name, RetryEvery: 20 * time.Millisecond}}
	ctx, cancel := context.WithCancel(context.Background())
	var running sync.WaitGroup
	running.Go(func() { _ = client.Run(ctx) })
	r.t.Cleanup(func() { cancel(); running.Wait() })
	return daemon
}

func (r *moveRig) exec(sql string, args ...any) {
	r.t.Helper()
	if _, err := r.d.Owner.Exec(r.t.Context(), sql, args...); err != nil {
		r.t.Fatalf("%s: %v", sql, err)
	}
}

func (r *moveRig) str(sql string, args ...any) (v string) {
	r.t.Helper()
	if strings.HasPrefix(sql, "SELECT") {
		sql = `SELECT coalesce((` + sql + `)::text, '')`
	}
	if err := r.d.Owner.QueryRow(r.t.Context(), sql, args...).Scan(&v); err != nil {
		r.t.Fatalf("%s: %v", sql, err)
	}
	return v
}

func (r *moveRig) wait(what string, ok func() bool) {
	r.t.Helper()
	for deadline := time.Now().Add(30 * time.Second); !ok(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			r.t.Fatalf("timed out waiting for %s; the run's events:\n%s", what, r.events())
		}
	}
}

func (r *moveRig) events() string {
	return r.str(`SELECT string_agg(kind || ': ' || text, E'\n' ORDER BY id) FROM workflow_run_events WHERE run_id = $1`, r.run)
}

func (r *moveRig) status() string {
	return r.str(`SELECT status || ' ' || host FROM workflow_runs WHERE id = $1`, r.run)
}

// pass is what the server's workers do between ticks: the devbox reconciler, the queue and the
// start retries.
func (r *moveRig) pass() {
	r.t.Helper()
	ctx := r.t.Context()
	if err := errors.Join(r.rec.Reconcile(ctx), r.h.App.Workflows().StartQueued(ctx), r.h.App.Workflows().RetryStarts(ctx)); err != nil {
		r.t.Fatal(err)
	}
}

// tearDown has the box at its hard-cap teardown, one wipe budget (2 minutes) before its cap.
func (r *moveRig) tearDown() {
	r.t.Helper()
	r.exec(`UPDATE devbox_instances SET hard_expires_at = $2 WHERE host_name = $1`, moveBox, r.h.App.Now().Add(2*time.Minute))
}

// missLogin has the run's agent say that a login is missing on the box.
func (r *moveRig) missLogin() {
	r.t.Helper()
	code, msg := move(r.t, r.h, keyOf(r.t, r.h, moveBox), r.run, map[string]string{"move": "fail", "why": "No login here.", "blockedBy": "credential"})
	if code != http.StatusOK {
		r.t.Fatalf("fail = %d %s", code, msg)
	}
	if strings.Contains(msg, "push") {
		r.t.Errorf("the agent is told of a push: %s", msg)
	}
}

// goesToLand has the run's agent move on to the step that lands.
func (r *moveRig) goesToLand() {
	r.t.Helper()
	r.exec(`UPDATE workflow_runs SET step = 0 WHERE id = $1`, r.run)
	code, msg := move(r.t, r.h, keyOf(r.t, r.h, moveBox), r.run, map[string]string{"move": "next", "summary": "Built."})
	if code != http.StatusOK {
		r.t.Fatalf("next = %d %s", code, msg)
	}
	if strings.Contains(msg, "push") || !strings.Contains(msg, moveHome) {
		r.t.Errorf("the agent is told: %s", msg)
	}
}

// settle passes until the run is running on its home host, or over.
func (r *moveRig) settle() {
	r.t.Helper()
	r.wait("the run to go home or end", func() bool {
		r.pass()
		s := r.status()
		return s == "running "+moveHome || strings.HasPrefix(s, "failed") || strings.HasPrefix(s, "canceled")
	})
}

func (r *moveRig) noPushes() {
	r.t.Helper()
	if b, err := os.ReadFile(r.pushes); err == nil {
		r.t.Errorf("origin saw pushes:\n%s", b)
	}
	if refs := gitIn(r.t, r.origin, "for-each-ref", "--format=%(refname)"); refs != "refs/heads/main" {
		r.t.Errorf("origin's refs = %q, want only its default branch", refs)
	}
	if !r.t.Failed() {
		r.t.Log("origin saw 0 pushes")
	}
}

// movedHome checks that the run goes on at home in a worktree with all of the box's work.
func (r *moveRig) movedHome() string {
	r.t.Helper()
	if s := r.status(); s != "running "+moveHome {
		r.t.Fatalf("the run is %q, want running on %s; its events:\n%s", s, moveHome, r.events())
	}
	tree := r.repo + "-worktrees/" + moveBranch
	got, want := gitIn(r.t, tree, "rev-list", "HEAD"), gitIn(r.t, r.boxTree, "rev-list", "HEAD")
	if got != want {
		r.t.Errorf("the commits at home are\n%s\nthe box's are\n%s", got, want)
	}
	r.t.Logf("%d commits, the same ids on both hosts", len(strings.Fields(got)))
	for file, want := range map[string]string{"done.txt": "committed work\n", "README.md": "start\nuncommitted change\n", "new.txt": "untracked work\n"} {
		if b, err := os.ReadFile(filepath.Join(tree, file)); err != nil || string(b) != want {
			r.t.Errorf("%s at home = %q (%v), want %q", file, b, err, want)
		}
	}
	return tree
}

// Every way off a box carries a run's committed and uncommitted work home, with the same commit ids,
// and pushes nothing.
func TestARunLeavesItsBoxWithItsWorkAndPushesNothing(t *testing.T) {
	t.Parallel()
	for name, leave := range map[string]func(*moveRig){"teardown": (*moveRig).tearDown, "missing login": (*moveRig).missLogin,
		"landing": (*moveRig).goesToLand} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newMoveRig(t)
			leave(r)
			r.settle()
			r.noPushes()
			r.movedHome()
		})
	}
}

// The commits a run made on its box are its own at home, where the reflogs do not show them: it does not
// finish while they are off the base branch, nor, once they are on it as they were, before it says how
// the live check went.
func TestAMovedRunAccountsForTheCommitsItMadeOnItsBox(t *testing.T) {
	t.Parallel()
	r := newMoveRig(t)
	r.exec(`UPDATE workflow_runs SET created_at = created_at - interval '1 hour' WHERE id = $1`, r.run) // before its commits
	r.goesToLand()
	r.settle()
	tree := r.movedHome()
	head := gitIn(t, tree, "rev-parse", "HEAD")
	if made := r.str(`SELECT array_to_string(made_commits, ' ') FROM run_handovers WHERE run_id = $1`, r.run); made != head+" "+gitIn(t, tree, "rev-parse", "HEAD^") {
		t.Errorf("made on the box: %q, want its two commits", made)
	}
	keyFile := filepath.Join(t.TempDir(), "key")
	writeFile(t, keyFile, keyOf(t, r.h, moveHome))
	env := map[string]string{"HOST_SERVER": r.url, "HOST_KEY_FILE": keyFile, "HOME": t.TempDir(), "PASEO_AGENT_ID": r.str(`SELECT orchestrator_id FROM workflow_runs WHERE id = $1`, r.run), "PWD": tree}
	cli := func(args ...string) (int, string) {
		t.Helper()
		var out, errb strings.Builder
		code := cli.CLI(t.Context(), append([]string{args[0], "--run", r.run}, args[1:]...), func(k string) string { return env[k] }, strings.NewReader(""), &out, &errb, http.DefaultClient)
		return code, out.String() + errb.String()
	}
	refused := func(wants ...string) {
		t.Helper()
		code, out := cli("done", "--summary", "finished")
		for _, want := range wants {
			if code == 0 || !strings.Contains(out, want) {
				t.Fatalf("done: exit %d, want it refused with %q:\n%s", code, want, out)
			}
		}
	}
	refused("2 commits", "not on origin/main")
	gitIn(t, r.origin, "fetch", "-q", r.repo, "+"+moveBranch+":refs/heads/main") // a push of them as they are
	refused("live check")
	if code, out := cli("live-check", "--done", "The new file is served."); code != 0 {
		t.Fatalf("live-check: %s", out)
	}
	if code, out := cli("done", "--summary", "finished"); code != 0 || r.status() != "succeeded "+moveHome {
		t.Fatalf("done: exit %d, the run is %s:\n%s", code, r.status(), out)
	}
}

// A run whose box has a client that cannot hand work over yet waits there with it, however long, and
// goes home with all of it, the same commit ids, once the client has updated.
func TestARunWaitsForItsBoxToUpdateAndLosesNothing(t *testing.T) {
	t.Parallel()
	for name, leave := range map[string]func(*moveRig){"missing login": (*moveRig).missLogin, "landing": (*moveRig).goesToLand} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newMoveRig(t)
			// The client's reports say that it can: an older one's do not.
			r.exec(`CREATE FUNCTION older_client() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN NEW.features := array_remove(NEW.features, 'run_handovers'); RETURN NEW; END $$`)
			r.exec(`CREATE TRIGGER older_client BEFORE UPDATE ON hosts FOR EACH ROW WHEN (NEW.name = '` + moveBox + `') EXECUTE FUNCTION older_client()`)
			r.exec(`UPDATE hosts SET features = array_remove(features, 'run_handovers') WHERE name = $1`, moveBox)
			leave(r)
			for range 9 {
				r.ahead(10 * time.Minute)
				r.pass()
			}
			if s := r.status(); s != "running "+moveBox {
				t.Fatalf("90 minutes on, the run is %q, want waiting on %s; its events:\n%s", s, moveBox, r.events())
			}
			if s := r.str(`SELECT state FROM devbox_instances WHERE host_name = $1`, moveBox); s != "ready" {
				t.Errorf("the box is %s, want ready", s)
			}
			r.exec(`DROP TRIGGER older_client ON hosts`)
			r.exec(`UPDATE hosts SET features = array_append(features, 'run_handovers') WHERE name = $1`, moveBox) // as its next report would
			r.settle()
			r.noPushes()
			r.movedHome()
		})
	}
}

// A private-text hook that refuses the box's half-done work does not lose it: it goes home
// unchecked and unpublished, and the agent there is told to commit it again through the hooks. The
// home clone also lacks the commit the branch builds on: the default branch moved meanwhile.
func TestAMoveSurvivesARefusingHookAndAMovedDefaultBranch(t *testing.T) {
	t.Parallel()
	r := newMoveRig(t)
	boxRepo := filepath.Join(filepath.Dir(r.repo), "box")
	writeFile(t, filepath.Join(boxRepo, "landed.txt"), "landed\n")
	gitIn(t, boxRepo, "add", "-A")
	gitIn(t, boxRepo, "commit", "-q", "-m", "landed")
	gitIn(t, r.origin, "fetch", "-q", boxRepo, "+main:refs/heads/main")
	gitIn(t, r.boxTree, "stash", "push", "-q", "-u", "-m", "work")
	gitIn(t, r.boxTree, "rebase", "-q", "main")
	gitIn(t, r.boxTree, "stash", "pop", "-q")
	hooks := filepath.Join(filepath.Dir(r.repo), "hooks")
	if err := os.MkdirAll(hooks, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hooks, "pre-commit"), []byte("#!/bin/sh\necho refused by hook >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	gitIn(t, boxRepo, "config", "core.hooksPath", hooks)
	r.tearDown()
	r.settle()
	r.noPushes()
	tree := r.movedHome()
	if got := gitIn(t, tree, "show", "HEAD~2:landed.txt"); got != "landed" {
		t.Errorf("the branch at home does not build on the moved default branch: %q", got)
	}
	want := "git reset --soft " + gitIn(t, tree, "rev-parse", "HEAD")[:12] + "^"
	if prompt := r.str(`SELECT args->'agent'->>'prompt' FROM commands WHERE host = $1 AND kind = 'create_workspace'`, moveHome); !strings.Contains(prompt, want) {
		t.Errorf("the agent at home is not told %q", want)
	}
	if n := r.str(`SELECT count(*) FROM run_handover_chunks`); n != "0" {
		t.Errorf("%s pieces of the bundle left on the server", n)
	}
}

// ahead moves the server's clock on, past the pause before a retry.
func (r *moveRig) ahead(d time.Duration) { r.offset.Add(int64(d)) }

// handovers has f answer the handover requests of a method; it is called with how many came before.
func (r *moveRig) handovers(method string, f func(n int, w http.ResponseWriter, req *http.Request) bool) {
	var n atomic.Int64
	g := func(w http.ResponseWriter, req *http.Request) bool {
		return req.Method == method && strings.HasSuffix(req.URL.Path, "/handover") && f(int(n.Add(1)-1), w, req)
	}
	r.intercept.Store(&g)
}

// One failed upload, or one bundle damaged on its way home, costs a retry and not the run.
func TestAMoveSurvivesOneFailure(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		method string
		fail   func(r *moveRig, w http.ResponseWriter, req *http.Request)
	}{
		"upload": {http.MethodPut, func(_ *moveRig, w http.ResponseWriter, _ *http.Request) { http.Error(w, "away", http.StatusBadGateway) }},
		"damaged download": {http.MethodGet, func(r *moveRig, w http.ResponseWriter, req *http.Request) {
			rec := httptest.NewRecorder()
			r.h.ServeHTTP(rec, req)
			b := rec.Body.Bytes()
			b[len(b)-9] ^= 1
			_, _ = w.Write(b)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newMoveRig(t)
			var failed atomic.Bool
			r.handovers(c.method, func(n int, w http.ResponseWriter, req *http.Request) bool {
				if n > 0 {
					return false
				}
				c.fail(r, w, req)
				failed.Store(true)
				return true
			})
			r.missLogin()
			r.wait("the failure", func() bool { r.pass(); return failed.Load() })
			r.wait("its report", func() bool { return r.str(`SELECT count(*) FROM commands WHERE status = 'failed'`) != "0" })
			if s := r.status(); strings.HasPrefix(s, "failed") || strings.HasPrefix(s, "canceled") {
				t.Fatalf("one failure ended the run: %s", s)
			}
			r.pass()
			r.ahead(20 * time.Second)
			r.settle()
			r.noPushes()
			r.movedHome()
		})
	}
}

// With every bundle damaged on its way home, the run stops and names its saved work, which the home
// host can fetch by hand. It never starts from the default branch.
func TestARunNeverStartsWithoutItsSavedWork(t *testing.T) {
	t.Parallel()
	r := newMoveRig(t)
	r.handovers(http.MethodGet, func(_ int, w http.ResponseWriter, _ *http.Request) bool {
		_, _ = w.Write([]byte("nonsense"))
		return true
	})
	r.missLogin()
	r.wait("the run to stop", func() bool {
		r.pass()
		if r.str(`SELECT start_retry_at FROM workflow_runs WHERE id = $1`, r.run) != "" {
			r.ahead(30 * time.Second)
		}
		return strings.HasPrefix(r.status(), "failed")
	})
	r.noPushes()
	if _, err := os.Stat(r.repo + "-worktrees"); err == nil {
		t.Error("a worktree was made without the saved work")
	}
	if len(r.home.Requests("create_agent_request")) > 0 {
		t.Error("an agent started without the saved work")
	}
	msg := r.str(`SELECT error FROM workflow_runs WHERE id = $1`, r.run)
	for _, want := range []string{"saved in Intelligence", moveBranch, "saved-work --run " + r.run} {
		if !strings.Contains(msg, want) {
			t.Errorf("error = %q, want it to say %q", msg, want)
		}
	}
	r.intercept.Store(nil)
	out := filepath.Join(t.TempDir(), "saved.bundle")
	cli := func(host string) (string, int) {
		key := filepath.Join(t.TempDir(), "host.key")
		writeFile(t, key, keyOf(t, r.h, host))
		env := map[string]string{"HOST_SERVER": r.url, "HOST_KEY_FILE": key}
		var said strings.Builder
		code := cli.CLI(t.Context(), []string{"saved-work", "--run", r.run, "--out", out}, func(k string) string { return env[k] }, strings.NewReader(""), &said, &said, nil)
		return said.String(), code
	}
	if said, code := cli(moveBox); code == 0 || !strings.Contains(said, "only the run's home host") {
		t.Errorf("on the box: %d %s", code, said)
	}
	if said, code := cli(moveHome); code != 0 {
		t.Fatalf("saved-work: %d %s", code, said)
	}
	gitIn(t, r.repo, "fetch", "-q", out, "refs/heads/"+moveBranch+":refs/heads/rescued")
	if got := gitIn(t, r.repo, "show", "rescued:new.txt"); got != "untracked work" {
		t.Errorf("the saved bundle has %q", got)
	}
}
