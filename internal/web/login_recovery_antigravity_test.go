package web

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/usage"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// What agy said to agents on a host leased a broker Antigravity login (2026-12-04 and 05): its
// running process could not renew the leased token, and the agent sat idle until nudged by hand.
const agyAuthFailedText = "[System Error] Antigravity authentication failed. Run `agy` and sign in, then retry."

// newAgyRig starts a run whose orchestrator (orch-1) is an Antigravity agent. With metered, the
// host reads its Antigravity login (lease@example.com, leased from the broker) and it works.
func newAgyRig(t *testing.T, metered bool) *loginRig {
	t.Helper()
	f := newStallFixture(t)
	b := f.reset(t)
	def := workflow.Starting
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	run := startRun(t, f.h, createWorkflow(t, f.h, def), "recover from an Antigravity sign-in error")
	succeed(t, b, b.command(), `{"workspaceId":"w-run","agentId":"orch-1"}`)
	rep := wfReport()
	rep.Paseo.Agents = []hostclient.Agent{{ID: "orch-1", WorkspaceID: "w-run", Title: "Orchestrator", Provider: "antigravity",
		Model: "gemini-3-pro", Status: "idle", RequiresAttention: true, AttentionReason: "finished"}}
	g := &loginRig{stallFixture: f, b: b, engine: workflow.NewEngine(f.d.Owner, f.clock.Now), run: run, rep: rep}
	g.report(t)
	if metered {
		agyUsage(t, g)
	}
	return g
}

