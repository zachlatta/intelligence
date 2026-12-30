package bot

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

func TestDetectProviderErrorShapes(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, provider, text string
	}{
		// Antigravity shapes (from recorded transcripts, in shape only).
		{"antigravity not found", "antigravity", "\n⚠ NOT_FOUND (code 404): Requested entity was not found.\n"},
		{"antigravity unavailable", "antigravity", "\n⚠ Our servers are experiencing high traffic right now, please try again in a minute. (UNAVAILABLE (code 503): No capacity available for model example-model on the server)\n"},
		{"antigravity executor bad gateway", "antigravity", "\n⚠ agent executor error: generating and executing: request failed: Post \"https://api.example.com/v1:streamGenerateContent?alt=sse\": Bad Gateway\n"},
		{"antigravity executor unknown model", "antigravity", "\n⚠ failed to construct executor: unknown model key MODEL_EXAMPLE_1: model not found\n"},
		{"antigravity system auth failed", "antigravity", "[System Error] Antigravity authentication failed. Run `agy` and sign in, then retry."},
		{"antigravity system token expired", "antigravity", `[System Error] agent executor error: generating and executing: request failed: Post "https://api.example.com/v1:streamGenerateContent?alt=sse": oauth2: token expired and refresh token is not set`},
		{"antigravity system unavailable", "antigravity", "[System Error] API error (attempt 1): UNAVAILABLE (code 503): The service is currently unavailable."},
		{"antigravity system quota", "antigravity", "[System Error] Individual quota reached. Please upgrade your subscription to increase your limits. Resets in 1h30m0s."},
		{"antigravity system stream interrupted", "antigravity", "[System Error] The stream was interrupted. Please continue the task you were working on."},
		{"antigravity trailing warning", "antigravity", "Checking the queue now.\n\n⚠ Our servers are experiencing high traffic right now, please try again in a minute. (UNAVAILABLE (code 503): No capacity available for model example-model on the server)\n"},
		// Claude shapes (from recorded transcripts, in shape only).
		{"claude connection lost", "claude", "API Error: Connection lost mid-response. The response above may be incomplete."},
		{"claude sleep mid-response", "claude", "API Error: Your computer went to sleep mid-response. The response above may be incomplete."},
		{"claude overloaded 529", "claude", `API Error: 529 {"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`},
		{"claude auth 401", "claude", `API Error: 401 {"type":"error","error":{"type":"authentication_error","message":"Invalid bearer token"}} · Please run /login`},
		{"claude rate limit 429", "claude", "API Error: 429 Too Many Requests"},
		{"claude server error 500", "claude", "API Error: 500 Internal Server Error"},
		{"claude unavailable 503", "claude", "API Error: 503 Service Unavailable"},
		{"claude cannot connect", "claude", "API Error: Unable to connect to API"},
		{"claude oauth expired", "claude", "Failed to authenticate: OAuth session expired and could not be refreshed"},
		{"claude not logged in", "claude", "Not logged in · Please run /login"},
		{"claude credit balance", "claude", "Credit balance is too low"},
		{"claude prompt too long", "claude", "Prompt is too long"},
		{"claude hit limit", "claude", "You've hit your limit · resets 5pm (UTC)"},
		{"claude system error json", "claude", "[System Error] {\n  \"type\": \"error\",\n  \"error\": {\n    \"type\": \"invalid_request_error\",\n    \"code\": null,\n    \"message\": \"Invalid input\"\n  },\n  \"status\": 400\n}"},
		// Codex shapes (from recorded transcripts, in shape only).
		{"codex unexpected 429", "codex", "unexpected status 429 Too Many Requests: Rate limit reached"},
		{"codex stream error 503", "codex", "stream error: unexpected status 503 Service Unavailable: upstream unavailable"},
		{"codex stream disconnected", "codex", "stream disconnected before completion: connection reset by peer"},
		{"codex token refresh", "codex", "Your access token could not be refreshed because your refresh token was already used. Please log out and sign in again."},
		{"codex usage limit", "codex", "You've hit your usage limit. Try again later."},
		{"codex system error", "codex", "[System Error] unexpected status 500 Internal Server Error"},
	} {
		t.Run(c.name, func(t *testing.T) {
			msg, ok := DetectProviderError(c.provider, c.text)
			if !ok || msg == "" {
				t.Fatalf("DetectProviderError(%q, %q) = (%q, %v); want match", c.provider, c.text, msg, ok)
			}
			if c.name == "antigravity trailing warning" {
				return // it begins as an answer
			}
			text := strings.TrimSpace(c.text)
			for i := range text { // errorBeginnings has every shape
				if _, ok := DetectProviderError(c.provider, text[:i]); i > 0 && !ok && !beginsUnposted(text[:i]) {
					t.Errorf("the beginning %q would be posted", text[:i])
				}
			}
		})
	}
}

