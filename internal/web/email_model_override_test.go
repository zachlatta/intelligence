package web

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

func multiModelReport() hostclient.Report {
	r := wfReport()
	r.Paseo.Providers = []hostclient.Provider{
		{
			Name: "antigravity", Available: true,
			Models: []hostclient.Model{
				{ID: "gemini-4-neon", Label: "Gemini 4 Neon", Default: true, Thinking: []string{"low", "medium", "high"}, DefaultThinking: "medium"},
				{ID: "claude-opus-5-5", Label: "Claude Opus 5.5", Thinking: []string{"low", "medium", "high"}, DefaultThinking: "medium"},
			},
		},
		{
			Name: "claude", Available: true,
			Models: []hostclient.Model{
				{ID: "claude-opus-5-5", Label: "Opus 5.5", Default: true, Thinking: []string{"low", "medium", "high"}, DefaultThinking: "medium"},
				{ID: "claude-sonnet-5-5", Label: "Sonnet 5.5", Thinking: []string{"low", "medium", "high"}, DefaultThinking: "medium"},
			},
		},
		{
			Name: "codex", Available: true,
			Models: []hostclient.Model{
				{ID: "gpt-6.2-sol", Label: "GPT-6.2-Sol", Default: true, Thinking: []string{"medium", "high"}, DefaultThinking: "medium"},
			},
		},
	}
	return r
}

func antigravityEmailWorkflow(t *testing.T, h http.Handler) string {
	t.Helper()
	d := workflow.Starting
	d.Host = "host-1"
	d.Trigger = workflow.TriggerEmail
	d.Email = &workflow.EmailFilter{From: []string{"christina@example.com"}, Replies: workflow.RepliesToRun}
	d.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	d.Orchestrator.Provider = "antigravity"
	d.Orchestrator.Model = "gemini-4-neon"
	d.Orchestrator.Thinking = ""
	return createWorkflow(t, h, d)
}

func finishEmailRun(t *testing.T, h *testServer, b *rawHost, key, run string) {
	t.Helper()
	answerBody := `{"channel":"email","messageId":"answer-1","threadId":"thread-1","checked":true}`
	if rec := call(t, anon(h), http.MethodPost, "/api/workflow-runs/"+run+"/answers", answerBody, map[string]string{"Authorization": "Bearer " + key}); rec.Code != http.StatusOK {
		t.Fatalf("answer: %d %s", rec.Code, rec.Body)
	}
	if code, msg := move(t, h, key, run, map[string]string{"move": "done", "summary": "Initial answer sent"}); code != http.StatusOK {
		t.Fatalf("done: %d %s", code, msg)
	}
	cleanup := b.command()
	succeed(t, b, cleanup, `{"workspaceId":"ws-1"}`)
}

