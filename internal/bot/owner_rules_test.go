package bot

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

func TestOwnerRulesCRUDConcurrencyAndLimits(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	s, acct := f.s, f.ann

	// Unset returns empty OwnerRules with revision 0.
	got, err := s.GetOwnerRules(ctx, acct)
	if err != nil {
		t.Fatal(err)
	}
	if got.Content != "" || got.SHA256 != "" || got.Revision != 0 {
		t.Fatalf("unset owner rules = %+v, want empty rev 0", got)
	}

	// Oversized (>16 KiB) fails 413; NUL fails 400.
	if _, err := s.PutOwnerRules(ctx, acct, Owner("alice"), strings.Repeat("x", MaxOwnerRulesBytes+1), ""); Status(err) != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized err = %v (status %d), want 413", err, Status(err))
	}
	if _, err := s.PutOwnerRules(ctx, acct, Owner("alice"), "bad\x00rule", ""); Status(err) != http.StatusBadRequest {
		t.Fatalf("nul err = %v (status %d), want 400", err, Status(err))
	}

	// First write with expect="new" succeeds.
	r1, err := s.PutOwnerRules(ctx, acct, Owner("alice"), "- Never send emails without approval.", "new")
	if err != nil {
		t.Fatal(err)
	}
	if r1.Revision != 1 || r1.SHA256 == "" || r1.UpdatedBy != "account:alice" {
		t.Fatalf("r1 = %+v", r1)
	}

	// Second write with stale expect="new" or wrong sha fails 409.
	if _, err := s.PutOwnerRules(ctx, acct, Owner("alice"), "other", "new"); Status(err) != http.StatusConflict {
		t.Fatalf("expect new on existing = %v (status %d), want 409", err, Status(err))
	}
	if _, err := s.PutOwnerRules(ctx, acct, Owner("alice"), "other", "deadbeef"); Status(err) != http.StatusConflict {
		t.Fatalf("wrong sha = %v (status %d), want 409", err, Status(err))
	}

	// Matching expectSha256 updates and increments revision.
	r2, err := s.PutOwnerRules(ctx, acct, Owner("alice"), "- Never send emails without approval.\n- Use metric units.", r1.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	if r2.Revision != 2 || r2.SHA256 == r1.SHA256 {
		t.Fatalf("r2 = %+v", r2)
	}

	// Cleared rules keep a hash, so a write that read an earlier text is still refused.
	r3, err := s.PutOwnerRules(ctx, acct, Owner("alice"), "", r2.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	if r3.Revision != 3 || r3.SHA256 != SHA256("") || r3.Content != "" {
		t.Fatalf("r3 = %+v", r3)
	}
	if _, err := s.PutOwnerRules(ctx, acct, Owner("alice"), "stale", r2.SHA256); Status(err) != http.StatusConflict {
		t.Fatalf("stale write over cleared rules = %v (status %d), want 409", err, Status(err))
	}

	// Append-only revision history has all 3 revisions.
	var revs int
	if err := s.DB.QueryRow(ctx, `SELECT count(*) FROM bot_owner_rule_revisions WHERE account_id = $1`, acct).Scan(&revs); err != nil {
		t.Fatal(err)
	}
	if revs != 3 {
		t.Fatalf("revisions = %d, want 3", revs)
	}
}

func TestOwnerRulesWarmSessionRefresh(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	b := f.bot(f.ann, "rules-bot")
	if _, err := f.s.PutOwnerRules(f.ctx, f.ann, owner, "- Rule v1: keep replies short.", "new"); err != nil {
		t.Fatal(err)
	}

	// Turn 1: fresh session includes ## Owner standing rules.
	m1, err := f.s.PostMessage(f.ctx, f.ann, owner, b.ID, "", "Hello")
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	c1, a1 := f.turnStartArgs(t, m1.TurnID)
	if !strings.Contains(a1.Prompt, "## Owner standing rules\n\n- Rule v1: keep replies short.") {
		t.Fatalf("turn 1 prompt missing owner standing rules:\n%s", a1.Prompt)
	}
	f.finish(c1, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "agent-1"}, "")
	f.agent("agent-1", "idle", 2, "Hi there.")
	f.clock.Add(2 * time.Second)
	f.pass()
	f.clock.Add(2 * time.Second)
	f.pass()
	f.collectAll(t)

	// Turn 2: owner rules unchanged -> warm session gets NO updated standing rules notice.
	m2, err := f.s.PostMessage(f.ctx, f.ann, owner, b.ID, "", "Still good?")
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	c2, a2 := f.turnStartArgs(t, m2.TurnID)
	if a2.ReuseAgentID != "agent-1" {
		t.Fatalf("turn 2 ReuseAgentID = %q, want agent-1", a2.ReuseAgentID)
	}
	if strings.Contains(a2.TurnPrompt, "Updated owner standing rules") {
		t.Fatalf("turn 2 TurnPrompt unexpectedly mentions updated owner rules:\n%s", a2.TurnPrompt)
	}
	f.finish(c2, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "agent-1"}, "")
	f.agent("agent-1", "idle", 4, "Yes.")
	f.clock.Add(2 * time.Second)
	f.pass()
	f.clock.Add(2 * time.Second)
	f.pass()
	f.collectAll(t)

	// Owner updates standing rules -> Turn 3 stays warm and TurnPrompt tells it to apply updated rules.
	if _, err := f.s.PutOwnerRules(f.ctx, f.ann, owner, "- Rule v2: never email without approval.", ""); err != nil {
		t.Fatal(err)
	}
	m3, err := f.s.PostMessage(f.ctx, f.ann, owner, b.ID, "", "Check inbox")
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	_, a3 := f.turnStartArgs(t, m3.TurnID)
	if a3.ReuseAgentID != "agent-1" {
		t.Fatalf("turn 3 ReuseAgentID = %q, want agent-1", a3.ReuseAgentID)
	}
	if !strings.Contains(a3.TurnPrompt, "## Updated owner standing rules (apply immediately)") ||
		!strings.Contains(a3.TurnPrompt, "- Rule v2: never email without approval.") {
		t.Fatalf("turn 3 TurnPrompt missing updated owner standing rules:\n%s", a3.TurnPrompt)
	}
}