func TestDetectProviderErrorIgnoresNormalReplies(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, provider, text string
	}{
		{"talks about 404", "antigravity", "I checked the webhook and got NOT_FOUND (code 404): Requested entity was not found, so I skipped that record."},
		{"talks about api error", "claude", "Earlier the upstream service returned API Error: 503, but the retry succeeded and everything is green."},
		{"warning emoji without provider error", "antigravity", "⚠ Alert: the greenhouse humidity sensor is offline."},
		{"not logged in to website", "claude", "Not logged in to the forum yet, so I read its public page instead."},
		{"quotes system error", "claude", "The test fixture checks `[System Error]` responses and confirms the parser handles them."},
		{"talks about prompt too long", "claude", "Prompt is too long for a single SMS, so I trimmed it to two sentences and sent it."},
		{"talks about rate limit", "codex", "We hit unexpected status 429 on the external calendar API and backed off for 30s."},
		{"antigravity warning about api error rate", "antigravity", "⚠ API error rate on the booking site is 4%, up from 1% yesterday. I opened a ticket."},
		{"claude narrative starting with api error", "claude", "API Error: the lock vendor returned 503 twice overnight. Both locks answer again now."},
		{"claude narrative about refund limit", "claude", "You've hit your limit of 3 guest refunds this month, so I held this one for you."},
		{"codex narrative about phone data usage limit", "codex", "You've hit your usage limit on the phone plan: 48 of 50 GB. Want me to top it up?"},
		{"antigravity warning api error prose", "antigravity", "⚠ API error: the lock vendor returned 503 twice overnight. Both locks answer again now."},
		{"codex phone plan resets in prose", "codex", "You've hit your usage limit on the phone plan: 48 of 50 GB. It resets in 3 days."},
		{"claude could not reach vendor prose", "claude", "API Error: Could not reach the lock vendor overnight, retrying in the morning."},
		{"claude 503 from vendor prose", "claude", "API Error: 503 from the lock vendor twice overnight, both locks answer now."},
		{"long message starting with warning", "antigravity", "⚠ Summary of today's checks:\n" + strings.Repeat("All systems normal and verified. ", 35)},
		{"empty", "claude", "   "},
		{"heartbeat ok", "antigravity", "HEARTBEAT_OK"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if msg, ok := DetectProviderError(c.provider, c.text); ok {
				t.Fatalf("DetectProviderError(%q, %q) = (%q, true); want false", c.provider, c.text, msg)
			}
		})
	}
}

func TestEngineProviderErrorRetriesOnAnotherGroupModel(t *testing.T) {
	t.Parallel()
	checkGroupRetry(t, "NOT_FOUND (code 404): Requested entity was not found.", "NOT_FOUND (code 404)")
}

func TestInvalidPayloadRetriesWithoutEchoingInput(t *testing.T) {
	t.Parallel()
	const invalid = "INVALID_ARGUMENT (code 400): Invalid JSON payload received."
	checkGroupRetry(t, invalid+" Unexpected token. example-fragment", invalid)
}