func TestEmailFollowUpModelOverride(t *testing.T) {
	t.Parallel()
	h, fake := emailServer(t)
	sendReport(t, h, multiModelReport())
	b := openStream(t, h, "host-1")
	key := keyOf(t, h, "host-1")
	antigravityEmailWorkflow(t, h)
	connectGmail(t, h, fake)

	fake.Add(mailMsg("init-1", "thread-1", "christina@example.com", "Question", "Please calculate the total."))
	run1 := continuityDecided(t, h, "init-1")["run_id"].(string)
	cmd1 := b.command()
	if cmd1.Kind != hostclient.CreateWorkspaceKind {
		t.Fatalf("initial command = %s, want create_workspace", cmd1.Kind)
	}
	succeed(t, b, cmd1, `{"workspaceId":"ws-1","agentId":"ag-antigravity-1"}`)
	finishEmailRun(t, h, b, key, run1)

	sent := mailMsg("sent-1", "thread-1", "bot@example.com", "Re: Question", "Total is $42.03")
	sent.LabelIDs = []string{"SENT"}
	fake.Add(sent)

	// Follow-up names "opus": must cold-start on claude/claude-opus-5-5 instead of resuming antigravity.
	fake.Add(mailMsg("follow-1", "thread-1", "christina@example.com", "Re: Question", "Use opus to do it"))
	run2 := continuityDecided(t, h, "follow-1")["run_id"].(string)
	if run2 == run1 {
		t.Fatalf("expected new continuation run, got same run %s", run1)
	}

	cmd2 := b.command()
	if cmd2.Kind != hostclient.CreateWorkspaceKind {
		t.Fatalf("follow-up command = %s, want create_workspace (cold start, not continue_email)", cmd2.Kind)
	}
	var ws hostclient.CreateWorkspaceArgs
	if err := json.Unmarshal(cmd2.Args, &ws); err != nil {
		t.Fatal(err)
	}
	if ws.Agent == nil {
		t.Fatal("create_workspace missing agent")
	}
	if ws.Agent.Provider != "claude" || ws.Agent.Model != "claude-opus-5-5" {
		t.Fatalf("orchestrator = %s/%s, want claude/claude-opus-5-5", ws.Agent.Provider, ws.Agent.Model)
	}
	if !strings.Contains(ws.Agent.Prompt, "Total is $42.03") {
		t.Fatalf("cold-start prompt missing earlier thread context: %s", ws.Agent.Prompt)
	}

	// Verify model_override and email_cold_start events recorded.
	_, ev := sqlPost(t, h, q("SELECT kind, text, continued_run_id::text FROM workflow_run_events WHERE run_id='"+run2+"' AND kind IN ('model_override','email_cold_start') ORDER BY kind"))
	if len(ev.Rows) != 2 {
		t.Fatalf("events = %+v, want email_cold_start and model_override", ev.Rows)
	}
	var overrideText string
	for _, row := range ev.Rows {
		if row[0] == "model_override" {
			overrideText = row[1].(string)
			if row[2] != run1 {
				t.Fatalf("model_override continued_run_id = %v, want %s", row[2], run1)
			}
		}
	}
	if !strings.Contains(strings.ToLower(overrideText), "opus") || !strings.Contains(overrideText, "claude/claude-opus-5-5") {
		t.Fatalf("model_override text = %q, want matched word and claude/claude-opus-5-5", overrideText)
	}

	// Verify run page renders the model_override event.
	page := get(t, h, "/workflow-runs/"+run2, nil)
	if page.Code != http.StatusOK {
		t.Fatalf("GET /workflow-runs/%s = %d", run2, page.Code)
	}
	if !strings.Contains(page.Body.String(), "claude/claude-opus-5-5") {
		t.Fatalf("run page missing model_override event text")
	}
}

func TestEmailFollowUpQuotedReplyDoesNotTriggerModelOverride(t *testing.T) {
	t.Parallel()
	h, fake := emailServer(t)
	sendReport(t, h, multiModelReport())
	b := openStream(t, h, "host-1")
	key := keyOf(t, h, "host-1")
	antigravityEmailWorkflow(t, h)
	connectGmail(t, h, fake)

	fake.Add(mailMsg("init-1", "thread-1", "christina@example.com", "Question", "Please calculate."))
	run1 := continuityDecided(t, h, "init-1")["run_id"].(string)
	succeed(t, b, b.command(), `{"workspaceId":"ws-1","agentId":"ag-antigravity-1"}`)
	finishEmailRun(t, h, b, key, run1)

	sent := mailMsg("sent-1", "thread-1", "bot@example.com", "Re: Question", "Done.")
	sent.LabelIDs = []string{"SENT"}
	fake.Add(sent)

	// Quoted reply mentions "opus", new body does not -> must resume old orchestrator.
	quotedBody := "Can you double check the tax?\n\nOn Mon, Dec 10, 2026 at 10:00 AM Christina wrote:\n> thanks, opus is great"
	fake.Add(mailMsg("follow-1", "thread-1", "christina@example.com", "Re: Question", quotedBody))
	run2 := continuityDecided(t, h, "follow-1")["run_id"].(string)

	cmd2 := b.command()
	if cmd2.Kind != hostclient.ContinueEmailKind {
		t.Fatalf("follow-up with quoted opus = %s, want continue_email (resume)", cmd2.Kind)
	}
	_, ev := sqlPost(t, h, q("SELECT count(*) FROM workflow_run_events WHERE run_id='"+run2+"' AND kind='model_override'"))
	if len(ev.Rows) != 1 || ev.Rows[0][0].(float64) != 0 {
		t.Fatalf("expected no model_override event for quoted reply, got %+v", ev.Rows)
	}
}

