package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/gittest"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/paseo/paseotest"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/runner/netfw"
	"github.com/zachlatta/intelligence/internal/scheduler"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// v2Rig is a server with the V2 runtime on, one container host (host-a) running its run containers
// in-process (fakeEngine, a fake gateway URL and object storage), and a bare repository to clone.
type v2Rig struct {
	t      *testing.T
	d      dbtest.DB
	h      *testServer
	key    string
	repo   string
	daemon *paseotest.Daemon
	state  string // the runner's state directory: each run's directory under it
	copies string // the host's transcript directory: its agent session ingest reads it
	eng    *fakeEngine
	tools  string // the host's tools directory (HOST_RUNNER_TOOLS_DIR): pdw for its containers
	m      *runner.Manager
	w      *hostclient.Watcher
	reg    *fleet.Registry
	sched  *scheduler.Scheduler
	cfg    runner.HostConfig // host-a's runner configuration: a restarted host client starts from it
}

func newV2Rig(t *testing.T) *v2Rig {
	t.Helper()
	return newV2RigWith(t, nil)
}

var (
	v2BareTmplOnce sync.Once
	v2BareTmplRoot string
	v2BareTmplDir  string
	v2BareTmplErr  error
)

func runGit(t *testing.T, dir string, args ...string) error {
	home, err := os.MkdirTemp("", "git-home-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(home)
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "HOME="+home, "GIT_TEMPLATE_DIR="+gittest.Template(t), "GIT_CONFIG_NOSYSTEM=1", "GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@example.com",
		"GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@example.com")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("git %v: %w\n%s", args, err, out)
	}
	return nil
}

// copyV2BareTemplate copies a once-per-process bare git repo (with one commit on main) into dst
// so hundreds of V2 tests skip four git subprocesses each while still getting isolated remotes.
func copyV2BareTemplate(t *testing.T, dst string) {
	t.Helper()
	v2BareTmplOnce.Do(func() {
		root, err := os.MkdirTemp("", "v2-bare-tmpl-*")
		if err != nil {
			v2BareTmplErr = err
			return
		}
		v2BareTmplRoot = root
		src, bare := filepath.Join(root, "src"), filepath.Join(root, "app.git")
		for _, step := range [][]string{
			{"init", "-q", "-b", "main", src},
		} {
			if err := runGit(t, root, step...); err != nil {
				v2BareTmplErr = err
				return
			}
		}
		if err := os.WriteFile(filepath.Join(src, "README.md"), []byte("hello\n"), 0o644); err != nil {
			v2BareTmplErr = err
			return
		}
		if err := runGit(t, src, "add", "."); err != nil {
			v2BareTmplErr = err
			return
		}
		if err := runGit(t, src, "commit", "-q", "-m", "first"); err != nil {
			v2BareTmplErr = err
			return
		}
		if err := runGit(t, root, "clone", "-q", "--bare", src, bare); err != nil {
			v2BareTmplErr = err
			return
		}
		_ = os.RemoveAll(src)
		v2BareTmplDir = bare
	})
	if v2BareTmplErr != nil {
		t.Fatal(v2BareTmplErr)
	}
	if err := os.CopyFS(dst, os.DirFS(v2BareTmplDir)); err != nil {
		t.Fatal(err)
	}
}

