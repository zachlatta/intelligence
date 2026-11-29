package db_test

import (
	"testing"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/grimm"
)

const (
	landNotesMigration = "20261129T1940_grimm_seed_directive_lands_desk_notes"
	oldSeedDirective   = "Never push, deploy, publish, open pull requests or send external messages."
)

// Active sessions whose seed rule is still Intelligence's old one get the new rule as a fresh
// directive (so running workers have it pushed with their next message); a seed the human removed
// or a rule someone else wrote, and archived sessions, are left alone.
func TestLandNotesMigrationReplacesOnlyUntouchedSeedRules(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	twoAccounts(t, d)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := d.Owner.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	session := func(id, status string) {
		exec(`INSERT INTO grimm_sessions (id, account_id, host, repo, branch, status) VALUES ($1, 1, 'ann-host', '/w/desk', 'grimm/x', $2)`, id, status)
	}
	const (
		live     = "11111111-1111-4111-8111-111111111111"
		removed  = "22222222-2222-4222-8222-222222222222"
		custom   = "33333333-3333-4333-8333-333333333333"
		archived = "44444444-4444-4444-8444-444444444444"
	)
	session(live, "active")
	session(removed, "active")
	session(custom, "active")
	session(archived, "archived")
	for _, id := range []string{live, removed, archived} {
		exec(`INSERT INTO grimm_directives (session_id, account_id, seq, text, added_by) VALUES ($1, 1, 1, $2, 'intelligence')`, id, oldSeedDirective)
	}
	exec(`INSERT INTO grimm_directives (session_id, account_id, seq, text, added_by) VALUES ($1, 1, 2, 'Use tabs', 'grimm')`, live)
	exec(`UPDATE grimm_directives SET removed_at = now() WHERE session_id = $1`, removed)
	exec(`INSERT INTO grimm_directives (session_id, account_id, seq, text, added_by) VALUES ($1, 1, 1, 'Pushing is fine', 'human')`, custom)

	check := func(round string) {
		t.Helper()
		type row struct {
			seq     int
			text    string
			by      string
			removed bool
		}
		got := map[string][]row{}
		rows, err := d.Owner.Query(ctx, `SELECT session_id::text, seq, text, added_by, removed_at IS NOT NULL FROM grimm_directives ORDER BY session_id, seq`)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var id string
			var r row
			if err := rows.Scan(&id, &r.seq, &r.text, &r.by, &r.removed); err != nil {
				t.Fatal(err)
			}
			got[id] = append(got[id], r)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		want := map[string][]row{
			live:     {{1, oldSeedDirective, "intelligence", true}, {2, "Use tabs", "grimm", false}, {3, grimm.SeedDirective, "intelligence", false}},
			removed:  {{1, oldSeedDirective, "intelligence", true}},
			custom:   {{1, "Pushing is fine", "human", false}},
			archived: {{1, oldSeedDirective, "intelligence", false}},
		}
		for id, w := range want {
			if len(got[id]) != len(w) {
				t.Fatalf("%s: session %s directives %+v, want %+v", round, id, got[id], w)
			}
			for i := range w {
				if got[id][i] != w[i] {
					t.Fatalf("%s: session %s directives %+v, want %+v", round, id, got[id], w)
				}
			}
		}
	}
	replayMigration(t, d, landNotesMigration)
	check("first run")
	replayMigration(t, d, landNotesMigration)
	check("replay")
	if err := db.CheckContract(ctx, d.Owner, d.Readonly); err != nil {
		t.Fatal(err)
	}
}
