package db_test

import (
	"os"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

const runLinksMigration = "20261129T2227_grimm_workflow_run_links.sql"

// shippedUpTo is the shipped migrations, without stop and every one that sorts after it.
func shippedUpTo(t *testing.T, stop string) fstest.MapFS {
	t.Helper()
	names, err := db.ShippedMigrations()
	if err != nil {
		t.Fatal(err)
	}
	out := fstest.MapFS{}
	for _, n := range names {
		if n == stop {
			return out
		}
		b, err := os.ReadFile("migrations/" + n)
		if err != nil {
			t.Fatal(err)
		}
		out[n] = &fstest.MapFile{Data: b}
	}
	t.Fatalf("%s is not shipped", stop)
	return nil
}

// A database at main's schema (before the run-links migration), with a session's requested
// proposal whose run started, a pending proposal, attached items and both kinds of prefill,
// upgrades with every row kept: requested links get their run, attachments and prefills stay,
// and the session's items read the same.
func TestRunLinksMigrationUpgradesExistingRows(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := d.Owner.Exec(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec(`DROP SCHEMA public CASCADE`)
	exec(`CREATE SCHEMA public`)
	// The read-only role's grants on the schema went with it; give them back as dbtest does.
	ro := pgx.Identifier{d.Role}.Sanitize()
	exec(`GRANT USAGE ON SCHEMA public TO ` + ro)
	exec(`ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT SELECT ON TABLES TO ` + ro)
	if err := db.MigrateFrom(ctx, d.Owner, shippedUpTo(t, runLinksMigration)); err != nil {
		t.Fatalf("migrate to main's schema: %v", err)
	}
	twoAccounts(t, d)

	wf := workflow.NewEngine(d.Owner, time.Now)
	def := workflow.Starting
	def.Host = "ann-host"
	def.Orchestrator.Provider = "antigravity"
	def.Orchestrator.Model = "gemini-4-neon-medium"
	def.Orchestrator.Thinking = ""
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w"}
	def.Steps = []workflow.Step{{ID: "build", Kind: workflow.KindStep, Title: "Build", Instructions: "Build it"}}
	wfID, err := wf.CreateWorkflow(ctx, 1, "Factory Task", "Build", def)
	if err != nil {
		t.Fatal(err)
	}
	// Seed pre-migration proposals and runs directly against the pre-run-links schema so this
	// migration test does not depend on later schema additions to workflow_proposals or workflow_run_secrets.
	var stateJSON []byte
	if err := d.Owner.QueryRow(ctx, `SELECT jsonb_build_object('name', w.name, 'description', w.description,
		'version', w.version, 'isDefault', w.is_default, 'deleted', w.deleted_at IS NOT NULL, 'definition', v.definition)
		FROM workflows w JOIN workflow_versions v ON v.workflow_id = w.id AND v.version = w.version WHERE w.id = $1`, wfID).Scan(&stateJSON); err != nil {
		t.Fatal(err)
	}
	insertRun := func(input string) string {
		t.Helper()
		var id string
		if err := d.Owner.QueryRow(ctx, `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, repo, project_selected, created_at, updated_at)
			VALUES (1, $1, 1, 'ann-host', $2, $2, 'queued', '/w', true, now(), now()) RETURNING id::text`, wfID, input).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	insertProp := func(input, status string, startedRunID *string) string {
		t.Helper()
		var id string
		if err := d.Owner.QueryRow(ctx, `INSERT INTO workflow_proposals (account_id, proposer, operation, workflow_id, summary, before_state, proposed_state, status, created_at, expires_at, input, started_run_id)
			VALUES (1, 'grimm:x:mgr', 'run', $1, $2, $3, $3, $4, now(), now() + interval '7 days', $2, $5::uuid) RETURNING id::text`,
			wfID, input, stateJSON, status, startedRunID).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	startedRun := insertRun("Started request")
	started := insertProp("Started request", "applied", &startedRun)
	pending := insertProp("Pending request", "pending", nil)
	external := insertProp("Another session's request", "pending", nil)
	direct := insertRun("Started from the board")

	const (
		sess  = "11111111-1111-4111-8111-111111111111"
		other = "22222222-2222-4222-8222-222222222222"
	)
	for _, id := range []string{sess, other} {
		exec(`INSERT INTO grimm_sessions (id, account_id, host, repo, branch, status) VALUES ($1, 1, 'ann-host', '/w', 'grimm/x', 'active')`, id)
	}
	exec(`INSERT INTO grimm_workflow_runs (proposal_id, session_id, account_id, last_proposal_status) VALUES ($1, $2, 1, 'applied')`, started, sess)
	exec(`INSERT INTO grimm_workflow_runs (proposal_id, session_id, account_id) VALUES ($1, $2, 1)`, pending, sess)
	exec(`INSERT INTO grimm_workflow_runs (proposal_id, session_id, account_id) VALUES ($1, $2, 1)`, external, other)
	exec(`INSERT INTO grimm_workflow_attachments (session_id, account_id, proposal_id) VALUES ($1, 1, $2)`, sess, external)
	exec(`INSERT INTO grimm_workflow_attachments (session_id, account_id, run_id) VALUES ($1, 1, $2)`, sess, direct)
	exec(`INSERT INTO grimm_workflow_prefills (session_id, account_id, proposal_id, target_kind, summary) VALUES ($1, 1, $2, 'proposal', 'mine')`, sess, pending)
	exec(`INSERT INTO grimm_workflow_prefills (session_id, account_id, proposal_id, target_kind, summary) VALUES ($1, 1, $2, 'proposal', 'attached')`, sess, external)
	exec(`INSERT INTO grimm_workflow_prefills (session_id, account_id, run_id, target_kind, ask_event_id, reply_text) VALUES ($1, 1, $2, 'ask', 1, 'board run')`, sess, direct)

	items := func() string {
		t.Helper()
		rows, err := d.Owner.Query(ctx, `SELECT item_key || ':' || source || ':' || coalesce(run_id::text, '-') || ':' || proposal_status
			FROM grimm_session_workflow_items WHERE session_id = $1 ORDER BY item_key`, sess)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				t.Fatal(err)
			}
			out = append(out, s)
		}
		return strings.Join(out, "\n")
	}
	before := items()
	var prefillsBefore int
	_ = d.Owner.QueryRow(ctx, `SELECT count(*) FROM grimm_workflow_prefills`).Scan(&prefillsBefore)

	if err := db.Migrate(ctx, d.Owner); err != nil {
		t.Fatalf("upgrade: %v", err)
	}

	if after := items(); after != before {
		t.Fatalf("session items changed by the upgrade:\nbefore\n%s\nafter\n%s", before, after)
	}
	if !strings.Contains(before, direct+":attached:") || !strings.Contains(before, started+":session:"+startedRun) {
		t.Fatalf("items before the upgrade:\n%s", before)
	}
	var prefillsAfter int
	_ = d.Owner.QueryRow(ctx, `SELECT count(*) FROM grimm_workflow_prefills`).Scan(&prefillsAfter)
	if prefillsAfter != prefillsBefore || prefillsAfter != 3 {
		t.Fatalf("prefills %d -> %d", prefillsBefore, prefillsAfter)
	}
	var runID, mode, status string
	var id int64
	if err := d.Owner.QueryRow(ctx, `SELECT id, coalesce(run_id::text, ''), mode, link_status FROM grimm_workflow_runs WHERE proposal_id = $1`, started).Scan(&id, &runID, &mode, &status); err != nil {
		t.Fatal(err)
	}
	if id <= 0 || runID != startedRun || mode != "requested" || status != "active" {
		t.Fatalf("started link = %d %q %s/%s", id, runID, mode, status)
	}
	if got := strings1(t, d.Owner, `SELECT coalesce(run_id::text, '-') FROM grimm_workflow_runs WHERE proposal_id = '`+pending+`'`); len(got) != 1 || got[0] != "-" {
		t.Fatalf("pending link run = %v", got)
	}
	var proposalPrefill string
	if err := d.Owner.QueryRow(ctx, `SELECT proposal_prefill->>'summary' FROM grimm_workflow_run_status WHERE proposal_id = $1`, pending).Scan(&proposalPrefill); err != nil || proposalPrefill != "mine" {
		t.Fatalf("pending proposal prefill = %q, %v", proposalPrefill, err)
	}
	// The one-steerer rule holds for the requested link now that it carries its run.
	if _, err := d.Owner.Exec(ctx, `INSERT INTO grimm_workflow_runs (session_id, account_id, run_id, mode, link_status) VALUES ($1, 1, $2, 'steer', 'active')`, other, startedRun); err == nil {
		t.Fatal("a second steerer of the requested run was accepted")
	}
	// Tracking a run the session has attached shows it once, as tracked.
	exec(`INSERT INTO grimm_workflow_runs (session_id, account_id, run_id, mode) VALUES ($1, 1, $2, 'watch')`, sess, direct)
	if got := strings1(t, d.Owner, `SELECT source FROM grimm_session_workflow_items WHERE session_id = '`+sess+`' AND run_id = '`+direct+`'`); len(got) != 1 || got[0] != "tracked" {
		t.Fatalf("tracked and attached run items = %v", got)
	}
	// Released, it falls back to the attachment.
	exec(`UPDATE grimm_workflow_runs SET link_status = 'released' WHERE session_id = $1 AND run_id = $2`, sess, direct)
	if got := strings1(t, d.Owner, `SELECT source FROM grimm_session_workflow_items WHERE session_id = '`+sess+`' AND run_id = '`+direct+`'`); len(got) != 1 || got[0] != "attached" {
		t.Fatalf("released and attached run items = %v", got)
	}
	if err := db.CheckContract(ctx, d.Owner, d.Readonly); err != nil {
		t.Fatalf("contract: %v", err)
	}
}