// newV2RigWith is newV2Rig with host-a's runner configured by setup, given the rig's repository
// (its bare origin's directory) before the runner starts, and the server's configuration changed
// by opts.
func newV2RigWith(t *testing.T, setup func(c *runner.HostConfig, bare string), opts ...func(*Config)) *v2Rig {
	t.Helper()
	s3 := newFakeS3(t)
	gc := &fakeGitCreds{}
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v", func(c *Config) {
		c.RunCheckpoints = s3.store()
		c.GitCredentials = gc
		c.WorkflowContainerRuntime = true
		for _, opt := range opts {
			opt(c)
		}
	})
	publishTestImage(t, d, testImageDigest)
	key := keyOf(t, h, "host-a")
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO hosts (name, last_seen, stream_id, runtime, arch, cpus, mem_total, disk_of, disk_total, disk_free, docker_version, capacity_at)
		VALUES ('host-a', now(), gen_random_uuid(), 'container', 'amd64', 8, 34359738368, 'docker', 1099511627776, 1099511627776, '27.3.1', now())
		ON CONFLICT (name) DO UPDATE SET last_seen = now(), stream_id = gen_random_uuid(), runtime = 'container', arch = 'amd64', cpus = 8,
			mem_total = 34359738368, disk_of = 'docker', disk_total = 1099511627776, disk_free = 1099511627776, docker_version = '27.3.1', capacity_at = now()`); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(anon(h))
	t.Cleanup(srv.Close)

	root := t.TempDir()
	bare := filepath.Join(root, "app.git")
	copyV2BareTemplate(t, bare)

	daemon := paseotest.New(t, e2eDaemonToken)
	eng := &fakeEngine{t: t, daemon: daemon, specs: map[string]runner.ContainerSpec{},
		stops: map[string]context.CancelFunc{}, dones: map[string]chan struct{}{}, runs: map[string]string{}}
	nw := &fakeNetwork{created: map[string]int{}, removed: map[string]int{}}
	state, err := os.MkdirTemp("", "ir")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(state) })
	copies, tools := t.TempDir(), t.TempDir()
	cfg := runner.HostConfig{StateDir: state, TranscriptDir: copies, ToolsDir: tools, Server: srv.URL, Key: func() (string, error) { return key, nil },
		Client: s3.srv.Client(), Engine: eng, Network: nw, Policy: netfw.GatewayPolicy(netip.AddrFrom4([4]byte{203, 0, 113, 9})),
		GatewayURL: "https://gateway.invalid:8443", GitName: "Run", GitEmail: "run@example.com", ReadyTimeout: 30 * time.Second,
		Heartbeat: time.Hour, Logf: t.Logf}
	w := &hostclient.Watcher{RunTranscriptPoll: 20 * time.Millisecond}
	cfg.BeforeRemove = w.LastRunTranscripts
	if setup != nil {
		setup(&cfg, bare)
	}
	m, err := runner.NewManager(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	w.RunContainers = m
	return &v2Rig{t: t, d: d, h: h, key: key, repo: (&url.URL{Scheme: "file", Path: bare}).String(), daemon: daemon, state: state, copies: copies, tools: tools, eng: eng, m: m,
		w: w, reg: fleet.New(d.Owner),
		sched: &scheduler.Scheduler{DB: d.Owner, Launch: h.srv.wf.LaunchContainer, Logf: t.Logf}, cfg: cfg}
}

// workflow makes a V2 workflow of definition d and returns its id.
func (g *v2Rig) workflow(name string, d workflow.Definition) string {
	g.t.Helper()
	d.Runtime = workflow.RuntimeV2
	rec := call(g.t, g.h, http.MethodPost, "/api/workflows", wfBody(g.t, name, d), sameOriginFetch)
	if rec.Code != http.StatusCreated {
		g.t.Fatalf("create workflow: %d %s", rec.Code, rec.Body)
	}
	var out struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return out.ID
}

func (g *v2Rig) start(wf, input string) string {
	g.t.Helper()
	body, _ := json.Marshal(map[string]string{"workflowId": wf, "input": input})
	rec := call(g.t, g.h, http.MethodPost, "/api/workflow-runs", string(body), sameOriginFetch)
	if rec.Code != http.StatusCreated && rec.Code != http.StatusAccepted {
		g.t.Fatalf("start run: %d %s", rec.Code, rec.Body)
	}
	var out struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return out.ID
}

func (g *v2Rig) run(id string) (status, host string, step int) {
	g.t.Helper()
	if err := g.d.Owner.QueryRow(g.t.Context(), `SELECT status, host, step FROM workflow_runs WHERE id = $1`, id).Scan(&status, &host, &step); err != nil {
		g.t.Fatal(err)
	}
	return status, host, step
}

// deliver plays host-a: it takes every queued command, runs it (run containers through the runner,
// agent commands through the Watcher), reports how it went, and lets the engine follow it, until
// none is left. It returns the kinds it ran, in order.
func (g *v2Rig) deliver() []string {
	g.t.Helper()
	ctx := g.t.Context()
	var kinds []string
	for range 10 {
		cmds, err := g.reg.Claim(ctx, "host-a", fleet.ClaimOptions{}, time.Now())
		if err != nil {
			g.t.Fatal(err)
		}
		if len(cmds) == 0 {
			return kinds
		}
		for _, c := range cmds {
			kinds = append(kinds, c.Kind)
			res, err := g.w.Execute(ctx, hostclient.Command{ID: c.ID, Kind: c.Kind, Args: c.Args})
			u := hostclient.CommandUpdate{ID: c.ID, Status: hostclient.CommandSucceeded}
			u.Result, _ = json.Marshal(res)
			if err != nil {
				u.Status, u.Error = hostclient.CommandFailed, err.Error()
			}
			if err := g.reg.UpdateCommand(ctx, "host-a", u, time.Now()); err != nil {
				g.t.Fatal(err)
			}
			if err := g.h.srv.wf.CommandUpdated(ctx, c.ID); err != nil {
				g.t.Fatal(err)
			}
		}
	}
	g.t.Fatal("host-a never ran out of commands")
	return nil
}

// move is the run's orchestrator's (or finder's) `intelligence workflow` call, which reaches the
// server through the container's agent socket with the host's key.
func (g *v2Rig) move(run, body string) string {
	g.t.Helper()
	rec := call(g.t, anon(g.h), http.MethodPost, "/api/workflow-runs/"+run+"/moves", body, map[string]string{"Authorization": "Bearer " + g.key})
	if rec.Code != http.StatusOK {
		g.t.Fatalf("move %s: %d %s", body, rec.Code, rec.Body)
	}
	return rec.Body.String()
}

func (g *v2Rig) pass() {
	g.t.Helper()
	if err := g.sched.Pass(g.t.Context()); err != nil {
		g.t.Fatal(err)
	}
}

func v2Definition(project workflow.Project) workflow.Definition {
	return workflow.Definition{Host: "host-a", Trigger: workflow.TriggerTask, Project: project,
		Orchestrator: workflow.Orchestrator{Provider: "claude", Model: "claude-opus-5-5", Instructions: "Run the steps."},
		Steps: []workflow.Step{
			{ID: "build", Kind: workflow.KindStep, Title: "Do the work", Instructions: "Do {{input}}."},
			{ID: "check", Kind: workflow.KindStep, Title: "Check it", Instructions: "Check it."},
		}}
}

// A workflow with runtime v2 runs end to end against the fake gateway: the run waits in its pool,
// the scheduler places it on a container host and launches its container from the published
// runtime image, the orchestrator starts in the container's own Paseo daemon on the checkout of
// the run's branch, its moves checkpoint the container, and the end of the run removes it.
func TestV2WorkflowRunsEndToEnd(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	ctx := t.Context()
	wf := g.workflow("Ship it", v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo}))
	run := g.start(wf, "Add a feature")
	if status, host, _ := g.run(run); status != workflow.Queued || host != "" {
		t.Fatalf("a new V2 run is %s on %q, want queued in its pool", status, host)
	}
	var runtime, pool string
	if err := g.d.Owner.QueryRow(ctx, `SELECT runtime, pool FROM workflow_runs WHERE id = $1`, run).Scan(&runtime, &pool); err != nil || runtime != "container" || pool != "default" {
		t.Fatalf("runtime %q pool %q (%v)", runtime, pool, err)
	}

	g.pass()
	if status, host, _ := g.run(run); status != workflow.StartingOrchestrator || host != "host-a" {
		t.Fatalf("placed run is %s on %q", status, host)
	}
	var create json.RawMessage
	if err := g.d.Owner.QueryRow(ctx, `SELECT args FROM commands WHERE host = 'host-a' AND kind = 'run_container_create' AND args->>'runId' = $1`, run).Scan(&create); err != nil {
		t.Fatal(err)
	}
	var ca hostclient.RunContainerCreateArgs
	_ = json.Unmarshal(create, &ca)
	if ca.Image != "ghcr.io/acme/intelligence-runtime@"+testImageDigest || ca.Repo != g.repo || !strings.HasPrefix(ca.Branch, "wf-ship-it-add-a-feature") ||
		ca.Generation != 0 || !contains(ca.Providers, "claude") {
		t.Fatalf("run_container_create %s", create)
	}

	// The host creates the container, then the orchestrator in it.
	if kinds := g.deliver(); strings.Join(kinds, ",") != "run_container_create,create_workspace" {
		t.Fatalf("host-a ran %v", kinds)
	}
	status, _, step := g.run(run)
	var orch, branch string
	if err := g.d.Owner.QueryRow(ctx, `SELECT orchestrator_id, branch FROM workflow_runs WHERE id = $1`, run).Scan(&orch, &branch); err != nil {
		t.Fatal(err)
	}
	if status != workflow.Running || step != 0 || orch == "" || branch != ca.Branch {
		t.Fatalf("after its container: %s step %d orchestrator %q branch %q", status, step, orch, branch)
	}
	if g.daemon.AgentStatus(orch) == "" {
		t.Fatal("the orchestrator is not in the run's container's daemon")
	}
	var wsArgs json.RawMessage
	if err := g.d.Owner.QueryRow(ctx, `SELECT args FROM commands WHERE kind = 'create_workspace' AND args->>'runContainer' = $1`, run).Scan(&wsArgs); err != nil {
		t.Fatalf("the orchestrator was not started in the run's container: %v", err)
	}
	var ws hostclient.CreateWorkspaceArgs
	if err := json.Unmarshal(wsArgs, &struct {
		*hostclient.CreateWorkspaceArgs
		RunContainer string `json:"runContainer"`
	}{CreateWorkspaceArgs: &ws}); err != nil {
		t.Fatal(err)
	}
	if ws.Cwd != "/work/app" || ws.Worktree || ws.Agent == nil || ws.Agent.Login != "" {
		t.Fatalf("a V2 orchestrator must work in the container's checkout, with no host worktree or login lease: %+v", ws)
	}

	// The orchestrator's work, and its move through the run's agent socket: a checkpoint of the container.
	runDir := filepath.Join(g.state, strings.ReplaceAll(run, "-", "")[:12])
	work := filepath.Join(runDir, "work", "app")
	// Its CLI writes its session in the container's home, which the container's removal takes away.
	session := filepath.Join(runDir, "work", "home", ".claude", "projects", "-work-app", "s1.jsonl")
	if err := os.MkdirAll(filepath.Dir(session), 0o700); err != nil {
		t.Fatal(err)
	}
	transcript := `{"type":"user","message":"Do Add a feature."}` + "\n"
	if err := os.WriteFile(session, []byte(transcript), 0o600); err != nil {
		t.Fatal(err)
	}
	copied := filepath.Join(g.copies, ".claude", "projects", "intelligence-run-"+run+"-work-app", "s1.jsonl")
	// transcriptCopied checks the host's copy of the session and the server's record of it.
	transcriptCopied := func(when string) {
		t.Helper()
		if b, err := os.ReadFile(copied); err != nil || string(b) != transcript {
			t.Fatalf("%s: the host's copy of the session: %q %v", when, b, err)
		}
		var provider, sessionID, path string
		var bytes int64
		if err := g.d.Owner.QueryRow(ctx, `SELECT provider, session_id, path, bytes FROM run_agent_transcripts WHERE run_id = $1 AND host = 'host-a'`, run).
			Scan(&provider, &sessionID, &path, &bytes); err != nil {
			t.Fatalf("%s: the server's record of the session: %v", when, err)
		}
		if provider != "claude" || sessionID != "s1" || bytes != int64(len(transcript)) ||
			path != ".claude/projects/intelligence-run-"+run+"-work-app/s1.jsonl" {
			t.Fatalf("%s: recorded %s %s %s %d", when, provider, sessionID, path, bytes)
		}
	}
	_ = os.WriteFile(filepath.Join(work, "feature.go"), []byte("package app\n"), 0o644)
	e2eGit(t, work, "add", "feature.go")
	e2eGit(t, work, "commit", "-q", "-m", "feature")
	if code, msg := g.sockMove(run, orch, `{"move":"next","summary":"built it"}`); code != http.StatusOK {
		t.Fatalf("%d %s", code, msg)
	}
	if kinds := g.deliver(); strings.Join(kinds, ",") != "run_container_checkpoint" {
		t.Fatalf("after next host-a ran %v", kinds)
	}
	if _, _, step := g.run(run); step != 1 {
		t.Fatalf("step %d after next", step)
	}
	var checkpoints int
	_ = g.d.Owner.QueryRow(ctx, `SELECT count(DISTINCT checkpoint_id) FROM run_artifacts WHERE run_id = $1 AND uploaded_at IS NOT NULL`, run).Scan(&checkpoints)
	if checkpoints != 1 {
		t.Fatalf("%d checkpoints after next", checkpoints)
	}
	transcriptCopied("after next")
	transcript += `{"type":"assistant","message":"Checked it."}` + "\n"
	if err := os.WriteFile(session, []byte(transcript), 0o600); err != nil {
		t.Fatal(err)
	}

	// The gateway goes down (its heartbeat is stale): the run waits for it, holding its container.
	reconcile := func() {
		t.Helper()
		if err := g.h.srv.wf.ReconcileContainerWaits(ctx); err != nil {
			t.Fatal(err)
		}
	}
	heartbeat := func(age string) {
		t.Helper()
		if _, err := g.d.Owner.Exec(ctx, `INSERT INTO gateway_heartbeats (instance, started_at, last_seen_at)
			VALUES ('gw-1', now() - interval '1 hour', now() - $1::interval)
			ON CONFLICT (instance) DO UPDATE SET last_seen_at = excluded.last_seen_at`, age); err != nil {
			t.Fatal(err)
		}
	}
	heartbeat("10 minutes")
	reconcile()
	if status, _, _ := g.run(run); status != workflow.WaitingGateway {
		t.Fatalf("with the gateway down, the run is %s", status)
	}
	reconcile() // unchanged: no second event
	if n := countRows(t, g.d, `SELECT count(*) FROM workflow_run_events WHERE run_id = $1 AND kind = 'waiting_gateway'`, run); n != 1 {
		t.Fatalf("%d waiting_gateway events", n)
	}
	heartbeat("5 seconds")
	reconcile()
	if status, _, _ := g.run(run); status != workflow.Running {
		t.Fatalf("with the gateway back, the run is %s", status)
	}
	if n := countRows(t, g.d, `SELECT count(*) FROM workflow_run_events WHERE run_id = $1 AND kind = 'resumed'`, run); n != 1 {
		t.Fatalf("%d resumed events", n)
	}
	// A waiting run whose orchestrator moves is working again, before the watchdog notices.
	heartbeat("10 minutes")
	reconcile()
	if status, _, _ := g.run(run); status != workflow.WaitingGateway {
		t.Fatalf("with the gateway down again, the run is %s", status)
	}
	g.move(run, `{"move":"status","now":"Running the tests."}`)
	if status, _, step := g.run(run); status != workflow.Running || step != 1 {
		t.Fatalf("after its orchestrator moved, the run is %s at step %d", status, step)
	}
	heartbeat("5 seconds")

	// Zach adds input: it reaches the orchestrator in the container.
	if rec := call(t, g.h, http.MethodPost, "/api/workflow-runs/"+run+"/input", `{"text":"Also update the README."}`, sameOriginFetch); rec.Code/100 != 2 {
		t.Fatalf("add input: %d %s", rec.Code, rec.Body)
	}
	if kinds := g.deliver(); strings.Join(kinds, ",") != "send_message" {
		t.Fatalf("after input host-a ran %v", kinds)
	}

	// The gateway refuses the run for want of a login: it waits for quota, and goes on by itself.
	if _, err := g.d.Owner.Exec(ctx, `INSERT INTO gateway_requests (account_id, run_id, host, provider, status, error_type, started_at)
		SELECT account_id, id, 'host-a', 'claude', 503, 'intelligence_no_login', now() FROM workflow_runs WHERE id = $1`, run); err != nil {
		t.Fatal(err)
	}
	if err := g.h.srv.wf.ReconcileContainerWaits(ctx); err != nil {
		t.Fatal(err)
	}
	if status, _, _ := g.run(run); status != workflow.WaitingQuota {
		t.Fatalf("refused for want of a login, the run is %s", status)
	}
	if _, err := g.d.Owner.Exec(ctx, `INSERT INTO gateway_requests (account_id, run_id, host, provider, status, started_at)
		SELECT account_id, id, 'host-a', 'claude', 200, now() + interval '1 second' FROM workflow_runs WHERE id = $1`, run); err != nil {
		t.Fatal(err)
	}
	if err := g.h.srv.wf.ReconcileContainerWaits(ctx); err != nil {
		t.Fatal(err)
	}
	if status, _, _ := g.run(run); status != workflow.Running {
		t.Fatalf("served again, the run is %s", status)
	}

	// The last step: the run succeeds and its container goes, after a last checkpoint.
	g.keepsItsWork(run)
	if code, msg := g.sockMove(run, orch, `{"move":"done","summary":"checked"}`); code != http.StatusOK {
		t.Fatalf("%d %s", code, msg)
	}
	if status, _, _ := g.run(run); status != workflow.Succeeded {
		t.Fatalf("after done: %s", status)
	}
	if kinds := g.deliver(); strings.Join(kinds, ",") != "run_container_remove" {
		t.Fatalf("after done host-a ran %v", kinds)
	}
	var phase string
	if err := g.d.Owner.QueryRow(ctx, `SELECT phase FROM run_containers WHERE run_id = $1`, run).Scan(&phase); err != nil || phase != "removed" {
		t.Fatalf("container phase %q (%v)", phase, err)
	}
	// The session as it was when the container went, out of the removed container.
	if _, err := os.Stat(session); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the container's home is still there: %v", err)
	}
	transcriptCopied("after the container's removal")
	// Its last checkpoint is kept though the run's credential was revoked when it ended.
	if head, kinds := g.collected(run); head == "" || len(kinds) == 0 {
		t.Fatalf("no last checkpoint was kept: %q %v", head, kinds)
	}
	var live int
	_ = g.d.Owner.QueryRow(ctx, `SELECT count(*) FROM run_credentials WHERE run_id = $1 AND revoked_at IS NULL`, run).Scan(&live)
	if live != 0 {
		t.Fatalf("%d live run credentials after the run", live)
	}
}

// A V2 workflow that matches its project runs its finder in a container with no repository yet;
// its choice restarts the run in the next container generation with that repository checked out,
// where the orchestrator starts. Canceling the run removes its container.
func TestV2WorkflowFinderRunsInTheContainer(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	ctx := t.Context()
	wf := g.workflow("Find it", v2Definition(workflow.Project{Mode: workflow.ProjectMatch, Provider: "claude", Instructions: "Pick the repository."}))
	run := g.start(wf, "Fix the README")
	g.pass()
	if kinds := g.deliver(); strings.Join(kinds, ",") != "run_container_create,create_agent" {
		t.Fatalf("host-a ran %v", kinds)
	}
	var finder string
	if err := g.d.Owner.QueryRow(ctx, `SELECT project_agent_id FROM workflow_runs WHERE id = $1`, run).Scan(&finder); err != nil {
		t.Fatal(err)
	}
	if status, _, _ := g.run(run); status != workflow.FindingProject || finder == "" || g.daemon.AgentStatus(finder) == "" {
		t.Fatalf("finder %q: run %s", finder, status)
	}
	var created []json.RawMessage
	rows, _ := g.d.Owner.Query(ctx, `SELECT args FROM commands WHERE kind = 'run_container_create' AND args->>'runId' = $1 ORDER BY created_at`, run)
	for rows.Next() {
		var a json.RawMessage
		_ = rows.Scan(&a)
		created = append(created, a)
	}
	rows.Close()
	if len(created) != 1 || strings.Contains(string(created[0]), `"repo":"file`) {
		t.Fatalf("the finder's container has a repository: %s", created)
	}

	// A finder must name a repository URL (or none).
	rec := call(t, anon(g.h), http.MethodPost, "/api/workflow-runs/"+run+"/moves", `{"move":"project","directory":"/srv/app"}`,
		map[string]string{"Authorization": "Bearer " + g.key})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("a host directory as a V2 project: %d %s", rec.Code, rec.Body)
	}
	g.move(run, `{"move":"project","directory":"`+g.repo+`"}`)
	if kinds := g.deliver(); strings.Join(kinds, ",") != "run_container_create,create_workspace" {
		t.Fatalf("after the project host-a ran %v", kinds)
	}
	var repo string
	var gen int
	if err := g.d.Owner.QueryRow(ctx, `SELECT r.repo, c.generation FROM workflow_runs r JOIN run_containers c ON c.run_id = r.id WHERE r.id = $1`, run).Scan(&repo, &gen); err != nil {
		t.Fatal(err)
	}
	if status, _, _ := g.run(run); status != workflow.Running || repo != g.repo || gen != 1 {
		t.Fatalf("after the project: %s repo %q generation %d", status, repo, gen)
	}
	runDir := filepath.Join(g.state, strings.ReplaceAll(run, "-", "")[:12])
	if _, err := os.Stat(filepath.Join(runDir, "work", "app", "README.md")); err != nil {
		t.Fatalf("the new generation has no checkout: %v", err)
	}

	if rec := call(t, g.h, http.MethodPost, "/api/workflow-runs/"+run+"/cancel", `{}`, sameOriginFetch); rec.Code/100 != 2 {
		t.Fatalf("cancel: %d %s", rec.Code, rec.Body)
	}
	if kinds := g.deliver(); strings.Join(kinds, ",") != "run_container_remove" {
		t.Fatalf("after cancel host-a ran %v", kinds)
	}
}

