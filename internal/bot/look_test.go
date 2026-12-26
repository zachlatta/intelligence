package bot

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/workflow"
)

// TestDefaultLook pins what a bot that chose no character looks like. ts/bots_next_mascot.test.tsx and the
// Android app's MascotTest pin the same: a bot is the same character everywhere.
func TestDefaultLook(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		shape, color, slug string
		primary            bool
		want               [2]string
	}{
		{"", "", "alpha-bot", false, [2]string{"cloud", "coral"}},
		{"", "", "beta-bot", false, [2]string{"cloud", "earth"}},
		{"", "", "helper", false, [2]string{"drop", "amber"}},
		{"", "", "alpha-bot", true, [2]string{"orb", "white"}},
		{"cloud", "", "alpha-bot", true, [2]string{"cloud", "white"}},
		{"", "pink", "alpha-bot", true, [2]string{"orb", "pink"}},
		{"flake", "blue", "alpha-bot", false, [2]string{"flake", "blue"}},
		{"gone", "gone", "alpha-bot", true, [2]string{"orb", "white"}}, // a look from a newer version
	} {
		shape, color := Look(c.shape, c.color, c.slug, c.primary)
		if got := [2]string{shape, color}; got != c.want {
			t.Errorf("Look(%q, %q, %q, %v) = %v, want %v", c.shape, c.color, c.slug, c.primary, got, c.want)
		}
	}
	if len(AvatarShapes) != 14 || len(AvatarColors) != 11 {
		t.Errorf("%d shapes and %d colours", len(AvatarShapes), len(AvatarColors))
	}
	for _, name := range slices.Concat(AvatarShapes, AvatarColors) {
		if !strings.Contains(workflow.BotCLIUsage, name) {
			t.Errorf("the help of intelligence bot does not say %s", name)
		}
	}
	seen := map[string]bool{}
	for _, slug := range []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k", "l", "m", "n", "o", "p"} {
		shape, color := Look("", "", slug, false)
		if !slices.Contains(AvatarShapes, shape) || !slices.Contains(AvatarColors, color) || color == "white" || color == "slate" {
			t.Errorf("%s is a %s %s", slug, color, shape)
		}
		seen[shape+color] = true
	}
	if len(seen) < 12 {
		t.Errorf("16 bots have only %d looks", len(seen))
	}
}

