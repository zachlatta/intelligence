package v2web

import (
	"context"
	"crypto/tls"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/zachlatta/intelligence/internal/cli"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/paseo/paseotest"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/scheduler"
	"github.com/zachlatta/intelligence/internal/web"
	"github.com/zachlatta/intelligence/internal/web/webtest"
	"github.com/zachlatta/intelligence/internal/web/webtest/app"
	"github.com/zachlatta/intelligence/internal/web/webtest/v2rig"
	"github.com/zachlatta/intelligence/internal/workflow"
)

func TestMain(m *testing.M) {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "workflow":
			client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}} //nolint:gosec // tests only
			os.Exit(cli.CLI(context.Background(), os.Args[2:], os.Getenv, os.Stdin, os.Stdout, os.Stderr, client))
		case "schedule", "schedules":
			os.Exit(cli.ScheduleCLI(context.Background(), os.Args[2:], os.Getenv, os.Stdin, os.Stdout, os.Stderr, http.DefaultClient))
		}
	}
	code := dbtest.RunWithTemplate(m)
	v2rig.CleanupTemplate()
	os.Exit(code)
}

type (
	Config             = web.Config
	GitCredentials     = web.GitCredentials
	SecretRequests     = web.SecretRequests
	testServer         = app.Server
	fakeEngine         = v2rig.FakeEngine
	fakeNetwork        = v2rig.FakeNetwork
	fakeGitCreds       = v2rig.FakeGitCreds
	fakeSecretRequests = webtest.FakeSecretRequests
	slowCloneEngine    = v2rig.SlowCloneEngine
	digestSpy          = v2rig.DigestSpy
)

const (
	e2eDaemonToken = v2rig.E2EDaemonToken
	runTokenHeader = v2rig.RunTokenHeader
)

var (
	anon                     = webtest.Anon
	call                     = webtest.Call
	contains                 = v2rig.Contains
	countRows                = webtest.CountRows
	e2eGit                   = v2rig.E2EGit
	itoa                     = v2rig.Itoa
	keyOf                    = webtest.KeyOf
	mintMCP                  = webtest.MintMCP
	moveAny                  = webtest.MoveAny
	mustJSON                 = webtest.MustJSON
	newFakeS3                = v2rig.NewFakeS3
	publishTestImage         = v2rig.PublishTestImage
	q                        = webtest.SQLQuery
	rowText                  = v2rig.RowText
	runAgent                 = v2rig.RunAgent
	sameOriginFetch          = webtest.SameOriginFetch
	setupRunningWorkflowWith = webtest.SetupRunningWorkflowWith
	showSignoff              = webtest.ShowSignoff
	signoffDefinition        = v2rig.SignoffDefinition
	signoffPanel             = webtest.SignoffPanel
	sqlPost                  = webtest.SQLPost
	testImageDigest          = v2rig.TestImageDigest
	testSecretBox            = webtest.SecretBox
	v2Definition             = v2rig.Definition
	wfBody                   = webtest.WorkflowBody
	writeFile                = v2rig.WriteFile
)

type v2Rig struct {
	rig    *v2rig.Rig
	t      *testing.T
	d      dbtest.DB
	h      *testServer
	key    string
	repo   string
	daemon *paseotest.Daemon
	state  string
	copies string
	eng    *v2rig.FakeEngine
	tools  string
	m      *runner.Manager
	w      *hostclient.Watcher
	reg    *fleet.Registry
	sched  *scheduler.Scheduler
	cfg    runner.HostConfig
}

func newV2Rig(t *testing.T) *v2Rig {
	t.Helper()
	return newV2RigWith(t, nil)
}

