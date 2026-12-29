package hostclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/devboxsecrets"
	"github.com/zachlatta/intelligence/internal/paseo/paseotest"
)

func TestContinueEmailRestoresArchivedAgentAndRetriesWithoutRefreshingLiveTurn(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	w := watcher(t, d)
	eventually(t, w, "connected", func(s PaseoStatus) bool { return s.Connected })
	if _, err := execute(t, w, ArchiveAgentKind, `{"agentId":"a1"}`); err != nil {
		t.Fatal(err)
	}
	cmd := Command{ID: "follow-up", Kind: ContinueEmailKind, Args: json.RawMessage(`{"agentId":"a1","text":"Did you do it?"}`)}
	for range 2 {
		res, err := w.Execute(t.Context(), cmd)
		if err != nil || res.AgentID != "a1" {
			t.Fatalf("continuation: %+v %v", res, err)
		}
	}
	if n := len(d.Requests("refresh_agent_request")); n != 1 {
		t.Fatalf("refreshes=%d; retry must not interrupt the running turn", n)
	}
	for _, r := range d.Requests("send_agent_message_request") {
		if r["agentId"] != "a1" || r["messageId"] != "follow-up" {
			t.Fatalf("send=%v", r)
		}
	}
	res, err := execute(t, w, ContinueEmailKind, `{"agentId":"missing","text":"hello"}`)
	if err == nil || !res.AgentGone {
		t.Fatalf("gone: %+v %v", res, err)
	}
}

func TestContinueEmailRestoresDeletedWorktreeBeforeRefreshAndLaterCleanup(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	w := watcher(t, d)
	eventually(t, w, "connected", func(s PaseoStatus) bool { return s.Connected })
	if _, err := execute(t, w, ArchiveWorkspaceKind, `{"workspaceId":"w1"}`); err != nil {
		t.Fatal(err)
	}
	if _, err := execute(t, w, ContinueEmailKind, `{"agentId":"a1","text":"Reply to the follow-up"}`); err != nil {
		t.Fatalf("restoration failed: %v", err)
	}
	if len(d.Requests("workspace.recovery.restore.request")) != 1 {
		t.Fatal("worktree was not explicitly restored")
	}
	if _, err := execute(t, w, ArchiveWorkspaceKind, `{"workspaceId":"w1"}`); err != nil {
		t.Fatalf("later cleanup: %v", err)
	}
	eventually(t, w, "cleaned up again", func(s PaseoStatus) bool {
		for _, ws := range s.Workspaces {
			if ws.ID == "w1" {
				return false
			}
		}
		return true
	})
}

// A restored orchestrator gets its sub-agents back too, before the message.
func TestContinueEmailUnparksSubAgentsAfterRestoringTheWorkspace(t *testing.T) {
	t.Parallel()
	for _, behavior := range []string{"", Steer, Interrupt, Queue} {
		t.Run("behavior "+behavior, func(t *testing.T) {
			d := daemon(t)
			d.SetAgents(paseotest.Agent("a1", "w1", "idle"), paseotest.Agent("a2", "w1", "idle"))
			w := watcher(t, d)
			eventually(t, w, "agents", func(s PaseoStatus) bool { return len(s.Agents) == 2 })
			if _, err := execute(t, w, ArchiveWorkspaceKind, `{"workspaceId":"w1"}`); err != nil {
				t.Fatal(err)
			}
			eventually(t, w, "both archived", func(s PaseoStatus) bool { return len(s.Agents) == 0 })
			if _, err := execute(t, w, ContinueEmailKind, `{"agentId":"a1","unparkAgents":["a2","gone"],"behavior":"`+behavior+`","text":"Go on"}`); err != nil {
				t.Fatal(err)
			}
			restore := d.Requests("workspace.recovery.restore.request")
			got := map[string]uint64{}
			for _, r := range d.Requests("refresh_agent_request") {
				got[r["agentId"].(string)] = reqSeq(t, r)
			}
			sent := d.Requests("send_agent_message_request")
			if len(restore) != 1 || got["a1"] == 0 || got["a2"] < reqSeq(t, restore[0]) || len(sent) != 1 || got["a2"] > reqSeq(t, sent[0]) {
				t.Fatalf("restores %v, refreshes %v, sends %v; want the workspace, then a1 and a2, then one message", restore, got, sent)
			}
			want := Steer // on an agent that is not running, a queued message starts a turn
			if behavior == Interrupt {
				want = Interrupt
			}
			if sent[0]["agentId"] != "a1" || sent[0]["activeTurnBehavior"] != want {
				t.Fatalf("send = %v, want %s to a1", sent[0], want)
			}
		})
	}
}

// Its agent may be live after all, and in a turn: a queued continuation waits for that to end.
func TestQueuedContinueEmailWaitsForTheRunningTurn(t *testing.T) {
	t.Parallel()
	d := daemon(t) // a1 is running
	w := watcher(t, d)
	eventually(t, w, "connected", func(s PaseoStatus) bool { return s.Connected })
	done := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, err := w.Execute(ctx, Command{ID: "c1", Kind: ContinueEmailKind, CreatedAt: t0, Args: json.RawMessage(`{"agentId":"a1","behavior":"queue","text":"later"}`)})
		done <- err
	}()
	time.Sleep(100 * time.Millisecond)
	if got := sentTexts(d); len(got) != 0 {
		t.Fatalf("sent %v while the agent was running", got)
	}
	d.Push("agent_update", map[string]any{"kind": "upsert", "agent": paseotest.Agent("a1", "w1", "idle")})
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := sentTexts(d); strings.Join(got, " ") != "later" {
		t.Fatalf("sent %v", got)
	}
}

func TestContinueEmailFailureStages(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		kind, stage  string
		notDelivered bool
	}{
		{"fetch_agent_request", "inspect_agent", true},
		{"workspace.recovery.inspect.request", "inspect_workspace", true},
		{"unrecoverable_workspace", "inspect_workspace", true},
		{"workspace.recovery.restore.request", "restore_workspace", true},
		{"refresh_agent_request", "refresh_agent", true},
		{"send_agent_message_request", "send_message", false},
	} {
		t.Run(tc.stage, func(t *testing.T) {
			d := daemon(t)
			w := watcher(t, d)
			eventually(t, w, "connected", func(s PaseoStatus) bool { return s.Connected })
			if _, err := execute(t, w, ArchiveWorkspaceKind, `{"workspaceId":"w1"}`); err != nil {
				t.Fatal(err)
			}
			if tc.kind == "unrecoverable_workspace" {
				d.UnrecoverableWorkspace("w1", "project_directory_missing")
			} else {
				d.FailRequest(tc.kind, "simulated RPC error")
			}
			res, err := execute(t, w, ContinueEmailKind, `{"agentId":"a1","text":"Follow-up"}`)
			if err == nil || res.NotDelivered != tc.notDelivered || res.FailureStage != tc.stage {
				t.Fatalf("failure stage: %+v %v", res, err)
			}
			want := 0
			if !tc.notDelivered {
				want = 1
			}
			if got := len(d.Requests("send_agent_message_request")); got != want {
				t.Fatalf("sends=%d want %d", got, want)
			}
		})
	}
}

func TestParseCommandChecksEachKind(t *testing.T) {
	t.Parallel()
	good := map[string]string{
		ContinueEmailKind:              `{"agentId":"a1","text":"follow-up"}`,
		ContinueEmailKind + " options": `{"agentId":"a1","text":"follow-up","unparkAgents":["a2"],"behavior":"queue","afterCommand":"c1"}`,
		CreateWorkspaceKind:            `{"cwd":"/w/app","worktree":true,"branch":"fix","base":"main","title":"Fix","agent":{"provider":"claude","prompt":"go"}}`,
		CreateAgentKind:                `{"workspaceId":"w1","provider":"claude","prompt":"go"}`,
		ArchiveWorkspaceKind:           `{"workspaceId":"w1"}`,
		RenameWorkspaceKind:            `{"workspaceId":"w1","title":"New"}`,
		ArchiveAgentKind:               `{"agentId":"a1"}`,
		CancelAgentKind:                `{"agentId":"a1"}`,
		RenameAgentKind:                `{"agentId":"a1","title":"New"}`,
		SendMessageKind:                `{"agentId":"a1","text":"hi"}`,
		SendMessageKind + " steer":     `{"agentId":"a1","text":"hi","behavior":"steer"}`,
		SendMessageKind + " interrupt": `{"agentId":"a1","text":"hi","behavior":"interrupt"}`,
		SendMessageKind + " queue":     `{"agentId":"a1","text":"hi","behavior":"queue"}`,
		SwitchLoginKind:                `{"provider":"claude","login":"two@example.com","from":"one@example.com","why":"one is out of quota"}`,
	}
	for name, args := range good {
		kind, _, _ := strings.Cut(name, " ")
		if _, err := ParseCommand(kind, json.RawMessage(args)); err != nil {
			t.Errorf("%s %s: %v", kind, args, err)
		}
	}
	bad := map[string]string{
		ArchiveAgentKind + " attachments":          `{"agentId":"a1","attachments":[{"id":"image"}]}`,
		CreateWorkspaceKind + " no cwd":            `{}`,
		CreateWorkspaceKind + " branch":            `{"cwd":"/w","branch":"x"}`,
		CreateWorkspaceKind + " agent no provider": `{"cwd":"/w","agent":{"prompt":"go"}}`,
		CreateWorkspaceKind + " agent elsewhere":   `{"cwd":"/w","agent":{"provider":"claude","cwd":"/x"}}`,
		CreateWorkspaceKind + " agent in another":  `{"cwd":"/w","agent":{"provider":"claude","workspaceId":"w1"}}`,
		CreateAgentKind + " no provider":           `{"cwd":"/w"}`,
		CreateAgentKind + " nowhere":               `{"provider":"claude"}`,
		CreateAgentKind + " unknown field":         `{"provider":"claude","cwd":"/w","env":{"X":"1"}}`,
		ArchiveWorkspaceKind + " no id":            `{}`,
		ArchiveAgentKind + " text":                 `{"agentId":"a1","text":"x"}`,
		RenameAgentKind + " no title":              `{"agentId":"a1"}`,
		SendMessageKind + " no text":               `{"agentId":"a1"}`,
		SendMessageKind + " unknown behavior":      `{"agentId":"a1","text":"hi","behavior":"later"}`,
		ContinueEmailKind + " unknown behavior":    `{"agentId":"a1","text":"hi","behavior":"later"}`,
		CancelAgentKind + " behavior":              `{"agentId":"a1","behavior":"queue"}`,
		"delete_everything x":                      `{}`,
		CreateWorkspaceKind + " not an object":     `[1]`,
		SwitchLoginKind + " no login":              `{"provider":"claude"}`,
		SwitchLoginKind + " codex":                 `{"provider":"codex","login":"two"}`,
		SwitchLoginKind + " slot":                  `{"provider":"claude","login":"two","slot":2}`,
	}
	for name, args := range bad {
		kind, _, _ := strings.Cut(name, " ")
		if _, err := ParseCommand(kind, json.RawMessage(args)); err == nil {
			t.Errorf("%s %s: no error", name, args)
		}
	}
}

