package runner

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Migrations in the merge queue. A deploy migrates the database while the version before it still
// serves, and a rollback puts that version back on the migrated schema. So a train's migrations must be
// ones the live version runs on: they add, and take nothing away that it reads or writes.

var (
	sqlNoise = regexp.MustCompile(`(?s)--[^\n]*|/\*.*?\*/|'(?:[^']|'')*'`)
	// sqlDollar is where a dollar-quoted body starts or ends: a function's own statements run later, not now.
	sqlDollar  = regexp.MustCompile(`\$[A-Za-z_]*\$`)
	sqlParens  = regexp.MustCompile(`\([^()]*\)`)
	sqlCreated = regexp.MustCompile(`^CREATE (?:OR REPLACE )?(?:UNLOGGED |MATERIALIZED )?(TABLE|VIEW|FUNCTION|TYPE|SEQUENCE) (?:IF NOT EXISTS )?([^ (]+)`)
	sqlDropped = regexp.MustCompile(`^DROP (?:MATERIALIZED )?(TABLE|VIEW|FUNCTION|TYPE|SEQUENCE|SCHEMA) (?:IF EXISTS )?([^ (;]+)`)
	sqlAltered = regexp.MustCompile(`^ALTER TABLE (?:IF EXISTS )?(?:ONLY )?([^ ]+) (.*)$`)
	sqlRetyped = regexp.MustCompile(`^ALTER (?:COLUMN )?[^ ]+ (?:SET DATA )?TYPE `)
	sqlAddsCol = regexp.MustCompile(`^ADD (?:COLUMN )?(?:IF NOT EXISTS )?([^ ]+) `)
	sqlDeletes = regexp.MustCompile(`(?:^|[^N] )DELETE FROM `)
)

// withoutBodies is s with its dollar-quoted bodies left out.
func withoutBodies(s string) string {
	var b strings.Builder
	for {
		at := sqlDollar.FindStringIndex(s)
		if at == nil {
			return b.String() + s
		}
		tag := s[at[0]:at[1]]
		b.WriteString(s[:at[0]])
		_, rest, ok := strings.Cut(s[at[1]:], tag)
		if !ok {
			return b.String()
		}
		s = rest
	}
}

