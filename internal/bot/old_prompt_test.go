package bot

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// newEngineFixtureBefore opens a fresh database migrated up to (but not including) the shipped
// migration whose name ends in suffix, cloned from dbtest's upgrade milestone templates.
func newEngineFixtureBefore(t *testing.T, suffix string) *engineFixture {
	t.Helper()
	d := dbtest.NewBeforeMigration(t, suffix)
	f := &engineFixture{fixture: &fixture{t: t, ctx: t.Context(), d: d, clock: &clock{t: t0}, push: &pushed{}}}
	f.s = &Store{DB: d.Owner, Now: f.clock.Now, Push: f.push}
	f.e = NewEngine(f.s)
	f.e.Logf = t.Logf
	return f
}

// migrate runs the migrations that are left, as a deploy does.
func (f *engineFixture) migrate() {
	f.t.Helper()
	if err := db.Migrate(f.ctx, f.d.Owner); err != nil {
		f.t.Fatal(err)
	}
}

// wantTheOnePrompt starts a turn of bot slug and checks that it is given today's prompt.
func (f *engineFixture) wantTheOnePrompt(slug string) {
	f.t.Helper()
	if _, err := f.s.PutFile(f.ctx, f.ann, owner, slug, hostclient.BotSkillPath("alpha"), "---\nname: alpha\ndescription: Alpha summary\n---\nBody.", "new"); err != nil {
		f.t.Fatal(err)
	}
	m, err := f.s.PostMessage(f.ctx, f.ann, owner, slug, "", "Hello")
	if err != nil {
		f.t.Fatal(err)
	}
	f.pass()
	_, args := f.turnStartArgs(f.t, m.TurnID)
	for _, want := range []string{"## About the owner\n\n- Ask before sending.", "- " + hostclient.BotSkillPath("alpha") + " — Alpha summary\n", "**Shared skills** (fleet-wide:",
		"after a line with only `Details`", "bot notify --reason decision|asked|urgent", ackPrompt} {
		if !strings.Contains(args.Prompt, want) {
			f.t.Errorf("%s's prompt lacks %q", slug, want)
		}
	}
	for _, old := range []string{"Your memory, skills and pages are yours alone", "Always say, in a line each", "bot notify --title"} {
		if strings.Contains(args.Prompt, old) {
			f.t.Errorf("%s's prompt has an earlier rule (%q)", slug, old)
		}
	}
}