// TestAvatarIsKeptAndChecked: a bot's shape and colour are stored as given, read back through bot_status,
// cleared by an empty one, and refused when there is no such one; the database refuses it too.
func TestAvatarIsKeptAndChecked(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	sp := spec("helper")
	sp.AvatarShape, sp.AvatarColor, sp.Emoji = " cloud ", "coral", "🛠️"
	b, err := f.s.Create(f.ctx, f.ann, owner, sp)
	if err != nil || b.AvatarShape != "cloud" || b.AvatarColor != "coral" || b.Emoji != "🛠️" {
		t.Fatalf("created = %q %q %q, %v", b.AvatarShape, b.AvatarColor, b.Emoji, err)
	}
	var shape, color string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT avatar_shape, avatar_color FROM bot_status WHERE id = $1`, b.ID).Scan(&shape, &color); err != nil || shape != "cloud" || color != "coral" {
		t.Fatalf("bot_status = %q %q, %v", shape, color, err)
	}
	flake, empty, name := "flake", "", "Renamed"
	if b, err = f.s.Update(f.ctx, f.ann, owner, "helper", Patch{AvatarShape: &flake, AvatarColor: &empty}); err != nil || b.AvatarShape != "flake" || b.AvatarColor != "" {
		t.Fatalf("updated = %q %q, %v", b.AvatarShape, b.AvatarColor, err)
	}
	if b, err = f.s.Update(f.ctx, f.ann, owner, "helper", Patch{Name: &name}); err != nil || b.AvatarShape != "flake" {
		t.Fatalf("a rename changed the shape: %q, %v", b.AvatarShape, err)
	}
	for _, wrong := range []string{"Orb", "circle", "orb\n;"} {
		if _, err := f.s.Update(f.ctx, f.ann, owner, "helper", Patch{AvatarShape: &wrong}); Status(err) != 400 {
			t.Errorf("shape %q = %v", wrong, err)
		}
		if _, err := f.s.Update(f.ctx, f.ann, owner, "helper", Patch{AvatarColor: &wrong}); Status(err) != 400 {
			t.Errorf("colour %q = %v", wrong, err)
		}
	}
	sp = spec("other")
	sp.AvatarColor = "#ff0000"
	if _, err := f.s.Create(f.ctx, f.ann, owner, sp); Status(err) != 400 {
		t.Errorf("a new bot's colour #ff0000 = %v", err)
	}
	// the database's own check has the same names
	for _, s := range AvatarShapes {
		if _, err := f.d.Owner.Exec(f.ctx, `UPDATE bots SET avatar_shape = $2 WHERE id = $1`, b.ID, s); err != nil {
			t.Error(err)
		}
	}
	for _, c := range AvatarColors {
		if _, err := f.d.Owner.Exec(f.ctx, `UPDATE bots SET avatar_color = $2 WHERE id = $1`, b.ID, c); err != nil {
			t.Error(err)
		}
	}
	if _, err := f.d.Owner.Exec(f.ctx, `UPDATE bots SET avatar_shape = 'circle' WHERE id = $1`, b.ID); err == nil {
		t.Error("the database took the shape circle")
	}
}

// TestAvatarProposals: a proposal creates a bot with its look, changes it and undoes that; one filed
// before bots had a look, whose snapshots say nothing of it, leaves the look the bot has.
func TestAvatarProposals(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	tx, err := f.d.Owner.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(f.ctx) }()
	look := func(id string) [2]string {
		t.Helper()
		var l [2]string
		if err := tx.QueryRow(f.ctx, `SELECT avatar_shape, avatar_color FROM bots WHERE id = $1`, id).Scan(&l[0], &l[1]); err != nil {
			t.Fatal(err)
		}
		return l
	}
	_, before, proposed, err := f.s.PrepareProposalTx(f.ctx, tx, f.ann, "bot_create", "", "",
		json.RawMessage(`{"slug":"fern","name":"Fern","provider":"claude","model":"m","avatarShape":"clover","avatarColor":"emerald","ownerMain":true}`))
	if err != nil {
		t.Fatal(err)
	}
	id, _, _, err := f.s.ApplyProposalTx(f.ctx, tx, f.ann, "ann", "bot_create", "", before, proposed)
	if err != nil {
		t.Fatal(err)
	}
	if got := look(id); got != [2]string{"clover", "emerald"} {
		t.Fatalf("created as %v", got)
	}
	var background int
	if err := tx.QueryRow(f.ctx, `SELECT count(*) FROM bot_threads h JOIN bots b ON b.id = h.bot_id WHERE b.id = $1 AND b.owner_main AND h.is_background`, id).Scan(&background); err != nil || background != 1 {
		t.Fatalf("ownerMain made %d background threads, %v", background, err)
	}
	if _, _, _, err := f.s.PrepareProposalTx(f.ctx, tx, f.ann, "bot_update", "fern", "", json.RawMessage(`{"avatarShape":"circle"}`)); err == nil {
		t.Fatal("a proposal for the shape circle was taken")
	}
	_, before, proposed, err = f.s.PrepareProposalTx(f.ctx, tx, f.ann, "bot_update", "fern", "", json.RawMessage(`{"avatarShape":"","avatarColor":"pink"}`))
	if err != nil {
		t.Fatal(err)
	}
	var effects string
	if err := tx.QueryRow(f.ctx, `SELECT string_agg((e->>'label') || ': ' || (e->>'old') || ' > ' || (e->>'new') || ' ' || (e->>'effect'), '; ')
		FROM jsonb_array_elements(bot_setting_effects(bot_update_diff($1::jsonb, $2::jsonb))) e`, string(before), string(proposed)).Scan(&effects); err != nil {
		t.Fatal(err)
	}
	if want := "Colour: emerald > pink Changes the colour of this bot's character.; Shape: clover > (from its slug) Changes the shape of this bot's character."; effects != want {
		t.Errorf("the card says %q, want %q", effects, want)
	}
	_, after, stale, err := f.s.ApplyProposalTx(f.ctx, tx, f.ann, "ann", "bot_update", id, before, proposed)
	if err != nil || stale {
		t.Fatal(stale, err)
	}
	if got := look(id); got != [2]string{"", "pink"} {
		t.Fatalf("updated to %v", got)
	}
	if _, err := f.s.UndoProposalTx(f.ctx, tx, f.ann, "ann", "bot_update", id, before, after); err != nil {
		t.Fatal(err)
	}
	if got := look(id); got != [2]string{"clover", "emerald"} {
		t.Fatalf("undone to %v", got)
	}

	// filed before bots had a look
	_, before, proposed, err = f.s.PrepareProposalTx(f.ctx, tx, f.ann, "bot_update", "fern", "", json.RawMessage(`{"name":"Fern II"}`))
	if err != nil {
		t.Fatal(err)
	}
	old := func(raw []byte) []byte {
		m := map[string]any{}
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		delete(m, "avatarShape")
		delete(m, "avatarColor")
		out, _ := json.Marshal(m)
		return out
	}
	if _, _, stale, err := f.s.ApplyProposalTx(f.ctx, tx, f.ann, "ann", "bot_update", id, old(before), old(proposed)); err != nil || stale {
		t.Fatal(stale, err)
	}
	if got := look(id); got != [2]string{"clover", "emerald"} {
		t.Fatalf("an older proposal left %v", got)
	}
}
