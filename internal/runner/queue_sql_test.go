package runner

import (
	"strings"
	"testing"
)

func TestMigrationLiteralAndReferenceProofs(t *testing.T) {
	t.Parallel()
	for _, sql := range []string{
		"ALTER TABLE beds ADD soil text NOT NULL DEFAULT E'\\n' CHECK (soil IN ('n'))",
		"ALTER TABLE beds ADD soil text DEFAULT e'\\156' CHECK (soil IN ('156'))",
		"ALTER TABLE beds ADD soil text DEFAULT E'\\x6e' CHECK (soil IN ('x6e'))",
		"ALTER TABLE beds ADD soil text DEFAULT 'n' CHECK (soil IN (E'\\n'))",
		"ALTER TABLE beds ADD soil text DEFAULT 'a\\b'",
		"ALTER TABLE beds ADD plot int DEFAULT 1 REFERENCES plots(id) ON DELETE SET NULL",
		"ALTER TABLE beds ADD plot int REFERENCES plots(id) ON DELETE SET NULL DEFAULT 1",
		"ALTER TABLE beds ADD plot int REFERENCES plots(id) ON DELETE SET NULL NOT NULL",
		"ALTER TABLE beds ADD plot int REFERENCES plots(id) ON DELETE SET NULL ON UPDATE CASCADE",
		"CREATE TABLE b(a int NOT NULL REFERENCES beds(id) ON DELETE SET NULL); INSERT INTO b VALUES(1)",
		"CREATE TABLE b(a int REFERENCES beds(id) ON DELETE SET NULL PRIMARY KEY)",
		"CREATE TABLE b(a int REFERENCES beds(id) ON DELETE SET NULL, PRIMARY KEY (a))",
		"CREATE TABLE b(CHECK (a IS NOT NULL), a int REFERENCES beds(id) ON DELETE SET NULL)",
		"CREATE TABLE b(a int REFERENCES beds(id) ON DELETE SET NULL, z int CHECK (a IS NOT NULL))",
		"CREATE TABLE b(a int REFERENCES beds(id) ON DELETE SET NULL, CHECK (a IS NOT NULL))",
		"CREATE TABLE b(a int, b int, FOREIGN KEY(a,b) REFERENCES beds(id,n) ON DELETE SET NULL)",
		"CREATE TABLE b(a int REFERENCES beds(id) ON DELETE SET DEFAULT)",
		"CREATE TABLE b(a int REFERENCES beds(id) ON DELETE SET NULL, v int); CREATE UNIQUE INDEX ON b(v) WHERE a IS NULL",
		"CREATE TABLE b(a int REFERENCES beds(id) ON DELETE CASCADE DEFERRABLE)",
	} {
		if why, _ := MigrationProblems(sql); why == "" {
			t.Errorf("accepted %s", sql)
		}
	}
	for _, sql := range []string{
		"ALTER TABLE beds ADD plot int DEFAULT NULL REFERENCES plots(id) ON DELETE SET NULL",
		"ALTER TABLE beds ADD soil text DEFAULT 'it''s' CHECK (soil IN ('it''s'))",
		"CREATE TABLE b(a int REFERENCES beds(id) ON DELETE SET NULL)",
		"CREATE TABLE b(a int REFERENCES beds(id) ON DELETE SET NULL, id int PRIMARY KEY, CHECK (id > 0))",
	} {
		if why, _ := MigrationProblems(sql); why != "" {
			t.Errorf("%s: %s", sql, why)
		}
	}
}

func TestMigrationObjectIdentity(t *testing.T) {
	t.Parallel()
	for _, sql := range []string{
		"CREATE VIEW tÖtals AS SELECT 1 AS n; CREATE OR REPLACE VIEW tötals AS SELECT 2 AS n",
		"CREATE FUNCTION f(text) RETURNS int LANGUAGE SQL AS $$SELECT 1$$; CREATE OR REPLACE FUNCTION f(int) RETURNS int LANGUAGE SQL AS $$SELECT 2$$",
		"CREATE VIEW v AS SELECT 1; CREATE OR REPLACE VIEW v AS SELECT 2",
		"CREATE OR REPLACE PROCEDURE p() LANGUAGE SQL AS $$SELECT 1$$",
		"CREATE TABLE tÖtals(id int); DROP TABLE tötals",
		"CREATE TABLE \"T\"(id int); DROP TABLE t",
		"CREATE TABLE \"public.t\"(id int); DROP TABLE public.t",
		"CREATE TABLE a(id int); DROP VIEW a",
		"CREATE FUNCTION f(text) RETURNS int LANGUAGE SQL AS $$SELECT 1$$; DROP FUNCTION f(int)",
		"CREATE FUNCTION f(text) RETURNS int LANGUAGE SQL AS $$SELECT 1$$; DROP PROCEDURE f(text)",
		"CREATE TABLE " + strings.Repeat("x", 64) + "(id int)",
	} {
		if why, _, _, _ := readMigrations([]string{sql}); why == "" {
			t.Errorf("accepted %s", sql)
		}
	}
	for _, sql := range []string{
		"CREATE TABLE TÖtals(id int); DROP TABLE \"tÖtals\"",
		"CREATE FUNCTION f(text) RETURNS int LANGUAGE SQL AS $$SELECT 1$$; DROP FUNCTION f(text)",
	} {
		if why, _, _, _ := readMigrations([]string{sql}); why != "" {
			t.Errorf("%s: %s", sql, why)
		}
	}
}