// A database from before the old prompt went works as it is, and goes on working for the server from before: what
// is made and changed now leaves bots.legacy_prompt there and false, for that server to read and write.
func TestADatabaseFromBeforeTheOldPromptWentWorksBothWays(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	if _, err := f.s.PutOwnerRules(f.ctx, f.ann, owner, "- Ask before sending.", "new"); err != nil {
		t.Fatal(err)
	}
	// as the server from before made a bot
	f.exec(`INSERT INTO bots (account_id, slug, name, provider, model, bg_provider, bg_model, legacy_prompt)
		VALUES ($1, 'from-before', 'From Before', 'claude', 'claude-opus-5-5', 'claude', 'claude-haiku-5-5', false)`, f.ann)
	f.exec(`INSERT INTO bot_threads (account_id, bot_id, title, is_default) SELECT account_id, id, 'Main', true FROM bots WHERE slug = 'from-before'`)
	f.wantTheOnePrompt("from-before")

	f.bot(f.ann, "made-now")
	role := "Waters the plants."
	for _, slug := range []string{"from-before", "made-now"} {
		if _, err := f.s.Update(f.ctx, f.ann, owner, slug, Patch{Role: &role}); err != nil {
			t.Fatal(err)
		}
	}
	if err := pgx.BeginFunc(f.ctx, f.s.DB, func(tx pgx.Tx) error {
		_, before, proposed, err := f.s.PrepareProposalTx(f.ctx, tx, f.ann, "bot_create", "", "",
			json.RawMessage(`{"slug":"proposed-now","name":"Proposed Now","provider":"claude","model":"claude-opus-5-5","bgProvider":"claude","bgModel":"claude-haiku-5-5"}`))
		if err != nil {
			return err
		}
		_, _, _, err = f.s.ApplyProposalTx(f.ctx, tx, f.ann, "account:ann", "bot_create", "", before, proposed)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	if n := f.count(`SELECT count(*) FROM bots WHERE legacy_prompt IS FALSE`); n != 3 {
		t.Errorf("legacy_prompt is false for %d bots, want all 3", n)
	}
	if n := f.count(`SELECT count(*) FROM bot_status WHERE legacy_prompt IS FALSE`); n != 3 {
		t.Errorf("bot_status has legacy_prompt false for %d bots, want all 3", n)
	}
	if n := f.count(`SELECT count(*) FROM information_schema.columns WHERE table_schema = 'public' AND table_name = 'bots' AND column_name = 'legacy_prompt'
		AND data_type = 'boolean' AND is_nullable = 'NO' AND column_default = 'false'`); n != 1 {
		t.Error("bots.legacy_prompt is not the column the server from before knows")
	}
	// as that server changes a bot
	f.exec(`UPDATE bots SET role = 'Rests.', legacy_prompt = false WHERE slug = 'made-now'`)
	if b, err := f.s.Get(f.ctx, f.ann, "made-now"); err != nil || b.Role != "Rests." {
		t.Errorf("after the server from before changed it: role %q (%v)", b.Role, err)
	}
	if err := db.CheckContract(f.ctx, f.d.Owner, f.d.Readonly); err != nil {
		t.Errorf("contract: %v", err)
	}
}

// Nothing reads the column: a bot from before it, which it is true for, has the one prompt too.
func TestABotFromBeforeTheColumnHasTheOnePrompt(t *testing.T) {
	t.Parallel()
	f := newEngineFixtureBefore(t, "_bot_owner_rules.sql")
	if err := f.d.Owner.QueryRow(f.ctx, `INSERT INTO accounts (username, password_hash, role_name) VALUES ('ann', 'x', 'role_ann') RETURNING id`).Scan(&f.ann); err != nil {
		t.Fatal(err)
	}
	f.enroll(f.ann, "host-1")
	f.exec(`INSERT INTO bots (account_id, slug, name, provider, model, bg_provider, bg_model, host)
		VALUES ($1, 'example-bot', 'Example Bot', 'claude', 'claude-opus-5-5', 'claude', 'claude-haiku-5-5', 'host-1')`, f.ann)
	f.exec(`INSERT INTO bot_threads (account_id, bot_id, title, is_default) SELECT account_id, id, 'Main', true FROM bots`)
	f.migrate()
	if n := f.count(`SELECT count(*) FROM bots WHERE legacy_prompt`); n != 1 {
		t.Fatalf("legacy_prompt is true for %d bots, want the one from before it", n)
	}
	if _, err := f.s.PutOwnerRules(f.ctx, f.ann, owner, "- Ask before sending.", "new"); err != nil {
		t.Fatal(err)
	}
	f.wantTheOnePrompt("example-bot")
}

// saying is snapshot raw as a server that had the old prompt stored it: with legacyPrompt as given, or, nil, without.
func saying(t *testing.T, raw []byte, legacy *bool) []byte {
	t.Helper()
	var snap map[string]any
	if err := json.Unmarshal(raw, &snap); err != nil {
		t.Fatal(err)
	}
	if _, ok := snap["legacyPrompt"]; ok {
		t.Errorf("a snapshot made now names legacyPrompt: %s", raw)
	}
	if legacy != nil {
		snap["legacyPrompt"] = *legacy
	}
	out, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func wantOldPromptGone(t *testing.T, what string, err error) {
	t.Helper()
	var refused *workflow.Refusal
	if !errors.As(err, &refused) || refused.Conflict || refused.Forbidden || !strings.Contains(refused.Msg, "the old prompt is gone") {
		t.Errorf("%s = %v, want it refused, as the old prompt is gone", what, err)
	}
}

// A stored change that names legacyPrompt applies and is undone, all but that; one that would turn it on is refused.
func TestStoredUpdatesThatNameTheOldPrompt(t *testing.T) {
	t.Parallel()
	on, off := boolPtr(true), boolPtr(false)
	for name, tc := range map[string]struct {
		before, proposed *bool
		refused          bool
	}{
		"from before the setting": {nil, nil, false},
		"off, and stays off":      {off, off, false},
		"turns it off":            {on, off, false},
		"on, and stays on":        {on, on, false},
		"turns it on":             {off, on, true},
		"turns it on, unsaid":     {nil, on, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			b := f.bot(f.ann, "example-bot")
			role := func(want string) {
				t.Helper()
				if got, err := f.s.Get(f.ctx, f.ann, b.ID); err != nil || got.Role != want {
					t.Errorf("role %q (%v), want %q", got.Role, err, want)
				}
			}
			var before, after []byte
			err := pgx.BeginFunc(f.ctx, f.s.DB, func(tx pgx.Tx) error {
				_, was, proposed, err := f.s.PrepareProposalTx(f.ctx, tx, f.ann, "bot_update", b.ID, "", json.RawMessage(`{"role":"Waters the plants."}`))
				if err != nil {
					return err
				}
				before = saying(t, was, tc.before)
				var stale bool
				_, after, stale, err = f.s.ApplyProposalTx(f.ctx, tx, f.ann, "account:ann", "bot_update", b.ID, before, saying(t, proposed, tc.proposed))
				if stale {
					t.Error("it is stale")
				}
				return err
			})
			if tc.refused {
				wantOldPromptGone(t, "applying it", err)
				role(b.Role)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			role("Waters the plants.")

			var undone []byte
			if err := pgx.BeginFunc(f.ctx, f.s.DB, func(tx pgx.Tx) error {
				var err error
				undone, err = f.s.UndoProposalTx(f.ctx, tx, f.ann, "account:ann", "bot_update", b.ID, before, saying(t, after, tc.proposed))
				return err
			}); err != nil {
				t.Fatal(err)
			}
			role(b.Role)
			var snap BotSnapshot
			if err := json.Unmarshal(undone, &snap); err != nil {
				t.Fatal(err)
			}
			var want []string
			if tc.before == on {
				want = []string{oldPromptStaysGone}
			}
			if snap.LegacyPrompt != nil || !slices.Equal(snap.StaysEnded, want) {
				t.Errorf("undone: legacyPrompt %v, what did not come back %q, want none and %q", snap.LegacyPrompt, snap.StaysEnded, want)
			}
			var legacy bool
			if err := f.d.Owner.QueryRow(f.ctx, `SELECT legacy_prompt FROM bots WHERE id = $1`, b.ID).Scan(&legacy); err != nil || legacy {
				t.Errorf("legacy_prompt = %v (%v), want false", legacy, err)
			}
		})
	}
}

// So do the stored proposals that make, archive and bring back a bot.
func TestStoredLifecycleProposalsThatNameTheOldPrompt(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	const made = `{"slug":"example-bot","name":"Example Bot","provider":"claude","model":"claude-opus-5-5","bgProvider":"claude","bgModel":"claude-haiku-5-5"}`
	// decide applies op, stored with legacyPrompt as given, and, with undo, undoes it.
	decide := func(op, id, raw string, legacy, undo bool) (string, error) {
		t.Helper()
		f.clock.Add(time.Minute)
		var after, before []byte
		err := pgx.BeginFunc(f.ctx, f.s.DB, func(tx pgx.Tx) error {
			_, was, proposed, err := f.s.PrepareProposalTx(f.ctx, tx, f.ann, op, id, "", json.RawMessage(raw))
			if err != nil {
				return err
			}
			if before = was; op != "bot_create" {
				before = saying(t, was, &legacy)
			}
			var stale bool
			id, after, stale, err = f.s.ApplyProposalTx(f.ctx, tx, f.ann, "account:ann", op, id, before, saying(t, proposed, &legacy))
			if stale {
				t.Errorf("%s is stale", op)
			}
			return err
		})
		if err != nil || !undo {
			return id, err
		}
		return id, pgx.BeginFunc(f.ctx, f.s.DB, func(tx pgx.Tx) error {
			_, err := f.s.UndoProposalTx(f.ctx, tx, f.ann, "account:ann", op, id, before, after)
			return err
		})
	}

	_, err := decide("bot_create", "", made, true, false)
	wantOldPromptGone(t, "making a bot with it", err)
	if _, err := f.s.Get(f.ctx, f.ann, "example-bot"); !errors.Is(err, ErrNotFound) {
		t.Errorf("a refused bot = %v, want none", err)
	}
	id, err := decide("bot_create", "", made, false, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, legacy := range []bool{false, true} { // true: the bot had it, and nothing here turns it on
		if _, err := decide("bot_delete", id, "", legacy, true); err != nil {
			t.Errorf("archive and undo with %v: %v", legacy, err)
		}
		if _, err := decide("bot_delete", id, "", legacy, false); err != nil {
			t.Errorf("archive with %v: %v", legacy, err)
		}
		if _, err := decide("bot_unarchive", id, "", legacy, false); err != nil {
			t.Errorf("bring back with %v: %v", legacy, err)
		}
		if _, err := f.s.Get(f.ctx, f.ann, id); err != nil {
			t.Errorf("brought back with %v: %v", legacy, err)
		}
	}
}

// A request that asks for the old prompt is refused, however it writes it; one that says false, as a page from
// before does with each save, is taken, and nothing is kept of it.
func TestARequestCannotTurnTheOldPromptOn(t *testing.T) {
	t.Parallel()
	for _, on := range []string{`{"legacyPrompt":true}`, `{"LEGACYPROMPT":true}`, `{"legacyPrompt":false,"legacyPrompt":true}`, `{"legacyPrompt":"true"}`, `{"legacyPrompt":1}`} {
		for name, into := range map[string]any{"a new bot": &Spec{}, "a change": &Patch{}, "a proposed change": &ProposalPatch{}} {
			if err := json.Unmarshal([]byte(on), into); Status(err) != http.StatusBadRequest || !strings.Contains(err.Error(), "the old prompt is gone") {
				t.Errorf("%s with %s = %v, want it refused, as the old prompt is gone", name, on, err)
			}
		}
	}
	for _, in := range []string{`{"legacyPrompt":false}`, `{"legacyPrompt":null}`, `{}`} {
		for _, into := range []any{&Spec{}, &Patch{}, &ProposalPatch{}} {
			if err := json.Unmarshal([]byte(in), into); err != nil {
				t.Errorf("%T from %s: %v", into, in, err)
			}
			if out, err := json.Marshal(into); err != nil || strings.Contains(string(out), "legacyPrompt") {
				t.Errorf("%T sends legacyPrompt on: %s (%v)", into, out, err)
			}
		}
	}

	f := newFixture(t)
	b := f.bot(f.ann, "example-bot")
	prepare := func(op, ref, raw string) (proposed []byte, err error) {
		t.Helper()
		err = pgx.BeginFunc(f.ctx, f.s.DB, func(tx pgx.Tx) error {
			var err error
			_, _, proposed, err = f.s.PrepareProposalTx(f.ctx, tx, f.ann, op, ref, "", json.RawMessage(raw))
			return err
		})
		return proposed, err
	}
	_, err := prepare("bot_update", b.ID, `{"role":"Rests.","legacyPrompt":true}`)
	wantOldPromptGone(t, "proposing it for a bot", err)
	_, err = prepare("bot_create", "", `{"slug":"other-bot","name":"Other Bot","legacyPrompt":true}`)
	wantOldPromptGone(t, "proposing a bot with it", err)
	if proposed, err := prepare("bot_update", b.ID, `{"role":"Rests.","legacyPrompt":false}`); err != nil {
		t.Errorf("a proposal that says false: %v", err)
	} else {
		saying(t, proposed, nil) // it does not name it
	}
	if _, err := prepare("bot_update", b.ID, `{"legacyPrompt":false}`); err == nil || !strings.Contains(err.Error(), "at least one") {
		t.Errorf("a proposal of nothing else = %v, want it refused as empty", err)
	}
}
