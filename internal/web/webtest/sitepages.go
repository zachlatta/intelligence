package webtest

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

const (
	AgentA1      = "a1000000-0000-4000-8000-000000000001"
	NewAgentPath = "/hosts/host-1/workspaces/w-app/agents/new"
)

// SitePages holds the seeded IDs and route-pattern-to-path map for every HTML page in the app.
type SitePages struct {
	Pages                             map[string]string
	Workflow, Run, Proposal, Schedule string
}

var SampleSchedules = hostclient.ScheduleReport{CollectedAt: SampleTime, Schedules: []hostclient.Schedule{
	{ID: "sch-nightly", Name: "Nightly <tidy>", Prompt: "tidy the <repo>", Status: "active", Cron: "0 2 * * *", Timezone: "America/New_York",
		Target: "new-agent", Provider: "claude", Cwd: "/w/app", Model: "claude-opus-5-5", Mode: "bypassPermissions", Thinking: "medium",
		Isolation: "worktree", ArchiveOnFinish: true, CreatedAt: SampleTime.Add(-48 * time.Hour), UpdatedAt: SampleTime, NextRunAt: SampleTime.Add(14 * time.Hour),
		LastRunAt: SampleTime.Add(-time.Hour), RunsIncluded: true, Runs: []hostclient.ScheduleRun{
			{ID: "run-1", Status: "succeeded", StartedAt: SampleTime.Add(-25 * time.Hour), EndedAt: SampleTime.Add(-24 * time.Hour), AgentID: AgentA1,
				Output: "All **tidy**: 3 files"},
			{ID: "run-2", Status: "failed", StartedAt: SampleTime.Add(-time.Hour), EndedAt: SampleTime.Add(-time.Hour + time.Minute),
				Error: "Working directory /w/gone no longer exists"},
		}},
	{ID: "sch-ping", Prompt: "ping the service", Status: "paused", EveryMs: 30 * 60 * 1000, Target: "new-agent", Provider: "claude",
		Cwd: "/w/app", PausedAt: SampleTime, RunsIncluded: true},
}}