func newV2RigWith(t *testing.T, setup func(c *runner.HostConfig, bare string), opts ...func(*Config)) *v2Rig {
	t.Helper()
	s3 := v2rig.NewFakeS3(t)
	gc := &v2rig.FakeGitCreds{}
	d := dbtest.New(t)
	h := app.NewServer(t, d, func(c *web.Config) {
		c.RunCheckpoints = s3.Store()
		c.GitCredentials = gc
		c.WorkflowContainerRuntime = true
		for _, opt := range opts {
			opt(c)
		}
	})
	r := v2rig.AttachToServer(t, d, h, h.App.Workflows(), s3, setup)
	return &v2Rig{
		rig: r, t: t, d: d, h: h, key: r.Key, repo: r.Repo, daemon: r.Daemon,
		state: r.State, copies: r.Copies, eng: r.Eng, tools: r.Tools, m: r.M,
		w: r.W, reg: r.Reg, sched: r.Sched, cfg: r.Cfg,
	}
}

func (g *v2Rig) workflow(name string, d workflow.Definition) string { return g.rig.Workflow(name, d) }
func (g *v2Rig) start(wf, input string) string                      { return g.rig.Start(wf, input) }
func (g *v2Rig) run(id string) (status, host string, step int)      { return g.rig.Run(id) }
func (g *v2Rig) deliver() []string                                  { return g.rig.Deliver() }
func (g *v2Rig) move(run, body string) string                       { return g.rig.Move(run, body) }
func (g *v2Rig) pass()                                              { g.rig.Pass() }
func (g *v2Rig) sockMove(run, agent, body string) (int, string) {
	return g.rig.SockMove(run, agent, body)
}
func (g *v2Rig) count(q string, args ...any) int { return g.rig.Count(q, args...) }
func (g *v2Rig) quotaGroup(used map[string]int, active string) string {
	return g.rig.QuotaGroup(used, active)
}
func (g *v2Rig) orchestratorPrompt(run string) string         { return g.rig.OrchestratorPrompt(run) }
func (g *v2Rig) startedRun(wf, input string) (string, string) { return g.rig.StartedRun(wf, input) }
func (g *v2Rig) commit(work, name, body string)               { g.rig.Commit(work, name, body) }
func (g *v2Rig) moveCode(run, body string) (int, string)      { return g.rig.MoveCode(run, body) }
func (g *v2Rig) workMove(run, body string) string             { return g.rig.WorkMove(run, body) }
func (g *v2Rig) lastMessage(run string) string                { return g.rig.LastMessage(run) }
func (g *v2Rig) review(run string) (string, []string, int)    { return g.rig.Review(run) }
func (g *v2Rig) remoteGit(args ...string) string              { return g.rig.RemoteGit(args...) }
func (g *v2Rig) deliverUntil(what string, done func() bool)   { g.rig.DeliverUntil(what, done) }
func (g *v2Rig) landStatuses() map[string]int                 { return g.rig.LandStatuses() }
func (g *v2Rig) seenLive(run string)                          { g.rig.SeenLive(run) }
func (g *v2Rig) keepsItsWork(run string)                      { g.rig.KeepsItsWork(run) }
func (g *v2Rig) collected(run string) (string, []string)      { return g.rig.Collected(run) }
func (g *v2Rig) liveCredentials(run string) (int, int)        { return g.rig.LiveCredentials(run) }
func (g *v2Rig) accepted(run, agent, body string) string      { return g.rig.Accepted(run, agent, body) }
func (g *v2Rig) createArgs(run string) hostclient.RunContainerCreateArgs {
	return g.rig.CreateArgs(run)
}
func (g *v2Rig) page(run string) string                  { return g.rig.Page(run) }
func (g *v2Rig) launch(run string)                       { g.rig.Launch(run) }
func (g *v2Rig) end(run, why string)                     { g.rig.End(run, why) }
func (g *v2Rig) container(run string) string             { return g.rig.Container(run) }
func (g *v2Rig) lastMessageTo(agent, like string) string { return g.rig.LastMessageTo(agent, like) }
func (g *v2Rig) v2RunRepo(run string) (string, string)   { return g.rig.V2RunRepo(run) }
func (g *v2Rig) v2HostlessWorkflow(name string, project workflow.Project) (string, int64) {
	return g.rig.V2HostlessWorkflow(name, project)
}
func (g *v2Rig) startV2(wf, input string, extra map[string]any) string {
	return g.rig.StartV2(wf, input, extra)
}
func (g *v2Rig) tryStartV2(wf, input string, extra map[string]any) (int, string, string) {
	return g.rig.TryStartV2(wf, input, extra)
}
func (g *v2Rig) reconcileDeps()                     { g.rig.ReconcileDeps() }
func (g *v2Rig) restartedHost() *hostclient.Watcher { return g.rig.RestartedHost() }
func (g *v2Rig) landRequests(run string) int        { return g.rig.LandRequests(run) }
func (g *v2Rig) refused(run, agent, body string, step int, want ...string) string {
	return g.rig.Refused(run, agent, body, step, want...)
}