func TestMigrationRequiresCompleteStatements(t *testing.T) {
	t.Parallel()
	for _, sql := range []string{
		"CREATE TABLE foo(a int DEFAULT 1 + pg_temp.opaque()); INSERT INTO foo DEFAULT VALUES",
		"CREATE TABLE foo(a int DEFAULT now()::text)",
		"CREATE TABLE foo(a int DEFAULT 1) AS SELECT 1",
		"CREATE TABLE foo(a mystery)",
		"CREATE TABLE foo(a uuid[] DEFAULT gen_random_uuid())",
		"CREATE TABLE foo(a uuid[)",
		"CREATE VIEW v AS",
		"CREATE VIEW v AS SELECT B'2'",
		"CREATE VIEW v AS SELECT E'x'\nE'y'",
		"CREATE VIEW v AS SELECT 1 FROM",
		"CREATE VIEW v AS SELECT 1 FROM t UNION",
		"CREATE VIEW v AS SELECT FROM",
		"CREATE VIEW v AS SELECT 1 FROM t WHERE",
		"CREATE VIEW v AS SELECT btrim(1,)",
		"CREATE VIEW v AS SELECT 1 + opaque()",
		"CREATE INDEX ON x ((id ^ 1000))",
		"CREATE INDEX ON x (id) WHERE opaque(id)",
		"CREATE INDEX ON x (id) INCLUDE (f(id))",
		"CREATE INDEX ON x (id) WITH (fillfactor = 70)",
		"CREATE TABLE foo(a int); CREATE UNIQUE INDEX ON foo ((opaque(a)))",
		"CREATE FUNCTION f() RETURNS int LANGUAGE sql AS $$SELECT 1; SELECT opaque()$$",
		"CREATE FUNCTION f() RETURNS int LANGUAGE sql AS $$SELECT 1$$ SECURITY DEFINER",
		"CREATE TABLE x(a int); ALTER TABLE x ADD b int DEFAULT 1 + opaque()",
		"CREATE TABLE x(a int); DROP TABLE x CASCADE",
		"INSERT INTO x(a) VALUES (1 + opaque())",
		"INSERT INTO x(a) VALUES (1,2)",
		"INSERT INTO a (b) VALUES ('DROP TABLE a', now())",
		"ALTER TABLE x ADD b int; UPDATE x SET b = 1 + opaque()",
		"DELETE FROM x WHERE opaque()",
		"TRUNCATE x RESTART IDENTITY",
		"CREATE TABLE x(a int); CREATE POLICY p ON x USING (opaque())",
	} {
		if why, _ := MigrationProblems(sql); why == "" {
			t.Errorf("accepted %s", sql)
		}
	}
}