func TestEmailFollowUpModelOverrideFallbacks(t *testing.T) {
	t.Parallel()

	t.Run("unknown model falls back to resume", func(t *testing.T) {
		t.Parallel()
		h, fake := emailServer(t)
		sendReport(t, h, multiModelReport())
		b := openStream(t, h, "host-1")
		key := keyOf(t, h, "host-1")
		antigravityEmailWorkflow(t, h)
		connectGmail(t, h, fake)

		fake.Add(mailMsg("init-1", "thread-1", "christina@example.com", "Question", "Calculate."))
		run1 := continuityDecided(t, h, "init-1")["run_id"].(string)
		succeed(t, b, b.command(), `{"workspaceId":"ws-1","agentId":"ag-1"}`)
		finishEmailRun(t, h, b, key, run1)

		fake.Add(mailMsg("follow-1", "thread-1", "christina@example.com", "Re: Question", "Use llama to check again"))
		run2 := continuityDecided(t, h, "follow-1")["run_id"].(string)
		cmd2 := b.command()
		if cmd2.Kind != hostclient.ContinueEmailKind {
			t.Fatalf("unknown model command = %s, want continue_email fallback", cmd2.Kind)
		}
		_, ev := sqlPost(t, h, q("SELECT text FROM workflow_run_events WHERE run_id='"+run2+"' AND kind='model_override'"))
		if len(ev.Rows) != 1 {
			t.Fatalf("expected 1 model_override fallback event, got %+v", ev.Rows)
		}
		if txt := strings.ToLower(ev.Rows[0][0].(string)); !strings.Contains(txt, "llama") || !strings.Contains(txt, "resum") {
			t.Fatalf("fallback text = %q", txt)
		}
	})

	t.Run("out of quota model falls back to resume", func(t *testing.T) {
		t.Parallel()
		h, fake := emailServer(t)
		sendReport(t, h, multiModelReport())
		b := openStream(t, h, "host-1")
		key := keyOf(t, h, "host-1")
		antigravityEmailWorkflow(t, h)
		connectGmail(t, h, fake)

		// Exhaust claude quota on host-1 via usage_active + usage_readings.
		now := time.Now().UTC()
		for _, q := range []struct {
			sql  string
			args []any
		}{
			{`INSERT INTO usage_accounts (provider, account, label, plan, first_seen, last_seen) VALUES ('claude', 'acct@example.com', 'Claude', 'max', $1, $1)`, []any{now}},
			{`INSERT INTO usage_sources (host, provider, account, ok, observed_at, received_at) VALUES ('host-1', 'claude', 'acct@example.com', true, $1, $1)`, []any{now}},
			{`INSERT INTO usage_active (host, provider, account, since, until) VALUES ('host-1', 'claude', 'acct@example.com', $1, $1)`, []any{now}},
			{`INSERT INTO usage_readings (provider, account, window_id, window_seconds, used_pct, resets_at, first_observed, last_observed) VALUES ('claude', 'acct@example.com', '5h', 18000, 98, $2, $1, $1)`, []any{now, now.Add(2 * time.Hour)}},
		} {
			if _, err := h.d.Owner.Exec(t.Context(), q.sql, q.args...); err != nil {
				t.Fatal(err)
			}
		}

		fake.Add(mailMsg("init-1", "thread-1", "christina@example.com", "Question", "Calculate."))
		run1 := continuityDecided(t, h, "init-1")["run_id"].(string)
		succeed(t, b, b.command(), `{"workspaceId":"ws-1","agentId":"ag-1"}`)
		finishEmailRun(t, h, b, key, run1)

		fake.Add(mailMsg("follow-1", "thread-1", "christina@example.com", "Re: Question", "Use sonnet to check again"))
		run2 := continuityDecided(t, h, "follow-1")["run_id"].(string)
		cmd2 := b.command()
		if cmd2.Kind != hostclient.ContinueEmailKind {
			t.Fatalf("out-of-quota command = %s, want continue_email fallback", cmd2.Kind)
		}
		_, ev := sqlPost(t, h, q("SELECT text FROM workflow_run_events WHERE run_id='"+run2+"' AND kind='model_override'"))
		if len(ev.Rows) != 1 {
			t.Fatalf("expected 1 model_override fallback event, got %+v", ev.Rows)
		}
		if txt := strings.ToLower(ev.Rows[0][0].(string)); !strings.Contains(txt, "quota") || !strings.Contains(txt, "resum") {
			t.Fatalf("fallback text = %q", txt)
		}
	})

	t.Run("disabled provider falls back to resume", func(t *testing.T) {
		t.Parallel()
		h, fake := emailServer(t)
		sendReport(t, h, multiModelReport())
		b := openStream(t, h, "host-1")
		key := keyOf(t, h, "host-1")
		antigravityEmailWorkflow(t, h)
		connectGmail(t, h, fake)

		if _, err := h.d.Owner.Exec(t.Context(), `INSERT INTO settings (scope, key, value) VALUES ('provider', 'muse', '{"enabled": false}') ON CONFLICT (account_id, scope, key) DO UPDATE SET value = excluded.value`); err != nil {
			t.Fatal(err)
		}

		fake.Add(mailMsg("init-1", "thread-1", "christina@example.com", "Question", "Calculate."))
		run1 := continuityDecided(t, h, "init-1")["run_id"].(string)
		succeed(t, b, b.command(), `{"workspaceId":"ws-1","agentId":"ag-1"}`)
		finishEmailRun(t, h, b, key, run1)

		fake.Add(mailMsg("follow-1", "thread-1", "christina@example.com", "Re: Question", "Use muse to check again"))
		run2 := continuityDecided(t, h, "follow-1")["run_id"].(string)
		cmd2 := b.command()
		if cmd2.Kind != hostclient.ContinueEmailKind {
			t.Fatalf("disabled provider command = %s, want continue_email fallback", cmd2.Kind)
		}
		_, ev := sqlPost(t, h, q("SELECT text FROM workflow_run_events WHERE run_id='"+run2+"' AND kind='model_override'"))
		if len(ev.Rows) != 1 {
			t.Fatalf("expected 1 model_override fallback event, got %+v", ev.Rows)
		}
		if txt := strings.ToLower(ev.Rows[0][0].(string)); !strings.Contains(txt, "disabled") || !strings.Contains(txt, "resum") {
			t.Fatalf("fallback text = %q", txt)
		}
	})
}