func execute(t *testing.T, w *Watcher, kind, args string) (CommandResult, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return w.Execute(ctx, Command{ID: "cmd-" + kind, Kind: kind, Args: json.RawMessage(args)})
}

func TestExecuteCreatesAnAgentInAWorkspacesDirectory(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	w := watcher(t, d)
	eventually(t, w, "connected", func(s PaseoStatus) bool { return s.Connected })
	res, err := execute(t, w, CreateAgentKind, `{"workspaceId":"w1","provider":"claude","prompt":"go","labels":{"team":"x"}}`)
	if err != nil {
		t.Fatal(err)
	}
	if res.AgentID == "" || res.WorkspaceID != "w1" {
		t.Errorf("result = %+v", res)
	}
	req := d.Requests("agent.create.request")[0]
	if cwd := req["config"].(map[string]any)["cwd"]; cwd != "/w/w1" {
		t.Errorf("cwd = %v, want the workspace's directory", cwd)
	}
	labels := req["labels"].(map[string]any)
	if labels["intelligence.command"] != "cmd-create_agent" || labels["team"] != "x" || req["idempotencyKey"] != "cmd-create_agent" {
		t.Errorf("request = %v: the command id is the idempotency key and a label", req)
	}
	eventually(t, w, "the new agent", func(s PaseoStatus) bool { return len(s.Agents) == 3 })
}

func TestExecuteCreatesAnAgentAtItsServiceTier(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	w := watcher(t, d)
	eventually(t, w, "connected", func(s PaseoStatus) bool { return s.Connected })
	args := `{"cwd":"/w/app","agent":{"provider":"codex","model":"gpt-6.2-sol","thinking":"high","serviceTier":"ultrafast","prompt":"go"}}`
	if _, err := execute(t, w, CreateWorkspaceKind, args); err != nil {
		t.Fatal(err)
	}
	cfg := d.Requests("agent.create.request")[0]["config"].(map[string]any)
	if fv, _ := cfg["featureValues"].(map[string]any); fv["service_tier"] != "ultrafast" {
		t.Errorf("config = %v: the service tier goes to Paseo as a feature value", cfg)
	}
}

func TestExecuteCreatesAWorkspaceWithAnAgentInIt(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	w := watcher(t, d)
	eventually(t, w, "connected", func(s PaseoStatus) bool { return s.Connected })
	args := `{"cwd":"/w/app","worktree":true,"branch":"dark","title":"Dark mode","agent":{"provider":"claude","prompt":"add dark mode","title":"Dark"}}`
	res, err := execute(t, w, CreateWorkspaceKind, args)
	if err != nil {
		t.Fatal(err)
	}
	if res.WorkspaceID == "" || res.AgentID == "" {
		t.Fatalf("result = %+v", res)
	}
	req := d.Requests("agent.create.request")[0]
	if req["workspaceId"] != res.WorkspaceID || req["config"].(map[string]any)["cwd"] != "/w/app-worktrees/dark" ||
		req["initialPrompt"] != "add dark mode" {
		t.Errorf("agent request = %v: it runs in the new workspace's directory", req)
	}
	if req["idempotencyKey"] != "cmd-create_workspace:agent" || req["labels"].(map[string]any)["intelligence.command"] != "cmd-create_workspace" {
		t.Errorf("agent request = %v", req)
	}
	again, err := execute(t, w, CreateWorkspaceKind, args) // redelivered
	if err != nil || again != res || len(d.Requests("agent.create.request")) != 2 {
		t.Errorf("a repeat made something new: %+v %v", again, err)
	}
	eventually(t, w, "the new workspace and agent", func(s PaseoStatus) bool { return len(s.Agents) == 3 })
}

func TestAFailedAgentStillReportsTheWorkspaceItsCommandMade(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	w := watcher(t, d)
	eventually(t, w, "connected", func(s PaseoStatus) bool { return s.Connected })
	res, err := execute(t, w, CreateWorkspaceKind, `{"cwd":"/w/app","agent":{"provider":"nope","prompt":"go"}}`)
	if err == nil || !strings.Contains(err.Error(), "Unknown provider") || res.WorkspaceID == "" || res.AgentID != "" {
		t.Errorf("result = %+v, %v", res, err)
	}
	u := &updates{}
	r := &Runner{Exec: func(context.Context, Command) (CommandResult, error) {
		return CommandResult{WorkspaceID: "w9"}, errors.New("agent: Unknown provider")
	}, Report: u.report}
	got := r.run(context.Background(), Command{ID: "c1"})
	if got.Status != CommandFailed || string(got.Result) != `{"workspaceId":"w9"}` {
		t.Errorf("update = %+v: a failure keeps what was made", got)
	}
}

func TestRetryDeliveryReusesPaseoCreationKey(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	w := watcher(t, d)
	eventually(t, w, "connected", func(s PaseoStatus) bool { return s.Connected })
	for _, kind := range []string{CreateWorkspaceKind, CreateAgentKind} {
		args := json.RawMessage(`{"cwd":"/w/app","provider":"claude","prompt":"go"}`)
		if kind == CreateWorkspaceKind {
			args = json.RawMessage(`{"cwd":"/w/app","worktree":true,"branch":"retry","agent":{"provider":"claude","prompt":"go"}}`)
		}
		first, err := w.Execute(t.Context(), Command{ID: "first-" + kind, Kind: kind, Args: args})
		if err != nil {
			t.Fatal(err)
		}
		// Simulates a creation whose success response was lost. A new delivery must
		// recover the existing workspace/agent, including its original first prompt.
		again, err := w.Execute(t.Context(), Command{ID: "retry-" + kind, IdempotencyKey: "first-" + kind, Kind: kind, Args: args})
		if err != nil || again != first {
			t.Fatalf("retry duplicated creation: %+v %+v %v", first, again, err)
		}
	}
}

// A start retry after a lost connection rebuilds its prompt (a voice memo's orchestrator lists the
// live runs), so Paseo refuses the reused key as a conflict although it made the agent the first
// time. The retry attaches to that agent, found by the command label it was made with
// (run 05fd6160, 2026-11-18).
func TestRetryKeyConflictAttachesToTheAgentAlreadyMade(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	w := watcher(t, d)
	eventually(t, w, "connected", func(s PaseoStatus) bool { return s.Connected })
	for _, kind := range []string{CreateWorkspaceKind, CreateAgentKind} {
		args := func(prompt string) json.RawMessage {
			if kind == CreateWorkspaceKind {
				return json.RawMessage(`{"cwd":"/w/app","worktree":true,"branch":"conflict","agent":{"provider":"claude","prompt":"` + prompt + `"}}`)
			}
			return json.RawMessage(`{"cwd":"/w/app","provider":"claude","prompt":"` + prompt + `"}`)
		}
		first, err := w.Execute(t.Context(), Command{ID: "made-" + kind, Kind: kind, Args: args("live runs: none")})
		if err != nil {
			t.Fatal(err)
		}
		again, err := w.Execute(t.Context(), Command{ID: "retry-" + kind, IdempotencyKey: "made-" + kind, Kind: kind, Args: args("live runs: one")})
		if err != nil || again != first {
			t.Fatalf("%s: retry = %+v, %v; want the agent made first, %+v", kind, again, err, first)
		}
	}
	if n := len(d.Requests("agent.create.request")); n != 4 {
		t.Errorf("agent create requests = %d, want 4", n)
	}
}

