package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/gatewayhealth"
	"github.com/zachlatta/intelligence/internal/gitproxy"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/secretbroker"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// mergeEngine is the rig's container engine that also runs the containers that merge: their steps are the runner's own,
// on the directories the host gave them.
type mergeEngine struct {
	*fakeEngine
	mu     sync.Mutex
	mounts map[string]map[string]string // of each merge's container
}

func (e *mergeEngine) of(name string) map[string]string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.mounts[name]
}

func (e *mergeEngine) Run(ctx context.Context, s runner.ContainerSpec) error {
	if !strings.HasPrefix(s.Name, "it-") {
		return e.fakeEngine.Run(ctx, s)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.mounts[s.Name] = map[string]string{}
	for _, m := range s.Mounts {
		e.mounts[s.Name][m.Target] = m.Source
	}
	return nil
}

func (e *mergeEngine) Exec(ctx context.Context, name, user, dir string, argv []string) (runner.ExecResult, error) {
	mounts := e.of(name)
	if mounts == nil {
		return e.fakeEngine.Exec(ctx, name, user, dir, argv)
	}
	at := func(p string) string {
		for target, source := range mounts {
			if strings.HasPrefix(p, target+"/") {
				return source + strings.TrimPrefix(p, target)
			}
		}
		return p
	}
	fail := func(err error) (runner.ExecResult, error) {
		return runner.ExecResult{ExitCode: 1, Output: err.Error()}, nil
	}
	in, err := os.ReadFile(at(argv[5]))
	if err != nil {
		return fail(err)
	}
	var out any
	if argv[3] == "prepare" {
		var a runner.TrainPrepareInput
		if err := json.Unmarshal(in, &a); err != nil {
			return fail(err)
		}
		a.BundlesDir, a.WorkDir, a.GatewayPath = at(a.BundlesDir), at(a.WorkDir), at(a.GatewayPath)
		out, err = runner.TrainPrepare(ctx, a)
	} else {
		var a runner.TrainPushInput
		if err := json.Unmarshal(in, &a); err != nil {
			return fail(err)
		}
		a.WorkDir, a.TokenPath = at(a.WorkDir), at(a.TokenPath)
		out, err = runner.TrainPush(ctx, a)
	}
	if err != nil {
		return fail(err)
	}
	b, err := json.Marshal(out)
	if err != nil {
		return fail(err)
	}
	return runner.ExecResult{}, os.WriteFile(at(argv[7]), b, 0o600)
}

func (e *mergeEngine) Stop(ctx context.Context, name string, grace time.Duration) error {
	if e.of(name) != nil {
		return nil
	}
	return e.fakeEngine.Stop(ctx, name, grace)
}

func (e *mergeEngine) Running(ctx context.Context, name string) (bool, error) {
	if strings.HasPrefix(name, "it-") {
		return e.of(name) != nil, nil
	}
	return e.fakeEngine.Running(ctx, name)
}

// fakeBranchReader is the secret broker's read of GitHub, on the throwaway repository.
type fakeBranchReader struct {
	fakeRepoCheckerBroker
	t    *testing.T
	bare string
}

func (f *fakeBranchReader) GitHubCheckRepo(_ context.Context, q secretbroker.GitHubCheckRepoRequest) (secretbroker.GitHubRepoCheck, error) {
	out := secretbroker.GitHubRepoCheck{OK: true, Repo: q.Repo, Branch: "main"}
	for line := range strings.SplitSeq(strings.TrimSpace(e2eGit(f.t, f.bare, "log", "-100", "--format=%H%x09%P%x09%s", "main")), "\n") {
		p := strings.SplitN(line, "\t", 3)
		out.History = append(out.History, secretbroker.GitHubCommit{SHA: p[0], Parents: strings.Fields(p[1]), Title: p[2], CommittedAt: time.Now()})
	}
	out.BaseSHA = out.History[0].SHA
	return out, nil
}

// mergeE2E is n V2 runs at their land step on a throwaway repository, with origin's pushes going to the private Git
// server, and nothing set up for the repository.
func mergeE2E(t *testing.T, n int, gates string) (*v2Rig, []landRun, *fakeBranchReader) {
	t.Helper()
	reader := &fakeBranchReader{t: t}
	g, runs := landRigUsing(t, n, gates, workflow.Step{ID: workflow.LandStepID, Kind: workflow.KindStep, Title: "Land", Instructions: "Land it."},
		func(c *runner.HostConfig, bare string) {
			reader.bare = bare
			c.Engine = &mergeEngine{fakeEngine: c.Engine.(*fakeEngine), mounts: map[string]map[string]string{}}
		}, func(c *Config) {
			c.SecretBox = testSecretBox(t)
			c.RepoChecker = reader
		})
	if _, err := g.d.Owner.Exec(t.Context(), `UPDATE hosts SET client_version = 'v', connected = true`); err != nil {
		t.Fatal(err)
	}
	cache := t.TempDir()
	proxy := &gitproxy.Server{Dir: cache, Rules: workflow.MergeGate{E: g.h.srv.wf}, Logf: t.Logf}
	for _, r := range runs {
		if got := g.one(`SELECT merge_target FROM workflow_runs WHERE id = $1`, r.id); got != "main" {
			t.Fatalf("the run's target is %q", got)
		}
		repo := g.one(`SELECT repo FROM workflow_runs WHERE id = $1`, r.id)
		key := g.one(`SELECT 'local/' || left(encode(sha256(convert_to($1, 'UTF8')), 'hex'), 12) || '/app'`, strings.TrimPrefix(repo, "file://"))
		from := gitproxy.Remote{URL: repo}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
			if q.Method == http.MethodGet {
				proxy.Refs(w, q, 1, r.id, key, from)
				return
			}
			proxy.Receive(w, q, 1, r.id, key, from)
		}))
		t.Cleanup(srv.Close)
		e2eGit(t, r.work, "config", "remote.origin.pushurl", srv.URL)
		g.moveTo(r, "next")
	}
	return g, runs, reader
}