func TestManualFollowUpAPIAndModelPicker(t *testing.T) {
	t.Parallel()
	h, fake := emailServer(t)
	sendReport(t, h, multiModelReport())
	b := openStream(t, h, "host-1")
	key := keyOf(t, h, "host-1")
	antigravityEmailWorkflow(t, h)
	connectGmail(t, h, fake)

	fake.Add(mailMsg("init-1", "thread-1", "christina@example.com", "Question", "Please calculate."))
	run1 := continuityDecided(t, h, "init-1")["run_id"].(string)
	succeed(t, b, b.command(), `{"workspaceId":"ws-1","agentId":"ag-1"}`)
	finishEmailRun(t, h, b, key, run1)

	// Finished run page shows follow-up composer with model picker.
	page := get(t, h, "/workflow-runs/"+run1, nil)
	if page.Code != http.StatusOK {
		t.Fatalf("GET /workflow-runs/%s = %d", run1, page.Code)
	}
	body := page.Body.String()
	if !strings.Contains(body, `id="follow-up-model"`) || !strings.Contains(body, `claude/claude-opus-5-5`) {
		t.Fatalf("finished run page missing follow-up model picker")
	}

	// POST /api/workflow-runs/{id}/follow-up with explicit model override.
	rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+run1+"/follow-up",
		`{"text":"Double check the numbers","provider":"claude","model":"claude-opus-5-5"}`, sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST follow-up = %d %s, want 201", rec.Code, rec.Body)
	}
	var resp struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || resp.ID == "" {
		t.Fatalf("follow-up response = %s", rec.Body)
	}

	cmd := b.command()
	if cmd.Kind != hostclient.CreateWorkspaceKind {
		t.Fatalf("manual follow-up command = %s, want create_workspace", cmd.Kind)
	}
	var ws hostclient.CreateWorkspaceArgs
	if err := json.Unmarshal(cmd.Args, &ws); err != nil {
		t.Fatal(err)
	}
	if ws.Agent == nil || ws.Agent.Provider != "claude" || ws.Agent.Model != "claude-opus-5-5" {
		t.Fatalf("manual follow-up agent = %+v, want claude/claude-opus-5-5", ws.Agent)
	}

	_, ev := sqlPost(t, h, q("SELECT text FROM workflow_run_events WHERE run_id='"+resp.ID+"' AND kind='model_override'"))
	if len(ev.Rows) != 1 || !strings.Contains(ev.Rows[0][0].(string), "claude/claude-opus-5-5") {
		t.Fatalf("manual follow-up model_override event = %+v", ev.Rows)
	}
}

