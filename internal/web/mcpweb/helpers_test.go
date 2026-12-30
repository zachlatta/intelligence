package mcpweb

import (
	"net/http"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/web"
	"github.com/zachlatta/intelligence/internal/web/webtest"
	"github.com/zachlatta/intelligence/internal/web/webtest/app"
)

func TestMain(m *testing.M) {
	os.Exit(dbtest.RunWithTemplate(m))
}

type (
	Config       = web.Config
	testServer   = app.Server
	shownSignoff = webtest.ShownSignoff
	sqlResult    = webtest.SQLResult
)

const (
	agentA1         = webtest.AgentA1
	testPassword    = webtest.Password
	mcpReviewAppURI = webtest.MCPReviewAppURI
	slotToken       = webtest.SlotToken
	slotPEM         = webtest.SlotPEM
)

var (
	anon                     = webtest.Anon
	assertNoLeak             = webtest.AssertNoLeak
	agentTokenPanel          = webtest.AgentTokenPanel
	batch                    = webtest.TranscriptBatch
	call                     = webtest.Call
	captureServerLog         = webtest.CaptureServerLog
	createSchedule           = webtest.CreateSchedule
	createWorkflow           = webtest.CreateWorkflow
	decideInline             = webtest.DecideInline
	decideSignoff            = webtest.DecideSignoff
	embedJSON                = webtest.EmbedJSON
	extraAccountFor          = webtest.ExtraAccountFor
	extractEmbedToken        = webtest.ExtractEmbedToken
	fetchSecretAs            = webtest.FetchSecretAs
	get                      = webtest.Get
	keyOf                    = webtest.KeyOf
	mcpJSON                  = webtest.MCPJSON
	mcpOK                    = webtest.MCPOK
	mcpRaw                   = webtest.MCPRaw
	mcpRefused               = webtest.MCPRefused
	mintMCP                  = webtest.MintMCP
	move                     = webtest.Move
	moveAny                  = webtest.MoveAny
	opaqueForm               = webtest.OpaqueForm
	otherAccountToken        = webtest.OtherAccountMCPToken
	q                        = webtest.SQLQuery
	qlimit                   = webtest.SQLQueryLimit
	readRun                  = webtest.ReadRun
	requestAgentToken        = webtest.RequestAgentToken
	rpc                      = webtest.MCPRPC
	sameOriginFetch          = webtest.SameOriginFetch
	sampleReport             = webtest.SampleReport
	scheduleStatus           = webtest.ScheduleStatus
	scheduleWorkflow         = webtest.ScheduleWorkflow
	secretIDs                = webtest.SecretIDs
	seedCardTestTargets      = webtest.SeedCardTestTargets
	sendBatch                = webtest.SendBatch
	sendReport               = webtest.SendReport
	sessionFor               = webtest.SessionFor
	setupRunningWorkflowWith = webtest.SetupRunningWorkflowWith
	showAgentToken           = webtest.ShowAgentToken
	showSignoff              = webtest.ShowSignoff
	signInAs                 = webtest.SignInAs
	signoffAttempts          = webtest.SignoffAttempts
	signoffEvents            = webtest.SignoffEvents
	signoffPanel             = webtest.SignoffPanel
	signoffWorkflow          = webtest.SignoffWorkflow
	startRun                 = webtest.StartRun
	succeed                  = webtest.Succeed
	tentry                   = webtest.TranscriptEntry
	testSecretBox            = webtest.SecretBox
	wfReport                 = webtest.WorkflowReport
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

func dbServerWithPublicURL(t *testing.T, publicURL string, opts ...func(*Config)) (http.Handler, dbtest.DB) {
	t.Helper()
	return app.DBServerWithPublicURL(t, publicURL, opts...)
}

func fixedWorkflow(t *testing.T, h http.Handler) string {
	t.Helper()
	return webtest.FixedWorkflow(t, h, "/w/app")
}
