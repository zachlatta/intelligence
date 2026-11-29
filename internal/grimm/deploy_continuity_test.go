package grimm

import (
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

func (r *rig) removeAgent(id string) {
	r.mu.Lock()
	var kept []hostclient.Agent
	for _, a := range r.agents {
		if a.ID != id {
			kept = append(kept, a)
		}
	}
	r.agents = kept
	r.mu.Unlock()
	r.report()
}

func TestManagerResumeOnRestart(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	id, err := r.s.CreateSession(ctx, r.acct, NewSession{Host: "host-1", Repo: "/repo/app"})
	if err != nil {
		t.Fatal(err)
	}
	r.succeed(r.take(hostclient.CreateWorkspaceKind), `{"workspaceId":"ws-1"}`)
	r.reconcile(id)
	r.succeed(r.take(hostclient.CreateAgentKind), `{"agentId":"mgr-1"}`)
	r.reconcile(id)
	r.setAgent("mgr-1", "idle")

	// Human message + directive + worker hire + bus message before restart.
	if _, err := r.s.Post(ctx, r.acct, id, "Remember secret code BLUE-42."); err != nil {
		t.Fatal(err)
	}
	cmd1 := r.take(hostclient.SendMessageKind)
	if cmd1.Args["agentId"] != "mgr-1" {
		t.Fatalf("first message went to %v, want mgr-1", cmd1.Args["agentId"])
	}
	r.succeed(cmd1, `{}`)
	if _, _, err := r.s.AddDirective(ctx, r.acct, id, "Always cite line numbers."); err != nil {
		t.Fatal(err)
	}
	w, err := r.s.HireWorker(ctx, r.acct, id, Hire{Role: "researcher", Name: "athena", Task: "Inspect config"})
	if err != nil {
		t.Fatal(err)
	}
	r.succeed(r.take(hostclient.CreateAgentKind), `{"agentId":"wk-1"}`)
	r.reconcile(id)
	r.setAgent("wk-1", "running")
	r.reconcile(id)

	// Simulate Intelligence server restart: brand new Service pointing at the same DB.
	r.s = &Service{DB: r.d.Owner, Now: r.s.Now}
	r.reconcile(id)

	// Manager must still be epoch 1 with the exact same Paseo agent_id.
	if got := r.one(`SELECT epoch || ':' || agent_id || ':' || status FROM grimm_managers WHERE session_id = $1 ORDER BY epoch DESC LIMIT 1`, id); got != "1:mgr-1:live" {
		t.Fatalf("manager after restart = %v, want 1:mgr-1:live", got)
	}

	// Follow-up human message goes to the same mgr-1.
	if _, err := r.s.Post(ctx, r.acct, id, "What was the secret code?"); err != nil {
		t.Fatal(err)
	}
	cmd2 := r.take(hostclient.SendMessageKind)
	if cmd2.Args["agentId"] != "mgr-1" {
		t.Fatalf("post-restart message went to %v, want mgr-1", cmd2.Args["agentId"])
	}
	r.succeed(cmd2, `{}`)

	// Worker finishes after restart: its result wakes mgr-1 once.
	r.exec(`INSERT INTO transcripts (host, agent_id, epoch, synced_at) VALUES ('host-1', 'wk-1', 'e1', now()) ON CONFLICT DO NOTHING`)
	r.exec(`INSERT INTO transcript_entries (host, agent_id, seq_start, seq_end, item)
		VALUES ('host-1', 'wk-1', 1, 1, '{"type":"assistant_message","text":"Config looks clean."}'::jsonb)`)
	r.setAgent("wk-1", "idle")
	r.reconcile(id)
	r.later(2 * time.Second)
	r.reconcile(id)

	wakeCmd := r.take(hostclient.SendMessageKind)
	if wakeCmd.Args["agentId"] != "mgr-1" {
		t.Fatalf("wakeup went to %v, want mgr-1", wakeCmd.Args["agentId"])
	}
	if !strings.Contains(wakeCmd.Args["text"].(string), "Config looks clean.") {
		t.Fatalf("wakeup text missing worker reply: %v", wakeCmd.Args["text"])
	}
	if got := r.one(`SELECT count(*) FROM grimm_directives WHERE session_id = $1 AND removed_at IS NULL`, id); got != int64(2) {
		t.Fatalf("active directives = %v, want 2", got)
	}
	if got := r.one(`SELECT status FROM grimm_workers WHERE session_id = $1 AND name = $2`, id, w.Name); got != "idle" {
		t.Fatalf("worker status = %v, want idle", got)
	}
}

func TestManagerRefreshWhenParkedAndRebuildWhenGone(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	id, err := r.s.CreateSession(ctx, r.acct, NewSession{Host: "host-1", Repo: "/repo/app"})
	if err != nil {
		t.Fatal(err)
	}
	r.succeed(r.take(hostclient.CreateWorkspaceKind), `{"workspaceId":"ws-1"}`)
	r.reconcile(id)
	r.succeed(r.take(hostclient.CreateAgentKind), `{"agentId":"mgr-1"}`)
	r.reconcile(id)
	r.setAgent("mgr-1", "idle")

	// Seed session history: human message, manager reply, directive, worker, bus message.
	if _, err := r.s.Post(ctx, r.acct, id, "Track deployment alpha-99."); err != nil {
		t.Fatal(err)
	}
	r.succeed(r.take(hostclient.SendMessageKind), `{}`)
	r.exec(`INSERT INTO transcripts (host, agent_id, epoch, synced_at) VALUES ('host-1', 'mgr-1', 'e1', now()) ON CONFLICT DO NOTHING`)
	r.exec(`INSERT INTO transcript_entries (host, agent_id, seq_start, seq_end, item)
		VALUES
		('host-1', 'mgr-1', 1, 1, '{"type":"user_message","text":"warm-up"}'::jsonb),
		('host-1', 'mgr-1', 2, 2, '{"type":"assistant_message","text":"Ready."}'::jsonb),
		('host-1', 'mgr-1', 3, 3, '{"type":"user_message","text":"Track deployment alpha-99."}'::jsonb),
		('host-1', 'mgr-1', 4, 4, '{"type":"assistant_message","text":"Tracking alpha-99 now."}'::jsonb)`)
	if _, _, err := r.s.AddDirective(ctx, r.acct, id, "Keep reports under 5 bullets."); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.HireWorker(ctx, r.acct, id, Hire{Role: "researcher", Name: "athena", Task: "Check alpha-99 logs"}); err != nil {
		t.Fatal(err)
	}
	r.succeed(r.take(hostclient.CreateAgentKind), `{"agentId":"wk-1"}`)
	r.reconcile(id)
	r.setAgent("wk-1", "idle")

	// Case A: Manager is parked/absent from host report past startGrace.
	// Supervisor should enqueue refresh_agent to resume the SAME Paseo agent.
	r.removeAgent("mgr-1")
	r.later(startGrace + 5*time.Second)
	r.reconcile(id)

	ref := r.take(hostclient.RefreshAgentKind)
	if ref.Args["agentId"] != "mgr-1" {
		t.Fatalf("refresh_agent target = %v, want mgr-1", ref.Args["agentId"])
	}
	// Refresh succeeds and mgr-1 reappears: same epoch, same agent_id.
	r.succeed(ref, `{"agentId":"mgr-1"}`)
	r.setAgent("mgr-1", "idle")
	r.reconcile(id)
	if got := r.one(`SELECT epoch || ':' || agent_id || ':' || status FROM grimm_managers WHERE session_id = $1 ORDER BY epoch DESC LIMIT 1`, id); got != "1:mgr-1:live" {
		t.Fatalf("after refresh, manager = %v, want 1:mgr-1:live", got)
	}

	// Case B: Manager disappears permanently (refresh_agent fails with agentGone=true).
	// Supervisor must end epoch 1 and start epoch 2 with rebuilt context.
	r.removeAgent("mgr-1")
	r.reconcile(id)
	ref2 := r.take(hostclient.RefreshAgentKind)
	r.exec(`UPDATE commands SET status = 'failed', result = '{"agentGone":true}', error = 'Agent not found: mgr-1', finished_at = now() WHERE id = $1`, ref2.ID)
	r.reconcile(id)

	create := r.take(hostclient.CreateAgentKind)
	prompt, _ := create.Args["prompt"].(string)
	for _, want := range []string{
		"Rebuilt",
		"Track deployment alpha-99.",
		"Tracking alpha-99 now.",
		"Keep reports under 5 bullets.",
		"athena",
		"Check alpha-99 logs",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("rebuilt manager prompt missing %q\nprompt:\n%s", want, prompt)
		}
	}
	if got := r.one(`SELECT max(epoch) FROM grimm_managers WHERE session_id = $1`, id); got != int32(2) {
		t.Fatalf("max epoch = %v, want 2", got)
	}
}