func TestRetryKeyConflictWithRefusedFirstCreateRetriesWithFreshKey(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	w := watcher(t, d)
	eventually(t, w, "connected", func(s PaseoStatus) bool { return s.Connected })
	for _, kind := range []string{CreateWorkspaceKind, CreateAgentKind} {
		refuse := true
		d.RefuseCreateAgent(func(map[string]any) string {
			if refuse {
				return "Antigravity effort is selected through the model ID"
			}
			return ""
		})
		args := func(prompt string) json.RawMessage {
			if kind == CreateWorkspaceKind {
				return json.RawMessage(`{"cwd":"/w/app","worktree":true,"branch":"refused-` + kind + `","agent":{"provider":"claude","prompt":"` + prompt + `"}}`)
			}
			return json.RawMessage(`{"cwd":"/w/app","provider":"claude","prompt":"` + prompt + `"}`)
		}
		if _, err := w.Execute(t.Context(), Command{ID: "refused-" + kind, Kind: kind, Args: args("live runs: none")}); err == nil || !strings.Contains(err.Error(), "Antigravity effort") {
			t.Fatalf("%s: first create err = %v, want daemon refusal", kind, err)
		}
		refuse = false
		got, err := w.Execute(t.Context(), Command{ID: "retry-" + kind, IdempotencyKey: "refused-" + kind, Kind: kind, Args: args("live runs: one")})
		if err != nil || got.AgentID == "" {
			t.Fatalf("%s: retry after refused create = %+v, %v; want fresh-key retry to succeed", kind, got, err)
		}
		// A later retry with the same creation key must attach to the agent that the fresh-key retry made.
		again, err := w.Execute(t.Context(), Command{ID: "retry2-" + kind, IdempotencyKey: "refused-" + kind, Kind: kind, Args: args("live runs: two")})
		if err != nil || again != got {
			t.Fatalf("%s: second retry = %+v, %v; want %+v", kind, again, err, got)
		}
	}
}

func TestRetryKeyConflictWithNoAgentLeftRetriesWithFreshKey(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	w := watcher(t, d)
	eventually(t, w, "connected", func(s PaseoStatus) bool { return s.Connected })
	first, err := w.Execute(t.Context(), Command{ID: "gone", Kind: CreateAgentKind, Args: json.RawMessage(`{"cwd":"/w/app","provider":"claude","prompt":"a"}`)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := execute(t, w, ArchiveAgentKind, `{"agentId":"`+first.AgentID+`"}`); err != nil {
		t.Fatal(err)
	}
	again, err := w.Execute(t.Context(), Command{ID: "retry", IdempotencyKey: "gone", Kind: CreateAgentKind, Args: json.RawMessage(`{"cwd":"/w/app","provider":"claude","prompt":"b"}`)})
	if err != nil || again.AgentID == "" || again.AgentID == first.AgentID {
		t.Errorf("retry = %+v, %v; want a new agent when no live agent carries the key", again, err)
	}
}

func TestRetryKeyConflictWhenAgentListFailsStillFails(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	w := watcher(t, d)
	eventually(t, w, "connected", func(s PaseoStatus) bool { return s.Connected })
	if _, err := w.Execute(t.Context(), Command{ID: "listfail", Kind: CreateAgentKind, Args: json.RawMessage(`{"cwd":"/w/app","provider":"claude","prompt":"a"}`)}); err != nil {
		t.Fatal(err)
	}
	d.FailRequest("fetch_agents_request", "daemon busy")
	defer d.FailRequest("fetch_agents_request", "")
	_, err := w.Execute(t.Context(), Command{ID: "retry-listfail", IdempotencyKey: "listfail", Kind: CreateAgentKind, Args: json.RawMessage(`{"cwd":"/w/app","provider":"claude","prompt":"b"}`)})
	if err == nil || !strings.Contains(err.Error(), "agent_request_key_conflict") {
		t.Errorf("err = %v, want conflict when agent listing fails", err)
	}
}

func TestExecuteEveryOtherKind(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	w := watcher(t, d)
	eventually(t, w, "connected", func(s PaseoStatus) bool { return s.Connected })
	res, err := execute(t, w, CreateWorkspaceKind, `{"cwd":"/w/app","title":"Docs"}`)
	if err != nil || !strings.HasPrefix(res.WorkspaceID, "wks_") {
		t.Fatalf("create workspace = %+v, %v", res, err)
	}
	for _, c := range [][2]string{
		{RenameWorkspaceKind, `{"workspaceId":"w1","title":"Login"}`},
		{RenameAgentKind, `{"agentId":"a1","title":"Fixer"}`},
		{SendMessageKind, `{"agentId":"a1","text":"more"}`},
		{CancelAgentKind, `{"agentId":"a1"}`},
		{ArchiveAgentKind, `{"agentId":"a2"}`},
		{ArchiveWorkspaceKind, `{"workspaceId":"w2"}`},
	} {
		if _, err := execute(t, w, c[0], c[1]); err != nil {
			t.Errorf("%s: %v", c[0], err)
		}
	}
	if r := d.Requests("send_agent_message_request")[0]; r["messageId"] != "cmd-send_message" {
		t.Errorf("message id = %v, want the command id", r["messageId"])
	}
	eventually(t, w, "archived ones gone", func(s PaseoStatus) bool {
		return len(s.Agents) == 1 && len(s.Workspaces) == 2 // w1 and the new one
	})
}

func TestExecuteReportsTheDaemonsRefusal(t *testing.T) {
	t.Parallel()
	w := watcher(t, daemon(t))
	eventually(t, w, "connected", func(s PaseoStatus) bool { return s.Connected })
	if _, err := execute(t, w, ArchiveWorkspaceKind, `{"workspaceId":"nope"}`); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("err = %v", err)
	}
	if _, err := execute(t, w, CreateAgentKind, `{"workspaceId":"nope","provider":"claude"}`); err == nil {
		t.Errorf("an agent in an unknown workspace: no error")
	}
}

type updates struct {
	mu   sync.Mutex
	got  []CommandUpdate
	fail int // fail this many reports first
}

func (u *updates) report(ctx context.Context, x CommandUpdate) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.fail > 0 {
		u.fail--
		return errors.New("not connected")
	}
	u.got = append(u.got, x)
	return nil
}

func (u *updates) statuses() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	var s []string
	for _, x := range u.got {
		s = append(s, x.ID+":"+x.Status)
	}
	return s
}

func TestRunnerRunsACommandOnceAndAnswersRedeliveries(t *testing.T) {
	t.Parallel()
	var runs int
	var mu sync.Mutex
	u := &updates{}
	r := &Runner{Exec: func(ctx context.Context, c Command) (CommandResult, error) {
		mu.Lock()
		runs++
		mu.Unlock()
		return CommandResult{AgentID: "a9"}, nil
	}, Report: u.report, Retry: time.Millisecond}
	ctx := context.Background()
	r.Handle(ctx, Command{ID: "c1", Kind: CreateAgentKind})
	r.Wait()
	r.Handle(ctx, Command{ID: "c1", Kind: CreateAgentKind}) // the result's ack was lost; the server sent it again
	r.Wait()
	if runs != 1 {
		t.Errorf("ran %d times, want once", runs)
	}
	got := strings.Join(u.statuses(), " ")
	if got != "c1:running c1:succeeded c1:succeeded" {
		t.Errorf("updates = %s", got)
	}
	if string(u.got[1].Result) != `{"agentId":"a9"}` {
		t.Errorf("result = %s", u.got[1].Result)
	}
}

func TestRunnerRetriesTheResultUntilTheServerHasIt(t *testing.T) {
	t.Parallel()
	u := &updates{fail: 3}
	r := &Runner{Exec: func(ctx context.Context, c Command) (CommandResult, error) {
		return CommandResult{}, errors.New("boom")
	},
		Report: u.report, Retry: time.Millisecond}
	r.Handle(context.Background(), Command{ID: "c1"})
	r.Wait()
	if got := u.statuses(); len(got) != 1 || got[0] != "c1:failed" || u.got[0].Error != "boom" {
		t.Errorf("updates = %v (the running update is best effort; the failure must arrive)", u.got)
	}
}

func TestRunnerDoesNotStartAnExpiredCommand(t *testing.T) {
	t.Parallel()
	u := &updates{}
	r := &Runner{Exec: func(ctx context.Context, c Command) (CommandResult, error) {
		t.Error("ran an expired command")
		return CommandResult{}, nil
	}, Report: u.report, Now: func() time.Time { return t0 }}
	r.Handle(context.Background(), Command{ID: "c1", ExpiresAt: t0.Add(-time.Second)})
	r.Wait()
	if got := u.statuses(); len(got) != 1 || got[0] != "c1:failed" {
		t.Errorf("updates = %v", got)
	}
}

func TestASentMessageSteersByDefaultOrInterrupts(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	w := watcher(t, d)
	eventually(t, w, "connected", func(s PaseoStatus) bool { return s.Connected })
	for _, args := range []string{`{"agentId":"a1","text":"one"}`, `{"agentId":"a1","text":"two","behavior":"steer"}`,
		`{"agentId":"a1","text":"three","behavior":"interrupt"}`} {
		if _, err := execute(t, w, SendMessageKind, args); err != nil {
			t.Fatal(err)
		}
	}
	var got []string
	for _, r := range d.Requests("send_agent_message_request") {
		got = append(got, r["text"].(string)+":"+r["activeTurnBehavior"].(string))
	}
	if strings.Join(got, " ") != "one:steer two:steer three:interrupt" {
		t.Errorf("sent %v", got)
	}
}

