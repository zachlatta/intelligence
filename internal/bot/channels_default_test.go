package bot

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/workflow"
)

const proposedBot = `{"slug":%q,"name":"Proposed","provider":"claude","model":"claude-opus-5-5","bgProvider":"claude","bgModel":"claude-haiku-5-5"%s}`

// inChannelsNow is whether the bot is let into Channels, archived ones too.
func (f *fixture) inChannelsNow(slug string) bool {
	f.t.Helper()
	var on bool
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT comms_wakes_enabled FROM bots WHERE slug = $1`, slug).Scan(&on); err != nil {
		f.t.Fatal(err)
	}
	return on
}

// decided prepares and applies a proposal, and with undo undoes it.
func (f *fixture) decided(op, ref, raw string, undo bool) (id string) {
	f.t.Helper()
	f.clock.Add(time.Minute)
	if err := pgx.BeginFunc(f.ctx, f.s.DB, func(tx pgx.Tx) error {
		target, before, proposed, err := f.s.PrepareProposalTx(f.ctx, tx, f.ann, op, ref, "", json.RawMessage(raw))
		if err != nil {
			return err
		}
		var after []byte
		var stale bool
		if id, after, stale, err = f.s.ApplyProposalTx(f.ctx, tx, f.ann, "account:ann", op, target, before, proposed); err != nil || !undo {
			return err
		}
		if stale {
			return errors.New("it is stale")
		}
		_, err = f.s.UndoProposalTx(f.ctx, tx, f.ann, "account:ann", op, id, before, after)
		return err
	}); err != nil {
		f.t.Fatalf("%s %s: %v", op, ref, err)
	}
	return id
}

func TestCreateWithGoalLimitAndChannels(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	check := func(slug string, goals int, wakes bool) {
		t.Helper()
		b, err := f.s.Get(f.ctx, f.ann, slug)
		if err != nil {
			t.Fatal(err)
		}
		if b.MaxGoals != goals || b.CommsWakesEnabled != wakes {
			t.Errorf("%s has maxGoals=%d and commsWakesEnabled=%v, want %d and %v", slug, b.MaxGoals, b.CommsWakesEnabled, goals, wakes)
		}
	}
	for _, slug := range []string{"default-wakes", "no-wakes"} {
		sp := spec(slug)
		sp.MaxGoals = 3
		if slug == "no-wakes" {
			sp.CommsWakesEnabled = boolPtr(false)
		}
		if _, err := f.s.Create(f.ctx, f.ann, owner, sp); err != nil {
			t.Fatal(err)
		}
		check(slug, 3, slug == "default-wakes")
	}
	f.decided("bot_create", "", fmt.Sprintf(proposedBot, "proposed", `,"maxGoals":4`), false)
	check("proposed", 4, true)
}

// A new bot is let into Channels, whoever makes it and however; the owner may make one that is not, or turn it off.
func TestANewBotIsLetIntoChannels(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	want := func(slug string, on bool) {
		t.Helper()
		if got := f.inChannelsNow(slug); got != on {
			t.Errorf("%s is let into Channels: %v, want %v", slug, got, on)
		}
	}
	made := func(slug string, actor Actor, set *bool) error {
		sp := spec(slug)
		sp.CommsWakesEnabled = set
		b, err := f.s.Create(f.ctx, f.ann, actor, sp)
		if err == nil && b.CommsWakesEnabled != f.inChannelsNow(slug) {
			t.Errorf("%s is answered with %v", slug, b.CommsWakesEnabled)
		}
		return err
	}
	for slug, c := range map[string]struct{ set, want *bool }{
		"unsaid": {nil, boolPtr(true)}, "with-it": {boolPtr(true), boolPtr(true)}, "without": {boolPtr(false), boolPtr(false)},
	} {
		if err := made(slug, owner, c.set); err != nil {
			t.Fatal(err)
		}
		want(slug, *c.want)
	}
	if err := made("by-an-agent", Token(f.token(f.ann, "create"), "agent-7"), nil); err != nil {
		t.Fatal(err)
	}
	want("by-an-agent", true)
	f.decided("bot_create", "", fmt.Sprintf(proposedBot, "proposed", ""), false)
	want("proposed", true)

	// one that waited since before new bots were let in: what is stored says nothing of it either way
	if err := pgx.BeginFunc(f.ctx, f.s.DB, func(tx pgx.Tx) error {
		_, _, _, err := f.s.ApplyProposalTx(f.ctx, tx, f.ann, "account:ann", "bot_create", "", []byte("null"), []byte(`{"slug":"waited","name":"Waited","primary":false,"status":"active",
			"provider":"claude","model":"m","bgProvider":"claude","bgModel":"m","runtime":"paseo","notifyPolicy":"important","deleted":false}`))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	want("waited", true)

	for _, on := range []bool{false, true} {
		if _, err := f.s.Update(f.ctx, f.ann, owner, "proposed", Patch{CommsWakesEnabled: &on}); err != nil {
			t.Fatal(err)
		}
		want("proposed", on)
	}
}

// Who is not the signed-in owner says nothing of it, on or off, and nothing is made or changed when they do.
func TestOnlyTheOwnerSaysWhetherABotIsLetIntoChannels(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.bot(f.ann, "helper")
	maker := Token(f.token(f.ann, "create", "bot_edit"), "agent-7")
	for _, on := range []bool{false, true} {
		sp := spec("made")
		sp.CommsWakesEnabled = &on
		_, err := f.s.Create(f.ctx, f.ann, maker, sp)
		wantStatus(t, err, 403)

		for op, c := range map[string]struct{ ref, raw string }{
			"bot_create": {"", fmt.Sprintf(proposedBot, "made", fmt.Sprintf(`,"commsWakesEnabled":%v`, on))},
			"bot_update": {"helper", fmt.Sprintf(`{"role":"Rests.","commsWakesEnabled":%v}`, on)},
		} {
			err := pgx.BeginFunc(f.ctx, f.s.DB, func(tx pgx.Tx) error {
				_, _, _, err := f.s.PrepareProposalTx(f.ctx, tx, f.ann, op, c.ref, "", json.RawMessage(c.raw))
				return err
			})
			var refused *workflow.Refusal
			if !errors.As(err, &refused) || !refused.Forbidden || !strings.Contains(refused.Msg, "commsWakesEnabled") {
				t.Errorf("%s with %v = %v, want it forbidden", op, on, err)
			}
		}
	}
	if n := f.scalar(`SELECT count(*) FROM bots WHERE slug <> 'helper' OR NOT comms_wakes_enabled`); n != 0 {
		t.Errorf("%d bots were made or changed", n)
	}
}

// A bot keeps what it has, through changes, pauses, archiving and proposals, applied and undone; so does one from
// before new bots were let in, whose row has the column's default.
func TestABotKeepsWhetherItIsLetIntoChannels(t *testing.T) {
	t.Parallel()
	for _, on := range []bool{false, true} {
		t.Run(fmt.Sprintf("let in %v", on), func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			id := f.bot(f.ann, "helper").ID
			f.exec(`INSERT INTO bots (account_id, slug, name, provider, model, bg_provider, bg_model) VALUES ($1, 'older', 'Older', 'claude', 'm', 'claude', 'm')`, f.ann)
			if f.inChannelsNow("older") {
				t.Error("the column's default lets a bot in, which would let in those a server from before this makes")
			}
			f.exec(`UPDATE bots SET comms_wakes_enabled = $1 WHERE slug = 'helper'`, on)
			kept := func(after string) {
				t.Helper()
				if got := f.inChannelsNow("helper"); got != on {
					t.Fatalf("after %s it is let in: %v, want %v", after, got, on)
				}
			}
			paused, active := StatusPaused, StatusActive
			for after, p := range map[string]Patch{"a change": {Role: str("Rests.")}, "a pause": {Status: &paused}} {
				if _, err := f.s.Update(f.ctx, f.ann, owner, "helper", p); err != nil {
					t.Fatal(err)
				}
				kept(after)
			}
			f.archive("helper")
			kept("archiving")
			f.clock.Add(time.Minute)
			f.unarchive(id, "")
			kept("coming back paused")
			if _, err := f.s.Update(f.ctx, f.ann, owner, "helper", Patch{Status: &active}); err != nil {
				t.Fatal(err)
			}
			for _, undo := range []bool{true, false} {
				f.decided("bot_update", id, `{"role":"Waters the plants."}`, undo)
				kept(fmt.Sprintf("an approved change, undone %v", undo))
			}
			for _, undo := range []bool{true, false} {
				f.decided("bot_delete", id, "", undo)
				kept(fmt.Sprintf("approved archiving, undone %v", undo))
			}
			for _, undo := range []bool{true, false} {
				f.decided("bot_unarchive", id, "", undo)
				kept(fmt.Sprintf("an approved return, undone %v", undo))
			}
			if f.inChannelsNow("older") {
				t.Error("the bot from before was let in")
			}
		})
	}
}

// What a turn is told follows the switch, and only the section on Channels comes and goes.
func TestThePromptOfABotNotLetIntoChannelsHasNothingOfThem(t *testing.T) {
	t.Parallel()
	in := promptCases()["chat"]
	without, turn := BuildPrompt(in)
	in.Bot.CommsWakesEnabled = true
	with, sameTurn := BuildPrompt(in)
	if strings.Contains(without, "intelligence bot comms") || strings.Replace(with, channelsPrompt, "", 1) != without || turn != sameTurn {
		t.Errorf("without Channels the prompt is not the other one less their section:\n%s", without)
	}

	f := newEngineFixture(t)
	f.bot(f.ann, "helper")
	for _, on := range []bool{true, false} {
		f.topicWakes("helper", on)
		m := f.post("helper", "Hello")
		f.pass()
		_, args := f.turnStartArgs(t, m.TurnID)
		if strings.Contains(args.Prompt, channelsPrompt) != on {
			t.Errorf("let in %v, the prompt has the section on Channels: %v", on, !on)
		}
		if _, err := f.s.CancelTurn(f.ctx, f.ann, owner, "helper", m.TurnID); err != nil {
			t.Fatal(err)
		}
	}
}