func TestManagerModelChangeRebuildsContext(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	id, err := r.s.CreateSession(ctx, r.acct, NewSession{Host: "host-1", Repo: "/repo/app"})
	if err != nil {
		t.Fatal(err)
	}
	r.succeed(r.take(hostclient.CreateWorkspaceKind), `{"workspaceId":"ws-1"}`)
	r.reconcile(id)
	r.succeed(r.take(hostclient.CreateAgentKind), `{"agentId":"mgr-1"}`)
	r.reconcile(id)
	r.setAgent("mgr-1", "idle")

	if _, err := r.s.Post(ctx, r.acct, id, "Remember project codename ORION."); err != nil {
		t.Fatal(err)
	}
	r.succeed(r.take(hostclient.SendMessageKind), `{}`)

	// Switch manager model to codex/gpt-6.2-sol (resume across providers is impossible).
	prov, model := "codex", "gpt-6.2-sol"
	if err := r.s.UpdateSession(ctx, r.acct, id, SessionUpdate{ManagerProvider: &prov, ManagerModel: &model}); err != nil {
		t.Fatal(err)
	}
	r.reconcile(id)

	// Old manager should be archived and a new manager created on codex/gpt-6.2-sol with rebuilt context.
	arch := r.take(hostclient.ArchiveAgentKind)
	if arch.Args["agentId"] != "mgr-1" {
		t.Fatalf("archived = %v, want mgr-1", arch.Args["agentId"])
	}
	create := r.take(hostclient.CreateAgentKind)
	if create.Args["provider"] != "codex" || create.Args["model"] != "gpt-6.2-sol" {
		t.Fatalf("new manager = %v/%v, want codex/gpt-6.2-sol", create.Args["provider"], create.Args["model"])
	}
	prompt, _ := create.Args["prompt"].(string)
	if !strings.Contains(prompt, "Remember project codename ORION.") {
		t.Fatalf("rebuilt prompt missing prior human message:\n%s", prompt)
	}
}