// sendQueued executes a queued message in the background and returns its result.
func sendQueued(w *Watcher, id string, created time.Time, text string) <-chan error {
	done := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, err := w.Execute(ctx, Command{ID: id, Kind: SendMessageKind, CreatedAt: created,
			Args: json.RawMessage(`{"agentId":"a1","text":"` + text + `","behavior":"queue"}`)})
		done <- err
	}()
	return done
}

func sentTexts(d interface {
	Requests(string) []map[string]any
}) []string {
	var got []string
	for _, r := range d.Requests("send_agent_message_request") {
		got = append(got, r["text"].(string))
	}
	return got
}

func TestAQueuedMessageWaitsForTheTurnToEndAndQueuedOnesGoInOrder(t *testing.T) {
	t.Parallel()
	d := daemon(t) // a1 is running
	w := watcher(t, d)
	eventually(t, w, "connected", func(s PaseoStatus) bool { return s.Connected })
	second := sendQueued(w, "q2", t0.Add(time.Second), "second") // arrives first, but was sent later
	time.Sleep(50 * time.Millisecond)
	first := sendQueued(w, "q1", t0, "first")
	time.Sleep(100 * time.Millisecond)
	if got := sentTexts(d); len(got) != 0 {
		t.Fatalf("sent %v while the agent was running", got)
	}

	d.Push("agent_update", map[string]any{"kind": "upsert", "agent": paseotest.Agent("a1", "w1", "idle")})
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond) // the first message's turn is running: the second waits for it
	if got := sentTexts(d); strings.Join(got, " ") != "first" {
		t.Fatalf("sent %v, want only the first", got)
	}
	if r := d.Requests("send_agent_message_request")[0]; r["messageId"] != "q1" {
		t.Errorf("message id = %v", r["messageId"])
	}

	d.Push("agent_update", map[string]any{"kind": "upsert", "agent": paseotest.Agent("a1", "w1", "idle")})
	if err := <-second; err != nil {
		t.Fatal(err)
	}
	if got := sentTexts(d); strings.Join(got, " ") != "first second" {
		t.Errorf("sent %v", got)
	}
}

func TestAQueuedMessageToAnInactiveAgentGoesAtOnce(t *testing.T) {
	t.Parallel()
	for _, status := range []string{"idle", "closed", "error"} {
		t.Run(status, func(t *testing.T) {
			d := daemon(t)
			d.SetAgents(paseotest.Agent("a2", "w1", status))
			w := watcher(t, d)
			eventually(t, w, status, func(s PaseoStatus) bool {
				return s.Connected && len(s.Agents) == 1 && s.Agents[0].Status == status
			})
			// No further agent update arrives to release a waiting message.
			if _, err := execute(t, w, SendMessageKind, `{"agentId":"a2","text":"now","behavior":"queue"}`); err != nil {
				t.Fatal(err)
			}
			if r := d.Requests("send_agent_message_request"); len(r) != 1 || r[0]["activeTurnBehavior"] != "steer" || r[0]["agentId"] != "a2" || r[0]["text"] != "now" {
				t.Errorf("requests = %v", r)
			}
		})
	}
}