func checkGroupRetry(t *testing.T, failure, want string) {
	t.Helper()
	f := newEngineFixture(t)
	fg := f.modelGroup(f.ann, "Primary Models", "primary_models_model")
	models := &fakeModels{t: f.t, choices: map[string][]workflow.ModelChoice{
		fg: {
			choice("antigravity", "model-a", "medium"),
			choice("claude", "model-b", "medium"),
		},
	}}
	f.e.Models = models
	b, err := f.s.Create(f.ctx, f.ann, owner, Spec{Slug: "watch", Name: "Watch", ModelGroup: "primary_models_model", BGModelGroup: "primary_models_model"})
	if err != nil {
		t.Fatal(err)
	}
	r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, b.Slug, RoutineSpec{Name: str("Daily check"), Instructions: str("Check status."), Every: str("1h")})
	if err != nil {
		t.Fatal(err)
	}
	f.clock.Add(time.Hour + time.Minute)
	f.pass()
	starts := f.commands(hostclient.BotTurnStartKind)
	if len(starts) != 1 {
		t.Fatalf("starts = %d, want 1", len(starts))
	}
	turn1ID := startArgs(t, starts[0]).TurnID
	f.finish(starts[0].ID, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-1", AgentID: "agent-1"}, "")
	f.agent("agent-1", "idle", 1, "\n⚠ "+failure+"\n")
	f.pass()
	f.clock.Add(15 * time.Second)
	f.pass()

	// Original turn must be failed with the error, never posted as a reply.
	turn1, _ := f.turn(turn1ID)
	if turn1.Status != TurnFailed || turn1.Outcome != "failed" || turn1.Replied || !strings.Contains(turn1.Error, want) || strings.Contains(turn1.Error, "example-fragment") {
		t.Fatalf("turn1 = %+v; want failed with %q and not replied", turn1, want)
	}
	if n := f.count(`SELECT count(*) FROM bot_messages WHERE bot_id = $1 AND role = 'bot'`, b.ID); n != 0 {
		t.Fatalf("posted %d bot messages for provider error; want 0", n)
	}

	// Finish turn1's workspace collect so the lane is free for the retry turn.
	collects := f.commands(hostclient.BotWorkspaceCollectKind)
	if len(collects) != 1 {
		t.Fatalf("collects after turn1 = %d, want 1", len(collects))
	}
	f.finish(collects[0].ID, hostclient.CommandSucceeded, hostclient.CommandResult{BotFiles: &hostclient.BotFilesResult{}}, "")

	// A retry turn must be queued and dispatched on another eligible model from the group.
	f.pass()
	starts = f.commands(hostclient.BotTurnStartKind)
	if len(starts) != 2 {
		t.Fatalf("starts after retry = %d, want 2", len(starts))
	}
	if len(models.asked) < 2 || !slices.Contains(models.asked[1].Exclude, "antigravity/model-a") {
		t.Fatalf("second model request = %+v; want Exclude containing antigravity/model-a", models.asked)
	}
	a2 := startArgs(t, starts[1])
	if a2.Provider != "claude" || a2.Model != "model-b" || a2.ReuseAgentID != "" {
		t.Fatalf("retry start args = %+v; want claude/model-b with fresh agent", a2)
	}
	var retryOf, excludeModel string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT coalesce(retry_of_turn_id::text, ''), exclude_model FROM bot_turns WHERE id = $1`, a2.TurnID).
		Scan(&retryOf, &excludeModel); err != nil || retryOf != turn1ID || excludeModel != "antigravity/model-a" {
		t.Fatalf("retry turn metadata = (%q, %q, %v); want (%q, antigravity/model-a)", retryOf, excludeModel, err, turn1ID)
	}

	// Retry succeeds: reply is posted, routine firing points to the retry turn, no failure alert sent.
	f.finish(starts[1].ID, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-1", AgentID: "agent-2"}, "")
	f.agent("agent-2", "idle", 1, "All clear.")
	f.pass()
	f.clock.Add(15 * time.Second)
	f.pass()
	turn2, _ := f.turn(a2.TurnID)
	if turn2.Status != TurnSucceeded || !turn2.Replied {
		t.Fatalf("turn2 = %+v; want succeeded and replied", turn2)
	}
	var firingTurn string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT turn_id::text FROM bot_routine_firings WHERE routine_id = $1 ORDER BY id DESC LIMIT 1`, r.ID).
		Scan(&firingTurn); err != nil || firingTurn != a2.TurnID {
		t.Fatalf("firing turn_id = %q (%v); want %q", firingTurn, err, a2.TurnID)
	}
	if n := f.count(`SELECT count(*) FROM notification_events WHERE account_id = $1 AND title LIKE '%error%'`, f.ann); n != 0 {
		t.Fatalf("unexpected error notification when retry succeeded: %d", n)
	}
}