func TestPromptUpdateInjectedOnceToExistingSession(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	version := 1
	hash := "prompt-hash-v1"
	r.s.PromptVersion = func() int { return version }
	r.s.PromptHash = func() string { return hash }
	r.s.PromptUpdateNote = func(fromVersion int) string {
		if fromVersion < 2 {
			return "Added ctl attach and --host flag."
		}
		return ""
	}

	id, err := r.s.CreateSession(ctx, r.acct, NewSession{Host: "host-1", Repo: "/repo/app"})
	if err != nil {
		t.Fatal(err)
	}
	r.succeed(r.take(hostclient.CreateWorkspaceKind), `{"workspaceId":"ws-1"}`)
	r.reconcile(id)
	r.succeed(r.take(hostclient.CreateAgentKind), `{"agentId":"mgr-1"}`)
	r.reconcile(id)
	r.setAgent("mgr-1", "idle")
	r.reconcile(id)

	// No update yet on v1.
	if cmds := r.commands(); len(cmds) != 0 {
		t.Fatalf("unexpected commands on same version: %+v", cmds)
	}

	// Deploy v2: existing session gets one "[Grimm update]" note on the SAME manager agent.
	version = 2
	hash = "prompt-hash-v2"
	r.reconcile(id)
	r.later(2 * time.Second)
	r.reconcile(id)

	cmd := r.take(hostclient.SendMessageKind)
	if cmd.Args["agentId"] != "mgr-1" {
		t.Fatalf("update sent to %v, want mgr-1", cmd.Args["agentId"])
	}
	text, _ := cmd.Args["text"].(string)
	if !strings.Contains(text, "[Grimm update]") || !strings.Contains(text, "Grimm was updated: Added ctl attach and --host flag.") {
		t.Fatalf("unexpected update text:\n%s", text)
	}
	r.succeed(cmd, `{}`)

	// Subsequent reconciles and another restart on v2 must NOT re-inject the update.
	r.later(5 * time.Second)
	r.reconcile(id)
	if cmds := r.commands(); len(cmds) != 0 {
		t.Fatalf("update re-injected: %+v", cmds)
	}
}

