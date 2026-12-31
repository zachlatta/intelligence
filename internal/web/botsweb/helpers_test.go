package botsweb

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
	sseFrame     = webtest.SSEFrame
	runStreamLog = webtest.SSELog
)

type botStreamMessage struct {
	ID          int64  `json:"id"`
	Body        string `json:"body"`
	Ack         bool   `json:"ack,omitempty"`
	BetweenBots bool   `json:"betweenBots,omitempty"`
}

const (
	agentA1      = webtest.AgentA1
	knownFiler   = webtest.KnownFiler
	testPassword = webtest.Password
)

var (
	allowBotTurns            = webtest.AllowBotTurns
	anon                     = webtest.Anon
	apiWorkflowDef           = webtest.APIWorkflowDef
	batch                    = webtest.TranscriptBatch
	bearer                   = webtest.Bearer
	botMessageSearchSQL      = webtest.BotMessageSearchSQL
	botToken                 = app.BotToken
	call                     = webtest.Call
	createWorkflow           = webtest.CreateWorkflow
	decodeBotBody            = webtest.Decode
	extraAccountFor          = webtest.ExtraAccountFor
	get                      = webtest.Get
	grantBotSession          = webtest.GrantBotSession
	hostJSON                 = webtest.HostJSON
	hostReport               = webtest.HostReport
	issueAPIKey              = webtest.IssueAPIKey
	keyOf                    = webtest.KeyOf
	knownApprover            = webtest.KnownApprover
	mcpCall                  = webtest.MCPCall
	mcpOK                    = webtest.MCPOK
	mintMCP                  = webtest.MintMCP
	openBotStream            = webtest.OpenSSEStream
	openStream               = webtest.OpenStream
	ownerExec                = webtest.Exec
	proposeBot               = webtest.ProposeBot
	q                        = webtest.SQLQuery
	runSQLAPI                = webtest.RunSQLAPI
	sameOriginFetch          = webtest.SameOriginFetch
	sampleReport             = webtest.SampleReport
	scopedBotToken           = app.ScopedBotToken
	seedBotPages             = webtest.SeedBotPages
	sendReport               = webtest.SendReport
	serve                    = webtest.Serve
	sessionFor               = webtest.SessionFor
	sqlPost                  = webtest.SQLPost
	startedBotTurn           = app.StartedBotTurn
	tentry                   = webtest.TranscriptEntry
	tokenJSON                = webtest.TokenJSON
	wfReport                 = webtest.WorkflowReport
	withStartingOrchestrator = webtest.WithStartingOrchestrator
	withTurnKey              = app.WithTurnKey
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

func decodeFrame[T any](t *testing.T, f sseFrame) T {
	t.Helper()
	return webtest.DecodeSSEFrame[T](t, f)
}

func needsValue[T any](t *testing.T, d dbtest.DB, sql string, args ...any) T {
	t.Helper()
	return webtest.Value[T](t, d, sql, args...)
}

var (
	mcpRefused = webtest.MCPRefused
	runBunTest = webtest.RunBunTest
)
