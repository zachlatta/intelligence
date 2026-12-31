package workflowsweb

import (
	"net/http"
	"os"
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
	fakeClock      = webtest.Clock
)

var (
	anon                     = webtest.Anon
	assertNoLeak             = webtest.AssertNoLeak
	call                     = webtest.Call
	callAPI                  = webtest.CallAPI
	captureServerLog         = webtest.CaptureServerLog
	commandText              = webtest.CommandText
	commandsByKind           = webtest.CommandsByKind
	countRows                = webtest.CountRows
	createSchedule           = webtest.CreateSchedule
	createWorkflow           = webtest.CreateWorkflow
	extraAccountFor          = webtest.ExtraAccountFor
	failCommand              = webtest.FailCommand
	fetchSecretAs            = webtest.FetchSecretAs
	get                      = webtest.Get
	hostJSON                 = webtest.HostJSON
	hostMinute               = webtest.HostMinutePct
	hostReport               = webtest.HostReport
	issueAPIKey              = webtest.IssueAPIKey
	issueAgentToken          = webtest.IssueAgentToken
	joinHost                 = webtest.JoinHost
	keyOf                    = webtest.KeyOf
	launchJSON               = webtest.LaunchJSON
	mcpCall                  = webtest.MCPCall
	move                     = webtest.Move
	moveAny                  = webtest.MoveAny
	mustJSON                 = webtest.MustJSON
	nextMessage              = webtest.NextMessage
	onlineClock              = webtest.OnlineClock
	openStream               = webtest.OpenStream
	otherAccount             = webtest.OtherAccount
	ownerExec                = webtest.Exec
	q                        = webtest.SQLQuery
	readRun                  = webtest.ReadRun
	reviewDigest             = webtest.SSHReviewDigest
	runBunTest               = webtest.RunBunTest
	runField                 = webtest.RunField
	runScheduleNowAPI        = webtest.RunScheduleNowAPI
	sameOriginFetch          = webtest.SameOriginFetch
	scheduleStatus           = webtest.ScheduleStatus
	scheduleWorkflow         = webtest.ScheduleWorkflow
	secretIDs                = webtest.SecretIDs
	seedRunAccess            = webtest.SeedRunAccess
	sendReport               = webtest.SendReport
	sessionFor               = webtest.SessionFor
	setupBotWithSession      = app.SetupBotWithSession
	setupRunningWorkflowWith = webtest.SetupRunningWorkflowWith
	shownVersion             = webtest.ShownVersion
	sqlPost                  = webtest.SQLPost
	sqlQuery                 = webtest.SQLQueryBody
	sshTargetBodyOf          = webtest.SSHTargetBodyOf
	startNamed               = webtest.StartNamed
	startRun                 = webtest.StartRun
	startRunOn               = webtest.StartRunOn
	succeed                  = webtest.Succeed
	synthHostKey             = webtest.SynthHostKey
	testSecretBox            = webtest.SecretBox
	tokenJSON                = webtest.TokenJSON
	variantBody              = webtest.VariantBody
	versionBody              = webtest.VersionBody
	wfBody                   = webtest.WorkflowBody
	wfReport                 = webtest.WorkflowReport
	withStartingOrchestrator = webtest.WithStartingOrchestrator
	writeIn                  = webtest.WriteIn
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

func dictationServer(t *testing.T, key, tokenURL string) http.Handler {
	t.Helper()
	return app.DictationServer(t, key, tokenURL)
}

func fixedWorkflow(t *testing.T, h http.Handler) string {
	t.Helper()
	return webtest.FixedWorkflow(t, h, "/w/app")
}

func newClock(start time.Time) *fakeClock {
	return webtest.NewClock(start)
}

func hostMinuteWithSize(t *testing.T, b *rawHost, minute time.Time, cpus int, cpu float64, memTotal, memAvail uint64) {
	t.Helper()
	webtest.HostMinute(t, b, minute, cpus, cpu, memTotal, memAvail)
}

func manualHeartbeats(cfg *Config) {
	cfg.StreamPing = time.Hour
}

func keepOnline(c *fakeClock, cfg *Config) {
	cfg.Now = c.Now
	manualHeartbeats(cfg)
}

const (
	agentA1        = webtest.AgentA1
	docsAgentsPath = "/hosts/host-1/workspaces/w-docs/agents"
	idlePath       = "/hosts/host-1/idle-workspaces"
	newAgentPath   = webtest.NewAgentPath
)

type noticeRecorder = webtest.NoticeRecorder

var (
	dialStream      = webtest.DialStream
	extraAccount    = webtest.ExtraAccount
	hosts           = webtest.Hosts
	sampleReport    = webtest.SampleReport
	serve           = webtest.Serve
	t0              = webtest.SampleTime
	workflowCatalog = webtest.WorkflowCatalog
)

func reported(t *testing.T) *testServer {
	t.Helper()
	return app.Reported(t)
}

func ensureChanges(h http.Handler) {
	if ts, ok := h.(*testServer); ok {
		ts.StartChanges()
	}
}