func TestWakeupAndWorkerBusDeliveryRetryOnRestart(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	id, err := r.s.CreateSession(ctx, r.acct, NewSession{Host: "host-1", Repo: "/repo/app"})
	if err != nil {
		t.Fatal(err)
	}
	r.succeed(r.take(hostclient.CreateWorkspaceKind), `{"workspaceId":"ws-1"}`)
	r.reconcile(id)
	r.succeed(r.take(hostclient.CreateAgentKind), `{"agentId":"mgr-1"}`)
	r.reconcile(id)
	r.setAgent("mgr-1", "idle")

	if _, err := r.s.HireWorker(ctx, r.acct, id, Hire{Role: "researcher", Name: "athena", Task: "Check tests"}); err != nil {
		t.Fatal(err)
	}
	r.succeed(r.take(hostclient.CreateAgentKind), `{"agentId":"wk-1"}`)
	r.reconcile(id)
	r.setAgent("wk-1", "running")
	r.reconcile(id)

	// 1. Worker finishes -> wakeup queued -> flushUpdates sends send_message -> command FAILS during deploy.
	r.exec(`INSERT INTO transcripts (host, agent_id, epoch, synced_at) VALUES ('host-1', 'wk-1', 'e1', now()) ON CONFLICT DO NOTHING`)
	r.exec(`INSERT INTO transcript_entries (host, agent_id, seq_start, seq_end, item)
		VALUES ('host-1', 'wk-1', 1, 1, '{"type":"assistant_message","text":"All 42 tests pass."}'::jsonb)`)
	r.setAgent("wk-1", "idle")
	r.reconcile(id)
	r.later(2 * time.Second)
	r.reconcile(id)

	firstWake := r.take(hostclient.SendMessageKind)
	r.exec(`UPDATE commands SET status = 'failed', error = 'stream dropped during deploy', finished_at = now() WHERE id = $1`, firstWake.ID)

	// Reconcile after restart: wakeup must be retried and delivered once.
	r.reconcile(id)
	r.later(2 * time.Second)
	r.reconcile(id)
	retryWake := r.take(hostclient.SendMessageKind)
	if retryWake.ID == firstWake.ID {
		t.Fatal("expected a new send_message command for retried wakeup")
	}
	if !strings.Contains(retryWake.Args["text"].(string), "All 42 tests pass.") {
		t.Fatalf("retried wakeup missing reply: %v", retryWake.Args["text"])
	}
	r.succeed(retryWake, `{}`)
	r.later(5 * time.Second)
	r.reconcile(id)
	if cmds := r.commands(); len(cmds) != 0 {
		t.Fatalf("wakeup delivered more than once: %+v", cmds)
	}
	// M3: Retried wakeup must appear only ONCE in the thread (no duplicate update row).
	if got := r.one(`SELECT count(*) FROM grimm_thread WHERE session_id = $1 AND kind = 'update'`, id); got != int64(1) {
		t.Fatalf("visible update rows in grimm_thread = %v, want 1", got)
	}
	if got := r.one(`SELECT count(*) FROM grimm_messages WHERE session_id = $1 AND kind = 'update'`, id); got != int64(1) {
		t.Fatalf("update rows in grimm_messages = %v, want 1", got)
	}

	// 2. Bus message to worker whose send_message fails during deploy is retried once host is connected.
	if _, err := r.s.SayToWorker(ctx, r.acct, id, "athena", "Please double check line 12."); err != nil {
		t.Fatal(err)
	}
	firstBus := r.take(hostclient.SendMessageKind)
	if firstBus.Args["agentId"] != "wk-1" {
		t.Fatalf("bus message went to %v, want wk-1", firstBus.Args["agentId"])
	}
	r.exec(`UPDATE commands SET status = 'expired', error = 'expired during deploy', finished_at = now() WHERE id = $1`, firstBus.ID)
	r.reconcile(id)

	retryBus := r.take(hostclient.SendMessageKind)
	if retryBus.ID == firstBus.ID || retryBus.Args["agentId"] != "wk-1" {
		t.Fatalf("expected retried bus send_message to wk-1, got %+v", retryBus)
	}
	if !strings.Contains(retryBus.Args["text"].(string), "Please double check line 12.") {
		t.Fatalf("retried bus message missing body: %v", retryBus.Args["text"])
	}
	r.succeed(retryBus, `{}`)
	r.reconcile(id)
	if cmds := r.commands(); len(cmds) != 0 {
		t.Fatalf("bus message delivered more than once: %+v", cmds)
	}
}