func TestMigrationBudgets(t *testing.T) {
	t.Parallel()
	const comment = "COMMENT ON TABLE x IS 'a';"
	for _, delta := range []int{-1, 0, 1} {
		over := delta > 0
		pad := func(n int) string { return comment + strings.Repeat(" ", n-len(comment)) }
		check := func(label string, files ...string) {
			t.Helper()
			why, kept := migrationProblems(files)
			if (why != "") != over || kept != "" || over && !strings.Contains(why, "limit") && label != "depth" {
				t.Errorf("%s delta %d: %q %q", label, delta, why, kept)
			}
		}
		check("blob", pad(maxSQLBlob+delta))
		check("change", pad(maxSQLBlob), pad(maxSQLChange-maxSQLBlob-100), pad(100+delta))
		check("statements", comment, strings.Repeat(comment, maxSQLStatements-1+delta))
		// Five prefix tokens and the last literal leave n tokens to fill.
		// A leading minus on the last literal contributes one extra token.
		n := maxSQLTokens + delta - 6
		last := "1"
		if n%2 != 0 {
			last = "-1"
		}
		check("tokens", "CREATE VIEW v AS SELECT "+strings.Repeat("1,", n/2)+last)
		depth := sqlDepth + delta
		check("depth", "CREATE VIEW v AS SELECT "+strings.Repeat("btrim(", depth)+"'a'"+strings.Repeat(")", depth))
		diagnostic := strings.Repeat("x", maxSQLDiagnostic+delta)
		if got := sqlDiagnostic(diagnostic); len(got) > maxSQLDiagnostic || (got != diagnostic) != over {
			t.Errorf("diagnostic delta %d: %d bytes", delta, len(got))
		}
	}
	if why, _ := migrationProblems([]string{"DROP TABLE x;", strings.Repeat(" ", maxSQLBlob+1)}); !strings.Contains(why, "limit") || strings.Contains(why, "DROP") {
		t.Fatalf("classified a prefix: %q", why)
	}
	if why, _ := MigrationProblems(strings.Repeat("DROP TABLE abc;", maxSQLStatements)); why == "" || len(why) > maxSQLDiagnostic {
		t.Fatalf("unbounded diagnostics: %d bytes", len(why))
	}
}

func TestMigrationSpecialNames(t *testing.T) {
	t.Parallel()
	for _, word := range []string{
		"current_user", "current_role", "session_user", "user", "current_date",
		"current_time", "current_timestamp", "localtime", "localtimestamp",
		"current_catalog", "current_schema", "system_user", "case", "end", "when", "else",
		"true", "false", "null", "default", "cast", "check", "primary",
	} {
		col := `"` + word + `"`
		prefix := "ALTER TABLE beds ADD " + col + " text NOT NULL DEFAULT 'n' CHECK ("
		for _, left := range []string{word, strings.ToUpper(word), "beds." + col} {
			if why, _ := MigrationProblems(prefix + left + " IN ('n'))"); why == "" {
				t.Errorf("accepted ambiguous operand %s", left)
			}
		}
		if why, _ := MigrationProblems(prefix + col + " IN ('n'))"); why != "" {
			t.Errorf("quoted %s: %s", col, why)
		}
	}
}

func TestMigrationForeignKeysAcrossFiles(t *testing.T) {
	t.Parallel()
	const child = "CREATE TABLE b(a int REFERENCES beds(id) ON DELETE SET NULL);"
	const key = "CREATE UNIQUE INDEX ON b(a);"
	const incoming = "CREATE TABLE c(k int REFERENCES b(a) ON DELETE CASCADE);"
	for _, files := range [][]string{
		{child, key, incoming, "INSERT INTO b VALUES (1); INSERT INTO c VALUES (1)"},
		{child, key},
		{child, incoming},
		{child, "CREATE TABLE c(k int REFERENCES public.b(a) ON DELETE CASCADE)"},
		{incoming, "ALTER TABLE public.b ADD a int REFERENCES beds(id) ON DELETE SET NULL"},
		{"CREATE TABLE b(a int REFERENCES b(a) ON DELETE SET NULL)"},
		{"INSERT INTO b VALUES (1)", "ALTER TABLE b ADD a int REFERENCES beds(id) ON DELETE SET NULL"},
		{child, "INSERT INTO public.b VALUES (1)"},
		{child, "UPDATE b SET a = 1"},
		{"CREATE TABLE b(a int REFERENCES beds(id) ON DELETE CASCADE)", "INSERT INTO b VALUES (1)"},
		{"CREATE TABLE b(id int)", "ALTER TABLE b ADD a int REFERENCES beds(id) ON DELETE SET NULL", key},
		{"ALTER TABLE b ADD a int REFERENCES beds(id) ON DELETE SET NULL", "UPDATE b SET a = 1"},
		{"CREATE TABLE b(a int REFERENCES beds(id) ON DELETE CASCADE)", "ALTER TABLE beds ADD val int", "UPDATE beds SET val = 2", "INSERT INTO b VALUES (1)"},
	} {
		if why, _ := migrationProblems(files); why == "" {
			t.Errorf("unprotected reference in %v", files)
		}
	}
	if why, _ := migrationProblems([]string{
		"CREATE TABLE b(a int REFERENCES beds(id) ON DELETE SET NULL, k int)",
		"CREATE UNIQUE INDEX ON b(k)",
		"CREATE TABLE c(k int REFERENCES b(k) ON DELETE CASCADE)",
	}); why != "" {
		t.Errorf("unrelated key refused: %s", why)
	}
}

