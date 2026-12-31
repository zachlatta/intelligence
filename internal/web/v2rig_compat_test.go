package web

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/devbox"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/paseo/paseotest"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/scheduler"
	"github.com/zachlatta/intelligence/internal/web/webtest/v2rig"
	"github.com/zachlatta/intelligence/internal/workflow"
)

type (
	fakeEngine   = v2rig.FakeEngine
	fakeNetwork  = v2rig.FakeNetwork
	fakeGitCreds = v2rig.FakeGitCreds
	digestSpy    = v2rig.DigestSpy
)

const e2eDaemonToken = v2rig.E2EDaemonToken

var (
	testImageDigest        = v2rig.TestImageDigest
	publishTestImage       = v2rig.PublishTestImage
	publishTestImageDigest = v2rig.PublishTestImageDigest
	runGit                 = v2rig.RunGit
	copyV2BareTemplate     = v2rig.CopyBareTemplate
	e2eGit                 = v2rig.E2EGit
	v2Definition           = v2rig.Definition
	signoffDefinition      = v2rig.SignoffDefinition
	runAgent               = v2rig.RunAgent
	contains               = v2rig.Contains
	itoa                   = v2rig.Itoa
	sha256Hex              = v2rig.SHA256Hex
)

// fakeS3 wraps v2rig.SignedRequest with unexported fields for merge_queue_* tests staying in web.
type fakeS3 struct {
	mu      sync.Mutex
	objects map[string][]byte
	srv     *httptest.Server
}

func newFakeS3(t *testing.T) *fakeS3 {
	t.Helper()
	f := &fakeS3{objects: map[string][]byte{}}
	f.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := signedRequest(r, "test-secret"); err != nil {
			_, _ = io.Copy(io.Discard, r.Body)
			http.Error(w, "SignatureDoesNotMatch: "+err.Error(), http.StatusForbidden)
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		switch r.Method {
		case http.MethodPut:
			b, _ := io.ReadAll(r.Body)
			f.objects[r.URL.Path] = b
		case http.MethodGet, http.MethodHead:
			b, ok := f.objects[r.URL.Path]
			if !ok {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Length", itoa(len(b)))
			if r.Method == http.MethodGet {
				_, _ = w.Write(b)
			}
		case http.MethodDelete:
			delete(f.objects, r.URL.Path)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeS3) store() *devbox.ObjectStore {
	return &devbox.ObjectStore{Endpoint: f.srv.URL, Region: "test", Bucket: "checkpoints", AccessKeyID: "AKIDTEST",
		SecretAccessKey: "test-secret", HTTP: f.srv.Client()}
}

func (f *fakeS3) count() int { f.mu.Lock(); defer f.mu.Unlock(); return len(f.objects) }

// v2Rig adapts v2rig.Rig for the few remaining V2 tests in internal/web that reach into *testServer.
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
	h := newServer(t, d, d.Owner, "v", func(c *Config) {
		c.RunCheckpoints = s3.Store()
		c.GitCredentials = gc
		c.WorkflowContainerRuntime = true
		for _, opt := range opts {
			opt(c)
		}
	})
	r := v2rig.AttachToServer(t, d, h, h.srv.wf, s3, setup)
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
func (g *v2Rig) collected(run string) (string, []string)      { return g.rig.Collected(run) }
func (g *v2Rig) liveCredentials(run string) (int, int)        { return g.rig.LiveCredentials(run) }
func (g *v2Rig) startedRun(wf, input string) (string, string) { return g.rig.StartedRun(wf, input) }
func (g *v2Rig) commit(work, name, body string)               { g.rig.Commit(work, name, body) }
func (g *v2Rig) moveCode(run, body string) (int, string)      { return g.rig.MoveCode(run, body) }
func (g *v2Rig) workMove(run, body string) string             { return g.rig.WorkMove(run, body) }
func (g *v2Rig) lastMessage(run string) string                { return g.rig.LastMessage(run) }
func (g *v2Rig) review(run string) (string, []string, int)    { return g.rig.Review(run) }
func (g *v2Rig) page(run string) string                       { return g.rig.Page(run) }
func (g *v2Rig) launch(run string)                            { g.rig.Launch(run) }
func (g *v2Rig) orchestrator(run string) string               { return g.rig.Orchestrator(run) }
func (g *v2Rig) end(run, why string)                          { g.rig.End(run, why) }
func (g *v2Rig) startV2(wf, input string, extra map[string]any) string {
	return g.rig.StartV2(wf, input, extra)
}
func (g *v2Rig) tryStartV2(wf, input string, extra map[string]any) (int, string, string) {
	return g.rig.TryStartV2(wf, input, extra)
}
func (g *v2Rig) reconcileDeps()                     { g.rig.ReconcileDeps() }
func (g *v2Rig) restartedHost() *hostclient.Watcher { return g.rig.RestartedHost() }
func (g *v2Rig) accepted(run, agent, body string) string {
	return g.rig.Accepted(run, agent, body)
}
func (g *v2Rig) refused(run, agent, body string, step int, want ...string) string {
	return g.rig.Refused(run, agent, body, step, want...)
}