func landRig(t *testing.T, n int) (*v2Rig, []landRun) {
	t.Helper()
	return landRigWith(t, n, "checks:\n"+
		"  - {name: readme, run: test -f README.md}\n"+
		"  - {name: public, run: '! git log --format=%B \"$INTELLIGENCE_LAND_RANGE\" | grep -q PRIVATE', public: true}\n")
}

func landRigWith(t *testing.T, n int, gates string) (*v2Rig, []landRun) {
	t.Helper()
	return landRigOn(t, n, gates, workflow.Step{ID: workflow.LandStepID, Kind: workflow.KindStep, Title: "Land and deploy", Instructions: "Land it."})
}

func landRigOn(t *testing.T, n int, gates string, last workflow.Step) (*v2Rig, []landRun) {
	t.Helper()
	g := newV2Rig(t)
	ctx := t.Context()
	seed := filepath.Join(t.TempDir(), "seed")
	e2eGit(t, filepath.Dir(seed), "clone", "-q", g.repo, seed)
	_ = os.MkdirAll(filepath.Join(seed, ".intelligence"), 0o755)
	if err := os.WriteFile(filepath.Join(seed, runner.GatesFile), []byte(gates), 0o644); err != nil {
		t.Fatal(err)
	}
	e2eGit(t, seed, "add", ".")
	e2eGit(t, seed, "commit", "-q", "-m", "gates")
	e2eGit(t, seed, "push", "-q", "origin", "HEAD:main")

	d := v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo})
	d.Steps = []workflow.Step{
		{ID: "build", Kind: workflow.KindStep, Title: "Do the work", Instructions: "Do {{input}}."},
		last,
	}
	wf := g.workflow("Landing", d)
	var runs []landRun
	for i := range n {
		runs = append(runs, landRun{id: g.start(wf, fmt.Sprintf("Change %d", i))})
	}
	g.pass()
	g.deliver()
	var agents []map[string]any
	for i := range runs {
		r := &runs[i]
		if err := g.d.Owner.QueryRow(ctx, `SELECT orchestrator_id FROM workflow_runs WHERE id = $1`, r.id).Scan(&r.orch); err != nil || r.orch == "" {
			t.Fatalf("run %d: orchestrator %q (%v)", i, r.orch, err)
		}
		r.work = filepath.Join(g.state, strings.ReplaceAll(r.id, "-", "")[:12], "work", "app")
		e2eGit(t, r.work, "pull", "-q", "--rebase", "origin", "main")
		agents = append(agents, runAgent(r.orch, ""))
	}
	g.daemon.SetAgents(agents...)
	return g, runs
}

type landRun struct {
	id, work, orch string
}

func (r landRun) commit(t *testing.T, msg string, files map[string]string) string {
	t.Helper()
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(r.work, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	e2eGit(t, r.work, "add", ".")
	e2eGit(t, r.work, "commit", "-q", "-m", msg)
	return strings.TrimSpace(e2eGit(t, r.work, "rev-parse", "HEAD"))
}

func newServer(t *testing.T, d dbtest.DB, p *pgxpool.Pool, v string, opts ...func(*Config)) *testServer {
	t.Helper()
	all := append([]func(*Config){func(c *Config) { c.Version = v; c.DB = p }}, opts...)
	return app.NewServer(t, d, all...)
}

func dbServer(t *testing.T) (http.Handler, dbtest.DB) {
	t.Helper()
	return app.DBServer(t)
}