func TestEngineProviderErrorDoubleFailureNotifiesOwnerOnce(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	b := f.bot(f.ann, "helper")
	m, err := f.s.PostMessage(f.ctx, f.ann, owner, b.Slug, "", "Check my calendar")
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	starts := f.commands(hostclient.BotTurnStartKind)
	f.finish(starts[0].ID, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-1", AgentID: "agent-1"}, "")
	f.agent("agent-1", "idle", 1, "API Error: Connection lost mid-response. The response above may be incomplete.")
	f.pass()
	f.clock.Add(15 * time.Second)
	f.pass()

	// Finish turn1's workspace collect, then retry turn runs and also ends in a provider error.
	collects := f.commands(hostclient.BotWorkspaceCollectKind)
	f.finish(collects[0].ID, hostclient.CommandSucceeded, hostclient.CommandResult{BotFiles: &hostclient.BotFilesResult{}}, "")
	f.clock.Add(time.Second)
	f.pass()
	starts = f.commands(hostclient.BotTurnStartKind)
	if len(starts) != 2 {
		t.Fatalf("starts = %d, want 2", len(starts))
	}
	retryTurnID := startArgs(t, starts[1]).TurnID
	f.finish(starts[1].ID, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-1", AgentID: "agent-2"}, "")
	f.agent("agent-2", "idle", 1, "API Error: 529 {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"Overloaded\"}}")
	f.pass()
	f.clock.Add(15 * time.Second)
	f.pass()
	f.pass()

	// Must not spawn a 3rd try; neither error is posted as a reply; owner is told once in plain words.
	if n := len(f.commands(hostclient.BotTurnStartKind)); n != 2 {
		t.Fatalf("starts after double failure = %d, want 2 (no 3rd try)", n)
	}
	if n := f.count(`SELECT count(*) FROM bot_messages WHERE bot_id = $1 AND role = 'bot'`, b.ID); n != 0 {
		t.Fatalf("posted %d bot messages on double failure; want 0", n)
	}
	turn1, _ := f.turn(m.TurnID)
	turn2, _ := f.turn(retryTurnID)
	if turn1.Status != TurnFailed || turn2.Status != TurnFailed {
		t.Fatalf("statuses = (%s, %s); want both failed", turn1.Status, turn2.Status)
	}
	var count int
	var body string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT count(*), coalesce(max(body), '') FROM notification_events WHERE account_id = $1 AND kind = 'bot_alert'`, f.ann).
		Scan(&count, &body); err != nil || count != 1 || body == "" {
		t.Fatalf("notifications = (%d, %q, %v); want 1 plain-word alert", count, body, err)
	}
}

func TestFinishContainerProviderErrorFailsAndRetries(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	b := f.bot(f.ann, "boxed")
	m, err := f.s.PostMessage(f.ctx, f.ann, owner, b.Slug, "", "Ping")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.Owner.Exec(f.ctx, `UPDATE bot_turns SET status = 'running', runtime = 'container', host = 'host-1', provider = 'antigravity', model = 'model-a', agent_id = 'agent-c1' WHERE id = $1`, m.TurnID); err != nil {
		t.Fatal(err)
	}
	turn, err := f.s.FinishContainer(f.ctx, f.ann, "host-1", m.TurnID, hostclient.BotContainerFinish{Answer: "\n⚠ NOT_FOUND (code 404): Requested entity was not found.\n"})
	if err != nil {
		t.Fatal(err)
	}
	if turn.Status != TurnFailed || turn.Replied || !strings.Contains(turn.Error, "NOT_FOUND (code 404)") {
		t.Fatalf("container turn = %+v; want failed with NOT_FOUND error and not replied", turn)
	}
	if n := f.count(`SELECT count(*) FROM bot_messages WHERE bot_id = $1 AND role = 'bot'`, b.ID); n != 0 {
		t.Fatalf("posted %d bot messages for container provider error; want 0", n)
	}
	if n := f.count(`SELECT count(*) FROM bot_turns WHERE retry_of_turn_id = $1 AND status = 'queued'`, m.TurnID); n != 1 {
		t.Fatalf("queued retry turns = %d, want 1", n)
	}
}

func TestEngineNormalReplyTalkingAboutErrorSucceeds(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	b := f.bot(f.ann, "helper")
	m, err := f.s.PostMessage(f.ctx, f.ann, owner, b.Slug, "", "What happened to the webhook?")
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	starts := f.commands(hostclient.BotTurnStartKind)
	f.finish(starts[0].ID, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-1", AgentID: "agent-1"}, "")
	reply := "The webhook returned NOT_FOUND (code 404): Requested entity was not found, so I skipped the deleted item."
	f.agent("agent-1", "idle", 1, reply)
	f.pass()
	f.clock.Add(15 * time.Second)
	f.pass()
	turn, _ := f.turn(m.TurnID)
	if turn.Status != TurnSucceeded || !turn.Replied {
		t.Fatalf("turn = %+v; want succeeded and replied", turn)
	}
	var body string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT body FROM bot_messages WHERE turn_id = $1 AND role = 'bot'`, m.TurnID).Scan(&body); err != nil || body != reply {
		t.Fatalf("posted body = %q (%v); want %q", body, err, reply)
	}
}

// M1: An agent that ends in Paseo's "error" status reads the provider error from its transcript,
// records that real error (not "its agent error"), and retries once.
func TestEngineAgentErrorStatusExtractsRealErrorAndRetries(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	fg := f.modelGroup(f.ann, "Primary Models", "primary_models_model")
	models := &fakeModels{t: f.t, choices: map[string][]workflow.ModelChoice{
		fg: {choice("antigravity", "model-a", "medium"), choice("claude", "model-b", "medium")},
	}}
	f.e.Models = models
	b, err := f.s.Create(f.ctx, f.ann, owner, Spec{Slug: "watch", Name: "Watch", ModelGroup: "primary_models_model"})
	if err != nil {
		t.Fatal(err)
	}
	m, err := f.s.PostMessage(f.ctx, f.ann, owner, b.Slug, "", "Check status")
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	starts := f.commands(hostclient.BotTurnStartKind)
	f.finish(starts[0].ID, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-1", AgentID: "agent-1"}, "")
	f.agent("agent-1", "error", 1, "[System Error] API error (attempt 1): UNAVAILABLE (code 503): The service is currently unavailable.")
	f.pass()

	turn1, _ := f.turn(m.TurnID)
	if turn1.Status != TurnFailed || !strings.Contains(turn1.Error, "UNAVAILABLE (code 503)") {
		t.Fatalf("turn1 = %+v; want failed with real UNAVAILABLE (code 503) error", turn1)
	}
	collects := f.commands(hostclient.BotWorkspaceCollectKind)
	f.finish(collects[0].ID, hostclient.CommandSucceeded, hostclient.CommandResult{BotFiles: &hostclient.BotFilesResult{}}, "")
	f.clock.Add(time.Second)
	f.pass()
	starts = f.commands(hostclient.BotTurnStartKind)
	if len(starts) != 2 {
		t.Fatalf("starts = %d, want 2 (retry after agent error status)", len(starts))
	}
	a2 := startArgs(t, starts[1])
	if a2.Provider != "claude" || a2.Model != "model-b" {
		t.Fatalf("retry args = %+v; want claude/model-b", a2)
	}
}

// M1 (container): FinishContainer with agent "error" status extracts the real provider error and retries once.
func TestFinishContainerAgentErrorStatusExtractsRealErrorAndRetries(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	b := f.bot(f.ann, "boxed")
	m, err := f.s.PostMessage(f.ctx, f.ann, owner, b.Slug, "", "Ping")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.Owner.Exec(f.ctx, `UPDATE bot_turns SET status = 'running', runtime = 'container', host = 'host-1', provider = 'antigravity', model = 'model-a', agent_id = 'agent-c1' WHERE id = $1`, m.TurnID); err != nil {
		t.Fatal(err)
	}
	turn, err := f.s.FinishContainer(f.ctx, f.ann, "host-1", m.TurnID, hostclient.BotContainerFinish{Answer: "[System Error] API error (attempt 1): UNAVAILABLE (code 503): The service is currently unavailable.", Error: "its agent error"})
	if err != nil {
		t.Fatal(err)
	}
	if turn.Status != TurnFailed || !strings.Contains(turn.Error, "UNAVAILABLE (code 503)") {
		t.Fatalf("container turn = %+v; want failed with UNAVAILABLE (code 503)", turn)
	}
	if n := f.count(`SELECT count(*) FROM bot_turns WHERE retry_of_turn_id = $1 AND status = 'queued'`, m.TurnID); n != 1 {
		t.Fatalf("queued retry turns = %d, want 1", n)
	}
}

// M2 + M7: A turn that already replied and then hit a provider error still fails with the error,
// retries once, and tells the retry agent that the earlier try failed and already replied.
func TestEngineProviderErrorAfterReplyFailsAndRetriesWithContext(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	b := f.bot(f.ann, "helper")
	m, err := f.s.PostMessage(f.ctx, f.ann, owner, b.Slug, "", "Check the reservation")
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	starts := f.commands(hostclient.BotTurnStartKind)
	f.finish(starts[0].ID, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-1", AgentID: "agent-1"}, "")
	if _, err := f.s.Reply(f.ctx, f.ann, "host-1", m.TurnID, "On it, checking now."); err != nil {
		t.Fatal(err)
	}
	f.agent("agent-1", "idle", 1, "API Error: Connection lost mid-response. The response above may be incomplete.")
	f.pass()
	f.clock.Add(2 * time.Second)
	f.pass()

	turn1, _ := f.turn(m.TurnID)
	if turn1.Status != TurnFailed || !strings.Contains(turn1.Error, "Connection lost mid-response") {
		t.Fatalf("turn1 = %+v; want failed with Connection lost mid-response", turn1)
	}
	collects := f.commands(hostclient.BotWorkspaceCollectKind)
	f.finish(collects[0].ID, hostclient.CommandSucceeded, hostclient.CommandResult{BotFiles: &hostclient.BotFilesResult{}}, "")
	f.clock.Add(time.Second)
	f.pass()
	starts = f.commands(hostclient.BotTurnStartKind)
	if len(starts) != 2 {
		t.Fatalf("starts = %d, want 2", len(starts))
	}
	a2 := startArgs(t, starts[1])
	for _, want := range []string{m.TurnID, "Connection lost mid-response", "already posted a reply", "before taking any external"} {
		if !strings.Contains(a2.TurnPrompt, want) {
			t.Fatalf("retry TurnPrompt lacks %q:\n%s", want, a2.TurnPrompt)
		}
	}
}

// M3: A failed-retry alert that falls in quiet hours is not lost; it is delivered once quiet hours end.
func TestProviderErrorAlertDeliveredAfterQuietHours(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	b := f.bot(f.ann, "helper")
	// Engine fixture starts at noon UTC; set quiet hours 11:00-13:00 UTC.
	if _, err := f.d.Owner.Exec(f.ctx, `UPDATE bots SET quiet_hours = '{"start":"11:00","end":"13:00","tz":"UTC"}'::jsonb WHERE id = $1`, b.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.PostMessage(f.ctx, f.ann, owner, b.Slug, "", "Ping"); err != nil {
		t.Fatal(err)
	}
	f.pass()
	starts := f.commands(hostclient.BotTurnStartKind)
	f.finish(starts[0].ID, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-1", AgentID: "agent-1"}, "")
	f.agent("agent-1", "idle", 1, "API Error: Connection lost mid-response. The response above may be incomplete.")
	f.pass()
	f.clock.Add(15 * time.Second)
	f.pass()
	collects := f.commands(hostclient.BotWorkspaceCollectKind)
	f.finish(collects[0].ID, hostclient.CommandSucceeded, hostclient.CommandResult{BotFiles: &hostclient.BotFilesResult{}}, "")
	f.clock.Add(time.Second)
	f.pass()
	starts = f.commands(hostclient.BotTurnStartKind)
	f.finish(starts[1].ID, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-1", AgentID: "agent-2"}, "")
	f.agent("agent-2", "idle", 1, "API Error: Connection lost mid-response. The response above may be incomplete.")
	f.pass()
	f.clock.Add(15 * time.Second)
	f.pass()

	// Still in quiet hours (10:00:30 UTC): 0 alerts so far.
	if n := f.count(`SELECT count(*) FROM notification_events WHERE account_id = $1 AND kind = 'bot_alert'`, f.ann); n != 0 {
		t.Fatalf("alerts during quiet hours = %d, want 0", n)
	}
	// Advance past quiet hours (11:05 UTC): alert is delivered once.
	f.clock.Add(65 * time.Minute)
	f.pass()
	f.pass()
	if n := f.count(`SELECT count(*) FROM notification_events WHERE account_id = $1 AND kind = 'bot_alert'`, f.ann); n != 1 {
		t.Fatalf("alerts after quiet hours = %d, want 1", n)
	}
}

// M4: A retry that fails via Store.Fail or a non-provider failure (timeout/closed) still alerts
// the owner once with the true reason (never blaming the model provider).
func TestRetryNonProviderFailureAlertsWithTrueReason(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	b := f.bot(f.ann, "helper")
	if _, err := f.s.PostMessage(f.ctx, f.ann, owner, b.Slug, "", "Ping"); err != nil {
		t.Fatal(err)
	}
	f.pass()
	starts := f.commands(hostclient.BotTurnStartKind)
	f.finish(starts[0].ID, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-1", AgentID: "agent-1"}, "")
	f.agent("agent-1", "idle", 1, "API Error: Connection lost mid-response. The response above may be incomplete.")
	f.pass()
	f.clock.Add(15 * time.Second)
	f.pass()
	collects := f.commands(hostclient.BotWorkspaceCollectKind)
	f.finish(collects[0].ID, hostclient.CommandSucceeded, hostclient.CommandResult{BotFiles: &hostclient.BotFilesResult{}}, "")
	f.clock.Add(time.Second)
	f.pass()
	starts = f.commands(hostclient.BotTurnStartKind)
	retryID := startArgs(t, starts[1]).TurnID
	f.finish(starts[1].ID, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-1", AgentID: "agent-2"}, "")

	// Retry fails via Store.Fail with a non-provider error.
	if _, err := f.s.Fail(f.ctx, f.ann, "host-1", retryID, "its agent closed"); err != nil {
		t.Fatal(err)
	}
	var count int
	var body string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT count(*), coalesce(max(body), '') FROM notification_events WHERE account_id = $1 AND kind = 'bot_alert'`, f.ann).
		Scan(&count, &body); err != nil || count != 1 {
		t.Fatalf("alerts = (%d, %q, %v); want 1", count, body, err)
	}
	if !strings.Contains(body, "its agent closed") || strings.Contains(strings.ToLower(body), "model provider") {
		t.Fatalf("alert body = %q; want true reason without blaming model provider", body)
	}
}

// M5: Goals use one unified retry policy — a provider-error retry does not double-count stalls,
// never runs after the goal is paused, alerts once, and does not duplicate when a checkpoint exists.
func TestGoalProviderErrorUnifiedRetryPauseAndCheckpoint(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	b := f.bot(f.ann, "worker")
	g, err := f.s.CreateGoal(f.ctx, f.ann, owner, b.Slug, CreateGoalInput{Title: "Sync report", Objective: "Run report", StallLimit: 1})
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	starts := f.commands(hostclient.BotTurnStartKind)
	if len(starts) != 1 {
		t.Fatalf("starts = %d, want 1", len(starts))
	}
	f.finish(starts[0].ID, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-1", AgentID: "agent-1"}, "")
	f.agent("agent-1", "idle", 1, "API Error: Connection lost mid-response. The response above may be incomplete.")
	f.pass()
	f.clock.Add(15 * time.Second)
	f.pass()

	// After try 1 fails with a provider error, the goal is still active (stall_count not incremented yet) and try 2 is queued.
	var gStatus string
	var stalls int
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT status, stall_count FROM bot_goals WHERE id = $1`, g.ID).Scan(&gStatus, &stalls); err != nil {
		t.Fatal(err)
	}
	if gStatus != GoalActive || stalls != 0 {
		t.Fatalf("after try 1: goal status=%s stalls=%d; want active, 0", gStatus, stalls)
	}
	collects := f.commands(hostclient.BotWorkspaceCollectKind)
	f.finish(collects[0].ID, hostclient.CommandSucceeded, hostclient.CommandResult{BotFiles: &hostclient.BotFilesResult{}}, "")
	f.clock.Add(time.Second)
	f.pass()
	starts = f.commands(hostclient.BotTurnStartKind)
	if len(starts) != 2 {
		t.Fatalf("starts = %d, want 2", len(starts))
	}
	f.finish(starts[1].ID, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-1", AgentID: "agent-2"}, "")
	f.agent("agent-2", "idle", 1, "API Error: Connection lost mid-response. The response above may be incomplete.")
	f.pass()
	f.clock.Add(15 * time.Second)
	f.pass()
	collects = f.commands(hostclient.BotWorkspaceCollectKind)
	f.finish(collects[len(collects)-1].ID, hostclient.CommandSucceeded, hostclient.CommandResult{BotFiles: &hostclient.BotFilesResult{}}, "")
	f.clock.Add(5 * time.Minute)
	f.pass()

	// Goal paused after retry failed, exactly 1 alert total, and no 3rd turn ever started.
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT status FROM bot_goals WHERE id = $1`, g.ID).Scan(&gStatus); err != nil || gStatus != GoalPaused {
		t.Fatalf("after try 2: goal status=%s (%v); want paused", gStatus, err)
	}
	if n := len(f.commands(hostclient.BotTurnStartKind)); n != 2 {
		t.Fatalf("starts after goal pause = %d, want 2", n)
	}
	if n := f.count(`SELECT count(*) FROM notification_events WHERE account_id = $1 AND kind = 'bot_alert'`, f.ann); n != 1 {
		t.Fatalf("goal alerts = %d, want 1", n)
	}

	// Second goal: checkpoint recorded before provider error -> must NOT queue a duplicate retry turn.
	g2, err := f.s.CreateGoal(f.ctx, f.ann, owner, b.Slug, CreateGoalInput{Title: "Checkpoint test", Objective: "Step once"})
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	starts = f.commands(hostclient.BotTurnStartKind)
	t3ID := startArgs(t, starts[len(starts)-1]).TurnID
	f.finish(starts[len(starts)-1].ID, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-1", AgentID: "agent-3"}, "")
	if _, err := f.d.Owner.Exec(f.ctx, `INSERT INTO bot_goal_events (account_id, goal_id, bot_id, turn_id, round, kind, decision, made_progress, reason, summary, created_at)
		VALUES ($1, $2, $3, $4, 1, 'checkpoint', 'continue', true, '', 'did step 1', $5)`, f.ann, g2.ID, b.ID, t3ID, f.clock.Now()); err != nil {
		t.Fatal(err)
	}
	f.agent("agent-3", "idle", 1, "API Error: Connection lost mid-response. The response above may be incomplete.")
	f.pass()
	f.clock.Add(15 * time.Second)
	f.pass()
	if n := f.count(`SELECT count(*) FROM bot_turns WHERE retry_of_turn_id = $1`, t3ID); n != 0 {
		t.Fatalf("checkpointed turn queued %d duplicate retry turns, want 0", n)
	}
}

// M1 (Pass 2): When agent status "error" arrives before the transcript syncs, the engine waits a
// bounded settle window so the real provider error is captured and retried.
func TestEngineAgentErrorWaitsForDelayedTranscript(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	b := f.bot(f.ann, "watch")
	m, err := f.s.PostMessage(f.ctx, f.ann, owner, b.Slug, "", "Check status")
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	starts := f.commands(hostclient.BotTurnStartKind)
	f.finish(starts[0].ID, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-1", AgentID: "agent-1"}, "")
	// Status "error" arrives before transcript entry.
	f.agent("agent-1", "error", 0, "")
	f.pass()
	// Still settling (not prematurely failed as "its agent error").
	if t1, _ := f.turn(m.TurnID); t1.Status != TurnRunning {
		t.Fatalf("turn1 status before settle = %s, want running", t1.Status)
	}
	// Transcript arrives within settle window.
	f.clock.Add(500 * time.Millisecond)
	f.agent("agent-1", "error", 1, "[System Error] API error (attempt 1): UNAVAILABLE (code 503): The service is currently unavailable.")
	f.pass()
	t1, _ := f.turn(m.TurnID)
	if t1.Status != TurnFailed || !strings.Contains(t1.Error, "UNAVAILABLE (code 503)") {
		t.Fatalf("turn1 = %+v; want failed with UNAVAILABLE (code 503)", t1)
	}
	if n := f.count(`SELECT count(*) FROM bot_turns WHERE retry_of_turn_id = $1 AND status = 'queued'`, m.TurnID); n != 1 {
		t.Fatalf("queued retry turns = %d, want 1", n)
	}
}

// M2 (Pass 2): When a bot replies and goes idle, a provider error arriving shortly after within
// the settle window still fails the turn and queues a retry.
func TestEngineReplyThenDelayedProviderError(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	b := f.bot(f.ann, "helper")
	m, err := f.s.PostMessage(f.ctx, f.ann, owner, b.Slug, "", "Check status")
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	starts := f.commands(hostclient.BotTurnStartKind)
	f.finish(starts[0].ID, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-1", AgentID: "agent-1"}, "")
	if _, err := f.s.Reply(f.ctx, f.ann, "host-1", m.TurnID, "On it, checking now."); err != nil {
		t.Fatal(err)
	}
	// Agent goes idle before error transcript entry arrives.
	f.agent("agent-1", "idle", 0, "")
	f.pass()
	if t1, _ := f.turn(m.TurnID); t1.Status != TurnRunning {
		t.Fatalf("turn1 status before settle = %s, want running", t1.Status)
	}
	// Error arrives shortly after, then settle completes.
	f.clock.Add(500 * time.Millisecond)
	f.agent("agent-1", "idle", 1, "API Error: Connection lost mid-response. The response above may be incomplete.")
	f.pass()
	f.clock.Add(time.Second)
	f.pass()
	t1, _ := f.turn(m.TurnID)
	if t1.Status != TurnFailed || !strings.Contains(t1.Error, "Connection lost mid-response") {
		t.Fatalf("turn1 = %+v; want failed with Connection lost mid-response", t1)
	}
	if n := f.count(`SELECT count(*) FROM bot_turns WHERE retry_of_turn_id = $1 AND status = 'queued'`, m.TurnID); n != 1 {
		t.Fatalf("queued retry turns = %d, want 1", n)
	}
}

// M3 (Pass 2): A goal that pauses in quiet hours delivers its pause alert once quiet hours end,
// and never stamps retry_alerted_at when no alert was recorded.
func TestGoalPausedInQuietHoursAlertsAfterQuietHours(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	b := f.bot(f.ann, "worker")
	// Engine fixture starts at noon UTC; quiet hours 11:00-13:00 UTC.
	if _, err := f.d.Owner.Exec(f.ctx, `UPDATE bots SET quiet_hours = '{"start":"11:00","end":"13:00","tz":"UTC"}'::jsonb WHERE id = $1`, b.ID); err != nil {
		t.Fatal(err)
	}
	g, err := f.s.CreateGoal(f.ctx, f.ann, owner, b.Slug, CreateGoalInput{Title: "Sync report", Objective: "Run report", StallLimit: 1})
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	starts := f.commands(hostclient.BotTurnStartKind)
	f.finish(starts[0].ID, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-1", AgentID: "agent-1"}, "")
	f.agent("agent-1", "idle", 1, "API Error: Connection lost mid-response. The response above may be incomplete.")
	f.pass()
	f.clock.Add(2 * time.Second)
	f.pass()
	collects := f.commands(hostclient.BotWorkspaceCollectKind)
	f.finish(collects[0].ID, hostclient.CommandSucceeded, hostclient.CommandResult{BotFiles: &hostclient.BotFilesResult{}}, "")
	f.clock.Add(time.Second)
	f.pass()
	starts = f.commands(hostclient.BotTurnStartKind)
	retryID := startArgs(t, starts[1]).TurnID
	f.finish(starts[1].ID, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-1", AgentID: "agent-2"}, "")
	f.agent("agent-2", "idle", 1, "API Error: Connection lost mid-response. The response above may be incomplete.")
	f.pass()
	f.clock.Add(2 * time.Second)
	f.pass()

	var gStatus string
	var pauseAlerted, retryAlerted *time.Time
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT status, pause_alerted_at FROM bot_goals WHERE id = $1`, g.ID).Scan(&gStatus, &pauseAlerted); err != nil {
		t.Fatal(err)
	}
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT retry_alerted_at FROM bot_turns WHERE id = $1`, retryID).Scan(&retryAlerted); err != nil {
		t.Fatal(err)
	}
	if gStatus != GoalPaused || pauseAlerted != nil || retryAlerted != nil {
		t.Fatalf("during quiet hours: status=%s pauseAlerted=%v retryAlerted=%v; want paused, nil, nil", gStatus, pauseAlerted, retryAlerted)
	}
	if n := f.count(`SELECT count(*) FROM notification_events WHERE account_id = $1 AND kind = 'bot_alert'`, f.ann); n != 0 {
		t.Fatalf("alerts during quiet hours = %d, want 0", n)
	}

	// Advance past quiet hours: 1 goal-paused alert is delivered, and not duplicated.
	f.clock.Add(65 * time.Minute)
	f.pass()
	f.pass()
	if n := f.count(`SELECT count(*) FROM notification_events WHERE account_id = $1 AND kind = 'bot_alert'`, f.ann); n != 1 {
		t.Fatalf("alerts after quiet hours = %d, want 1", n)
	}
}

// M2 (Pass 3): Even when the agent wrote assistant text before replying (making answered=true),
// the engine still waits the 1s settle window so a provider error arriving shortly after idle
// fails the turn and queues a retry.
func TestEngineTextBeforeReplyThenDelayedProviderError(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	b := f.bot(f.ann, "helper")
	m, err := f.s.PostMessage(f.ctx, f.ann, owner, b.Slug, "", "Check status")
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	starts := f.commands(hostclient.BotTurnStartKind)
	f.finish(starts[0].ID, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-1", AgentID: "agent-1"}, "")
	// Assistant text written before replying.
	f.agent("agent-1", "running", 1, "Let me check that for you.")
	if _, err := f.s.Reply(f.ctx, f.ann, "host-1", m.TurnID, "On it, checking now."); err != nil {
		t.Fatal(err)
	}
	// Agent goes idle before the trailing error entry syncs.
	f.agent("agent-1", "idle", 0, "")
	f.pass()
	if t1, _ := f.turn(m.TurnID); t1.Status != TurnRunning {
		t.Fatalf("turn1 status before settle = %s, want running", t1.Status)
	}
	// Error arrives 500ms later, then settle completes.
	f.clock.Add(500 * time.Millisecond)
	f.agent("agent-1", "idle", 2, "API Error: Connection lost mid-response. The response above may be incomplete.")
	f.clock.Add(time.Second)
	f.pass()
	t1, _ := f.turn(m.TurnID)
	if t1.Status != TurnFailed || !strings.Contains(t1.Error, "Connection lost mid-response") {
		t.Fatalf("turn1 = %+v; want failed with Connection lost mid-response", t1)
	}
	if n := f.count(`SELECT count(*) FROM bot_turns WHERE retry_of_turn_id = $1 AND status = 'queued'`, m.TurnID); n != 1 {
		t.Fatalf("queued retry turns = %d, want 1", n)
	}
}
