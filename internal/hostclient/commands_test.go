package hostclient

import (
	"context"
	"encoding/json"
	"errors"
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

func TestAQueuedMessageToAnIdleAgentGoesAtOnce(t *testing.T) {
	t.Parallel()
	d := daemon(t) // a2 is idle
	w := watcher(t, d)
	eventually(t, w, "connected", func(s PaseoStatus) bool { return s.Connected })
	if _, err := execute(t, w, SendMessageKind, `{"agentId":"a2","text":"now","behavior":"queue"}`); err != nil {
		t.Fatal(err)
	}
	if r := d.Requests("send_agent_message_request"); len(r) != 1 || r[0]["activeTurnBehavior"] != "steer" {
		t.Errorf("requests = %v", r)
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

func TestRefreshIdleAntigravityAgentsReloadsOnlyIdleAntigravity(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	d.SetAgents(
		map[string]any{"id": "agy-idle", "workspaceId": "w1", "provider": "antigravity", "status": "idle"},
		map[string]any{"id": "agy-run", "workspaceId": "w1", "provider": "antigravity", "status": "running"},
		map[string]any{"id": "claude-idle", "workspaceId": "w1", "provider": "claude", "status": "idle"},
	)
	w := watcher(t, d)
	eventually(t, w, "agents", func(s PaseoStatus) bool { return len(s.Agents) == 3 })

	w.RefreshIdleAntigravityAgents(t.Context())
	refreshes := d.Requests("refresh_agent_request")
	if len(refreshes) != 1 || refreshes[0]["agentId"] != "agy-idle" {
		t.Fatalf("refresh_agent_request = %v, want only agy-idle", refreshes)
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
