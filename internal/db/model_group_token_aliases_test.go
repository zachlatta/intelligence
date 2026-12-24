package db_test

import (
	"slices"
	"testing"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

const tokenAliasesMigration = "20261224T1733_model_group_token_aliases.sql"

// The A Tier and S Tier groups get IDs that match their names, and keep their old ones as aliases.
// Any other group (another name, deleted, or whose new ID is taken) keeps its ID.
func TestTierModelGroupsGetNewTokensAndKeepTheOldAsAliases(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	if _, err := d.Owner.Exec(ctx, `DROP SCHEMA public CASCADE; CREATE SCHEMA public`); err != nil {
		t.Fatal(err)
	}
	if err := db.MigrateFrom(ctx, d.Owner, shippedMigrations(t, tokenAliasesMigration)); err != nil {
		t.Fatalf("previous schema: %v", err)
	}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO accounts (id, username, password_hash, role_name)
			SELECT n, 'upgrade-' || n, 'x', 'upgrade_reader_' || n FROM generate_series(1, 4) n;
		INSERT INTO model_groups (account_id, name, token, revision, deleted_at) VALUES
			(1, 'A Tier', 'a_tier_models_model', 2, NULL), (1, 's tier', 'frontier_models_model', 13, NULL), (1, 'Fast', 'fast_model', 1, NULL),
			(2, 'Frontier Models', 'frontier_models_model', 1, NULL),
			(3, 'S Tier', 'frontier_models_model', 1, now()),
			(4, 'S Tier', 'frontier_models_model', 1, NULL), (4, 'Another', 's_tier_model', 1, now())`); err != nil {
		t.Fatal(err)
	}
	if err := db.MigrateFrom(ctx, d.Owner, shippedMigrations(t, "")); err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	got := strings1(t, d.Owner, `SELECT concat_ws(' ', account_id, token, token_aliases, revision) FROM model_groups ORDER BY account_id, token`)
	if want := []string{
		"1 a_tier_model {a_tier_models_model} 2", "1 fast_model {} 1", "1 s_tier_model {frontier_models_model} 13",
		"2 frontier_models_model {} 1",
		"3 frontier_models_model {} 1",
		"4 frontier_models_model {} 1", "4 s_tier_model {} 1",
	}; !slices.Equal(got, want) {
		t.Errorf("groups = %q\nwant %q", got, want)
	}
}