func TestWorkerRefreshOnMissingAndPendingResultNotDropped(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	id, err := r.s.CreateSession(ctx, r.acct, NewSession{Host: "host-1", Repo: "/repo/app"})
	if err != nil {
		t.Fatal(err)
	}
	r.succeed(r.take(hostclient.CreateWorkspaceKind), `{"workspaceId":"ws-1"}`)
	r.reconcile(id)
	r.succeed(r.take(hostclient.CreateAgentKind), `{"agentId":"mgr-1"}`)
	r.reconcile(id)
	r.setAgent("mgr-1", "idle")

	// Part 1: Worker disappears from connected host -> supervisor sends refresh_agent instead of
	// immediately archiving -> worker resumes and delivers its result to the manager.
	if _, err := r.s.HireWorker(ctx, r.acct, id, Hire{Role: "researcher", Name: "athena", Task: "Audit security"}); err != nil {
		t.Fatal(err)
	}
	r.succeed(r.take(hostclient.CreateAgentKind), `{"agentId":"wk-1"}`)
	r.reconcile(id)
	r.setAgent("wk-1", "running")
	r.reconcile(id)

	r.removeAgent("wk-1")
	r.later(3*startGrace + 5*time.Second)
	r.reconcile(id)

	ref := r.take(hostclient.RefreshAgentKind)
	if ref.Args["agentId"] != "wk-1" {
		t.Fatalf("refresh_agent target = %v, want wk-1", ref.Args["agentId"])
	}
	if got := r.one(`SELECT status FROM grimm_workers WHERE session_id = $1 AND name = 'athena'`, id); got != "running" {
		t.Fatalf("worker status while refreshing = %v, want running", got)
	}
	r.succeed(ref, `{"agentId":"wk-1"}`)
	r.exec(`INSERT INTO transcripts (host, agent_id, epoch, synced_at) VALUES ('host-1', 'wk-1', 'e1', now()) ON CONFLICT DO NOTHING`)
	r.exec(`INSERT INTO transcript_entries (host, agent_id, seq_start, seq_end, item)
		VALUES ('host-1', 'wk-1', 1, 1, '{"type":"assistant_message","text":"Audit finished: 0 issues."}'::jsonb)`)
	r.setAgent("wk-1", "idle")
	r.reconcile(id) // clears resume_command_id
	r.reconcile(id) // observes idle + queues result wakeup
	r.later(2 * time.Second)
	r.reconcile(id) // flushes wakeup to mgr-1

	wake1 := r.take(hostclient.SendMessageKind)
	if !strings.Contains(wake1.Args["text"].(string), "Audit finished: 0 issues.") {
		t.Fatalf("wakeup missing resumed worker reply: %v", wake1.Args["text"])
	}
	r.succeed(wake1, `{}`)

	// Part 2: Worker posts a result on the bus, then disappears permanently (agentGone=true)
	// before the wakeup flushes -> worker is marked archived (archive_reason='gone'), and its
	// pending wakeup MUST still be delivered to mgr-1 (not dropped).
	if _, err := r.s.HireWorker(ctx, r.acct, id, Hire{Role: "researcher", Name: "hermes", Task: "Check metrics"}); err != nil {
		t.Fatal(err)
	}
	r.succeed(r.take(hostclient.CreateAgentKind), `{"agentId":"wk-2"}`)
	r.reconcile(id)
	r.setAgent("wk-2", "running")
	r.reconcile(id)

	// Worker posts its result to grimm on the bus (queues a grimm_wakeups row for hermes).
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "wk-2", Call{Verb: "bus-post", To: "grimm", Kind: "result", Text: "Metrics nominal: p99=12ms."}); err != nil {
		t.Fatal(err)
	}
	// Make mgr-1 momentarily busy so wakeup doesn't flush yet while wk-2 goes gone.
	r.setAgent("mgr-1", "running")
	r.removeAgent("wk-2")
	r.later(3*startGrace + 5*time.Second)
	r.reconcile(id)

	ref2 := r.take(hostclient.RefreshAgentKind)
	if ref2.Args["agentId"] != "wk-2" {
		t.Fatalf("refresh_agent target = %v, want wk-2", ref2.Args["agentId"])
	}
	r.exec(`UPDATE commands SET status = 'failed', result = '{"agentGone":true}', error = 'Agent not found: wk-2', finished_at = now() WHERE id = $1`, ref2.ID)
	r.reconcile(id)

	if got := r.one(`SELECT status || ':' || archive_reason FROM grimm_workers WHERE session_id = $1 AND name = 'hermes'`, id); got != "archived:gone" {
		t.Fatalf("hermes status:reason = %v, want archived:gone", got)
	}

	// Now mgr-1 becomes idle: hermes's pending result wakeup must still be delivered (not dropped).
	r.setAgent("mgr-1", "idle")
	r.later(2 * time.Second)
	r.reconcile(id)
	wake2 := r.take(hostclient.SendMessageKind)
	if !strings.Contains(wake2.Args["text"].(string), "Metrics nominal: p99=12ms.") {
		t.Fatalf("pending wakeup for gone worker was dropped or missing text: %v", wake2.Args["text"])
	}
}

