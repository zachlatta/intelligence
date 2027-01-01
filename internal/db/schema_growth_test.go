package db_test

import (
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

// What the migrations leave is what they left at the baseline plus what each one since says on its
// schema-growth line, to the last column. Both ways: a drop that nobody wrote down would be the next
// feature's to spend.
//
// The baseline names the migrations it covers, and every other one needs a line, also one that sorts before
// the baseline's newest: branches merge late, so an old timestamp says nothing about which came first. Nobody
// edits the baseline to land a change, only to take in migrations that landed: their names, and on its first
// line what they change.
func TestSchemaGrowth(t *testing.T) {
	t.Parallel()
	baseline, err := os.ReadFile(strings.TrimPrefix(growthBaselineFile, "internal/db/"))
	if err != nil {
		t.Fatal(err)
	}
	if problem := growthProblem(t, dbtest.New(t), db.MigrationDir(), string(baseline)); problem != "" {
		t.Error(problem)
	}
}

const growthBaselineFile = "internal/db/testdata/schema_growth_baseline.txt"

// schemaSize counts what is in the public schema, schema_migrations too. A partition is its table's storage,
// not one more table. (There is none yet.)
func schemaSize(t *testing.T, d dbtest.DB) (size db.Growth) {
	t.Helper()
	if err := d.Owner.QueryRow(ctx, `WITH rel AS (SELECT oid, relkind FROM pg_class WHERE relnamespace = 'public'::regnamespace AND NOT relispartition)
		SELECT (SELECT count(*) FROM rel WHERE relkind IN ('r', 'p')), (SELECT count(*) FROM rel WHERE relkind IN ('v', 'm')),
			(SELECT count(*) FROM pg_attribute JOIN rel ON rel.oid = attrelid WHERE relkind IN ('r', 'p') AND attnum > 0 AND NOT attisdropped),
			(SELECT count(*) FROM pg_proc p WHERE pronamespace = 'public'::regnamespace
				AND NOT EXISTS (SELECT 1 FROM pg_depend WHERE classid = 'pg_proc'::regclass AND objid = p.oid AND deptype = 'e')),
			(SELECT count(*) FROM pg_trigger JOIN rel ON rel.oid = tgrelid WHERE NOT tgisinternal)`).
		Scan(&size[0], &size[1], &size[2], &size[3], &size[4]); err != nil {
		t.Fatal(err)
	}
	return size
}

// growthText is by as a line has it.
func growthText(by db.Growth) string {
	var kinds []string
	for i, n := range by {
		if n != 0 {
			kinds = append(kinds, fmt.Sprintf("%s %+d", db.GrowthKinds[i], n))
		}
	}
	if kinds == nil {
		return "none"
	}
	return strings.Join(kinds, ", ")
}

// growthProblem is how what dir's migrations left in d differs from what baseline and their lines say, "" when it
// does not. It then empties d and runs them again, those the baseline does not cover one by one, to say whose line
// is wrong.
func growthProblem(t *testing.T, d dbtest.DB, dir fs.FS, baseline string) string {
	t.Helper()
	plus := func(a, b db.Growth, sign int) db.Growth {
		for i := range a {
			a[i] += sign * b[i]
		}
		return a
	}
	migrate := func(files fstest.MapFS) db.Growth {
		t.Helper()
		if err := db.MigrateFrom(ctx, d.Owner, files); err != nil {
			t.Fatal(err)
		}
		return schemaSize(t, d)
	}
	entries, err := fs.ReadDir(dir, ".")
	if err != nil {
		t.Fatal(err)
	}
	start, _, err := db.SchemaGrowth(baseline)
	if err != nil {
		t.Fatalf("the baseline's first line: %v", err)
	}
	names, covered, files := strings.Fields(baseline), fstest.MapFS{}, fstest.MapFS{}
	sum, unread := start, false
	for _, e := range entries {
		b, err := fs.ReadFile(dir, e.Name())
		if err != nil {
			t.Fatal(err)
		}
		if slices.Contains(names, e.Name()) {
			covered[e.Name()] = &fstest.MapFile{Data: b}
			continue
		}
		files[e.Name()] = &fstest.MapFile{Data: b}
		by, _, err := db.SchemaGrowth(string(b))
		sum, unread = plus(sum, by, 1), unread || err != nil
	}
	left := schemaSize(t, d)
	if left == sum && !unread {
		return ""
	}

	out := fmt.Sprintf("The migrations leave %s.\nBeyond what the baseline and the schema-growth lines say: %s.\n", growthText(left), growthText(plus(left, sum, -1)))
	if _, err := d.Owner.Exec(ctx, `DROP SCHEMA public CASCADE; CREATE SCHEMA public`); err != nil {
		t.Fatal(err)
	}
	size, wrong := migrate(covered), false
	cut := size == start
	if !cut {
		out += "The migrations that the baseline names leave " + growthText(size) + ", and its first line says " + growthText(start) + ".\n"
	}
	for _, e := range entries {
		file := files[e.Name()]
		if file == nil {
			continue
		}
		now := migrate(fstest.MapFS{e.Name(): file})
		by := plus(now, size, -1)
		size = now
		said, there, err := db.SchemaGrowth(string(file.Data))
		switch {
		case err != nil:
			out += fmt.Sprintf("%s has a schema-growth line that cannot be read: %v. Make it:\n", e.Name(), err)
		case by == said:
			continue
		case there:
			out += fmt.Sprintf("%s says %s. Make it:\n", e.Name(), growthText(said))
		default:
			out += fmt.Sprintf("%s has no schema-growth line. Add:\n", e.Name())
		}
		wrong = true
		out += "    -- schema-growth: " + growthText(by)
		if slices.Max(by[:]) > 0 {
			out += " (<why nothing that exists fits>)"
		}
		out += "\n"
	}
	if wrong { // the merge queue refuses an edit of a migration that ran
		out += "One that is on main already stays as it is: add its name to " + growthBaselineFile + ", and what it changes to the numbers on that file's first line. " +
			"Land that by itself, in a change with no migration: the merge queue tests a change's migrations against the copy of this file that main has.\n"
	} else if cut {
		out += "Each line is right where the baseline ran first, as in production, and a new database ends up with something else: " +
			"one that sorts before the baseline's newest came after it. Name it by the current time, if it has not landed.\n"
	}
	return out + db.InsteadOfATable
}

const (
	growthFirst    = "20261201T0000_first.sql"
	growthCut      = "20261203T0000_cut.sql"
	growthBaseline = "-- schema-growth: tables +3, views +2, columns +5, functions +1 (these, and schema_migrations)\n" + growthFirst + "\n" + growthCut + "\n"
)

// growthAfter is growthProblem for a small schema and the migrations added to it.
func growthAfter(t *testing.T, d dbtest.DB, added map[string]string) string {
	t.Helper()
	dir := fstest.MapFS{
		growthFirst: {Data: []byte(`CREATE TABLE hosts (name text, seen date); CREATE VIEW host_names AS SELECT name FROM hosts;
			CREATE FUNCTION touch() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NEW; END $$;`)},
		growthCut: {Data: []byte(`DROP VIEW IF EXISTS note_bodies; CREATE TABLE notes (body text); CREATE VIEW note_kinds AS SELECT 'plain' AS kind;`)},
	}
	for name, sql := range added {
		dir[name] = &fstest.MapFile{Data: []byte(sql)}
	}
	if _, err := d.Owner.Exec(ctx, `DROP SCHEMA public CASCADE; CREATE SCHEMA public`); err != nil {
		t.Fatal(err)
	}
	if err := db.MigrateFrom(ctx, d.Owner, dir); err != nil {
		t.Fatal(err)
	}
	return growthProblem(t, d, dir, growthBaseline)
}

// What each migration changes, and so the line that the test asks it for.
func TestSchemaGrowthNamesTheMigrationAndItsLine(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	const added, why = "20261204T0000_added.sql", " (<why nothing that exists fits>)"
	for _, tt := range []struct{ name, file, sql, line string }{ // line "": nothing changes, and it need not say so
		{"replaced", added, `CREATE OR REPLACE VIEW host_names AS SELECT name, seen FROM hosts; CREATE OR REPLACE FUNCTION touch() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NULL; END $$;`, ""},
		{"a view dropped and made again", added, `DROP VIEW host_names; CREATE VIEW host_names AS SELECT seen FROM hosts;`, ""},
		{"a table for the migration alone", added, `CREATE TEMP TABLE kept ON COMMIT DROP AS SELECT 1 AS id; CREATE TEMP TABLE also (id int); DROP TABLE also;`, ""},
		{"a table", added, `CREATE TABLE widgets (id bigint PRIMARY KEY, name text, kind text);`, "tables +1, columns +3" + why},
		{"a partitioned table", added, `CREATE TABLE logs (at date, line text) PARTITION BY RANGE (at); CREATE TABLE logs_old PARTITION OF logs DEFAULT;
			CREATE TRIGGER logged BEFORE INSERT ON logs FOR EACH ROW EXECUTE FUNCTION touch();`, "tables +1, columns +2, triggers +1" + why},
		{"columns", added, `ALTER TABLE hosts ADD COLUMN a int, ADD COLUMN b int; ALTER TABLE hosts DROP COLUMN seen CASCADE;`, "columns +1" + why},
		{"a table dropped with its view", added, `DROP TABLE hosts CASCADE;`, "tables -1, views -1, columns -2"},
		{"a table in place of a view", added, `DROP VIEW host_names; CREATE TABLE host_names (name text);`, "tables +1, views -1, columns +1" + why},
		{"a function and a trigger", added, `CREATE FUNCTION f() RETURNS int LANGUAGE sql AS $$ SELECT 1 $$; CREATE TRIGGER touched BEFORE INSERT ON hosts FOR EACH ROW EXECUTE FUNCTION touch();`, "functions +1, triggers +1" + why},
		{"one merged late, before the baseline's newest", "20261202T0000_late.sql", `CREATE VIEW late AS SELECT 1 AS n;`, "views +1" + why},
	} {
		t.Run(tt.name, func(t *testing.T) {
			with := func(line string) string {
				return growthAfter(t, d, map[string]string{
					tt.file:                         line + "\n" + tt.sql,
					"20261204T0001_other.sql":       "-- schema-growth: columns +1 (notes have no other place for it)\nALTER TABLE notes ADD COLUMN kind text;",
					"20261204T0002_not_counted.sql": "CREATE INDEX notes_body ON notes (body);",
				})
			}
			said := "-- schema-growth: " + strings.Replace(tt.line, why, " (a test)", 1)
			if tt.line == "" {
				said = "-- schema-growth: none"
			}
			if got := with(said); got != "" {
				t.Errorf("with its line:\n%s", got)
			}
			got := with("")
			if tt.line == "" {
				if got != "" {
					t.Errorf("without a line:\n%s", got)
				}
				return
			}
			if want := tt.file + " has no schema-growth line. Add:\n    -- schema-growth: " + tt.line + "\n"; !strings.Contains(got, want) {
				t.Errorf("without a line:\n%s\nwant %q", got, want)
			}
			got = with("-- schema-growth: tables +7 (a guess)")
			if want := tt.file + " says tables +7. Make it:\n    -- schema-growth: " + tt.line + "\n"; !strings.Contains(got, want) {
				t.Errorf("with a wrong line:\n%s\nwant %q", got, want)
			}
			for _, innocent := range []string{growthFirst, growthCut, "other", "not_counted"} {
				if strings.Contains(got, innocent) {
					t.Errorf("it blames %s:\n%s", innocent, got)
				}
			}
		})
	}
}

// When more than one line is wrong, or none is and the sum still does not fit.
func TestSchemaGrowthSaysWhatIsOff(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	for _, tt := range []struct {
		name  string
		added map[string]string
		want  []string
	}{
		{"two with no line", map[string]string{
			"20261204T0000_a.sql": "CREATE TABLE a (id int);",
			"20261204T0000_b.sql": "ALTER TABLE a ADD COLUMN n int; CREATE VIEW b AS SELECT n FROM a;",
		}, []string{"lines say: tables +1, views +1, columns +2.\n", "_a.sql has no schema-growth line. Add:\n    -- schema-growth: tables +1, columns +1 (", "_b.sql has no schema-growth line. Add:\n    -- schema-growth: views +1, columns +1 (", "\nOne that is on main already ", "\nBefore a new table, "}},
		{"a drop that nobody wrote down", map[string]string{"20261204T0000_a.sql": "DROP TABLE notes;"}, []string{"lines say: tables -1, columns -1.\n", "Add:\n    -- schema-growth: tables -1, columns -1\n"}},
		{"one it cannot read", map[string]string{"20261204T0000_a.sql": "-- schema-growth: table +1 (x)\nCREATE TABLE a (id int);"},
			[]string{"_a.sql has a schema-growth line that cannot be read", "Make it:\n    -- schema-growth: tables +1, columns +1 ("}},
		{"one it cannot read, and nothing is off", map[string]string{"20261204T0000_a.sql": "-- schema-growth: nothing\nCREATE INDEX notes_body ON notes (body);"},
			[]string{"_a.sql has a schema-growth line that cannot be read", "Make it:\n    -- schema-growth: none\n"}},
		// production ran the baseline first and keeps the view, which a new database loses
		{"one that the baseline undoes in a new database", map[string]string{"20261202T0000_late.sql": "-- schema-growth: views +1 (a test)\nCREATE VIEW note_bodies AS SELECT 1 AS n;"},
			[]string{"lines say: views -1.\n", "Each line is right"}},
	} {
		got := growthAfter(t, d, tt.added)
		for _, want := range tt.want {
			if !strings.Contains(got, want) {
				t.Errorf("%s:\n%s\nwant %q", tt.name, got, want)
			}
		}
	}
}

func TestSchemaGrowthLine(t *testing.T) {
	t.Parallel()
	const sql = "CREATE TABLE widgets (id int);\n"
	for _, tt := range []struct {
		line string
		want db.Growth
		err  string // "": it reads
	}{
		{"-- schema-growth: tables +1, columns +9, views -2 (no table has rows like these)", db.Growth{1, -2, 9}, ""},
		{"  --schema-growth:functions +1,triggers +2 (every write (of any kind) has to be seen)  \r", db.Growth{0, 0, 0, 1, 2}, ""},
		{"-- Schema-Growth: Tables -1, Columns -12", db.Growth{-1, 0, -12}, ""},
		{"-- schema-growth: tables -1 (nothing reads it)", db.Growth{-1}, ""},
		{"-- schema-growth: none", db.Growth{}, ""},
		{"-- schema-growth: none (the same view, with one more column)", db.Growth{}, ""},

		{"-- schema-growth: tables +1", db.Growth{}, "a reason"},
		{"-- schema-growth: tables +1 ( )", db.Growth{}, "a reason"},
		{"-- schema-growth: tables +1, columns +9 (<why nothing that exists fits>)", db.Growth{}, "a reason"},
		{"-- schema-growth: tables +1 (a reason that goes on", db.Growth{}, "one line"},
		{"-- schema-growth: tables +1 (a reason) and more", db.Growth{}, "one line"},
		{"-- schema-growth: table +1 (x)", db.Growth{}, `"table +1"`},
		{"-- schema-growth: tables 1 (x)", db.Growth{}, `"tables 1"`},
		{"-- schema-growth: tables +0", db.Growth{}, `"tables +0"`},
		{"-- schema-growth: +1 tables (x)", db.Growth{}, `"+1 tables"`},
		{"-- schema-growth: tables +1 columns +2 (x)", db.Growth{}, `"tables +1 columns +2"`},
		{"-- schema-growth: tables +99999999999999999999 (x)", db.Growth{}, `"tables +99999999999999999999"`},
		{"-- schema-growth: tables +1, tables +1 (x)", db.Growth{}, "twice"},
		{"-- schema-growth: none, columns +1 (x)", db.Growth{}, `"none"`},
		{"-- schema-growth:", db.Growth{}, `""`},
		{"-- schema-growth tables -1", db.Growth{}, "colon"},
		{"-- schema-growth: tables -1\n-- schema-growth: views -1", db.Growth{}, "more than one"},
	} {
		got, said, err := db.SchemaGrowth("-- what it is for\n" + tt.line + "\n" + sql)
		if !said || got != tt.want || (err == nil) != (tt.err == "") || err != nil && !strings.Contains(err.Error(), tt.err) {
			t.Errorf("%q = %v, %v, %v, want %v and an error with %q", tt.line, got, said, err, tt.want, tt.err)
		}
	}
	for _, none := range []string{sql, "-- it has no schema-growth: tables +1 (x)\n" + sql, "SELECT 1; -- schema-growth: none\n", "-- schema-growths: none\n"} {
		if got, said, err := db.SchemaGrowth(none); said || err != nil || got != (db.Growth{}) {
			t.Errorf("%q = %v, %v, %v, want no line", none, got, said, err)
		}
	}
}