// With the V2 runtime off (the default), a runtime v2 workflow saves, but its runs are refused:
// nothing would launch their containers.
func TestV2RunsRefusedWhileTheRuntimeIsOff(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	keyOf(t, h, "host-a")
	d := v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: "https://github.com/acme/app"})
	d.Runtime = workflow.RuntimeV2
	rec := call(t, h, http.MethodPost, "/api/workflows", wfBody(t, "Off", d), sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create workflow: %d %s", rec.Code, rec.Body)
	}
	var wf struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &wf)
	// A V2 workflow may leave its host out: its runs go to any container host of the pool.
	d.Host = ""
	anyHost, _ := json.Marshal(map[string]any{"name": "Any host", "definition": d})
	if rec := call(t, h, http.MethodPost, "/api/workflows", string(anyHost), sameOriginFetch); rec.Code != http.StatusCreated {
		t.Fatalf("a V2 workflow with no host: %d %s", rec.Code, rec.Body)
	}
	rec = call(t, h, http.MethodPost, "/api/workflow-runs", `{"workflowId":"`+wf.ID+`","input":"x"}`, sameOriginFetch)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "WORKFLOW_CONTAINER_RUNTIME") {
		t.Fatalf("a V2 run with the runtime off: %d %s", rec.Code, rec.Body)
	}
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
