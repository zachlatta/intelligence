package bot

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
)

// The bot_container_turns migration renames the retired pdw_write capability to
// pdw_propose_mutation in every bot (keeping the rest and their order, with no duplicate), so a bot
// saved with it before reaches proposals as it did and can still be saved.
func TestMigrationRenamesPDWWrite(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	set := map[string]string{
		"writer": `["pdw_read", "pdw_write", "skills_read"]`,
		"both":   `["pdw_propose_mutation", "pdw_write"]`,
		"reader": `["pdw_read"]`,
		"none":   `[]`,
	}
	for slug, caps := range set {
		b := f.bot(f.ann, slug)
		if _, err := f.d.Owner.Exec(f.ctx, `UPDATE bots SET pdw_capabilities = $2::jsonb WHERE id = $1`, b.ID, caps); err != nil {
			t.Fatal(err)
		}
	}
	sql, err := os.ReadFile("../db/migrations/20261221T0032_bot_container_turns.sql")
	if err != nil {
		t.Fatal(err)
	}
	const marker = "-- pdw_write is retired"
	_, rename, ok := strings.Cut(string(sql), marker)
	if !ok {
		t.Fatal("no pdw_write rename in the migration")
	}
	rename = marker + rename
	for range 2 { // and it is idempotent
		if _, err := f.d.Owner.Exec(f.ctx, rename); err != nil {
			t.Fatal(err)
		}
	}
	for slug, want := range map[string][]string{
		"writer": {"pdw_read", "pdw_propose_mutation", "skills_read"},
		"both":   {"pdw_propose_mutation"},
		"reader": {"pdw_read"},
		"none":   {},
	} {
		var raw []byte
		if err := f.d.Owner.QueryRow(f.ctx, `SELECT pdw_capabilities FROM bots WHERE slug = $1`, slug).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var got []string
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got, want) && !(len(got) == 0 && len(want) == 0) {
			t.Fatalf("%s's capabilities = %v, want %v", slug, got, want)
		}
	}
	role := "Still saves."
	if _, err := f.s.Update(f.ctx, f.ann, owner, "writer", Patch{Role: &role}); err != nil {
		t.Fatalf("saving a migrated bot: %v", err)
	}
}
