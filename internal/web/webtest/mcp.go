package webtest

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

func MintMCP(t *testing.T, h http.Handler) (string, string) {
	t.Helper()
	r := Call(t, h, http.MethodPost, "/api/mcp-tokens", `{}`, SameOriginFetch)
	var tok struct{ ID, Token string }
	if r.Code != http.StatusCreated || json.Unmarshal(r.Body.Bytes(), &tok) != nil || tok.Token == "" {
		t.Fatalf("mint: %d %s", r.Code, r.Body)
	}
	return tok.ID, tok.Token
}

func MCPRPC(t *testing.T, h http.Handler, token, body string) string {
	t.Helper()
	r := Call(t, Anon(h), http.MethodPost, "/mcp", body, map[string]string{
		"Authorization":        "Bearer " + token,
		"Accept":               "application/json, text/event-stream",
		"MCP-Protocol-Version": "2025-06-18",
	})
	if r.Code != http.StatusOK {
		t.Fatalf("rpc: %d %s", r.Code, r.Body)
	}
	return r.Body.String()
}

// MCPCall invokes one MCP tool and returns whether the result was an error along with its text.
func MCPCall(t *testing.T, h http.Handler, token, name string, args any) (bool, string) {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	got := MCPRPC(t, h, token, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+name+`","arguments":`+string(raw)+`}}`)
	var out struct {
		Result *struct {
			IsError bool `json:"isError"`
			Content []struct{ Text string }
		}
		Error *struct{ Message string }
	}
	if err := json.Unmarshal([]byte(got), &out); err != nil {
		t.Fatalf("%s: %v %s", name, err, got)
	}
	if out.Error != nil {
		return true, out.Error.Message
	}
	if out.Result == nil || len(out.Result.Content) == 0 {
		t.Fatalf("%s: no result: %s", name, got)
	}
	return out.Result.IsError, out.Result.Content[0].Text
}

func MCPOK(t *testing.T, h http.Handler, token, name string, args any) string {
	t.Helper()
	failed, text := MCPCall(t, h, token, name, args)
	if failed {
		t.Fatalf("%s %v: %s", name, args, text)
	}
	return text
}

func MCPRefused(t *testing.T, h http.Handler, token, name string, args any, want string) {
	t.Helper()
	failed, text := MCPCall(t, h, token, name, args)
	if !failed || !strings.Contains(text, want) {
		t.Fatalf("%s %v = %v %q, want a refusal containing %q", name, args, failed, text, want)
	}
}

func MCPJSON(t *testing.T, h http.Handler, token, body string, out any) {
	t.Helper()
	got := MCPRPC(t, h, token, body)
	if err := json.Unmarshal([]byte(got), out); err != nil {
		t.Fatalf("decode MCP response %s: %v", got, err)
	}
}

func OtherAccountMCPToken(t *testing.T, h http.Handler, username string) string {
	t.Helper()
	c := OtherAccountCookie(t, h, username)
	_, token := MintMCP(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.AddCookie(c)
		Anon(h).ServeHTTP(w, r)
	}))
	return token
}

func SignoffWorkflow(t *testing.T, h http.Handler) string {
	t.Helper()
	d := workflow.Starting
	d.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	d.Steps = []workflow.Step{
		{ID: "build", Kind: workflow.KindStep, Title: "Build", Instructions: "Do the work"},
		{ID: "signoff", Kind: workflow.KindSignoff, Title: "Human sign-off", Instructions: "Ask for sign-off", RequireHumanSignoff: true},
	}
	return CreateWorkflow(t, h, d)
}

func Succeed(t *testing.T, b *Host, cmd hostclient.Command, result string) {
	t.Helper()
	if ack := b.Call(hostclient.Frame{Type: hostclient.CommandUpdateFrame, Update: &hostclient.CommandUpdate{
		ID: cmd.ID, Status: hostclient.CommandSucceeded, Result: json.RawMessage(result),
	}}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
}

func FixedWorkflow(t *testing.T, h http.Handler, dir string) string {
	t.Helper()
	d := workflow.Starting
	d.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: dir}
	return CreateWorkflow(t, h, d)
}

func ScheduleWorkflow(t *testing.T, h http.Handler) string {
	t.Helper()
	d := workflow.Starting
	d.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	d.Steps = []workflow.Step{{ID: "do", Kind: workflow.KindStep, Title: "Do the task", Instructions: "Do it."}}
	return CreateWorkflow(t, h, d)
}

func V1SignoffWorkflow(t *testing.T, h http.Handler, repo string, required bool) string {
	t.Helper()
	return CreateWorkflow(t, h, workflow.Definition{
		Host:    "host-1",
		Trigger: workflow.TriggerManual,
		Project: workflow.Project{Mode: workflow.ProjectFixed, Directory: repo},
		Orchestrator: workflow.Orchestrator{
			Provider: "claude", Model: "opus", Instructions: "Orchestrate.",
		},
		Steps: []workflow.Step{
			{ID: "build", Kind: workflow.KindStep, Title: "Build", Instructions: "Build {{input}}."},
			{ID: "signoff", Kind: workflow.KindSignoff, Title: "Zach's sign-off", Instructions: "Ask Zach to sign off.", RequireHumanSignoff: required},
			{ID: "land", Kind: workflow.KindStep, Title: "Land", Instructions: "Land it."},
		},
	})
}

func LaunchedRun(t *testing.T, h http.Handler, host *Host, wf, input, agent string) string {
	t.Helper()
	run := StartRun(t, h, wf, input)
	Succeed(t, host, host.Command(), `{"workspaceId":"w-`+agent+`","agentId":"`+agent+`"}`)
	return run
}

func BotWithRoutine(t *testing.T, h http.Handler, slug string) (bot.Bot, bot.Routine) {
	t.Helper()
	rec := Call(t, h, http.MethodPost, "/api/bots", `{"slug":"`+slug+`","name":"`+strings.ToUpper(slug[:1])+slug[1:]+`","provider":"claude","model":"claude-opus-5-5"}`, SameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("bot = %d %s", rec.Code, rec.Body)
	}
	var b bot.Bot
	Decode(t, rec.Body.Bytes(), &b)
	rec = Call(t, h, http.MethodPost, "/api/bots/"+slug+"/routines", `{"name":"Hourly","instructions":"Check the garden.","every":"1h"}`, SameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("routine = %d %s", rec.Code, rec.Body)
	}
	var r bot.Routine
	Decode(t, rec.Body.Bytes(), &r)
	return b, r
}