func TestRetryPreservesModelOverride(t *testing.T) {
	t.Parallel()
	h, fake := emailServer(t)
	sendReport(t, h, multiModelReport())
	b := openStream(t, h, "host-1")
	key := keyOf(t, h, "host-1")
	antigravityEmailWorkflow(t, h)
	connectGmail(t, h, fake)

	fake.Add(mailMsg("init-1", "thread-1", "christina@example.com", "Question", "Please calculate."))
	run1 := continuityDecided(t, h, "init-1")["run_id"].(string)
	succeed(t, b, b.command(), `{"workspaceId":"ws-1","agentId":"ag-antigravity-1"}`)
	finishEmailRun(t, h, b, key, run1)

	// Follow-up switches to claude/claude-opus-5-5 (medium thinking).
	fake.Add(mailMsg("follow-1", "thread-1", "christina@example.com", "Re: Question", "Use opus to do it"))
	run2 := continuityDecided(t, h, "follow-1")["run_id"].(string)
	cmd2 := b.command()
	succeed(t, b, cmd2, `{"workspaceId":"ws-2","agentId":"ag-claude-2"}`)

	// Fail run2.
	if code, msg := move(t, h, key, run2, map[string]string{"move": "fail", "why": "transient failure"}); code != http.StatusOK {
		t.Fatalf("fail run2: %d %s", code, msg)
	}
	takeStop(t, b)

	// Retry run2 and assert the retry keeps claude/claude-opus-5-5 and thinking "medium".
	rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+run2+"/retry", `{}`, sameOriginFetch)
	if rec.Code != http.StatusCreated && rec.Code != http.StatusOK {
		t.Fatalf("POST retry = %d %s", rec.Code, rec.Body)
	}
	var retryResp struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &retryResp); err != nil || retryResp.ID == "" {
		t.Fatalf("retry response = %s", rec.Body)
	}

	cmd3 := b.command()
	if cmd3.Kind != hostclient.CreateWorkspaceKind {
		t.Fatalf("retry command = %s, want create_workspace", cmd3.Kind)
	}
	var ws hostclient.CreateWorkspaceArgs
	if err := json.Unmarshal(cmd3.Args, &ws); err != nil {
		t.Fatal(err)
	}
	if ws.Agent == nil {
		t.Fatal("retry create_workspace missing agent")
	}
	if ws.Agent.Provider != "claude" || ws.Agent.Model != "claude-opus-5-5" || ws.Agent.Thinking != "medium" {
		t.Fatalf("retry orchestrator = %s/%s (thinking=%q), want claude/claude-opus-5-5 (thinking=\"medium\")",
			ws.Agent.Provider, ws.Agent.Model, ws.Agent.Thinking)
	}

	_, cols := sqlPost(t, h, q("SELECT orchestrator_provider, orchestrator_model, orchestrator_thinking FROM workflow_runs WHERE id='"+retryResp.ID+"'"))
	if len(cols.Rows) != 1 || cols.Rows[0][0] != "claude" || cols.Rows[0][1] != "claude-opus-5-5" || cols.Rows[0][2] != "medium" {
		t.Fatalf("retry workflow_runs override columns = %+v, want [claude claude-opus-5-5 medium]", cols.Rows)
	}
}