// sqlStatements are src's statements in upper case, on one line each, without comments, strings and
// function bodies.
func sqlStatements(src string) []string {
	var out []string
	for _, s := range strings.Split(withoutBodies(sqlNoise.ReplaceAllString(src, " '' ")), ";") {
		if s = strings.Join(strings.Fields(strings.ToUpper(strings.ReplaceAll(s, `"`, ""))), " "); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func sqlName(s string) string { return strings.TrimPrefix(s, "PUBLIC.") }

// sqlActions are an ALTER TABLE's actions, split at the commas outside parentheses, with what is in
// parentheses left out.
func sqlActions(s string) []string {
	for sqlParens.MatchString(s) {
		s = sqlParens.ReplaceAllString(s, " ")
	}
	var out []string
	for _, a := range strings.Split(s, ",") {
		out = append(out, strings.Join(strings.Fields(a), " "))
	}
	return out
}

// MigrationProblems reads a migration for what the live version could not run on (breaks: a table,
// column, view or function taken away or changed under it, a column its inserts do not know they must
// fill) and for what taking the code back does not undo (keeps: rows deleted). Each is "" when there is
// nothing. It reads statements, not their effect: a tighter CHECK, for one, passes.
func MigrationProblems(src string) (breaks, keeps string) {
	stmts := sqlStatements(src)
	made := map[string]bool{}
	for _, s := range stmts {
		if m := sqlCreated.FindStringSubmatch(s); m != nil {
			made[m[1]+" "+sqlName(m[2])] = true
		}
	}
	var broke, kept []string
	add := func(to *[]string, what string) {
		if !slices.Contains(*to, what) {
			*to = append(*to, what)
		}
	}
	for _, s := range stmts {
		if m := sqlDropped.FindStringSubmatch(s); m != nil && !made[m[1]+" "+sqlName(m[2])] {
			add(&broke, "DROP "+m[1]+" "+strings.ToLower(sqlName(m[2])))
		}
		if m := sqlAltered.FindStringSubmatch(s); m != nil {
			table := sqlName(m[1])
			if made["TABLE "+table] {
				continue
			}
			for _, a := range sqlActions(m[2]) {
				if what := alterBreaks(a); what != "" {
					add(&broke, what+" on "+strings.ToLower(table))
				}
			}
		} else if strings.HasPrefix(s, "ALTER ") && strings.Contains(s, " RENAME ") {
			add(&broke, "RENAME of a "+strings.ToLower(strings.Fields(s)[1]))
		}
		if sqlDeletes.MatchString(s) {
			add(&kept, "DELETE")
		}
		if strings.HasPrefix(s, "TRUNCATE ") {
			add(&kept, "TRUNCATE")
		}
	}
	return strings.Join(broke, ", "), strings.Join(kept, ", ")
}

// alterBreaks is what an ALTER TABLE action takes from the live version, "" for nothing.
func alterBreaks(a string) string {
	switch {
	case strings.HasPrefix(a, "DROP CONSTRAINT"):
		return ""
	case strings.HasPrefix(a, "DROP "):
		return "DROP COLUMN"
	case strings.HasPrefix(a, "RENAME "), strings.HasPrefix(a, "SET SCHEMA "):
		return "RENAME"
	case sqlRetyped.MatchString(a):
		return "a column's TYPE changed"
	case strings.HasPrefix(a, "ALTER ") && strings.HasSuffix(a, " SET NOT NULL"):
		return "SET NOT NULL"
	}
	if m := sqlAddsCol.FindStringSubmatch(a + " "); m != nil && strings.Contains(a, " NOT NULL") && !strings.Contains(a, " DEFAULT") && !strings.Contains(a, " GENERATED") &&
		!slices.Contains([]string{"CONSTRAINT", "CHECK", "UNIQUE", "PRIMARY", "FOREIGN", "EXCLUDE"}, m[1]) {
		return "a new column NOT NULL with no DEFAULT"
	}
	return ""
}

// changeMigrations reads the migrations head changes since base: why the live version could not run on
// them, and why the change cannot be taken back with others.
func changeMigrations(ctx context.Context, env []string, repo, base, head string) (breaks, keeps string, err error) {
	old, err := gitPaths(ctx, env, repo, "diff", "-z", "--name-only", "--no-renames", "--diff-filter=a", base, head, "--", migrationsDir)
	if err != nil {
		return "", "", err
	}
	if len(old) > 0 {
		return "it changes " + listed(old, 5) + ", which main has and the live database already ran", "", nil
	}
	m, err := addedMigrations(ctx, env, repo, base, head)
	if err != nil {
		return "", "", err
	}
	var all strings.Builder // together: one may change what another of the change made
	for _, n := range m.names {
		b, err := gitBytes(ctx, env, repo, "show", head+":"+migrationsDir+n+".sql")
		if err != nil {
			return "", "", err
		}
		all.Write(b)
		all.WriteString("\n;\n")
	}
	breaks, keeps = MigrationProblems(all.String())
	if breaks != "" {
		breaks = "main's live version cannot run on its migration: " + breaks
	}
	if keeps != "" {
		keeps = "taking its code back does not bring back the rows its migration removes (" + keeps + ")"
	}
	return breaks, keeps, nil
}

// MigrationMove is a migration's file name as its change has it, and in the train.
type MigrationMove struct {
	From string `json:"from"`
	To   string `json:"to"`
}

const migrationTime = "20060102T1504"

// orderMigrations renames the migrations head, checked out in dir, adds on onto when one of them does
// not run after every one onto has: all of them, in their own order, from now or the minute after
// onto's newest. The names they are called by in the change's files move too, in its last commit.
func orderMigrations(ctx context.Context, env []string, dir, onto, head string, now time.Time) (string, []MigrationMove, error) {
	stale, err := StaleMigrations(ctx, env, dir, head, onto)
	if err != nil || len(stale) == 0 {
		return head, nil, err
	}
	m, err := addedMigrations(ctx, env, dir, onto, head)
	if err != nil {
		return "", nil, err
	}
	have, err := gitPaths(ctx, env, dir, "ls-tree", "-z", "--name-only", onto, "--", migrationsDir)
	if err != nil {
		return "", nil, err
	}
	at := now.UTC().Truncate(time.Minute)
	for _, p := range have {
		if f := migrationFile.FindStringSubmatch(p); f != nil {
			if t, err := time.Parse(migrationTime, f[1][:len(migrationTime)]); err == nil && !t.Before(at) {
				at = t.Add(time.Minute)
			}
		}
	}
	files, err := changedPaths(ctx, env, dir, onto, head)
	if err != nil {
		return "", nil, err
	}
	var moves []MigrationMove
	for i, name := range m.names {
		to := at.Add(time.Duration(i)*time.Minute).Format(migrationTime) + "_" + m.stems[i]
		if _, err := git(ctx, env, dir, "mv", migrationsDir+name+".sql", migrationsDir+to+".sql"); err != nil {
			return "", nil, err
		}
		moves = append(moves, MigrationMove{From: name + ".sql", To: to + ".sql"})
	}
	if err := renameIn(dir, files, moves); err != nil {
		return "", nil, err
	}
	if _, err := git(ctx, env, dir, "add", "-A"); err != nil {
		return "", nil, err
	}
	if _, err := git(ctx, env, dir, "commit", "-q", "--amend", "--no-edit", "--no-verify", "--allow-empty"); err != nil {
		return "", nil, fmt.Errorf("renaming its migrations: %w", err)
	}
	h, err := git(ctx, env, dir, "rev-parse", "HEAD")
	return h, moves, err
}
