package bot

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

func TestPrimaryBotDelegationAndLoopGuard(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	owner := Owner("ann")

	chiefSpec := spec("chief")
	chiefSpec.Primary = true
	chief, err := f.s.Create(f.ctx, f.ann, owner, chiefSpec)
	if err != nil {
		t.Fatal(err)
	}
	ops := f.bot(f.ann, "ops")
	gone := f.bot(f.ann, "gone")
	if err := f.s.Delete(f.ctx, f.ann, owner, gone.Slug); err != nil {
		t.Fatal(err)
	}

	// Start an active turn on chief.
	msg, err := f.s.PostMessage(f.ctx, f.ann, owner, chief.Slug, "", "Ask ops to check disk space.")
	if err != nil {
		t.Fatal(err)
	}
	turn, err := f.s.StartTurn(f.ctx, f.ann, msg.TurnID, "host-1", "agent-1")
	if err != nil {
		t.Fatal(err)
	}

	// Primary bot delegates to ops: succeeds, audited with origin_class = 'bot'.
	delMsg, err := f.s.Delegate(f.ctx, f.ann, "host-1", turn.ID, ops.Slug, "Check disk space on host-1.")
	if err != nil {
		t.Fatalf("Delegate: %v", err)
	}
	if delMsg.BotID != ops.ID || delMsg.Origin != OriginBot || delMsg.TurnID == "" {
		t.Fatalf("delegated message = %+v", delMsg)
	}
	if !strings.Contains(delMsg.Author, "chief") {
		t.Errorf("delegated author = %q, want reference to chief", delMsg.Author)
	}

	// Cannot delegate to self (400).
	wantStatus(t, func() error {
		_, err := f.s.Delegate(f.ctx, f.ann, "host-1", turn.ID, chief.Slug, "Loop to self")
		return err
	}(), 400)

	// Cannot delegate to archived or missing bot (404).
	wantStatus(t, func() error {
		_, err := f.s.Delegate(f.ctx, f.ann, "host-1", turn.ID, gone.Slug, "To archived")
		return err
	}(), 404)
	wantStatus(t, func() error {
		_, err := f.s.Delegate(f.ctx, f.ann, "host-1", turn.ID, "missing-bot", "To missing")
		return err
	}(), 404)

	// Rate limit: 5 delegations per turn max; 6th returns 429.
	for i := range 4 {
		if _, err := f.s.Delegate(f.ctx, f.ann, "host-1", turn.ID, ops.Slug, "Task "+string(rune('2'+i))); err != nil {
			t.Fatalf("delegation %d failed: %v", i+2, err)
		}
	}
	wantStatus(t, func() error {
		_, err := f.s.Delegate(f.ctx, f.ann, "host-1", turn.ID, ops.Slug, "One too many")
		return err
	}(), 429)

	// Non-primary bot cannot delegate (403).
	opsTurn, err := f.s.StartTurn(f.ctx, f.ann, delMsg.TurnID, "host-1", "agent-2")
	if err != nil {
		t.Fatal(err)
	}
	wantStatus(t, func() error {
		_, err := f.s.Delegate(f.ctx, f.ann, "host-1", opsTurn.ID, chief.Slug, "Bounce back")
		return err
	}(), 403)

	// Depth-1 loop guard: even if ops is later promoted to primary, a turn triggered by a
	// bot-origin message (origin_class = 'bot') must still be refused from delegating further (403).
	yes := true
	if _, err := f.s.Update(f.ctx, f.ann, owner, ops.Slug, Patch{Primary: &yes}); err != nil {
		t.Fatal(err)
	}
	wantStatus(t, func() error {
		_, err := f.s.Delegate(f.ctx, f.ann, "host-1", opsTurn.ID, chief.Slug, "Recursive delegation")
		return err
	}(), 403)
}

func TestUpdateTransfersPrimaryBotCleanly(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	owner := Owner("ann")

	s1 := spec("chief")
	s1.Primary = true
	if _, err := f.s.Create(f.ctx, f.ann, owner, s1); err != nil {
		t.Fatal(err)
	}
	f.bot(f.ann, "helper")

	// Promoting helper to primary demotes chief in one atomic update.
	yes, no := true, false
	h, err := f.s.Update(f.ctx, f.ann, owner, "helper", Patch{Primary: &yes})
	if err != nil {
		t.Fatalf("promote helper: %v", err)
	}
	if !h.Primary {
		t.Fatal("helper should now be primary")
	}
	c, err := f.s.Get(f.ctx, f.ann, "chief")
	if err != nil {
		t.Fatal(err)
	}
	if c.Primary {
		t.Fatal("chief should have been demoted")
	}
	// Toggling primary off works cleanly.
	h, err = f.s.Update(f.ctx, f.ann, owner, "helper", Patch{Primary: &no})
	if err != nil || h.Primary {
		t.Fatalf("demote helper: primary=%v err=%v", h.Primary, err)
	}
}

func TestEngineInjectsLiveRosterForPrimaryBot(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	owner := Owner("ann")

	chiefSpec := spec("chief")
	chiefSpec.Primary = true
	chiefSpec.Role = "Front door"
	chief, err := f.s.Create(f.ctx, f.ann, owner, chiefSpec)
	if err != nil {
		t.Fatal(err)
	}
	opsSpec := spec("ops")
	opsSpec.Name = "Ops Monitor"
	opsSpec.Role = "Watches hosts"
	ops, err := f.s.Create(f.ctx, f.ann, owner, opsSpec)
	if err != nil {
		t.Fatal(err)
	}
	rName, rInst, rEvery := "Disk check", "Check disk", "1h"
	if _, err := f.s.CreateRoutine(f.ctx, f.ann, owner, ops.Slug, RoutineSpec{
		Name: &rName, Instructions: &rInst, Every: &rEvery,
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := f.s.PostMessage(f.ctx, f.ann, owner, chief.Slug, "", "Who is on my team?"); err != nil {
		t.Fatal(err)
	}
	f.pass()

	var raw []byte
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT args FROM commands WHERE kind = $1 ORDER BY created_at DESC LIMIT 1`,
		hostclient.BotTurnStartKind).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var args hostclient.BotTurnStartArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"## Your Bot Roster (live)", "ops", "Ops Monitor", "Watches hosts", "1 routine"} {
		if !strings.Contains(args.Prompt, want) {
			t.Errorf("started primary turn prompt lacks %q", want)
		}
	}
}