func SendSchedules(t *testing.T, h http.Handler, rep hostclient.ScheduleReport) {
	t.Helper()
	b := OpenStream(t, h, "host-1")
	if ack := b.Call(hostclient.Frame{Type: hostclient.SchedulesFrame, Schedules: &rep}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
}

func SendBatch(t *testing.T, h http.Handler, b hostclient.TranscriptBatch) hostclient.Frame {
	t.Helper()
	s := OpenStream(t, h, b.Host)
	defer func() { _ = s.Conn.Close(websocket.StatusNormalClosure, "") }()
	return s.Call(hostclient.Frame{Type: hostclient.TranscriptFrame, Transcript: &b})
}

func TranscriptBatch(replace bool, epoch string, entries ...hostclient.TranscriptEntry) hostclient.TranscriptBatch {
	return hostclient.TranscriptBatch{Host: "host-1", AgentID: AgentA1, Epoch: epoch, Replace: replace, Entries: entries}
}

func TranscriptEntry(start int, item string) hostclient.TranscriptEntry {
	return hostclient.TranscriptEntry{SeqStart: start, SeqEnd: start, Provider: "claude", At: SampleTime.Add(time.Duration(start) * time.Minute), Item: json.RawMessage(item)}
}

// SeedSitePages populates one example of every resource needed to visit all HTML routes.
func SeedSitePages(t *testing.T, h http.Handler) SitePages {
	t.Helper()
	SendReport(t, h, WorkflowReport())
	SeedBotPages(t, h)
	wf := CreateWorkflow(t, h, workflow.Starting)
	run := StartRun(t, h, wf, "Ship the thing")

	propRec := Call(t, Anon(h), http.MethodPost, "/api/workflow-proposals",
		`{"operation":"create","summary":"**Explain this change**\n\nQuoted ref [attachment:00000000-0000-4000-8000-000000000001] stays data.","workflow":`+WorkflowBody(t, "Question workflow", workflow.Starting)+`}`,
		map[string]string{"Authorization": "Bearer " + KeyOf(t, h, "host-1")})
	if propRec.Code != http.StatusCreated {
		t.Fatal(propRec.Body)
	}
	var prop struct{ ID string }
	Decode(t, propRec.Body.Bytes(), &prop)

	_, _, schedule := CreateSchedule(t, h, SameOriginFetch, `{"workflowId":"`+wf+`","name":"Watch","input":"Watch.","every":"1h"}`)

	topicRec := Call(t, h, http.MethodPost, "/api/comms/topics", `{"channel":"general","topic":"Feed","text":"Look"}`, SameOriginFetch)
	if topicRec.Code != http.StatusCreated {
		t.Fatalf("POST /api/comms/topics = %d %s", topicRec.Code, topicRec.Body)
	}
	var posted struct {
		Topic struct{ ID string }
	}
	Decode(t, topicRec.Body.Bytes(), &posted)

	SendSchedules(t, h, SampleSchedules)
	SendBatch(t, h, TranscriptBatch(true, "ep1", TranscriptEntry(1, `{"type":"user_message","text":"go"}`)))

	pages := map[string]string{
		"/agent-tokens":                "/agent-tokens",
		"/settings":                    "/settings",
		"/queue":                       "/queue",
		"/queue/releases":              "/queue/releases",
		"/settings/pdw":                "/settings/pdw",
		"/proxy-secrets":               "/proxy-secrets",
		"/shells":                      "/shells",
		"/whats-new":                   "/whats-new",
		"/audit":                       "/audit",
		"/account":                     "/account",
		"/hosts":                       "/hosts",
		"/hosts/{host}/workspaces/new": "/hosts/host-1/workspaces/new",
		"/hosts/{host}/workspaces/{ws}/agents/new":   NewAgentPath,
		"/hosts/{host}/agents/{agent}":               "/hosts/host-1/agents/" + AgentA1,
		"/hosts/{host}/agents/{agent}/entries/{seq}": "/hosts/host-1/agents/" + AgentA1 + "/entries/1",
		"/hosts/{host}/schedules/new":                "/hosts/host-1/schedules/new",
		"/hosts/{host}/schedules/{id}":               "/hosts/host-1/schedules/sch-nightly",
		"/schedules":                                 "/schedules",
		"/schedules/new":                             "/schedules/new",
		"/schedules/{id}":                            "/schedules/" + schedule,
		"/workflow-proposals":                        "/workflow-proposals",
		"/workflow-proposals/{id}":                   "/workflow-proposals/" + prop.ID,
		"/workflows":                                 "/workflows",
		"/workflows/email":                           "/workflows/email",
		"/workflows/voice-memos":                     "/workflows/voice-memos",
		"/workflows/{id}":                            "/workflows/" + wf,
		"/workflows/{id}/versions/{version}":         "/workflows/" + wf + "/versions/1",
		"/workflow-runs/{id}":                        "/workflow-runs/" + run,
		"/credentials":                               "/credentials",
		"/ssh-targets":                               "/ssh-targets",
		"/ended-runs/{day}":                          "/ended-runs/2026-12-25",
		"/usage":                                     "/usage",
		"/resources":                                 "/resources",
		"/bots":                                      "/bots",
		"/bots/{slug}":                               "/bots/chief",
		"/bots/{slug}/pages/{name}":                  "/bots/chief/pages/weekly-plan",
		"/bots/channels":                             "/bots/channels",
		"/bots/channels/{channel}":                   "/bots/channels/general",
		"/bots/{slug}/{channel}/{topic}":             "/bots/channels/general/" + posted.Topic.ID,
		"/bots-next":                                 "/bots-next",
		"/bots-next/{rest...}":                       "/bots-next/chief",
	}
	return SitePages{Pages: pages, Workflow: wf, Run: run, Proposal: prop.ID, Schedule: schedule}
}
