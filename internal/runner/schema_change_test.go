package runner

import "testing"

// Which migrations must say how the schema grows: those with a statement that makes or drops what is counted.
func TestSchemaChange(t *testing.T) {
	t.Parallel()
	const before = `CREATE TABLE hosts (name text); CREATE VIEW host_status AS SELECT name FROM hosts; CREATE VIEW gone AS SELECT 1; DROP VIEW gone;
		CREATE FUNCTION touch() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NEW; END $$;`
	for _, tt := range []struct{ name, sql, want string }{
		{"a table", `CREATE TABLE widgets (id bigint PRIMARY KEY);`, "CREATE TABLE widgets"},
		{"a table that may be there", `create table if not exists public."widgets" (id bigint);`, "CREATE TABLE widgets"},
		{"a table of another make", `CREATE UNLOGGED TABLE widgets AS SELECT 1 AS id;`, "CREATE TABLE widgets"},
		{"a view", `CREATE VIEW host_names WITH (security_invoker = true) AS SELECT name FROM hosts;`, "CREATE VIEW host_names"},
		{"a function", `CREATE FUNCTION f() RETURNS int LANGUAGE sql AS $$ SELECT 1 $$;`, "CREATE FUNCTION f"},
		{"a trigger", `CREATE TRIGGER touched AFTER INSERT ON hosts FOR EACH ROW EXECUTE FUNCTION touch();`, "CREATE TRIGGER touched"},
		{"a constraint trigger", `CREATE CONSTRAINT TRIGGER touched AFTER INSERT ON hosts FOR EACH ROW EXECUTE FUNCTION touch();`, "CREATE TRIGGER touched"},

		{"a view and a function replaced", `CREATE OR REPLACE VIEW host_status AS SELECT 1; CREATE OR REPLACE FUNCTION touch() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NULL; END $$;`, ""},
		{"a view that replaces none", `CREATE OR REPLACE VIEW host_names AS SELECT 1;`, "CREATE VIEW host_names"},
		{"a view that replaces one dropped before", `CREATE OR REPLACE VIEW gone AS SELECT 1;`, "CREATE VIEW gone"},
		{"a view dropped and made again", `DROP VIEW host_status; CREATE VIEW host_status AS SELECT 1;`, "DROP VIEW host_status"},

		{"a table dropped with its views", `DROP TABLE IF EXISTS hosts CASCADE;`, "DROP TABLE hosts"},
		{"a function dropped", `DROP FUNCTION touch(int, text);`, "DROP FUNCTION touch"},
		{"a trigger dropped", `DROP TRIGGER touched ON hosts;`, "DROP TRIGGER touched"},
		{"a type dropped with what uses it", `DROP TYPE colour CASCADE;`, "DROP TYPE COLOUR CASCADE"},
		{"a type dropped", `DROP TYPE colour; DROP INDEX hosts_name;`, ""},

		{"a column", `ALTER TABLE hosts ADD COLUMN colour text;`, "ADD COLUMN on hosts"},
		{"a column without the word", `ALTER TABLE IF EXISTS ONLY public.hosts ADD IF NOT EXISTS colour text;`, "ADD COLUMN on hosts"},
		{"a column after another change", `ALTER TABLE hosts ALTER COLUMN name SET DEFAULT coalesce('a', 'b'), ADD colour text;`, "ADD COLUMN on hosts"},
		{"a column dropped", `ALTER TABLE hosts DROP COLUMN name;`, "DROP COLUMN on hosts"},
		{"changes that add no column", `ALTER TABLE hosts ADD CONSTRAINT short CHECK (length(name) < 9), ADD CHECK (name <> ''), ADD PRIMARY KEY (name, kind), DROP CONSTRAINT hosts_once;
			ALTER TABLE hosts ALTER COLUMN name DROP NOT NULL, ALTER name DROP DEFAULT; ALTER TABLE hosts RENAME COLUMN name TO title; ALTER TABLE hosts ENABLE ROW LEVEL SECURITY;`, ""},

		{"words that are no statement", `-- CREATE TABLE widgets (id int);
			/* DROP TABLE hosts; */ INSERT INTO settings VALUES ('x; CREATE TABLE widgets (id int); DROP VIEW host_status');
			COMMENT ON TABLE hosts IS 'ALTER TABLE hosts ADD COLUMN colour text;';
			CREATE OR REPLACE FUNCTION touch() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN CREATE TABLE widgets (id int); DROP TABLE hosts; END $$;`, ""},
		{"what is not counted", `CREATE INDEX hosts_name ON hosts (name); CREATE POLICY own ON hosts USING (true); CREATE TYPE colour AS ENUM ('red'); GRANT SELECT ON hosts TO someone;`, ""},
		{"a table for the migration alone", `CREATE TEMP TABLE kept ON COMMIT DROP AS SELECT 1 AS id; ALTER TABLE kept ADD COLUMN n int; DROP TABLE kept;`, ""},
		{"a real table beside it", `CREATE TEMPORARY TABLE kept (id int); DROP TABLE kept, hosts;`, "DROP TABLE hosts"},
		{"SQL it cannot read", `SELECT 'a' 'b';`, "SQL it cannot read (continued string literal)"},
	} {
		if got := SchemaChange(tt.sql, before); got != tt.want {
			t.Errorf("%s: SchemaChange = %q, want %q", tt.name, got, tt.want)
		}
	}
}
