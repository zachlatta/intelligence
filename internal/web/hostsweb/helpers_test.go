package hostsweb

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/secretbox"
	"github.com/zachlatta/intelligence/internal/web"
	"github.com/zachlatta/intelligence/internal/web/webtest"
	"github.com/zachlatta/intelligence/internal/web/webtest/app"
)

func TestMain(m *testing.M) {
	os.Exit(dbtest.RunWithTemplate(m))
}

type (
	Config         = web.Config
	GitCredentials = web.GitCredentials
	SecretRequests = web.SecretRequests
	testServer     = app.Server
	rawHost        = webtest.Host
	sqlResult      = webtest.SQLResult
	fakeClock      = webtest.Clock
)

const (
	agentA1        = webtest.AgentA1
	docsAgentsPath = "/hosts/host-1/workspaces/w-docs/agents"
	gib            = int64(1 << 30)
	idlePath       = "/hosts/host-1/idle-workspaces"
	newAgentPath   = webtest.NewAgentPath
	streamWait     = webtest.StreamWait
	testPassword   = webtest.Password
)

var (
	anon                = webtest.Anon
	batch               = webtest.TranscriptBatch
	call                = webtest.Call
	callAPI             = webtest.CallAPI
	countRows           = webtest.CountRows
	createWorkflow      = webtest.CreateWorkflow
	eventually          = webtest.Eventually
	extraAccountFor     = webtest.ExtraAccountFor
	get                 = webtest.Get
	hostMinute          = webtest.HostMinutePct
	hostReport          = webtest.HostReport
	joinHost            = webtest.JoinHost
	jsonString          = webtest.JSON
	keyOf               = webtest.KeyOf
	memMinute           = webtest.MemMinute
	move                = webtest.Move
	okPage              = webtest.OKPage
	onlineClock         = webtest.OnlineClock
	openStream          = webtest.OpenStream
	pageProblem         = webtest.PageProblem
	pdwCLI              = webtest.PDWCLI
	q                   = webtest.SQLQuery
	readRun             = webtest.ReadRun
	reviewDigest        = webtest.SSHReviewDigest
	runField            = webtest.RunField
	sameOriginFetch     = webtest.SameOriginFetch
	sampleReport        = webtest.SampleReport
	sendBatch           = webtest.SendBatch
	sendReport          = webtest.SendReport
	serve               = webtest.Serve
	sessionFor          = webtest.SessionFor
	signedIn            = webtest.SignIn
	signoffWorkflow     = webtest.SignoffWorkflow
	sqlPost             = webtest.SQLPost
	sqlQuery            = webtest.SQLQueryBody
	sshTarget           = webtest.SSHTarget
	sshTargetBody       = webtest.SSHTargetBody
	sshTargetBodyOf     = webtest.SSHTargetBodyOf
	sshTestRun          = webtest.SSHTestRun
	startNamed          = webtest.StartNamed
	startRun            = webtest.StartRun
	startedOrchestrator = webtest.StartedOrchestrator
	succeed             = webtest.Succeed
	synthHostKey        = webtest.SynthHostKey
	synthPrivateKey     = webtest.SynthPrivateKey
	tentry              = webtest.TranscriptEntry
	testSecretBox       = webtest.SecretBox
	wfReport            = webtest.WorkflowReport
)

func newServer(t *testing.T, d dbtest.DB, p *pgxpool.Pool, v string, opts ...func(*Config)) *testServer {
	t.Helper()
	all := append([]func(*Config){func(c *Config) { c.Version = v; c.DB = p }}, opts...)
	return app.NewServer(t, d, all...)
}

func dbServer(t *testing.T) (http.Handler, dbtest.DB) {
	t.Helper()
	return app.DBServer(t)
}

func dbServerWithSecrets(t *testing.T, box *secretbox.Box) (http.Handler, dbtest.DB) {
	t.Helper()
	return app.DBServerWithSecrets(t, box)
}

func fixedWorkflow(t *testing.T, h http.Handler) string {
	t.Helper()
	return webtest.FixedWorkflow(t, h, "/w/app")
}

func newClock(start time.Time) *fakeClock {
	return webtest.NewClock(start)
}

func manualHeartbeats(cfg *Config) {
	cfg.StreamPing = time.Hour
}

func ensureChanges(h http.Handler) {
	if ts, ok := h.(*testServer); ok {
		ts.StartChanges()
	}
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func allowOnBoxes(t *testing.T, d dbtest.DB, wf, host, dir string) {
	t.Helper()
	webtest.Exec(t, d, `UPDATE hosts SET projects = coalesce((SELECT jsonb_agg(p) FROM jsonb_array_elements(projects) p WHERE p->>'directory' <> $2), '[]')
		|| jsonb_build_array(jsonb_build_object('directory', $2::text, 'name', 'app', 'kind', 'git', 'originUrl', 'https://github.com/acme/app'))
		WHERE name = $1`, host, dir)
	webtest.Exec(t, d, `INSERT INTO settings (account_id, scope, key, value) SELECT account_id, 'devbox_work', id || '/acme/app', jsonb_build_object('workflow_id', id, 'repository', 'acme/app') FROM workflows WHERE id = $1
		ON CONFLICT DO NOTHING`, wf)
}

var (
	dialStream   = webtest.DialStream
	failCommand  = webtest.FailCommand
	otherAccount = webtest.OtherAccount
	startRunOn   = webtest.StartRunOn
)

func runHost(t *testing.T, h http.Handler, run string) (string, bool) {
	t.Helper()
	code, r := sqlPost(t, h, q(`SELECT host, host_chosen FROM workflow_runs WHERE id = '`+run+`'`))
	if code != http.StatusOK || len(r.Rows) != 1 {
		t.Fatalf("run %s: %d %+v", run, code, r)
	}
	return r.Rows[0][0].(string), r.Rows[0][1].(bool)
}
