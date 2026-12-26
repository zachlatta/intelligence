package web

import (
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/web/webtest"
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
	joinHost         = webtest.JoinHost
	keyOf            = webtest.KeyOf
	needsExec        = webtest.Exec
	sameOriginFetch  = webtest.SameOriginFetch
	serve            = webtest.Serve
	sessionFor       = webtest.SessionFor
	signedIn         = webtest.SignIn

	createWorkflow     = webtest.CreateWorkflow
	enrollPushTestHost = webtest.EnrollHost
	sampleReport       = webtest.SampleReport
	startRun           = webtest.StartRun
	t0                 = webtest.SampleTime
	wfBody             = webtest.WorkflowBody
	wfReport           = webtest.WorkflowReport
	wsURL              = webtest.StreamURL
	workflowCatalog    = webtest.WorkflowCatalog

	addAudit            = webtest.AddAudit
	fakeAssemblyAI      = webtest.FakeAssemblyAI
	jsonString          = webtest.JSON
	reviewDigest        = webtest.SSHReviewDigest
	seedBotPages        = webtest.SeedBotPages
	seedCardTestTargets = webtest.SeedCardTestTargets
	seedRunAccess       = webtest.SeedRunAccess
	sshTarget           = webtest.SSHTarget
	sshTargetBody       = webtest.SSHTargetBody
	sshTargetBodyOf     = webtest.SSHTargetBodyOf
	sshTestRun          = webtest.SSHTestRun
	synthHostKey        = webtest.SynthHostKey
	synthPrivateKey     = webtest.SynthPrivateKey

	demoText        = webtest.DemoText
	demoTool        = webtest.DemoTool
	seedRunPageDemo = webtest.SeedRunPageDemo
)

const (
	streamWait   = webtest.StreamWait
	testPassword = webtest.Password
)

type (
	fakeSecretRequests = webtest.FakeSecretRequests
	runPageDemo        = webtest.RunPageDemo
)

func needsValue[T any](t *testing.T, d dbtest.DB, sql string, args ...any) T {
	t.Helper()
	return webtest.Value[T](t, d, sql, args...)
}