func TestRebuildContextPersistsAcrossFailedStartAndNextHumanMessage(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	id, err := r.s.CreateSession(ctx, r.acct, NewSession{Host: "host-1", Repo: "/repo/app"})
	if err != nil {
		t.Fatal(err)
	}
	r.succeed(r.take(hostclient.CreateWorkspaceKind), `{"workspaceId":"ws-1"}`)
	r.reconcile(id)
	r.succeed(r.take(hostclient.CreateAgentKind), `{"agentId":"mgr-1"}`)
	r.reconcile(id)
	r.setAgent("mgr-1", "idle")

	if _, err := r.s.Post(ctx, r.acct, id, "Keep track of project VEGA."); err != nil {
		t.Fatal(err)
	}
	r.succeed(r.take(hostclient.SendMessageKind), `{}`)
	if _, _, err := r.s.AddDirective(ctx, r.acct, id, "Use concise bullets."); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.HireWorker(ctx, r.acct, id, Hire{Role: "researcher", Name: "athena", Task: "Inspect VEGA"}); err != nil {
		t.Fatal(err)
	}
	r.succeed(r.take(hostclient.CreateAgentKind), `{"agentId":"wk-1"}`)
	r.reconcile(id)
	r.setAgent("wk-1", "idle")

	// Trigger rebuild: mgr-1 permanently gone -> epoch 2 create_agent enqueued.
	r.removeAgent("mgr-1")
	r.later(startGrace + 5*time.Second)
	r.reconcile(id)
	ref := r.take(hostclient.RefreshAgentKind)
	r.exec(`UPDATE commands SET status = 'failed', result = '{"agentGone":true}', error = 'Agent not found: mgr-1', finished_at = now() WHERE id = $1`, ref.ID)
	r.reconcile(id)

	// Fail epoch 2's create_agent!
	create2 := r.take(hostclient.CreateAgentKind)
	r.exec(`UPDATE commands SET status = 'failed', error = 'provider temporarily overloaded', finished_at = now() WHERE id = $1`, create2.ID)
	r.reconcile(id)

	// needs_context_rebuild must still be true because epoch 2 never became live.
	if got := r.one(`SELECT needs_context_rebuild FROM grimm_sessions WHERE id = $1`, id); got != true {
		t.Fatalf("needs_context_rebuild after failed rebuild start = %v, want true", got)
	}

	// Next human message triggers deliverHuman -> epoch 3 MUST still include rebuilt context!
	if _, err := r.s.Post(ctx, r.acct, id, "Status on VEGA?"); err != nil {
		t.Fatal(err)
	}
	create3 := r.take(hostclient.CreateAgentKind)
	prompt, _ := create3.Args["prompt"].(string)
	for _, want := range []string{
		"Rebuilt",
		"Keep track of project VEGA.",
		"Use concise bullets.",
		"athena",
		"Inspect VEGA",
		"Status on VEGA?",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("epoch 3 prompt after failed rebuild missing %q\nprompt:\n%s", want, prompt)
		}
	}

	// Once epoch 3 actually succeeds and becomes live, needs_context_rebuild clears.
	r.succeed(create3, `{"agentId":"mgr-3"}`)
	r.reconcile(id)
	if got := r.one(`SELECT needs_context_rebuild FROM grimm_sessions WHERE id = $1`, id); got != false {
		t.Fatalf("needs_context_rebuild after epoch 3 live = %v, want false", got)
	}
}

