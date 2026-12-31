package v2rig

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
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
	"github.com/zachlatta/intelligence/internal/web/webtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// Rig is a server with the V2 runtime on, one container host (host-a) running its run containers
// in-process (FakeEngine, a fake gateway URL and object storage), and a bare repository to clone.
type Rig struct {
	T       *testing.T
	D       dbtest.DB
	Key     string
	Repo    string
	Daemon  *paseotest.Daemon
	State   string
	Copies  string
	Eng     *FakeEngine
	Tools   string
	M       *runner.Manager
	W       *hostclient.Watcher
	Reg     *fleet.Registry
	Sched   *scheduler.Scheduler
	Cfg     runner.HostConfig
	wf      *workflow.Engine
	handler http.Handler
}

var (
	v2BareTmplOnce sync.Once
	v2BareTmplRoot string
	v2BareTmplDir  string
	v2BareTmplErr  error
)

// CleanupTemplate removes the once-per-process bare git template repository.
func CleanupTemplate() {
	if v2BareTmplRoot != "" {
		_ = os.RemoveAll(v2BareTmplRoot)
	}
}

func RunGit(t *testing.T, dir string, args ...string) error {
	home, err := os.MkdirTemp("", "git-home-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(home) }()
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

// CopyBareTemplate copies a once-per-process bare git repo (with one commit on main) into dst
// so V2 tests skip four git subprocesses each while still getting isolated remotes.
func CopyBareTemplate(t *testing.T, dst string) {
	t.Helper()
	v2BareTmplOnce.Do(func() {
		root, err := os.MkdirTemp("", "v2-bare-tmpl-*")
		if err != nil {
			v2BareTmplErr = err
			return
		}
		v2BareTmplRoot = root
		src, bare := filepath.Join(root, "src"), filepath.Join(root, "app.git")
		if err := RunGit(t, root, "init", "-q", "-b", "main", src); err != nil {
			v2BareTmplErr = err
			return
		}
		if err := os.WriteFile(filepath.Join(src, "README.md"), []byte("hello\n"), 0o644); err != nil {
			v2BareTmplErr = err
			return
		}
		if err := RunGit(t, src, "add", "."); err != nil {
			v2BareTmplErr = err
			return
		}
		if err := RunGit(t, src, "commit", "-q", "-m", "first"); err != nil {
			v2BareTmplErr = err
			return
		}
		if err := RunGit(t, root, "clone", "-q", "--bare", src, bare); err != nil {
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

// AttachToServer wires host-a's in-process runner, bare repository, and scheduler to an existing
// test server handler and workflow engine.
func AttachToServer(t *testing.T, d dbtest.DB, handler http.Handler, wf *workflow.Engine, s3 *FakeS3, setup func(c *runner.HostConfig, bare string)) *Rig {
	t.Helper()
	PublishTestImage(t, d, TestImageDigest)
	key := webtest.KeyOf(t, handler, "host-a")
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO hosts (name, last_seen, stream_id, runtime, arch, cpus, mem_total, disk_of, disk_total, disk_free, docker_version, capacity_at)
		VALUES ('host-a', now(), gen_random_uuid(), 'container', 'amd64', 8, 34359738368, 'docker', 1099511627776, 1099511627776, '27.3.1', now())
		ON CONFLICT (name) DO UPDATE SET last_seen = now(), stream_id = gen_random_uuid(), runtime = 'container', arch = 'amd64', cpus = 8,
			mem_total = 34359738368, disk_of = 'docker', disk_total = 1099511627776, disk_free = 1099511627776, docker_version = '27.3.1', capacity_at = now()`); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(webtest.Anon(handler))
	t.Cleanup(srv.Close)

	root := t.TempDir()
	bare := filepath.Join(root, "app.git")
	CopyBareTemplate(t, bare)

	daemon := paseotest.New(t, E2EDaemonToken)
	eng := NewFakeEngine(t, daemon)
	nw := NewFakeNetwork()
	state, err := os.MkdirTemp("", "ir")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(state) })
	copies, tools := t.TempDir(), t.TempDir()
	cfg := runner.HostConfig{
		StateDir: state, TranscriptDir: copies, ToolsDir: tools, Server: srv.URL,
		Key: func() (string, error) { return key, nil }, Client: s3.Srv.Client(),
		Engine: eng, Network: nw, Policy: netfw.GatewayPolicy(netip.AddrFrom4([4]byte{203, 0, 113, 9})),
		GatewayURL: "https://gateway.invalid:8443", GitName: "Run", GitEmail: "run@example.com",
		ReadyTimeout: 30 * time.Second, Heartbeat: time.Hour, Logf: t.Logf,
	}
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
	return &Rig{
		T: t, D: d, Key: key, Repo: (&url.URL{Scheme: "file", Path: bare}).String(),
		Daemon: daemon, State: state, Copies: copies, Eng: eng, Tools: tools, M: m,
		W: w, Reg: fleet.New(d.Owner),
		Sched:   &scheduler.Scheduler{DB: d.Owner, Launch: wf.LaunchContainer, Logf: t.Logf},
		Cfg:     cfg,
		wf:      wf,
		handler: handler,
	}
}

func (g *Rig) Workflow(name string, d workflow.Definition) string {
	g.T.Helper()
	d.Runtime = workflow.RuntimeV2
	rec := webtest.Call(g.T, g.handler, http.MethodPost, "/api/workflows", webtest.WorkflowBody(g.T, name, d), webtest.SameOriginFetch)
	if rec.Code != http.StatusCreated {
		g.T.Fatalf("create workflow: %d %s", rec.Code, rec.Body)
	}
	var out struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return out.ID
}

func (g *Rig) Start(wf, input string) string {
	g.T.Helper()
	body, _ := json.Marshal(map[string]string{"workflowId": wf, "input": input})
	rec := webtest.Call(g.T, g.handler, http.MethodPost, "/api/workflow-runs", string(body), webtest.SameOriginFetch)
	if rec.Code != http.StatusCreated && rec.Code != http.StatusAccepted {
		g.T.Fatalf("start run: %d %s", rec.Code, rec.Body)
	}
	var out struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return out.ID
}

func (g *Rig) Run(id string) (status, host string, step int) {
	g.T.Helper()
	if err := g.D.Owner.QueryRow(g.T.Context(), `SELECT status, host, step FROM workflow_runs WHERE id = $1`, id).Scan(&status, &host, &step); err != nil {
		g.T.Fatal(err)
	}
	return status, host, step
}

func (g *Rig) Deliver() []string {
	g.T.Helper()
	ctx := g.T.Context()
	var kinds []string
	for range 10 {
		cmds, err := g.Reg.Claim(ctx, "host-a", fleet.ClaimOptions{}, time.Now())
		if err != nil {
			g.T.Fatal(err)
		}
		if len(cmds) == 0 {
			return kinds
		}
		for _, c := range cmds {
			kinds = append(kinds, c.Kind)
			res, err := g.W.Execute(ctx, hostclient.Command{ID: c.ID, Kind: c.Kind, Args: c.Args})
			u := hostclient.CommandUpdate{ID: c.ID, Status: hostclient.CommandSucceeded}
			u.Result, _ = json.Marshal(res)
			if err != nil {
				u.Status, u.Error = hostclient.CommandFailed, err.Error()
			}
			if err := g.Reg.UpdateCommand(ctx, "host-a", u, time.Now()); err != nil {
				g.T.Fatal(err)
			}
			if err := g.wf.CommandUpdated(ctx, c.ID); err != nil {
				g.T.Fatal(err)
			}
		}
	}
	g.T.Fatal("host-a never ran out of commands")
	return nil
}

func (g *Rig) Move(run, body string) string {
	g.T.Helper()
	rec := webtest.Call(g.T, webtest.Anon(g.handler), http.MethodPost, "/api/workflow-runs/"+run+"/moves", body, map[string]string{"Authorization": "Bearer " + g.Key})
	if rec.Code != http.StatusOK {
		g.T.Fatalf("move %s: %d %s", body, rec.Code, rec.Body)
	}
	return rec.Body.String()
}

func (g *Rig) Pass() {
	g.T.Helper()
	if err := g.Sched.Pass(g.T.Context()); err != nil {
		g.T.Fatal(err)
	}
}

func (g *Rig) SockMove(run, agent, body string) (int, string) {
	g.T.Helper()
	sock := filepath.Join(g.State, strings.ReplaceAll(run, "-", "")[:12], "io", runner.AgentSockName)
	c := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", sock)
	}}}
	req, err := http.NewRequestWithContext(g.T.Context(), http.MethodPost, "http://agent/api/workflow-runs/"+run+"/moves", strings.NewReader(body))
	if err != nil {
		g.T.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if agent != "" {
		req.Header.Set(workflow.AgentHeader, agent)
	}
	req.Header.Set(runner.HeadHeader, strings.Repeat("0", 40))
	req.Header.Set(runner.AgentsHeader, runner.EncodeRunAgents([]runner.RunAgent{{ID: agent}}))
	req.Header.Set(runner.AgentsAllHeader, runner.EncodeRunAgentsAll([]runner.RunAgent{{ID: agent}}))
	req.Header.Set(runner.AheadHeader, "0")
	req.Header.Set(runner.UncommittedHeader, "0")
	req.Header.Set(runner.CommittedHeader, "1")
	req.Header.Set(runner.LandedHeader, strings.Repeat("0", 40))
	resp, err := c.Do(req)
	if err != nil {
		g.T.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	var out struct {
		Message string `json:"message"`
	}
	_ = json.Unmarshal(b, &out)
	return resp.StatusCode, out.Message
}

func Definition(project workflow.Project) workflow.Definition {
	return workflow.Definition{
		Host: "host-a", Trigger: workflow.TriggerTask, Project: project,
		Orchestrator: workflow.Orchestrator{Provider: "claude", Model: "claude-opus-5-5", Instructions: "Run the steps."},
		Steps: []workflow.Step{
			{ID: "build", Kind: workflow.KindStep, Title: "Do the work", Instructions: "Do {{input}}."},
			{ID: "check", Kind: workflow.KindStep, Title: "Check it", Instructions: "Check it."},
		},
	}
}

func RunAgent(id, parent string) map[string]any {
	a := paseotest.Agent(id, "ws-run", "idle")
	a["labels"] = map[string]any{}
	if parent != "" {
		a["labels"] = map[string]any{"paseo.parent-agent-id": parent}
	}
	return a
}

func Contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