func TestAQueuedMessageFailsWhenItsAgentIsGone(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	w := watcher(t, d)
	eventually(t, w, "connected", func(s PaseoStatus) bool { return s.Connected })
	if _, err := execute(t, w, SendMessageKind, `{"agentId":"nope","text":"x","behavior":"queue"}`); err == nil {
		t.Errorf("queued for an agent the host does not have: no error")
	}
	waiting := sendQueued(w, "q1", t0, "x")
	time.Sleep(100 * time.Millisecond)
	d.Push("agent_update", map[string]any{"kind": "remove", "agentId": "a1"})
	select {
	case err := <-waiting:
		if err == nil || !strings.Contains(err.Error(), "archived") {
			t.Errorf("err = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("still waiting for an archived agent")
	}
	if got := sentTexts(d); len(got) != 0 {
		t.Errorf("sent %v", got)
	}
}

func TestRunnerLetsAQueuedMessageWaitUntilItExpires(t *testing.T) {
	t.Parallel()
	expires := time.Now().Add(time.Hour)
	var deadlines []time.Time
	r := &Runner{Exec: func(ctx context.Context, c Command) (CommandResult, error) {
		d, _ := ctx.Deadline()
		deadlines = append(deadlines, d)
		return CommandResult{}, nil
	}, Report: (&updates{}).report, Timeout: time.Minute}
	r.run(context.Background(), Command{ID: "q", Kind: SendMessageKind, ExpiresAt: expires,
		Args: json.RawMessage(`{"agentId":"a1","text":"x","behavior":"queue"}`)})
	r.run(context.Background(), Command{ID: "s", Kind: SendMessageKind, ExpiresAt: expires,
		Args: json.RawMessage(`{"agentId":"a1","text":"x"}`)})
	r.run(context.Background(), Command{ID: "archive", Kind: ArchiveWorkspaceKind, ExpiresAt: expires,
		Args: json.RawMessage(`{"workspaceId":"w1","waitForAgent":"a1"}`)})
	if !deadlines[2].Equal(expires) {
		t.Errorf("archive deadline = %v, want its expiry %v", deadlines[2], expires)
	}
	if !deadlines[0].Equal(expires) {
		t.Errorf("queued deadline = %v, want its expiry %v", deadlines[0], expires)
	}
	if time.Until(deadlines[1]) > time.Minute {
		t.Errorf("a steering message's deadline = %v, want the runner's timeout", deadlines[1])
	}
	// A V2 run's gate checks may run as long as the command lives: a test suite takes most of an hour.
	r.run(context.Background(), Command{ID: "gate", Kind: RunContainerGateKind, ExpiresAt: expires,
		Args: json.RawMessage(`{"runId":"0123abcd-0000-4000-8000-000000000001","sha":"` + strings.Repeat("a", 40) + `","step":1}`)})
	if !deadlines[3].Equal(expires) {
		t.Errorf("gate deadline = %v, want its expiry %v", deadlines[3], expires)
	}
	r.run(context.Background(), Command{ID: "restore", Kind: ContinueEmailKind, ExpiresAt: expires,
		Args: json.RawMessage(`{"agentId":"a1","text":"x","behavior":"queue"}`)})
	if !deadlines[4].Equal(expires) {
		t.Errorf("queued continuation deadline = %v, want its expiry %v", deadlines[4], expires)
	}
}

func TestArchivingAWorkspaceArchivesItsAgentsFirst(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	w := watcher(t, d)
	eventually(t, w, "agents", func(s PaseoStatus) bool { return len(s.Agents) == 2 })
	res, err := execute(t, w, ArchiveWorkspaceKind, `{"workspaceId":"w1"}`)
	if err != nil {
		t.Fatal(err)
	}
	if res.WorkspaceID != "w1" || res.ArchivedAgents != 2 {
		t.Errorf("result = %+v, want w1 with its two agents archived", res)
	}
	var got []string
	for _, r := range d.Requests("archive_agent_request") {
		got = append(got, r["agentId"].(string))
	}
	if strings.Join(got, ",") != "a1,a2" || len(d.Requests("archive_workspace_request")) != 1 {
		t.Errorf("archived agents %v, workspaces %d", got, len(d.Requests("archive_workspace_request")))
	}
	eventually(t, w, "the workspace and its agents gone", func(s PaseoStatus) bool {
		return len(s.Agents) == 0 && len(s.Workspaces) == 1
	})
}

func TestArchivingAWorkspaceSkipsAnAgentAlreadyGone(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	w := watcher(t, d)
	eventually(t, w, "agents", func(s PaseoStatus) bool { return len(s.Agents) == 2 })
	d.SetAgents(paseotest.Agent("a2", "w1", "idle")) // a1 archived elsewhere, before the watcher heard
	res, err := execute(t, w, ArchiveWorkspaceKind, `{"workspaceId":"w1"}`)
	if err != nil {
		t.Fatal(err)
	}
	if res.ArchivedAgents != 1 || len(d.Requests("archive_workspace_request")) != 1 {
		t.Errorf("result = %+v, want a2 archived and then the workspace", res)
	}
}

// TestExecuteTakesTildeAsTheHomeDirectory: the server does not know a host's home directory, so a
// workflow's project finder starts in "~", which the host expands.
func TestExecuteTakesTildeAsTheHomeDirectory(t *testing.T) {
	t.Setenv("HOME", "/home/someone")
	d := daemon(t)
	w := watcher(t, d)
	eventually(t, w, "connected", func(s PaseoStatus) bool { return s.Connected })
	if _, err := execute(t, w, CreateAgentKind, `{"cwd":"~","provider":"claude","prompt":"go"}`); err != nil {
		t.Fatal(err)
	}
	if cwd := d.Requests("agent.create.request")[0]["config"].(map[string]any)["cwd"]; cwd != "/home/someone" {
		t.Errorf("cwd = %v, want the home directory", cwd)
	}
	for in, want := range map[string]string{"~": "/home/someone", "~/dev/app": "/home/someone/dev/app", "/w/app": "/w/app", "~other": "~other"} {
		if got := expandHome(in, "/home/someone"); got != want {
			t.Errorf("expandHome(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestWorkflowArchiveWaitsForOrchestrator(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	w := watcher(t, d)
	eventually(t, w, "connected", func(s PaseoStatus) bool { return s.Connected })
	done := make(chan error, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	go func() {
		_, err := w.Execute(ctx, Command{ID: "cleanup", Kind: ArchiveWorkspaceKind,
			Args: json.RawMessage(`{"workspaceId":"w1","waitForAgent":"a1"}`)})
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("archive returned during the workflow move: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	if len(d.Requests("archive_agent_request")) != 0 || len(d.Requests("archive_workspace_request")) != 0 {
		t.Fatal("archived before the orchestrator's turn ended")
	}
	d.SetAgents(paseotest.Agent("a1", "w1", "idle"), paseotest.Agent("a2", "w1", "running"))
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if len(d.Requests("archive_agent_request")) != 2 || len(d.Requests("archive_workspace_request")) != 1 {
		t.Fatal("workspace and sub-agents were not archived")
	}
}

func TestWorkflowArchiveExpiresWithoutInterruptingOrchestrator(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	w := watcher(t, d)
	eventually(t, w, "connected", func(s PaseoStatus) bool { return s.Connected })
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	_, err := w.Execute(ctx, Command{ID: "cleanup", Kind: ArchiveWorkspaceKind,
		Args: json.RawMessage(`{"workspaceId":"w1","waitForAgent":"a1"}`)})
	if err == nil || !strings.Contains(err.Error(), "waiting") {
		t.Fatalf("error = %v", err)
	}
	if len(d.Requests("archive_agent_request")) != 0 {
		t.Fatal("interrupted the orchestrator")
	}
}

func TestWorkflowArchiveSurvivesDaemonRestart(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	w := watcher(t, d)
	eventually(t, w, "agents", func(s PaseoStatus) bool { return len(s.Agents) == 2 })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := w.Execute(ctx, Command{ID: "restart-cleanup", Kind: ArchiveWorkspaceKind, Args: json.RawMessage(`{"workspaceId":"w1","waitForAgent":"a1"}`)})
		done <- err
	}()
	time.Sleep(100 * time.Millisecond)
	d.DropAll()
	eventually(t, w, "reconnected", func(s PaseoStatus) bool { return s.Connected && d.Connections() > 1 })
	select {
	case err := <-done:
		t.Fatalf("archive stopped after restart: %v", err)
	case <-time.After(5 * 20 * time.Millisecond): // five TurnPolls after the reconnect
	}
	d.SetAgents(paseotest.Agent("a1", "w1", "idle"), paseotest.Agent("a2", "w1", "idle"))
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if len(d.Requests("archive_workspace_request")) != 1 {
		t.Fatal("workspace not archived")
	}
}

func TestParkAgentsWaitsForTurnArchivesAgentsAndKeepsWorkspace(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	w := watcher(t, d)
	eventually(t, w, "agents", func(s PaseoStatus) bool { return len(s.Agents) == 2 })
	done := make(chan CommandResult, 1)
	errs := make(chan error, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	go func() {
		res, err := w.Execute(ctx, Command{ID: "park-1", Kind: ParkAgentsKind,
			Args: json.RawMessage(`{"workspaceId":"w1","agentId":"a1","waitForAgent":"a1"}`)})
		done <- res
		errs <- err
	}()
	select {
	case err := <-errs:
		t.Fatalf("park returned during orchestrator turn: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	if len(d.Requests("archive_agent_request")) != 0 {
		t.Fatal("parked before orchestrator turn ended")
	}
	d.SetAgents(paseotest.Agent("a1", "w1", "idle"), paseotest.Agent("a2", "w1", "idle"))
	res, err := <-done, <-errs
	if err != nil {
		t.Fatalf("park failed: %v", err)
	}
	if res.ArchivedAgents != 2 {
		t.Fatalf("ArchivedAgents = %d, want 2", res.ArchivedAgents)
	}
	if len(d.Requests("archive_agent_request")) != 2 {
		t.Fatalf("archive_agent_request = %d, want 2", len(d.Requests("archive_agent_request")))
	}
	if len(d.Requests("archive_workspace_request")) != 0 {
		t.Fatal("park_agents must NOT archive the workspace")
	}
}

func TestSendMessageUnparksArchivedAgent(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	w := watcher(t, d)
	eventually(t, w, "connected", func(s PaseoStatus) bool { return s.Connected })
	if _, err := execute(t, w, ArchiveAgentKind, `{"agentId":"a1"}`); err != nil {
		t.Fatal(err)
	}
	eventually(t, w, "a1 removed from live agents", func(s PaseoStatus) bool {
		for _, a := range s.Agents {
			if a.ID == "a1" {
				return false
			}
		}
		return true
	})
	if _, err := execute(t, w, SendMessageKind, `{"agentId":"a1","text":"Zach replied"}`); err != nil {
		t.Fatalf("send_message to parked agent failed: %v", err)
	}
	if n := len(d.Requests("refresh_agent_request")); n != 1 {
		t.Fatalf("refresh_agent_request = %d, want 1", n)
	}
	sends := d.Requests("send_agent_message_request")
	if len(sends) != 1 || sends[0]["agentId"] != "a1" || sends[0]["text"] != "Zach replied" {
		t.Fatalf("sends = %v", sends)
	}
}

// M1: park_agents waits for busy sub-agents too, and parks sub-agents in other workspaces
// (passed via agentIds or discovered as descendants), reporting only actually parked IDs.
func TestParkAgentsWaitsForBusySubAgentAndParksOtherWorkspaceAgent(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	// a1 (orchestrator) in w1, a2 (busy sub-agent) in w1, a3 (sub-agent in another workspace w2).
	a1 := paseotest.Agent("a1", "w1", "idle")
	a2 := paseotest.Agent("a2", "w1", "running")
	a3 := paseotest.Agent("a3", "w2", "idle")
	a3["labels"] = map[string]any{"paseo.parent-agent-id": "a1"}
	d.SetAgents(a1, a2, a3)
	w := watcher(t, d)
	eventually(t, w, "3 agents", func(s PaseoStatus) bool { return len(s.Agents) == 3 })

	done := make(chan CommandResult, 1)
	errs := make(chan error, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	go func() {
		res, err := w.Execute(ctx, Command{ID: "park-m1", Kind: ParkAgentsKind,
			Args: json.RawMessage(`{"workspaceId":"w1","agentId":"a1","agentIds":["a1","a3"],"waitForAgent":"a1"}`)})
		done <- res
		errs <- err
	}()
	// Even though a1 is idle, a2 is still busy so park_agents must wait and not cut off a2 mid-turn.
	select {
	case err := <-errs:
		t.Fatalf("park returned while sub-agent a2 was still busy: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	if len(d.Requests("archive_agent_request")) != 0 {
		t.Fatal("archived agents while sub-agent a2 was still busy")
	}
	// Once a2 becomes idle, all 3 agents (including a3 in w2) are parked.
	d.SetAgents(paseotest.Agent("a1", "w1", "idle"), paseotest.Agent("a2", "w1", "idle"), a3)
	res, err := <-done, <-errs
	if err != nil {
		t.Fatalf("park failed: %v", err)
	}
	if res.ParkedAgents == nil || len(*res.ParkedAgents) != 3 {
		t.Fatalf("ParkedAgents = %v, want [a1 a2 a3]", res.ParkedAgents)
	}
	if len(d.Requests("archive_workspace_request")) != 0 {
		t.Fatal("park_agents must not archive workspaces")
	}
}

// M2: send_message unparks parked sub-agents listed in unparkAgents alongside the orchestrator.
func TestSendMessageUnparksSubAgentsAlongsideOrchestrator(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	w := watcher(t, d)
	eventually(t, w, "agents", func(s PaseoStatus) bool { return len(s.Agents) == 2 })
	for _, id := range []string{"a1", "a2"} {
		if _, err := execute(t, w, ArchiveAgentKind, `{"agentId":"`+id+`"}`); err != nil {
			t.Fatal(err)
		}
	}
	eventually(t, w, "both archived", func(s PaseoStatus) bool { return len(s.Agents) == 0 })
	if _, err := execute(t, w, SendMessageKind, `{"agentId":"a1","unparkAgents":["a2"],"text":"Resume now"}`); err != nil {
		t.Fatalf("send_message failed: %v", err)
	}
	refreshes := d.Requests("refresh_agent_request")
	got := map[string]bool{}
	for _, r := range refreshes {
		got[r["agentId"].(string)] = true
	}
	if !got["a1"] || !got["a2"] {
		t.Fatalf("refreshed = %v, want both a1 and a2 unparked", got)
	}
}

func TestRefreshAgentCommand(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	w := watcher(t, d)
	eventually(t, w, "agents", func(s PaseoStatus) bool { return len(s.Agents) == 2 })

	// Archive a1, then refresh it: it should come back with the same agentId.
	if _, err := execute(t, w, ArchiveAgentKind, `{"agentId":"a1"}`); err != nil {
		t.Fatal(err)
	}
	eventually(t, w, "a1 archived", func(s PaseoStatus) bool { return len(s.Agents) == 1 })
	res, err := execute(t, w, RefreshAgentKind, `{"agentId":"a1"}`)
	if err != nil {
		t.Fatalf("refresh_agent failed: %v", err)
	}
	if res.AgentID != "a1" {
		t.Fatalf("AgentID = %q, want a1", res.AgentID)
	}
	if n := len(d.Requests("refresh_agent_request")); n != 1 {
		t.Fatalf("refresh_agent_request count = %d, want 1", n)
	}
	eventually(t, w, "a1 restored", func(s PaseoStatus) bool { return len(s.Agents) == 2 })

	// Refreshing a nonexistent agent reports AgentGone = true.
	res, err = execute(t, w, RefreshAgentKind, `{"agentId":"does-not-exist"}`)
	if err == nil || !res.AgentGone {
		t.Fatalf("missing agent: res=%+v err=%v, want AgentGone=true and error", res, err)
	}
}

// reqSeq is the order in which the client sent req, from its request ID.
func reqSeq(t *testing.T, req map[string]any) uint64 {
	t.Helper()
	id, _ := req["requestId"].(string)
	n, err := strconv.ParseUint(strings.TrimPrefix(id, "i"), 10, 64)
	if err != nil {
		t.Fatalf("unexpected requestId %q in %v", id, req)
	}
	return n
}

func leasedAntigravityClient(t *testing.T, d *paseotest.Daemon, initialToken string) (*Client, devboxsecrets.Dir, func(token string)) {
	t.Helper()
	dir := devboxsecrets.Dir{Path: t.TempDir()}
	var mu sync.Mutex
	leases := []devboxsecrets.Lease{
		{Provider: "antigravity", Login: "a@example.com", File: []byte(`{"access_token":"` + initialToken + `"}`)},
	}
	firstApplied := make(chan struct{})
	var once sync.Once
	s := newStreamServer(t)
	c := hostRig(t, s, d, func(b *Client) {
		b.Watcher.Credentials = &dir
		b.Leases = &LeaseSync{
			Dir: dir,
			Fetch: func(context.Context) ([]devboxsecrets.Lease, error) {
				mu.Lock()
				defer mu.Unlock()
				return append([]devboxsecrets.Lease(nil), leases...), nil
			},
			Changed: func(context.Context) {
				once.Do(func() { close(firstApplied) })
			},
			Every: time.Hour,
			Logf:  t.Logf,
		}
	})
	select {
	case <-firstApplied:
	case <-time.After(5 * time.Second):
		t.Fatal("initial lease sync did not complete")
	}
	rotate := func(token string) {
		t.Helper()
		mu.Lock()
		leases = []devboxsecrets.Lease{
			{Provider: "antigravity", Login: "a@example.com", File: []byte(`{"access_token":"` + token + `"}`)},
		}
		mu.Unlock()
		if err := c.Leases.SyncOnce(t.Context()); err != nil {
			t.Fatalf("rotate lease sync: %v", err)
		}
	}
	return c, dir, rotate
}

func TestFortyIdleAntigravityAgentsLazyReloadOnMessage(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	agents := make([]map[string]any, 0, 41)
	for i := range 40 {
		agents = append(agents, map[string]any{
			"id":          fmt.Sprintf("agy-%02d", i),
			"workspaceId": "w1",
			"provider":    "antigravity",
			"status":      "idle",
		})
	}
	agents = append(agents, map[string]any{
		"id":          "claude-00",
		"workspaceId": "w1",
		"provider":    "claude",
		"status":      "idle",
	})
	d.SetAgents(agents...)

	c, dir, rotate := leasedAntigravityClient(t, d, "tok-1")
	eventually(t, c.Watcher, "41 agents", func(s PaseoStatus) bool { return len(s.Agents) == 41 })

	// Lease rotation must NOT eagerly reload any of the 40 idle Antigravity agents.
	rotate("tok-2")
	if got := d.Requests("refresh_agent_request"); len(got) != 0 {
		t.Fatalf("after rotation with 40 idle agents: refresh_agent_request = %d, want 0", len(got))
	}

	// Messaging a single idle Antigravity agent lazily reloads ONLY that agent before send_message.
	if _, err := execute(t, c.Watcher, SendMessageKind, `{"agentId":"agy-17","text":"pick up work"}`); err != nil {
		t.Fatalf("send_message failed: %v", err)
	}
	refreshes := d.Requests("refresh_agent_request")
	if len(refreshes) != 1 || refreshes[0]["agentId"] != "agy-17" {
		t.Fatalf("refresh_agent_request = %v, want exactly 1 refresh for agy-17", refreshes)
	}
	msgs := d.Requests("send_agent_message_request")
	if len(msgs) != 1 || msgs[0]["agentId"] != "agy-17" {
		t.Fatalf("send_agent_message_request = %v, want agy-17", msgs)
	}
	if reqSeq(t, refreshes[0]) >= reqSeq(t, msgs[0]) {
		t.Fatalf("refresh_agent_request (%v) must precede send_agent_message_request (%v)", refreshes[0]["requestId"], msgs[0]["requestId"])
	}
	if b, err := os.ReadFile(filepath.Join(dir.Path, devboxsecrets.AntigravityFile)); err != nil || !strings.Contains(string(b), "tok-2") {
		t.Fatalf("lease file on disk = %q err=%v, want tok-2", b, err)
	}

	// Messaging an idle Claude agent after Antigravity rotation triggers no reload.
	if _, err := execute(t, c.Watcher, SendMessageKind, `{"agentId":"claude-00","text":"hello"}`); err != nil {
		t.Fatalf("claude send_message failed: %v", err)
	}
	if got := d.Requests("refresh_agent_request"); len(got) != 1 {
		t.Fatalf("after claude message: refresh_agent_request = %d, want 1", len(got))
	}
}

func TestAntigravityIdleToRunningBetweenRotationAndReload(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	d.SetAgents(
		map[string]any{"id": "agy-live", "workspaceId": "w1", "provider": "antigravity", "status": "idle"},
		map[string]any{"id": "agy-stale-cache", "workspaceId": "w1", "provider": "antigravity", "status": "idle"},
	)
	c, _, rotate := leasedAntigravityClient(t, d, "tok-1")
	eventually(t, c.Watcher, "2 agents", func(s PaseoStatus) bool { return len(s.Agents) == 2 })

	// Lease rotates while both agents are idle: 0 reloads on rotation.
	rotate("tok-2")
	if got := d.Requests("refresh_agent_request"); len(got) != 0 {
		t.Fatalf("on rotation: refresh_agent_request = %d, want 0", len(got))
	}

	// Case 1: agy-live transitions to running (notified via agent_update) before a steer message.
	d.MoveAgent("agy-live", "running")
	eventually(t, c.Watcher, "agy-live running", func(s PaseoStatus) bool {
		for _, a := range s.Agents {
			if a.ID == "agy-live" {
				return a.Status == "running"
			}
		}
		return false
	})
	if _, err := execute(t, c.Watcher, SendMessageKind, `{"agentId":"agy-live","text":"steer"}`); err != nil {
		t.Fatalf("steer agy-live failed: %v", err)
	}
	if got := d.Requests("refresh_agent_request"); len(got) != 0 {
		t.Fatalf("reloaded running agent agy-live: %v", got)
	}
	// Turn finishes cleanly.
	d.MoveAgent("agy-live", "idle")
	if st := d.AgentStatus("agy-live"); st != "idle" {
		t.Fatalf("agy-live final status = %q, want idle", st)
	}

	// Case 2: agy-stale-cache starts running on the daemon WITHOUT an agent_update push yet
	// (watcher's cached snapshot still says idle). Delivery must check live daemon state and
	// still perform 0 reloads so the live turn is never killed.
	d.SetAgents(
		map[string]any{"id": "agy-live", "workspaceId": "w1", "provider": "antigravity", "status": "idle"},
		map[string]any{"id": "agy-stale-cache", "workspaceId": "w1", "provider": "antigravity", "status": "running"},
	)
	if _, err := execute(t, c.Watcher, SendMessageKind, `{"agentId":"agy-stale-cache","text":"steer"}`); err != nil {
		t.Fatalf("steer agy-stale-cache failed: %v", err)
	}
	if got := d.Requests("refresh_agent_request"); len(got) != 0 {
		t.Fatalf("reloaded agent that turned running before reload: %v", got)
	}
	d.MoveAgent("agy-stale-cache", "idle")
	if st := d.AgentStatus("agy-stale-cache"); st != "idle" {
		t.Fatalf("agy-stale-cache final status = %q, want idle", st)
	}
}

// A turn that has ended on the daemon, when the update saying so has not reached the watcher yet: the
// next message still reloads the agent after a rotation, or its turn would start on the old lease.
func TestAntigravityMessageRightAfterATurnEndsStillReloads(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	agent := func(status string) map[string]any {
		return map[string]any{"id": "agy-ended", "workspaceId": "w1", "provider": "antigravity", "status": status}
	}
	d.SetAgents(agent("running"))
	c, _, rotate := leasedAntigravityClient(t, d, "tok-1")
	eventually(t, c.Watcher, "agy-ended running", func(s PaseoStatus) bool {
		return len(s.Agents) == 1 && s.Agents[0].Status == "running"
	})
	rotate("tok-2")
	d.SetAgents(agent("idle")) // pushes no update
	if _, err := execute(t, c.Watcher, SendMessageKind, `{"agentId":"agy-ended","text":"next"}`); err != nil {
		t.Fatal(err)
	}
	if got := d.Requests("refresh_agent_request"); len(got) != 1 {
		t.Fatalf("refreshes = %v, want 1: the agent is idle on the daemon and its lease is old", got)
	}
}

func TestAntigravityIdleAcrossRotationAnswersNextMessageAndErroredRecovers(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	d.SetAgents(
		map[string]any{"id": "agy-idle", "workspaceId": "w1", "provider": "antigravity", "status": "idle"},
		map[string]any{"id": "agy-err", "workspaceId": "w1", "provider": "antigravity", "status": "error"},
	)
	c, dir, rotate := leasedAntigravityClient(t, d, "tok-1")
	eventually(t, c.Watcher, "2 agents", func(s PaseoStatus) bool { return len(s.Agents) == 2 })

	// finishTurn ends agy-idle's turn once the watcher has seen it running. Its update comes after the
	// message's answer, so until then the watcher still has the idle from before the turn.
	finishTurn := func() {
		t.Helper()
		for _, status := range []string{"running", "idle"} {
			if status == "idle" {
				d.MoveAgent("agy-idle", "idle")
			}
			eventually(t, c.Watcher, "agy-idle "+status, func(s PaseoStatus) bool {
				return slices.ContainsFunc(s.Agents, func(a Agent) bool { return a.ID == "agy-idle" && a.Status == status })
			})
		}
	}

	// Rotate to tok-2 while agy-idle is idle.
	rotate("tok-2")
	if got := d.Requests("refresh_agent_request"); len(got) != 0 {
		t.Fatalf("on rotation: refresh_agent_request = %d, want 0", len(got))
	}

	// First message to agy-idle reloads once with tok-2 on disk and starts its turn.
	if _, err := execute(t, c.Watcher, SendMessageKind, `{"agentId":"agy-idle","text":"turn 1"}`); err != nil {
		t.Fatalf("turn 1 failed: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(dir.Path, devboxsecrets.AntigravityFile)); err != nil || !strings.Contains(string(b), "tok-2") {
		t.Fatalf("lease file = %q err=%v, want tok-2", b, err)
	}
	if got := d.Requests("refresh_agent_request"); len(got) != 1 || got[0]["agentId"] != "agy-idle" {
		t.Fatalf("after turn 1: refreshes = %v, want 1 for agy-idle", got)
	}
	if st := d.AgentStatus("agy-idle"); st != "running" {
		t.Fatalf("agy-idle status after send = %q, want running", st)
	}

	// Turn finishes; a second message with no new rotation must NOT reload again.
	finishTurn()
	if _, err := execute(t, c.Watcher, SendMessageKind, `{"agentId":"agy-idle","text":"turn 2"}`); err != nil {
		t.Fatalf("turn 2 failed: %v", err)
	}
	if got := d.Requests("refresh_agent_request"); len(got) != 1 {
		t.Fatalf("after turn 2 without rotation: refreshes = %d, want 1", len(got))
	}

	// Another rotation while idle triggers 1 more lazy reload on the next message.
	finishTurn()
	rotate("tok-3")
	if got := d.Requests("refresh_agent_request"); len(got) != 1 {
		t.Fatalf("immediately after second rotation: refreshes = %d, want 1", len(got))
	}
	if _, err := execute(t, c.Watcher, SendMessageKind, `{"agentId":"agy-idle","text":"turn 3"}`); err != nil {
		t.Fatalf("turn 3 failed: %v", err)
	}
	if got := d.Requests("refresh_agent_request"); len(got) != 2 || got[1]["agentId"] != "agy-idle" {
		t.Fatalf("after turn 3: refreshes = %v, want 2", got)
	}

	// Errored agent agy-err still reloads and recovers when messaged.
	if _, err := execute(t, c.Watcher, SendMessageKind, `{"agentId":"agy-err","text":"recover"}`); err != nil {
		t.Fatalf("recover agy-err failed: %v", err)
	}
	refreshes := d.Requests("refresh_agent_request")
	if len(refreshes) != 3 || refreshes[2]["agentId"] != "agy-err" {
		t.Fatalf("after agy-err recovery: refreshes = %v, want 3 with agy-err", refreshes)
	}
	if st := d.AgentStatus("agy-err"); st != "running" {
		t.Fatalf("agy-err status after recovery = %q, want running", st)
	}
}

func TestAntigravityQueuedMessageReloadsOnlyAfterTurnFinishes(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	d.SetAgents(
		map[string]any{"id": "agy-q", "workspaceId": "w1", "provider": "antigravity", "status": "running"},
	)
	c, _, rotate := leasedAntigravityClient(t, d, "tok-1")
	eventually(t, c.Watcher, "agy-q running", func(s PaseoStatus) bool {
		return len(s.Agents) == 1 && s.Agents[0].Status == "running"
	})

	rotate("tok-2")
	done := make(chan error, 1)
	go func() {
		_, err := execute(t, c.Watcher, SendMessageKind, `{"agentId":"agy-q","text":"queued next","behavior":"queue"}`)
		done <- err
	}()

	select {
	case err := <-done:
		t.Fatalf("queued message returned while agent was still running: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	if got := d.Requests("refresh_agent_request"); len(got) != 0 {
		t.Fatalf("reloaded running agent while queued message waited: %v", got)
	}

	// Finish the active turn: the queued message must now lazily reload and deliver.
	d.MoveAgent("agy-q", "idle")
	if err := <-done; err != nil {
		t.Fatalf("queued send_message failed: %v", err)
	}
	refreshes := d.Requests("refresh_agent_request")
	if len(refreshes) != 1 || refreshes[0]["agentId"] != "agy-q" {
		t.Fatalf("refreshes = %v, want 1 for agy-q", refreshes)
	}
	msgs := d.Requests("send_agent_message_request")
	if len(msgs) != 1 || msgs[0]["agentId"] != "agy-q" {
		t.Fatalf("msgs = %v, want 1 for agy-q", msgs)
	}
	if reqSeq(t, refreshes[0]) >= reqSeq(t, msgs[0]) {
		t.Fatalf("refresh (%v) must precede queued send (%v)", refreshes[0]["requestId"], msgs[0]["requestId"])
	}
}

func TestAntigravityConcurrentSendMessageSerializedPerAgent(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	d.SetAgents(
		map[string]any{"id": "agy-conc", "workspaceId": "w1", "provider": "antigravity", "status": "idle"},
	)
	d.Delay("refresh_agent_request", 60*time.Millisecond)
	c, _, rotate := leasedAntigravityClient(t, d, "tok-1")
	eventually(t, c.Watcher, "agy-conc idle", func(s PaseoStatus) bool { return len(s.Agents) == 1 })

	rotate("tok-2")
	if got := d.Requests("refresh_agent_request"); len(got) != 0 {
		t.Fatalf("on rotation: refresh_agent_request = %d, want 0", len(got))
	}

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for i := range 2 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			cmd := Command{
				ID:   fmt.Sprintf("conc-%d", i),
				Kind: SendMessageKind,
				Args: json.RawMessage(fmt.Sprintf(`{"agentId":"agy-conc","text":"msg %d"}`, i)),
			}
			_, err := c.Watcher.Execute(t.Context(), cmd)
			errs <- err
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent send_message failed: %v", err)
		}
	}

	refreshes := d.Requests("refresh_agent_request")
	if len(refreshes) != 1 {
		t.Fatalf("concurrent send_message refreshes = %d, want 1", len(refreshes))
	}
	msgs := d.Requests("send_agent_message_request")
	if len(msgs) != 2 {
		t.Fatalf("concurrent send_message count = %d, want 2", len(msgs))
	}
	rSeq := reqSeq(t, refreshes[0])
	for _, m := range msgs {
		if rSeq >= reqSeq(t, m) {
			t.Fatalf("refresh (%v) did not precede message (%v)", refreshes[0]["requestId"], m["requestId"])
		}
	}
}

func TestAntigravityBotTurnStartLazyReloadsIdleAgentAfterRotation(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	botsDir := t.TempDir()
	const botID = "00000000-0000-4000-8000-000000000001"
	const turn1 = "00000000-0000-4000-8000-000000000011"
	const turn2 = "00000000-0000-4000-8000-000000000012"
	const turn3 = "00000000-0000-4000-8000-000000000013"
	botDir := filepath.Join(botsDir, botID)
	envHash := botEnvFingerprint(map[string]string{
		botIDEnv:         botID,
		botTurnIDEnv:     turn1,
		botDirEnv:        botDir,
		gitParametersEnv: NoPushToGitHub,
	})
	d.SetAgents(map[string]any{
		"id":          "agy-bot",
		"workspaceId": "w1",
		"cwd":         botDir,
		"provider":    "antigravity",
		"model":       "gemini-4-neon",
		"status":      "idle",
		"labels": map[string]any{
			botLabel:        botID,
			botEnvHashLabel: envHash,
		},
	})
	c, _, rotate := leasedAntigravityClient(t, d, "tok-1")
	c.Watcher.BotsDir = botsDir
	eventually(t, c.Watcher, "agy-bot idle", func(s PaseoStatus) bool { return len(s.Agents) == 1 })

	rotate("tok-2")
	if got := d.Requests("refresh_agent_request"); len(got) != 0 {
		t.Fatalf("on rotation: refreshes = %d, want 0", len(got))
	}

	raw, _ := json.Marshal(BotTurnStartArgs{
		BotID:        botID,
		TurnID:       turn2,
		Provider:     "antigravity",
		Model:        "gemini-4-neon",
		Prompt:       "full prompt",
		TurnPrompt:   "next turn",
		ReuseAgentID: "agy-bot",
	})
	res, err := execute(t, c.Watcher, BotTurnStartKind, string(raw))
	if err != nil {
		t.Fatalf("bot_turn_start failed: %v", err)
	}
	if !res.Reused || res.AgentID != "agy-bot" {
		t.Fatalf("res = %+v, want Reused=true AgentID=agy-bot", res)
	}
	refreshes := d.Requests("refresh_agent_request")
	if len(refreshes) != 1 || refreshes[0]["agentId"] != "agy-bot" {
		t.Fatalf("refreshes = %v, want 1 for agy-bot", refreshes)
	}
	msgs := d.Requests("send_agent_message_request")
	if len(msgs) != 1 || reqSeq(t, refreshes[0]) >= reqSeq(t, msgs[0]) {
		t.Fatalf("refresh must precede bot turn send: refreshes=%v msgs=%v", refreshes, msgs)
	}

	// While agy-bot is running, another rotation + turn delivery must NOT reload it.
	rotate("tok-3")
	raw, _ = json.Marshal(BotTurnStartArgs{
		BotID:        botID,
		TurnID:       turn3,
		Provider:     "antigravity",
		Model:        "gemini-4-neon",
		Prompt:       "full prompt",
		TurnPrompt:   "while running",
		ReuseAgentID: "agy-bot",
	})
	if _, err := execute(t, c.Watcher, BotTurnStartKind, string(raw)); err != nil {
		t.Fatalf("second bot_turn_start failed: %v", err)
	}
	if got := d.Requests("refresh_agent_request"); len(got) != 1 {
		t.Fatalf("reloaded running bot agent: refreshes = %d, want 1", len(got))
	}
}

func TestSendMessageRefreshesErroredLeasedAntigravityAgent(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	d.SetAgents(
		map[string]any{"id": "agy-err", "workspaceId": "w1", "provider": "antigravity", "status": "error"},
	)
	w := watcher(t, d)
	creds := devboxsecrets.Dir{Path: t.TempDir()}
	w.Credentials = &creds
	eventually(t, w, "agents", func(s PaseoStatus) bool { return len(s.Agents) == 1 })

	if _, err := execute(t, w, SendMessageKind, `{"agentId":"agy-err","text":"continue"}`); err != nil {
		t.Fatalf("send_message failed: %v", err)
	}
	refreshes := d.Requests("refresh_agent_request")
	if len(refreshes) != 1 || refreshes[0]["agentId"] != "agy-err" {
		t.Fatalf("refresh_agent_request = %v, want agy-err reloaded before send_message", refreshes)
	}
	msgs := d.Requests("send_agent_message_request")
	if len(msgs) != 1 || msgs[0]["agentId"] != "agy-err" {
		t.Fatalf("send_agent_message_request = %v, want agy-err", msgs)
	}
}

func TestRefreshAgentSkipsBusyAgent(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	d.SetAgents(
		map[string]any{"id": "agy-run", "workspaceId": "w1", "provider": "antigravity", "status": "running"},
		map[string]any{"id": "agy-init", "workspaceId": "w1", "provider": "antigravity", "status": "initializing"},
	)
	w := watcher(t, d)
	eventually(t, w, "2 agents", func(s PaseoStatus) bool { return len(s.Agents) == 2 })

	for _, id := range []string{"agy-run", "agy-init"} {
		res, err := execute(t, w, RefreshAgentKind, fmt.Sprintf(`{"agentId":%q}`, id))
		if err != nil {
			t.Fatalf("refresh_agent(%s) failed: %v", id, err)
		}
		if res.AgentID != id || res.WorkspaceID != "w1" {
			t.Fatalf("refresh_agent(%s) = %+v, want AgentID=%s WorkspaceID=w1", id, res, id)
		}
	}
	if got := d.Requests("refresh_agent_request"); len(got) != 0 {
		t.Fatalf("refresh_agent reloaded busy agent(s): %v", got)
	}
}

func TestAntigravityRestartAfterRotationLazyReloadsOnSendAndBotTurn(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	botsDir := t.TempDir()
	const botID = "00000000-0000-4000-8000-000000000002"
	const turn1 = "00000000-0000-4000-8000-000000000021"
	const turn2 = "00000000-0000-4000-8000-000000000022"
	botDir := filepath.Join(botsDir, botID)
	envHash := botEnvFingerprint(map[string]string{
		botIDEnv:         botID,
		botTurnIDEnv:     turn1,
		botDirEnv:        botDir,
		gitParametersEnv: NoPushToGitHub,
	})
	d.SetAgents(
		map[string]any{"id": "agy-msg", "workspaceId": "w1", "provider": "antigravity", "status": "idle"},
		map[string]any{
			"id":          "agy-bot",
			"workspaceId": "w1",
			"cwd":         botDir,
			"provider":    "antigravity",
			"model":       "gemini-4-neon",
			"status":      "idle",
			"labels": map[string]any{
				botLabel:        botID,
				botEnvHashLabel: envHash,
			},
		},
		map[string]any{"id": "agy-untouched", "workspaceId": "w1", "provider": "antigravity", "status": "idle"},
	)

	c1, dir, rotate := leasedAntigravityClient(t, d, "tok-1")
	eventually(t, c1.Watcher, "3 agents on c1", func(s PaseoStatus) bool { return len(s.Agents) == 3 })
	rotate("tok-2")
	if got := d.Requests("refresh_agent_request"); len(got) != 0 {
		t.Fatalf("on rotation before restart: refreshes = %d, want 0", len(got))
	}

	// Simulate hostclient restart: fresh Client/Watcher/LeaseSync against the same daemon and lease dir.
	synced := make(chan struct{}, 8)
	c2 := hostRig(t, newStreamServer(t), d, func(b *Client) {
		b.Watcher.Credentials = &dir
		b.Watcher.BotsDir = botsDir
		b.Leases = &LeaseSync{
			Dir:   dir,
			Every: time.Hour,
			Logf:  t.Logf,
			Fetch: func(context.Context) ([]devboxsecrets.Lease, error) {
				select {
				case synced <- struct{}{}:
				default:
				}
				return []devboxsecrets.Lease{
					{Provider: "antigravity", Login: "a@example.com", File: []byte(`{"access_token":"tok-2"}`)},
				}, nil
			},
		}
	})
	eventually(t, c2.Watcher, "3 agents on c2", func(s PaseoStatus) bool { return len(s.Agents) == 3 })
	select {
	case <-synced:
	case <-time.After(5 * time.Second):
		t.Fatal("restarted client did not sync leases")
	}
	if err := c2.Leases.SyncOnce(t.Context()); err != nil {
		t.Fatalf("restarted SyncOnce: %v", err)
	}
	if got := d.Requests("refresh_agent_request"); len(got) != 0 {
		t.Fatalf("after restart and unchanged sync: refreshes = %d, want 0", len(got))
	}

	// Delivering send_message to agy-msg reloads ONLY agy-msg once.
	if _, err := execute(t, c2.Watcher, SendMessageKind, `{"agentId":"agy-msg","text":"after restart"}`); err != nil {
		t.Fatalf("send_message after restart failed: %v", err)
	}
	refreshes := d.Requests("refresh_agent_request")
	if len(refreshes) != 1 || refreshes[0]["agentId"] != "agy-msg" {
		t.Fatalf("after send_message: refreshes = %v, want 1 for agy-msg", refreshes)
	}

	// A second message to agy-msg after its turn finishes needs 0 additional reloads.
	d.MoveAgent("agy-msg", "idle")
	eventually(t, c2.Watcher, "agy-msg idle", func(s PaseoStatus) bool {
		for _, a := range s.Agents {
			if a.ID == "agy-msg" {
				return a.Status == "idle"
			}
		}
		return false
	})
	if _, err := execute(t, c2.Watcher, SendMessageKind, `{"agentId":"agy-msg","text":"second turn"}`); err != nil {
		t.Fatalf("second send_message failed: %v", err)
	}
	if got := d.Requests("refresh_agent_request"); len(got) != 1 {
		t.Fatalf("after second send_message: refreshes = %d, want 1", len(got))
	}

	// Delivering bot_turn_start reusing agy-bot reloads ONLY agy-bot once; agy-untouched stays at 0.
	raw, _ := json.Marshal(BotTurnStartArgs{
		BotID:        botID,
		TurnID:       turn2,
		Provider:     "antigravity",
		Model:        "gemini-4-neon",
		Prompt:       "full prompt",
		TurnPrompt:   "after restart",
		ReuseAgentID: "agy-bot",
	})
	res, err := execute(t, c2.Watcher, BotTurnStartKind, string(raw))
	if err != nil {
		t.Fatalf("bot_turn_start after restart failed: %v", err)
	}
	if !res.Reused || res.AgentID != "agy-bot" {
		t.Fatalf("bot_turn_start res = %+v, want Reused=true AgentID=agy-bot", res)
	}
	refreshes = d.Requests("refresh_agent_request")
	if len(refreshes) != 2 || refreshes[1]["agentId"] != "agy-bot" {
		t.Fatalf("after bot_turn_start: refreshes = %v, want 2 (agy-msg, agy-bot)", refreshes)
	}
}