// A refresh_agent that succeeds while the agent still never shows up in the host's report must
// not loop forever: attempts count up until the manager is rebuilt and the worker is archived.
func TestRefreshSucceedingWithoutAgentReappearingDoesNotLoop(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	id, err := r.s.CreateSession(ctx, r.acct, NewSession{Host: "host-1", Repo: "/repo/app"})
	if err != nil {
		t.Fatal(err)
	}
	r.succeed(r.take(hostclient.CreateWorkspaceKind), `{"workspaceId":"ws-1"}`)
	r.reconcile(id)
	r.succeed(r.take(hostclient.CreateAgentKind), `{"agentId":"mgr-1"}`)
	r.reconcile(id)
	r.setAgent("mgr-1", "idle")
	if _, err := r.s.HireWorker(ctx, r.acct, id, Hire{Role: "researcher", Name: "athena", Task: "Inspect config"}); err != nil {
		t.Fatal(err)
	}
	r.succeed(r.take(hostclient.CreateAgentKind), `{"agentId":"wk-1"}`)
	r.reconcile(id)
	r.setAgent("wk-1", "running")
	r.reconcile(id)

	// Worker: every refresh "succeeds" but wk-1 never reappears.
	r.removeAgent("wk-1")
	r.later(3*startGrace + 5*time.Second)
	for i := 0; i < maxWorkerResumeAttempts; i++ {
		r.reconcile(id)
		r.succeed(r.take(hostclient.RefreshAgentKind), `{"agentId":"wk-1"}`)
		r.reconcile(id)
	}
	r.reconcile(id)
	if got := r.one(`SELECT status || ':' || archive_reason FROM grimm_workers WHERE session_id = $1 AND name = 'athena'`, id); got != "archived:gone" {
		t.Fatalf("athena after %d fruitless refreshes = %v, want archived:gone", maxWorkerResumeAttempts, got)
	}

	// Manager: the same, then it is rebuilt on a new epoch instead of refreshed again.
	r.removeAgent("mgr-1")
	r.later(startGrace + 5*time.Second)
	for i := 0; i < maxManagerResumeAttempts; i++ {
		r.reconcile(id)
		r.succeed(r.take(hostclient.RefreshAgentKind), `{"agentId":"mgr-1"}`)
		r.reconcile(id)
	}
	r.reconcile(id)
	for _, c := range r.commands() {
		if c.Kind == hostclient.RefreshAgentKind {
			t.Fatalf("refresh_agent queued again after %d fruitless attempts", maxManagerResumeAttempts)
		}
	}
	r.take(hostclient.CreateAgentKind)
	if got := r.one(`SELECT max(epoch) FROM grimm_managers WHERE session_id = $1`, id); got != int32(2) {
		t.Fatalf("max epoch = %v, want 2 (rebuilt)", got)
	}
}

// Resume attempts reset once the agent is seen again, so a later park gets fresh attempts.
func TestResumeAttemptsResetWhenAgentSeenAgain(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	id, err := r.s.CreateSession(ctx, r.acct, NewSession{Host: "host-1", Repo: "/repo/app"})
	if err != nil {
		t.Fatal(err)
	}
	r.succeed(r.take(hostclient.CreateWorkspaceKind), `{"workspaceId":"ws-1"}`)
	r.reconcile(id)
	r.succeed(r.take(hostclient.CreateAgentKind), `{"agentId":"mgr-1"}`)
	r.reconcile(id)
	r.setAgent("mgr-1", "idle")

	r.removeAgent("mgr-1")
	r.later(startGrace + 5*time.Second)
	r.reconcile(id)
	r.succeed(r.take(hostclient.RefreshAgentKind), `{"agentId":"mgr-1"}`)
	r.reconcile(id)
	if got := r.one(`SELECT resume_attempts FROM grimm_managers WHERE session_id = $1`, id); got != int32(1) {
		t.Fatalf("resume_attempts before mgr-1 reappears = %v, want 1", got)
	}
	r.setAgent("mgr-1", "idle")
	r.reconcile(id)
	if got := r.one(`SELECT resume_attempts FROM grimm_managers WHERE session_id = $1`, id); got != int32(0) {
		t.Fatalf("resume_attempts after mgr-1 reappears = %v, want 0", got)
	}
}