func (g *v2Rig) one(q string, args ...any) (s string) {
	g.t.Helper()
	if err := g.d.Owner.QueryRow(g.t.Context(), q, args...).Scan(&s); err != nil {
		g.t.Fatalf("%s: %v", q, err)
	}
	return s
}

func (g *v2Rig) moveTo(r landRun, move string) {
	g.t.Helper()
	if code, msg, err := g.tryMove(r.id, r.orch, `{"move":"`+move+`"}`); err != nil || code != http.StatusOK {
		g.t.Fatalf("%s: %d %s %v", move, code, msg, err)
	}
}

func pushAs(t *testing.T, dir string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"push"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	out, err := cmd.CombinedOutput()
	return string(out), err
}

const mergeE2EGates = "checks:\n  - {name: readme, run: test -f README.md}\n  - {name: whole, run: test ! -f broken.txt}\n"

// The whole way on a throwaway repository, with real Git on both ends: a run pushes its commit and is over, and the
// queue merges it with the original commits, checks it, pushes it to the repository and records its times.
func TestV2RunPushesItsBranchAndIsOver(t *testing.T) {
	t.Parallel()
	g, runs, _ := mergeE2E(t, 3, mergeE2EGates)
	main := g.remoteGit("rev-parse", "main")

	// Whatever a saved workflow says, main is not a run's to push to: the refusal has the right command.
	first := runs[0].commit(t, "Add one", map[string]string{"one.txt": "1\n"})
	out, err := pushAs(t, runs[0].work, "origin", "HEAD:main")
	right := "git push origin HEAD:merge/main/" + runs[0].id
	if err == nil || !strings.Contains(out, "[remote rejected]") || !strings.Contains(out, right) {
		t.Fatalf("git push origin HEAD:main: %v\n%s", err, out)
	}
	if got := g.remoteGit("rev-parse", "main"); got != main {
		t.Fatal("main moved")
	}

	if out, err := pushAs(t, runs[0].work, strings.Fields(right)[2:]...); err != nil {
		t.Fatalf("%s: %v\n%s", right, err, out)
	}
	if refs := g.remoteGit("for-each-ref", "--format=%(refname)"); refs != "refs/heads/main" {
		t.Fatalf("the repository has %s", refs)
	}
	g.moveTo(runs[0], "next") // its last step: the run is over with nothing merged
	if status, _, _ := g.run(runs[0].id); status != workflow.Succeeded {
		t.Fatalf("the run is %s", status)
	}
	if got := g.remoteGit("rev-parse", "main"); got != main {
		t.Fatal("main moved before the queue looked")
	}

	defer func() {
		if t.Failed() {
			t.Log(g.one(`SELECT coalesce(string_agg(state || ' ' || why || ' ' || created_at, E'\n' ORDER BY created_at), '') FROM repo_merge_trains`))
		}
	}()
	// Plain Go merges the single clean branch without waking a merge agent.
	for range 3 {
		if err := g.h.srv.wf.ReconcileLand(t.Context()); err != nil {
			t.Fatal(err)
		}
		g.deliver()
	}
	if got := g.one(`SELECT state || ': ' || detail FROM merge_branches WHERE run_id = $1`, runs[0].id); !strings.HasPrefix(got, "live: ") {
		t.Fatalf("branch 0 is %s", got)
	}

	// A second one conflicts with the first, and a third fails a check: plain Go hands each to a merge agent without moving main or stopping the line.
	runs[1].commit(t, "Another one", map[string]string{"one.txt": "2\n"})
	runs[2].commit(t, "Break", map[string]string{"broken.txt": "x\n"})
	for _, r := range runs[1:] {
		if out, err := pushAs(t, r.work, "origin", "HEAD:merge/main/"+r.id); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		g.moveTo(r, "next")
	}
	for range 6 {
		if err := g.h.srv.wf.ReconcileLand(t.Context()); err != nil {
			t.Fatal(err)
		}
		g.deliver()
	}
	for i, want := range []string{"live", "agent", "agent"} {
		if got := g.one(`SELECT state || ': ' || detail FROM merge_branches WHERE run_id = $1`, runs[i].id); !strings.HasPrefix(got, want+": ") {
			t.Fatalf("branch %d is %s", i, got)
		}
	}
	if got := g.one(`SELECT agent_reason || ': ' || detail FROM merge_branches WHERE run_id = $1`, runs[1].id); !strings.HasPrefix(got, "conflict: ") || !strings.Contains(got, "one.txt") {
		t.Fatalf("the conflict says %q", got)
	}
	if got := g.one(`SELECT agent_reason || ': ' || detail FROM merge_branches WHERE run_id = $1`, runs[2].id); !strings.HasPrefix(got, "checks_failed: ") || !strings.Contains(got, "whole") {
		t.Fatalf("the failed check says %q", got)
	}
	merge := g.remoteGit("rev-parse", "main")
	if parents := g.remoteGit("show", "-s", "--format=%P", "main"); parents != main+" "+first {
		t.Fatalf("main's newest commit has the parents %s, want %s %s", parents, main, first)
	}
	if got := g.one(`SELECT merged_sha FROM merge_branches WHERE run_id = $1 AND merged_at IS NOT NULL AND live_at IS NOT NULL`, runs[0].id); got != merge {
		t.Fatalf("recorded %s, main has %s", got, merge)
	}

	// Somebody pushes to main without the queue: it shows, and the queue goes on.
	seed := filepath.Join(t.TempDir(), "v1")
	e2eGit(t, filepath.Dir(seed), "clone", "-q", g.repo, seed)
	e2eGit(t, seed, "commit", "-q", "--allow-empty", "-m", "A job's own push")
	e2eGit(t, seed, "push", "-q", "origin", "HEAD:main")
	if _, err := g.d.Owner.Exec(t.Context(), `UPDATE merge_targets SET next_read = now()`); err != nil {
		t.Fatal(err)
	}
	if err := g.h.srv.wf.ReconcileLand(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := g.one(`SELECT string_agg(title, ',') FROM merge_strays`); got != "A job's own push" {
		t.Fatalf("without a merge record: %s", got)
	}
}

// Until the gateway that takes pushes is the only one that answers, a new run lands as before, to its end.
func TestV2RunPushesOnlyWithAGatewayThatTakesIt(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	d := v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo})
	wf := g.workflow("Landing", d)
	target := func() string {
		t.Helper()
		run := g.start(wf, "Change")
		g.pass()
		g.deliver()
		return g.one(`SELECT merge_target || '|' || (orchestrator_id <> '') FROM workflow_runs WHERE id = $1`, run)
	}
	exec := func(q string) {
		t.Helper()
		if _, err := g.d.Owner.Exec(t.Context(), q); err != nil {
			t.Fatal(err)
		}
	}
	if got := target(); got != "|true" {
		t.Fatalf("with no gateway: %s", got)
	}
	exec(`INSERT INTO gateway_heartbeats (instance, version, started_at, last_seen_at) VALUES ('old', 'a', now(), now())`)
	if err := gatewayhealth.Beat(t.Context(), g.d.Owner, "new", "b", time.Now(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if got := target(); got != "|true" {
		t.Fatalf("while an older gateway answers too: %s", got)
	}
	exec(`UPDATE gateway_heartbeats SET last_seen_at = now() - interval '5 minutes' WHERE instance = 'old'`)
	if got := target(); got != "main|true" {
		t.Fatalf("with the new gateway alone: %s", got)
	}
}
