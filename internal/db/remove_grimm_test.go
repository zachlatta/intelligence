package db_test

import (
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

// Grimm is gone: after every migration, no relation, column, function or comment in the public
// schema names it, hosts keep no Docker sandbox capability (container_*), and the read-only
// contract still holds.
func TestNothingNamesGrimmAfterMigrating(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	rows, err := d.Owner.Query(ctx, `
		SELECT 'relation ' || c.relname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public' AND c.relname ILIKE '%grimm%'
		UNION ALL
		SELECT 'column ' || c.relname || '.' || a.attname FROM pg_attribute a
		JOIN pg_class c ON c.oid = a.attrelid JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public' AND a.attnum > 0 AND NOT a.attisdropped
		  AND (a.attname ILIKE '%grimm%' OR (c.relname = 'hosts' AND a.attname LIKE 'container\_%'))
		UNION ALL
		SELECT 'function ' || p.proname FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
		WHERE n.nspname = 'public' AND (p.proname ILIKE '%grimm%' OR p.prosrc ILIKE '%grimm%')
		UNION ALL
		SELECT 'view ' || c.relname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public' AND c.relkind IN ('v', 'm') AND pg_get_viewdef(c.oid) ILIKE '%grimm%'
		UNION ALL
		SELECT 'comment on ' || c.relname || ': ' || d.description FROM pg_description d
		JOIN pg_class c ON c.oid = d.objoid JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public' AND d.description ILIKE '%grimm%'`)
	if err != nil {
		t.Fatal(err)
	}
	left, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range left {
		t.Errorf("still names Grimm: %s", l)
	}
	if err := db.CheckContract(ctx, d.Owner, d.Readonly); err != nil {
		t.Fatal(err)
	}
}
