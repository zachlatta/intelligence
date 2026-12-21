package bot

import "testing"

// The drop_bot_pdw_capabilities migration removes pdw_capabilities from bots, bot_turns and
// bot_status so every bot gets full PDW access without per-bot capability lists.
func TestPDWCapabilitiesColumnsDropped(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	for _, rel := range []string{"bots", "bot_turns", "bot_status"} {
		var exists bool
		if err := f.d.Owner.QueryRow(f.ctx, `SELECT EXISTS (
			SELECT 1 FROM pg_attribute
			WHERE attrelid = ('public.' || $1)::regclass AND attname = 'pdw_capabilities' AND NOT attisdropped
		)`, rel).Scan(&exists); err != nil {
			t.Fatal(err)
		}
		if exists {
			t.Errorf("%s still has column pdw_capabilities", rel)
		}
	}
	b := f.bot(f.ann, "alpha-bot")
	role := "Still saves."
	if _, err := f.s.Update(f.ctx, f.ann, owner, b.Slug, Patch{Role: &role}); err != nil {
		t.Fatalf("saving a bot after dropping pdw_capabilities: %v", err)
	}
}