func TestOwnerRulesRejectsNonOwnerActorAndLegacyBotSkipsRules(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	// Store-level defense-in-depth: agent token actor cannot write owner standing rules.
	if _, err := f.s.PutOwnerRules(f.ctx, f.ann, Token("11111111-2222-4333-8444-555555555555", "agent-1"), "injected", ""); Status(err) != http.StatusForbidden {
		t.Fatalf("token PutOwnerRules = %v (status %d), want 403", err, Status(err))
	}
	if _, err := f.s.PutOwnerRules(f.ctx, f.ann, owner, "- Account rule v1.", "new"); err != nil {
		t.Fatal(err)
	}
	b := f.bot(f.ann, "example-bot")
	legacy := true
	if _, err := f.s.Update(f.ctx, f.ann, owner, b.ID, Patch{LegacyPrompt: &legacy}); err != nil {
		t.Fatal(err)
	}
	m1, err := f.s.PostMessage(f.ctx, f.ann, owner, b.ID, "", "Hello")
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	c1, a1 := f.turnStartArgs(t, m1.TurnID)
	if strings.Contains(a1.Prompt, "Owner standing rules") || strings.Contains(a1.Prompt, "Account rule v1") {
		t.Fatalf("legacy bot turn 1 prompt should omit owner standing rules:\n%s", a1.Prompt)
	}
	f.finish(c1, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "agent-legacy"}, "")
	f.agent("agent-legacy", "idle", 2, "Hi.")
	f.clock.Add(2 * time.Second)
	f.pass()
	f.clock.Add(2 * time.Second)
	f.pass()
	f.collectAll(t)

	if _, err := f.s.PutOwnerRules(f.ctx, f.ann, owner, "- Account rule v2.", ""); err != nil {
		t.Fatal(err)
	}
	m2, err := f.s.PostMessage(f.ctx, f.ann, owner, b.ID, "", "Follow-up")
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	_, a2 := f.turnStartArgs(t, m2.TurnID)
	if strings.Contains(a2.TurnPrompt, "Updated owner standing rules") || strings.Contains(a2.TurnPrompt, "Account rule v2") {
		t.Fatalf("legacy bot warm turn should omit updated owner standing rules:\n%s", a2.TurnPrompt)
	}
}
