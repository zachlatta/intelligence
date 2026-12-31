package web

import (
	"net/http"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/secretbox"
	"github.com/zachlatta/intelligence/internal/web/webtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// What this package's tests share with internal/web/browsertest, by the names they use here.
var (
	createSchedule           = webtest.CreateSchedule
	shownVersion             = webtest.ShownVersion
	testSecretBox            = webtest.SecretBox
	setupRunningWorkflowWith = webtest.SetupRunningWorkflowWith
	moveAny                  = webtest.MoveAny
	fetchSecretAs            = webtest.FetchSecretAs
	secretIDs                = webtest.SecretIDs
	assertNoLeak             = webtest.AssertNoLeak
	signoffEvents            = webtest.SignoffEvents

	anon             = webtest.Anon
	call             = webtest.Call
	captureServerLog = webtest.CaptureServerLog
	decodeBotBody    = webtest.Decode
	extraAccount     = webtest.ExtraAccount
	hostJSON         = webtest.HostJSON
	hostRuns         = webtest.HostRuns
	joinHost         = webtest.JoinHost
	keyOf            = webtest.KeyOf
	needsExec        = webtest.Exec
	ownerExec        = webtest.Exec
	setArchived      = webtest.SetArchived
	sameOriginFetch  = webtest.SameOriginFetch
	serve            = webtest.Serve
	sessionFor       = webtest.SessionFor
	signedIn         = webtest.SignIn

	createWorkflow     = webtest.CreateWorkflow
	enrollPushTestHost = webtest.EnrollHost
	sampleReport       = webtest.SampleReport
	startNamed         = webtest.StartNamed
	startRun           = webtest.StartRun
	t0                 = webtest.SampleTime
	wfBody             = webtest.WorkflowBody
	wfReport           = webtest.WorkflowReport
	wsURL              = webtest.StreamURL

	addAudit            = webtest.AddAudit
	fakeAssemblyAI      = webtest.FakeAssemblyAI
	seedBotPages        = webtest.SeedBotPages
	seedCardTestTargets = webtest.SeedCardTestTargets

	demoText        = webtest.DemoText
	demoTool        = webtest.DemoTool
	seedRunPageDemo = webtest.SeedRunPageDemo

	mintMCP           = webtest.MintMCP
	rpc               = webtest.MCPRPC
	mcpCall           = webtest.MCPCall
	mcpOK             = webtest.MCPOK
	mcpRefused        = webtest.MCPRefused
	mcpJSON           = webtest.MCPJSON
	mcpRaw            = webtest.MCPRaw
	otherAccountToken = webtest.OtherAccountMCPToken
	extractEmbedToken = webtest.ExtractEmbedToken
	embedJSON         = webtest.EmbedJSON
	opaqueForm        = webtest.OpaqueForm
	showAgentToken    = webtest.ShowAgentToken
	agentTokenPanel   = webtest.AgentTokenPanel
	decideInline      = webtest.DecideInline
	showSignoff       = webtest.ShowSignoff
	signoffPanel      = webtest.SignoffPanel
	decideSignoff     = webtest.DecideSignoff
	signoffAttempts   = webtest.SignoffAttempts
	runStatus         = webtest.RunStatus
	v1SignoffWorkflow = webtest.V1SignoffWorkflow
	jsonNumber        = webtest.JSONNumber

	allowBotTurns       = webtest.AllowBotTurns
	proposeBot          = webtest.ProposeBot
	runSQLAPI           = webtest.RunSQLAPI
	botMessageSearchSQL = webtest.BotMessageSearchSQL

	countRows        = webtest.CountRows
	scheduleWorkflow = webtest.ScheduleWorkflow
	scheduleStatus   = webtest.ScheduleStatus
	versionBody      = webtest.VersionBody
	variantBody      = webtest.VariantBody
	otherAccount     = webtest.OtherAccount
)

const (
	streamWait   = webtest.StreamWait
	testPassword = webtest.Password
	slotToken    = webtest.SlotToken
	slotPEM      = webtest.SlotPEM
)

type (
	fakeSecretRequests = webtest.FakeSecretRequests
	runPageDemo        = webtest.RunPageDemo
	shownSignoff       = webtest.ShownSignoff
	shownAgentToken    = webtest.ShownAgentToken
)

func needsValue[T any](t *testing.T, d dbtest.DB, sql string, args ...any) T {
	t.Helper()
	return webtest.Value[T](t, d, sql, args...)
}

func hostMinuteWithSize(t *testing.T, b *rawHost, minute time.Time, cpus int, cpu float64, memTotal, memAvail uint64) {
	t.Helper()
	webtest.HostMinute(t, b.Host, minute, cpus, cpu, memTotal, memAvail)
}

func botToken(t *testing.T, h http.Handler, account int64, actions ...string) string {
	t.Helper()
	return webtest.BotToken(t, h.(*testServer).d, account, actions...)
}

func scopedBotToken(t *testing.T, h http.Handler, account int64, scope, value string, actions ...string) string {
	t.Helper()
	return webtest.ScopedBotToken(t, h.(*testServer).d, account, scope, value, actions...)
}

func (s *testServer) proposalIs(t *testing.T, id string) string {
	t.Helper()
	return webtest.ProposalStatus(t, s.d, id)
}

func dbServerWithSecrets(t *testing.T, box *secretbox.Box) (http.Handler, dbtest.DB) {
	t.Helper()
	d := dbtest.New(t)
	return newServer(t, d, d.Owner, "test", func(c *Config) { c.SecretBox = box }), d
}

func setupRunningWorkflow(t *testing.T, h http.Handler, d dbtest.DB) (hostKey, runID string) {
	t.Helper()
	return setupRunningWorkflowWith(t, h, d, workflow.Step{ID: "do", Kind: workflow.KindStep, Title: "Do the work", Instructions: "work"})
}

var (
	mustJSON                 = webtest.MustJSON
	withStartingOrchestrator = webtest.WithStartingOrchestrator
)

type depPushRecorder = webtest.PushRecorder