func TestMigrationRoutineOverloads(t *testing.T) {
	t.Parallel()
	const define = "CREATE FUNCTION btrim(int) RETURNS void LANGUAGE SQL AS $$DELETE FROM beds$$;"
	const check = "CREATE TABLE sample(a int CHECK ((btrim(a) IS NULL) IN (TRUE, FALSE)));"
	for _, files := range [][]string{
		{define, check, "INSERT INTO sample VALUES (1)"},
		{define + check + "INSERT INTO sample VALUES (1)"},
		{"CREATE FUNCTION btrim(int) RETURNS int LANGUAGE SQL AS $$SELECT 1$$", "CREATE VIEW v AS SELECT btrim(1)"},
		{"CREATE FUNCTION public.now() RETURNS int LANGUAGE SQL AS $$SELECT 1$$", "CREATE TABLE b(dt timestamptz DEFAULT now())"},
		{"CREATE FUNCTION \"jsonb_typeof\"(int) RETURNS int LANGUAGE SQL AS $$SELECT 1$$", "CREATE TABLE b(a int CHECK (jsonb_typeof(a) = 1))"},
	} {
		if why, _ := migrationProblems(files); why == "" {
			t.Errorf("accepted overload: %v", files)
		}
	}
}

// TestMigrationRefusesWhatItCannotPlace: a new function's name may be one the live version calls (a
// constant-returning overload could then answer its calls), TRUNCATE ignores ON DELETE and cascades
// over keys the reader cannot see, and a pg_ name resolves to the system catalogs first. Each is
// refused, not judged.
func TestMigrationRefusesWhatItCannotPlace(t *testing.T) {
	t.Parallel()
	for _, files := range [][]string{
		{"CREATE FUNCTION lower(int) RETURNS int LANGUAGE SQL AS $$SELECT 1$$"},
		{"CREATE FUNCTION garden_size() RETURNS int LANGUAGE SQL AS $$SELECT 1$$"},
		{"CREATE FUNCTION f() RETURNS int LANGUAGE SQL AS $$SELECT 1$$", "DROP FUNCTION f()"}, // it is there between the two
		{"TRUNCATE beds"},
		{"TRUNCATE TABLE public.beds"},
		{"CREATE TABLE a(id int PRIMARY KEY)", "CREATE TABLE b(a int REFERENCES a(id) ON DELETE CASCADE)", "TRUNCATE a"},
		{"CREATE TABLE a(id int PRIMARY KEY)", "ALTER TABLE beds ADD a int REFERENCES a(id) ON DELETE SET NULL", "TRUNCATE a"},
		{"CREATE TABLE a(id int)", "TRUNCATE a CASCADE"},
		{"CREATE TABLE pg_settings(id int)", "INSERT INTO pg_settings VALUES (1)"},
		{`CREATE TABLE "pg_garden"(id int)`},
		{"CREATE TABLE garden(pg_id int)"},
		{"CREATE VIEW v AS SELECT 1 FROM pg_authid"},
		{"CREATE TABLE a(id int)", "DELETE FROM PG_Largeobject"},
		{"COMMENT ON TABLE pg_class IS 'x'"},
	} {
		if why, _ := migrationProblems(files); why == "" {
			t.Errorf("accepted %v", files)
		}
	}
	for _, files := range [][]string{
		{"CREATE TABLE a(id int)", "TRUNCATE a"},
		{"CREATE TABLE a(id int PRIMARY KEY)", "CREATE TABLE b(a int REFERENCES a(id) ON DELETE CASCADE)", "TRUNCATE b"},
		{"COMMENT ON TABLE garden IS 'pg_class is not read'"},
	} {
		if why, kept := migrationProblems(files); why != "" || kept != "" {
			t.Errorf("%v: %q %q", files, why, kept)
		}
	}
}

func TestMigrationQualification(t *testing.T) {
	t.Parallel()
	for _, sql := range []string{
		"CREATE TABLE a(id int); DROP TABLE public.a",
		"CREATE TABLE public.a(id int); DROP TABLE a",
		"CREATE TABLE public.a(id int); ALTER TABLE a DROP COLUMN id",
		"CREATE TABLE a(id int); CREATE UNIQUE INDEX ON public.a(id)",
		"ALTER TABLE a ADD n int; UPDATE public.a SET n = 1",
		"CREATE TABLE \"public.a\"(id int); DROP TABLE public.a",
		"CREATE FUNCTION f(int) RETURNS int LANGUAGE SQL AS $$SELECT 1$$; DROP FUNCTION public.f(int)",
	} {
		if why, _ := MigrationProblems(sql); why == "" {
			t.Errorf("mixed qualification accepted: %s", sql)
		}
	}
	for _, sql := range []string{
		"CREATE TABLE a(id int); DROP TABLE a",
		"CREATE TABLE public.a(id int); DROP TABLE public.a",
		"CREATE TABLE \"public\".a(id int); DROP TABLE public.\"a\"",
	} {
		if why, _ := MigrationProblems(sql); why != "" {
			t.Errorf("%s: %s", sql, why)
		}
	}
}