// agyUsage sends a working read of the host's Antigravity login.
func agyUsage(t *testing.T, g *loginRig) {
	t.Helper()
	g.clock.Add(10 * time.Second)
	now := g.clock.Now()
	a := usage.Account{ID: "lease@example.com", Label: "lease@example.com", Active: true, AuthSource: usage.AuthBroker, ObservedAt: now,
		Windows: []usage.Window{{ID: "pro/7d", Seconds: usage.Week, UsedPct: 10, ResetsAt: now.Add(72 * time.Hour)}}}
	if ack := g.b.call(hostclient.Frame{Type: hostclient.UsageFrame, Usage: &usage.Report{CollectedAt: now,
		Sources: []usage.Source{{Provider: usage.Antigravity, Accounts: []usage.Account{a}}}}}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
}

// agyFail sends agent's transcript ending at seq in agy's sign-in error.
func agyFail(t *testing.T, g *loginRig, agent string, seq int) {
	t.Helper()
	at := g.clock.Now()
	item, _ := json.Marshal(map[string]string{"type": "assistant_message", "text": agyAuthFailedText})
	user, _ := json.Marshal(map[string]string{"type": "user_message", "text": "carry on"})
	if ack := g.b.call(hostclient.Frame{Type: hostclient.TranscriptFrame, Transcript: &hostclient.TranscriptBatch{Host: "host-1", AgentID: agent,
		Epoch: "e", Replace: true, Entries: []hostclient.TranscriptEntry{
			{SeqStart: seq - 1, SeqEnd: seq - 1, Provider: "antigravity", At: at.Add(-time.Second), Item: user},
			{SeqStart: seq, SeqEnd: seq, Provider: "antigravity", At: at, Item: item}}}}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
}

// The 2026-12-04 case: agy's error stops the orchestrator; Intelligence records it like a Claude
// login failure, waits for a working read of the host's Antigravity login, and resumes the same
// agent, backing off 2, 5 and 15 minutes between tries, and gives up after the third.
func TestAnAntigravitySignInErrorIsResumedWithBackoff(t *testing.T) {
	t.Parallel()
	g := newAgyRig(t, true)
	agyFail(t, g, "orch-1", 20)
	if s := g.status(t, "orch-1"); s != "waiting" {
		t.Fatalf("status %q", s)
	}
	rows := g.sql(t, "SELECT x.reason, x.provider, i.login, i.reason FROM agent_interruptions x JOIN login_incidents i ON i.id = x.incident_id")
	if len(rows) != 1 || rows[0][0] != "auth_rejected" || rows[0][1] != "antigravity" || rows[0][2] != "lease@example.com" {
		t.Fatalf("interruption: %v", rows)
	}
	if ev := g.sql(t, "SELECT count(*) FROM workflow_run_events WHERE run_id = '"+g.run+"' AND kind = 'interrupted'"); ev[0][0] != float64(1) {
		t.Fatalf("interrupted events: %v", ev)
	}
	// no read since it failed: the login is not known to work yet
	g.clock.Add(3 * time.Minute)
	g.recover(t)
	if m := g.messages(t); len(m) != 0 {
		t.Fatalf("messages before a working read: %+v", m)
	}
	// a read that works closes the incident, and the agent is resumed
	agyUsage(t, g)
	g.recover(t)
	m := g.messages(t)
	if len(m) != 1 || m[0].AgentID != "orch-1" || !strings.Contains(m[0].Text, "did not run") || !strings.Contains(m[0].Text, "Antigravity authentication failed") {
		t.Fatalf("messages: %+v", m)
	}
	if s := g.status(t, "orch-1"); s != "resumed" {
		t.Fatalf("status %q", s)
	}
	// it fails again: the second try waits 5 minutes from the failure, even with a working read
	for i, wait := range []time.Duration{5 * time.Minute, 15 * time.Minute} {
		g.clock.Add(time.Minute)
		agyFail(t, g, "orch-1", 30+2*i)
		agyUsage(t, g)
		g.clock.Add(wait - 2*time.Minute)
		g.recover(t)
		if n := len(g.messages(t)); n != 1+i {
			t.Fatalf("try %d: %d messages before %s", i+2, n, wait)
		}
		g.clock.Add(2 * time.Minute)
		g.recover(t)
		if n := len(g.messages(t)); n != 2+i {
			t.Fatalf("try %d: %d messages after %s", i+2, n, wait)
		}
	}
	// a fourth failure after three resumes is left for someone to look at
	g.clock.Add(time.Minute)
	agyFail(t, g, "orch-1", 40)
	agyUsage(t, g)
	g.clock.Add(20 * time.Minute)
	g.recover(t)
	if s := g.status(t, "orch-1"); s != "gave_up" || len(g.messages(t)) != 3 {
		t.Fatalf("status %q, %d messages", s, len(g.messages(t)))
	}
}

// A host that does not read its Antigravity login has no check to wait for: the resume is retried
// on the backoff alone, rather than waiting a day for someone to mark the login fixed.
func TestAnUnmeteredAntigravityHostIsResumedOnTheBackoff(t *testing.T) {
	t.Parallel()
	g := newAgyRig(t, false)
	agyFail(t, g, "orch-1", 20)
	g.clock.Add(time.Minute)
	g.recover(t)
	if m := g.messages(t); len(m) != 0 {
		t.Fatalf("messages within the first 2 minutes: %+v", m)
	}
	g.clock.Add(time.Minute)
	g.recover(t)
	if m := g.messages(t); len(m) != 1 || m[0].AgentID != "orch-1" {
		t.Fatalf("messages: %+v", m)
	}
}

// A running agy holds a leased access token in memory and fails with "oauth2: token expired and
// refresh token is not set" once its hour ends even after the host wrote a fresh lease to disk:
// sending another turn to the same process repeats the error, so recovery must reload the agent
// (refresh_agent) before delivering send_message via afterCommand. For a sub-agent, the parent is
// told to run `paseo agent reload` before `paseo send`.
func TestAntigravityLeaseExpiryReloadsBeforeResuming(t *testing.T) {
	t.Parallel()
	g := newAgyRig(t, true)
	g.rep.Paseo.Agents = append(g.rep.Paseo.Agents, hostclient.Agent{
		ID: "sub-1", WorkspaceID: "w-run", ParentID: "orch-1", Title: "Builder", Provider: "antigravity",
		Model: "gemini-4-neon", Status: "error",
	})
	g.report(t)

	const warn = "\n⚠ agent executor error: generating and executing: request failed: Post \"https://daily-cloudcode-pa.googleapis.com/v1internal:streamGenerateContent?alt=sse\": oauth2: token expired and refresh token is not set\n"
	const sysErr = `[System Error] agent executor error: generating and executing: request failed: Post "https://daily-cloudcode-pa.googleapis.com/v1internal:streamGenerateContent?alt=sse": oauth2: token expired and refresh token is not set`
	sendLeaseErr := func(agent string, seq int) {
		t.Helper()
		at := g.clock.Now()
		wItem, _ := json.Marshal(map[string]string{"type": "assistant_message", "text": warn})
		eItem, _ := json.Marshal(map[string]string{"type": "assistant_message", "text": sysErr})
		if ack := g.b.call(hostclient.Frame{Type: hostclient.TranscriptFrame, Transcript: &hostclient.TranscriptBatch{Host: "host-1", AgentID: agent,
			Epoch: "e", Replace: true, Entries: []hostclient.TranscriptEntry{
				{SeqStart: seq - 1, SeqEnd: seq - 1, Provider: "antigravity", At: at.Add(-time.Second), Item: wItem},
				{SeqStart: seq, SeqEnd: seq, Provider: "antigravity", At: at, Item: eItem}}}}); ack.Error != "" {
			t.Fatal(ack.Error)
		}
	}
	sendLeaseErr("orch-1", 20)
	sendLeaseErr("sub-1", 30)
	agyUsage(t, g)
	g.clock.Add(3 * time.Minute)
	// First recovery reloads and resumes orch-1, while sub-1 waits until orch-1's refresh finishes
	// so the parent notice cannot race ahead of the reload onto the stale agy process.
	g.recover(t)
	refreshes := g.sql(t, "SELECT id::text, args->>'agentId' FROM commands WHERE kind = 'refresh_agent' ORDER BY created_at")
	if len(refreshes) != 1 || refreshes[0][1] != "orch-1" {
		t.Fatalf("refresh_agent commands = %v, want one for orch-1", refreshes)
	}
	refreshID := refreshes[0][0].(string)
	if msgs := g.messages(t); len(msgs) != 1 || msgs[0].AgentID != "orch-1" || msgs[0].AfterCommand == nil || *msgs[0].AfterCommand != refreshID {
		t.Fatalf("before refresh finishes, send_message commands = %+v, want only orch-1 resume after %q", msgs, refreshID)
	}
	// Complete orch-1's refresh_agent; on the next recovery pass sub-1 notifies the reloaded parent.
	succeed(t, g.b, g.b.command(), `{"agentId":"orch-1"}`)
	g.clock.Add(time.Second)
	g.recover(t)
	msgs := g.messages(t)
	if len(msgs) != 2 {
		t.Fatalf("send_message commands = %+v, want 2 (orch resume + parent sub-agent notice)", msgs)
	}
	if msgs[0].AgentID != "orch-1" || msgs[0].AfterCommand == nil || *msgs[0].AfterCommand != refreshID {
		t.Fatalf("orch resume = %+v, want AfterCommand=%q", msgs[0], refreshID)
	}
	if msgs[1].AgentID != "orch-1" || msgs[1].AfterCommand != nil || !strings.Contains(msgs[1].Text, "paseo agent reload sub-1") {
		t.Fatalf("parent notice = %+v, want reload instruction for sub-1 and no AfterCommand", msgs[1])
	}
}

// On a burst devbox with 1-hour leased Antigravity tokens, a long-running orchestrator can hit
// hourly lease expiry more than 3 times in 6 hours. When each previous recovery succeeded (the
// agent produced normal assistant/tool activity afterward), the 4th hourly expiry must still
// reload and resume instead of giving up permanently.
func TestAntigravityHourlyLeaseExpiriesAfterProgressDoNotGiveUp(t *testing.T) {
	t.Parallel()
	g := newAgyRig(t, true)
	const sysErr = `[System Error] agent executor error: generating and executing: request failed: Post "https://daily-cloudcode-pa.googleapis.com/v1internal:streamGenerateContent?alt=sse": oauth2: token expired and refresh token is not set`
	// Simulate 4 hourly lease expiries over 4 hours, each followed by normal progress after reload.
	first := true
	sendEntry := func(seq int, text string) {
		t.Helper()
		item, _ := json.Marshal(map[string]string{"type": "assistant_message", "text": text})
		if ack := g.b.call(hostclient.Frame{Type: hostclient.TranscriptFrame, Transcript: &hostclient.TranscriptBatch{Host: "host-1", AgentID: "orch-1",
			Epoch: "e", Replace: first, Entries: []hostclient.TranscriptEntry{
				{SeqStart: seq, SeqEnd: seq, Provider: "antigravity", At: g.clock.Now(), Item: item}}}}); ack.Error != "" {
			t.Fatal(ack.Error)
		}
		first = false
	}
	for i := range 4 {
		seq := 20 + i*10
		sendEntry(seq, sysErr)
		agyUsage(t, g)
		g.clock.Add(3 * time.Minute)
		g.recover(t)
		if s := g.status(t, "orch-1"); s != "resumed" {
			t.Fatalf("hour %d: status = %q, want resumed", i+1, s)
		}
		if msgs := g.messages(t); len(msgs) != i+1 {
			t.Fatalf("hour %d: messages = %d, want %d", i+1, len(msgs), i+1)
		}
		// Agent resumes and does normal work before the next hour's lease expires.
		g.clock.Add(time.Minute)
		sendEntry(seq+2, "Checked builder status; continuing workflow.")
		g.clock.Add(55 * time.Minute)
	}
	// If the login then genuinely breaks and fails repeatedly with no progress between tries,
	// it must still back off and give up after 3 consecutive failed recoveries.
	baseMsgs := len(g.messages(t))
	for i, wait := range []time.Duration{2 * time.Minute, 5 * time.Minute, 15 * time.Minute} {
		seq := 100 + i*2
		sendEntry(seq, sysErr)
		agyUsage(t, g)
		g.clock.Add(wait + time.Minute)
		g.recover(t)
		if s := g.status(t, "orch-1"); s != "resumed" {
			t.Fatalf("broken try %d: status = %q, want resumed", i+1, s)
		}
		if msgs := g.messages(t); len(msgs) != baseMsgs+i+1 {
			t.Fatalf("broken try %d: messages = %d, want %d", i+1, len(msgs), baseMsgs+i+1)
		}
		g.clock.Add(time.Minute)
	}
	sendEntry(120, sysErr)
	agyUsage(t, g)
	g.clock.Add(20 * time.Minute)
	g.recover(t)
	if s := g.status(t, "orch-1"); s != "gave_up" {
		t.Fatalf("4th consecutive failure without progress: status = %q, want gave_up", s)
	}
}