func TestMigrationViewOperators(t *testing.T) {
	t.Parallel()
	for _, expr := range []string{"CASE", "CASE WHEN", "CURRENT_USER", "1 AS CASE", "1 FROM t AS", "1 WHERE 1 > = 0"} {
		if why, _ := MigrationProblems("CREATE VIEW v AS SELECT " + expr); why == "" {
			t.Errorf("accepted incomplete SELECT %s", expr)
		}
	}
	for _, op := range []string{">=", "<=", "<>", "!=", "||", "::"} {
		var budget sqlBudget
		stmt, err := budget.statementsIn(op)
		if err != nil || len(stmt) != 1 || len(stmt[0]) != 1 || stmt[0][0] != (sqlToken{'o', op}) {
			t.Fatalf("operator %s: %v %v", op, stmt, err)
		}
		const prefix = "CREATE VIEW v AS SELECT 1 WHERE 1 "
		if op != "||" && op != "::" {
			if why, _ := MigrationProblems(prefix + op + " 0"); why != "" {
				t.Errorf("contiguous %s: %s", op, why)
			}
		}
		for _, gap := range []string{" ", "\n", "/* gap */", "-- gap\n"} {
			split := op[:1] + gap + op[1:]
			parts, err := budget.statementsIn(split)
			if err != nil || len(parts) != 1 || len(parts[0]) != 2 || parts[0][0].text != op[:1] || parts[0][1].text != op[1:] {
				t.Fatalf("split operator %q: %v %v", split, parts, err)
			}
			if why, _ := MigrationProblems(prefix + split + " 0"); why == "" {
				t.Errorf("accepted split %q", split)
			}
		}
	}
}

func TestMigrationIndirectWrites(t *testing.T) {
	t.Parallel()
	const child = "CREATE TABLE b(a int REFERENCES beds(id) ON DELETE CASCADE);"
	const view = "CREATE VIEW seed_b AS SELECT a FROM b;"
	const seed = "INSERT INTO seed_b VALUES (1);"
	const reuse = "CREATE VIEW scratch AS SELECT size FROM beds;"
	for _, files := range [][]string{
		{child + view + seed},
		{child, view, seed},
		{child, view, "CREATE VIEW again AS SELECT a FROM seed_b", "INSERT INTO again VALUES (1)"},
		{view, "INSERT INTO public.seed_b VALUES (1)"},
		{view, "DELETE FROM seed_b"},
		{child, "INSERT INTO unknown_target VALUES (1)"},
		{"INSERT INTO unknown_target VALUES (1)", child},
		{"CREATE TABLE scratch(id int)", "ALTER TABLE scratch ADD size int", "DROP TABLE scratch", reuse, "UPDATE scratch SET size = 0"},
		{"ALTER TABLE scratch ADD size int", "CREATE TABLE public.scratch(id int)", "DROP TABLE public.scratch", "UPDATE scratch SET size = 0"},
		{"CREATE VIEW v AS SELECT 1 FROM (beds)"},
		{"CREATE TABLE sample(a int CHECK ((btrim(a) IS NULL) IN (TRUE, FALSE)))", "INSERT INTO sample VALUES (1)"},
		{"CREATE TABLE sample(a int CHECK (jsonb_typeof(a) IS NULL))"},
	} {
		if why, _ := migrationProblems(files); why == "" {
			t.Errorf("accepted %v", files)
		}
	}
	for _, files := range [][]string{
		{child, "CREATE TABLE flowers(id int)", "INSERT INTO flowers VALUES (1)"},
		{"ALTER TABLE beds ADD depth int", "UPDATE beds SET depth = 2"},
		{"CREATE VIEW v AS SELECT 1 FROM (beds JOIN plots ON beds.id = plots.id)"},
		{"CREATE VIEW v AS SELECT 1 FROM ((beds JOIN plots ON beds.id = plots.id) JOIN x ON x.id = beds.id)"},
		{"CREATE TABLE logs(data jsonb CHECK (jsonb_typeof(data) = 'array'))"},
	} {
		if why, _ := migrationProblems(files); why != "" {
			t.Errorf("%v: %s", files, why)
		}
	}
}
